package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"mr-guard/ast"
)

func testViolations() []ast.Violation {
	return []ast.Violation{
		{RuleID: "STATIC_CONTEXT_LEAK", File: "f.kt", Line: 4, Message: "leak", Severity: ast.SeverityBlocker},
		{RuleID: "THREAD_SLEEP", File: "f.kt", Line: 9, Message: "sleep", Severity: ast.SeverityWarn},
	}
}

func server(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

func writeChat(t *testing.T, w http.ResponseWriter, content string) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": content}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(payload)
}

func TestVerifyBatchParsesVerdicts(t *testing.T) {
	srv := server(t, func(w http.ResponseWriter, r *http.Request) {
		writeChat(t, w, `{"verdicts":[
			{"index":0,"is_false_positive":false,"reason":"static field","gof_pattern":"DI","refactored_code":"val ctx = app"},
			{"index":1,"is_false_positive":true,"reason":"in a coroutine"}
		]}`)
	})

	client := NewClient(srv.URL, "m", "")
	got, err := client.VerifyBatch(context.Background(), "f.kt", testViolations(), []byte("package x\n"), 5)
	if err != nil {
		t.Fatalf("VerifyBatch: %v", err)
	}
	if got[0].IsFalsePositive || got[0].Reason != "static field" || !got[0].Reviewed {
		t.Fatalf("verdict 0 = %+v", got[0])
	}
	if !got[1].IsFalsePositive || !got[1].Reviewed {
		t.Fatalf("verdict 1 = %+v", got[1])
	}
	if client.Calls() != 1 {
		t.Fatalf("calls = %d, want 1", client.Calls())
	}
}

func TestVerifyBatchAcceptsBareArray(t *testing.T) {
	srv := server(t, func(w http.ResponseWriter, r *http.Request) {
		writeChat(t, w, "[{\"index\":0,\"is_false_positive\":true,\"reason\":\"safe\"},{\"index\":1,\"is_false_positive\":true,\"reason\":\"safe\"}]")
	})
	client := NewClient(srv.URL, "m", "")
	got, err := client.VerifyBatch(context.Background(), "f.kt", testViolations(), []byte("x\n"), 2)
	if err != nil {
		t.Fatalf("VerifyBatch: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d verdicts, want 2", len(got))
	}
}

func TestVerifyBatchAcceptsQuotedIndexAndFences(t *testing.T) {
	srv := server(t, func(w http.ResponseWriter, r *http.Request) {
		writeChat(t, w, "```json\n{\"verdicts\":[{\"index\":\"0\",\"is_false_positive\":false,\"reason\":\"a\"},{\"index\":\"1\",\"is_false_positive\":false,\"reason\":\"b\"}]}\n```")
	})
	client := NewClient(srv.URL, "m", "")
	got, err := client.VerifyBatch(context.Background(), "f.kt", testViolations(), []byte("x\n"), 2)
	if err != nil {
		t.Fatalf("VerifyBatch: %v", err)
	}
	if len(got) != 2 || !got[1].Reviewed {
		t.Fatalf("got %+v", got)
	}
}

// A partial answer must not be reported as a full review: the missing item has
// to stay unverified.
func TestVerifyBatchPartialAnswerIsAnError(t *testing.T) {
	srv := server(t, func(w http.ResponseWriter, r *http.Request) {
		writeChat(t, w, `{"verdicts":[{"index":0,"is_false_positive":false,"reason":"a"}]}`)
	})
	client := NewClient(srv.URL, "m", "")
	got, err := client.VerifyBatch(context.Background(), "f.kt", testViolations(), []byte("x\n"), 2)
	if err == nil || !strings.Contains(err.Error(), "1 of 2") {
		t.Fatalf("expected a partial-answer error, got %v", err)
	}
	if !got[0].Reviewed {
		t.Fatal("item 0 should keep its verdict")
	}
	if got[1].Reviewed {
		t.Fatal("item 1 must not be marked reviewed")
	}
}

func TestVerifyBatchDropsHallucinatedIndices(t *testing.T) {
	srv := server(t, func(w http.ResponseWriter, r *http.Request) {
		writeChat(t, w, `{"verdicts":[
			{"index":7,"is_false_positive":true,"reason":"nope"},
			{"index":0,"is_false_positive":false,"reason":"real"}
		]}`)
	})
	client := NewClient(srv.URL, "m", "")
	got, err := client.VerifyBatch(context.Background(), "f.kt", testViolations(), []byte("x\n"), 2)
	if err == nil {
		t.Fatal("expected an error for the missing second verdict")
	}
	if !got[0].Reviewed || got[0].IsFalsePositive {
		t.Fatalf("index 0 = %+v", got[0])
	}
}

func TestCacheAvoidsSecondCall(t *testing.T) {
	var requests int32
	srv := server(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		writeChat(t, w, `{"verdicts":[{"index":0,"is_false_positive":false,"reason":"a"},{"index":1,"is_false_positive":false,"reason":"b"}]}`)
	})

	client := NewClient(srv.URL, "m", "")
	content := []byte("class A\n")
	if _, err := client.VerifyBatch(context.Background(), "f.kt", testViolations(), content, 2); err != nil {
		t.Fatal(err)
	}
	got, err := client.VerifyBatch(context.Background(), "f.kt", testViolations(), content, 2)
	if err != nil {
		t.Fatal(err)
	}
	if n := atomic.LoadInt32(&requests); n != 1 {
		t.Fatalf("made %d requests, want 1 (second run should be cached)", n)
	}
	for i, v := range got {
		if !v.Cached {
			t.Fatalf("verdict %d should be marked cached", i)
		}
	}
	if client.CacheHits() != 2 {
		t.Fatalf("cache hits = %d, want 2", client.CacheHits())
	}
}

// Some OpenAI-compatible servers reject response_format; the client must drop
// it and carry on instead of failing the run.
func TestResponseFormatRejectionFallsBack(t *testing.T) {
	var calls int32
	srv := server(t, func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		body, _ := io.ReadAll(r.Body)
		if n == 1 {
			if !strings.Contains(string(body), "response_format") {
				t.Errorf("first request should have asked for JSON mode: %s", body)
			}
			http.Error(w, "unknown field response_format", http.StatusBadRequest)
			return
		}
		if strings.Contains(string(body), "response_format") {
			t.Errorf("retry should have dropped response_format: %s", body)
		}
		writeChat(t, w, `{"verdicts":[{"index":0,"is_false_positive":false,"reason":"a"},{"index":1,"is_false_positive":false,"reason":"b"}]}`)
	})

	client := NewClient(srv.URL, "m", "")
	if _, err := client.VerifyBatch(context.Background(), "f.kt", testViolations(), []byte("x\n"), 2); err != nil {
		t.Fatalf("VerifyBatch: %v", err)
	}
	if n := atomic.LoadInt32(&calls); n != 2 {
		t.Fatalf("made %d calls, want 2", n)
	}
}

// TestConcurrentBatchesShareJSONFallback pins the shared-client race: batches
// are adjudicated in parallel, and the "endpoint rejects response_format"
// memory must be safe under concurrent reads and writes. Run under -race.
func TestConcurrentBatchesShareJSONFallback(t *testing.T) {
	srv := server(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "response_format") {
			http.Error(w, "unknown field response_format", http.StatusBadRequest)
			return
		}
		writeChat(t, w, `{"verdicts":[{"index":0,"is_false_positive":false,"reason":"a"},{"index":1,"is_false_positive":false,"reason":"b"}]}`)
	})

	client := NewClient(srv.URL, "m", "")
	const workers = 8
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = client.VerifyBatch(context.Background(), "f.kt", testViolations(), []byte("x\n"), 2)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d: %v", i, err)
		}
	}
}

func TestServerErrorIsRetriedThenFails(t *testing.T) {
	var calls int32
	srv := server(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		http.Error(w, "boom", http.StatusInternalServerError)
	})

	client := NewClient(srv.URL, "m", "")
	client.MaxAttempts = 2
	if _, err := client.VerifyBatch(context.Background(), "f.kt", testViolations(), []byte("x\n"), 2); err == nil {
		t.Fatal("expected an error")
	}
	if n := atomic.LoadInt32(&calls); n != 2 {
		t.Fatalf("made %d calls, want 2 retry attempts", n)
	}
}

func TestClientErrorIsNotRetried(t *testing.T) {
	var calls int32
	srv := server(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		http.Error(w, "bad request", http.StatusBadRequest)
	})

	client := NewClient(srv.URL, "m", "")
	client.MaxAttempts = 3
	if _, err := client.VerifyBatch(context.Background(), "f.kt", testViolations(), []byte("x\n"), 2); err == nil {
		t.Fatal("expected an error")
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("made %d calls, want 1 (4xx must not be retried)", n)
	}
}

func TestExtractContextWindowMarksTargetLine(t *testing.T) {
	content := []byte("a\nb\nc\nd\ne\n")
	got := ExtractContextWindow(content, 3, 1)
	if !strings.Contains(got, ">>    3 | c") {
		t.Fatalf("target line not marked:\n%s", got)
	}
	if strings.Contains(got, "1 | a") || strings.Contains(got, "5 | e") {
		t.Fatalf("radius not respected:\n%s", got)
	}
}

func TestExtractJSONHandlesProse(t *testing.T) {
	got, err := extractJSON("here you go:\n{\"verdicts\":[]}\nthanks")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != `{"verdicts":[]}` {
		t.Fatalf("got %s", got)
	}
	if _, err := extractJSON("no json here"); err == nil {
		t.Fatal("expected an error")
	}
}
