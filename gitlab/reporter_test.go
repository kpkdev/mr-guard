package gitlab

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"mr-guard/ast"
	"mr-guard/report"
)

type fakeDiscussion struct {
	id       string
	body     string
	resolved bool
}

// fakeGitlab is a stateful stand-in for the merge request API. It mirrors the
// fields that matter to mr-guard: note bodies, and resolvable/resolved state.
type fakeGitlab struct {
	mu           sync.Mutex
	discs        []*fakeDiscussion
	notes        []map[string]any
	nextID       int
	discPosts    int
	notePosts    int
	notePuts     int
	discResolves int
}

func (f *fakeGitlab) seed(ruleID, file string, line int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	d := &fakeDiscussion{id: fmt.Sprintf("d%d", f.nextID), body: fmt.Sprintf("%s %s @ %s:%d -->", discussionMarkerPrefix, ruleID, file, line)}
	f.discs = append(f.discs, d)
	return d.id
}

func (f *fakeGitlab) state(id string) (resolved bool, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, d := range f.discs {
		if d.id == id {
			return d.resolved, true
		}
	}
	return false, false
}

func (f *fakeGitlab) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	path := r.URL.Path
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/merge_requests/5"):
		_, _ = io.WriteString(w, `{"diff_refs":{"base_sha":"base","head_sha":"head","start_sha":"start"}}`)

	case r.Method == http.MethodGet && strings.HasSuffix(path, "/discussions"):
		out := make([]map[string]any, 0, len(f.discs))
		for _, d := range f.discs {
			out = append(out, map[string]any{
				"id": d.id,
				"notes": []map[string]any{{
					"body":       d.body,
					"resolvable": true,
					"resolved":   d.resolved,
				}},
			})
		}
		_ = json.NewEncoder(w).Encode(out)

	case r.Method == http.MethodPost && strings.HasSuffix(path, "/discussions"):
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		body, _ := payload["body"].(string)
		f.nextID++
		f.discPosts++
		f.discs = append(f.discs, &fakeDiscussion{id: fmt.Sprintf("d%d", f.nextID), body: body})
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":"d"}`)

	case r.Method == http.MethodPut && strings.Contains(path, "/discussions/"):
		id := path[strings.LastIndex(path, "/")+1:]
		for _, d := range f.discs {
			if d.id == id {
				if strings.Contains(r.URL.RawQuery, "resolved=true") {
					d.resolved = true
					f.discResolves++
				}
				_, _ = io.WriteString(w, `{"id":"`+id+`"}`)
				return
			}
		}
		http.NotFound(w, r)

	case r.Method == http.MethodGet && strings.HasSuffix(path, "/notes"):
		_ = json.NewEncoder(w).Encode(f.notes)

	case r.Method == http.MethodPost && strings.HasSuffix(path, "/notes"):
		var payload map[string]string
		_ = json.NewDecoder(r.Body).Decode(&payload)
		f.nextID++
		f.notePosts++
		f.notes = append(f.notes, map[string]any{"id": f.nextID, "body": payload["body"]})
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":1}`)

	case r.Method == http.MethodPut && strings.Contains(path, "/notes/"):
		var payload map[string]string
		_ = json.NewDecoder(r.Body).Decode(&payload)
		f.notePuts++
		if len(f.notes) > 0 {
			f.notes[0]["body"] = payload["body"]
		}
		_, _ = io.WriteString(w, `{"id":1}`)

	default:
		http.NotFound(w, r)
	}
}

func newFake(t *testing.T) (*fakeGitlab, *Config) {
	t.Helper()
	fake := &fakeGitlab{}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	return fake, &Config{
		APIURL:    srv.URL,
		ProjectID: "1",
		MRIID:     "5",
		Token:     "token",
		HeadSHA:   "head",
	}
}

func blockerReport() *report.Report {
	rep := report.New()
	rep.HeadRef = "deadbeefcafe"
	rep.Stats.FilesChanged = 3
	rep.Stats.Candidates = 2
	rep.Findings = []report.Finding{
		{RuleID: "STATIC_CONTEXT_LEAK", Severity: ast.SeverityBlocker, File: "app/X.kt", Line: 42, Status: report.Confirmed, Reason: "leaks"},
		{RuleID: "THREAD_SLEEP", Severity: ast.SeverityWarn, File: "app/Y.kt", Line: 7, Status: report.Confirmed, Reason: "blocks"},
	}
	return rep
}

func TestPostIsIdempotent(t *testing.T) {
	fake, cfg := newFake(t)
	rep := blockerReport()

	res, err := Post(cfg, rep, PostOptions{ResolveStale: true})
	if err != nil {
		t.Fatalf("first Post: %v", err)
	}
	if res.Posted != 2 || fake.notePosts != 1 {
		t.Fatalf("first run: posted=%d notes=%d, want 2 and 1", res.Posted, fake.notePosts)
	}

	res, err = Post(cfg, rep, PostOptions{ResolveStale: true})
	if err != nil {
		t.Fatalf("second Post: %v", err)
	}
	if res.Posted != 0 || fake.discPosts != 2 {
		t.Fatalf("re-run duplicated output: posted=%d total=%d", res.Posted, fake.discPosts)
	}
	if res.Resolved != 0 {
		t.Fatalf("still-valid findings were resolved: %d", res.Resolved)
	}
	if fake.notePosts != 1 || fake.notePuts != 0 {
		t.Fatalf("summary churned: %d posts, %d updates", fake.notePosts, fake.notePuts)
	}
}

func TestStaleThreadsAreResolved(t *testing.T) {
	fake, cfg := newFake(t)
	staleA := fake.seed("STATIC_CONTEXT_LEAK", "app/Old.kt", 1)
	staleB := fake.seed("TRUST_ALL_CERTS", "app/Net.kt", 1)

	rep := report.New()
	rep.HeadRef = "deadbeefcafe"
	rep.Findings = []report.Finding{
		{RuleID: "THREAD_SLEEP", Severity: ast.SeverityWarn, File: "app/Y.kt", Line: 7, Status: report.Confirmed},
	}

	res, err := Post(cfg, rep, PostOptions{ResolveStale: true})
	if err != nil {
		t.Fatalf("Post: %v", err)
	}
	if res.Resolved != 2 {
		t.Fatalf("resolved %d threads, want 2", res.Resolved)
	}
	for _, id := range []string{staleA, staleB} {
		if resolved, _ := fake.state(id); !resolved {
			t.Fatalf("thread %s should be resolved", id)
		}
	}
	if res.Posted != 1 {
		t.Fatalf("posted %d new threads, want 1", res.Posted)
	}
}

func TestCurrentThreadsAreNotResolved(t *testing.T) {
	fake, cfg := newFake(t)
	current := fake.seed("STATIC_CONTEXT_LEAK", "app/X.kt", 42)
	other := fake.seed("TRUST_ALL_CERTS", "app/Net.kt", 1)

	res, err := Post(cfg, blockerReport(), PostOptions{ResolveStale: true})
	if err != nil {
		t.Fatal(err)
	}
	if resolved, _ := fake.state(current); resolved {
		t.Fatal("a thread with a still-confirmed finding must stay open")
	}
	if resolved, _ := fake.state(other); !resolved {
		t.Fatal("a thread whose finding is gone should be resolved")
	}
	if res.Resolved != 1 || res.Posted != 1 {
		t.Fatalf("resolved=%d posted=%d, want 1 and 1", res.Resolved, res.Posted)
	}
}

func TestResolveStaleCanBeDisabled(t *testing.T) {
	fake, cfg := newFake(t)
	id := fake.seed("TRUST_ALL_CERTS", "app/Net.kt", 1)

	if _, err := Post(cfg, blockerReport(), PostOptions{ResolveStale: false}); err != nil {
		t.Fatal(err)
	}
	if resolved, _ := fake.state(id); resolved {
		t.Fatal("-resolve-stale=false must not resolve anything")
	}
}

// An already-resolved thread plus a regression should produce a fresh thread.
func TestRegressionAfterResolvePostsAgain(t *testing.T) {
	fake, cfg := newFake(t)
	id := fake.seed("STATIC_CONTEXT_LEAK", "app/X.kt", 42)
	fake.mu.Lock()
	for _, d := range fake.discs {
		if d.id == id {
			d.resolved = true
		}
	}
	fake.mu.Unlock()

	res, err := Post(cfg, blockerReport(), PostOptions{ResolveStale: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Posted != 2 {
		t.Fatalf("posted %d, want 2 (both findings get new threads)", res.Posted)
	}
}

func TestSummaryIsUpdatedWhenVerdictChanges(t *testing.T) {
	fake, cfg := newFake(t)
	if _, err := Post(cfg, blockerReport(), PostOptions{ResolveStale: true}); err != nil {
		t.Fatal(err)
	}

	clean := report.New()
	clean.HeadRef = "deadbeefcafe"
	if _, err := Post(cfg, clean, PostOptions{ResolveStale: true}); err != nil {
		t.Fatal(err)
	}
	if fake.notePuts != 1 {
		t.Fatalf("summary should be updated in place, got %d updates", fake.notePuts)
	}
	body, _ := fake.notes[0]["body"].(string)
	if !strings.Contains(body, "clean") {
		t.Fatalf("stale red summary was not replaced:\n%s", body)
	}
	if strings.Contains(body, "blocked") {
		t.Fatalf("old verdict is still in the note:\n%s", body)
	}
}

func TestRepostForcesNewThreads(t *testing.T) {
	fake, cfg := newFake(t)
	rep := blockerReport()
	if _, err := Post(cfg, rep, PostOptions{ResolveStale: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := Post(cfg, rep, PostOptions{Repost: true, ResolveStale: true}); err != nil {
		t.Fatal(err)
	}
	if fake.discPosts != 4 {
		t.Fatalf("expected 4 discussion posts with -repost, got %d", fake.discPosts)
	}
}

func TestUnverifiedIsNeverPosted(t *testing.T) {
	fake, cfg := newFake(t)
	rep := report.New()
	rep.HeadRef = "deadbeefcafe"
	rep.Stats.Unverified = 1
	rep.Findings = []report.Finding{
		{RuleID: "STATIC_CONTEXT_LEAK", Severity: ast.SeverityBlocker, File: "app/X.kt", Line: 42, Status: report.Unverified},
	}

	if _, err := Post(cfg, rep, PostOptions{ResolveStale: true}); err != nil {
		t.Fatal(err)
	}
	if fake.discPosts != 0 {
		t.Fatalf("posted %d discussions for an unverified candidate", fake.discPosts)
	}
	body, _ := fake.notes[0]["body"].(string)
	if !strings.Contains(body, "inconclusive") {
		t.Fatalf("summary should say the gate could not decide:\n%s", body)
	}
	if strings.Contains(body, "must be fixed") {
		t.Fatalf("unverified finding leaked into the must-fix list:\n%s", body)
	}
}

func TestSummaryCarriesHintAndCounts(t *testing.T) {
	_, _ = newFake(t)
	rep := blockerReport()
	rep.ReviewHint = "Consider a full-codebase review on this branch: it touches a broadcast receiver."
	body := formatSummary(rep)

	for _, want := range []string{"blocked", "STATIC_CONTEXT_LEAK", "THREAD_SLEEP", "full-codebase review", "deadbee"} {
		if !strings.Contains(body, want) {
			t.Errorf("summary missing %q:\n%s", want, body)
		}
	}
	if !strings.HasPrefix(body, summaryMarker) {
		t.Error("summary must start with its marker so re-runs can find it")
	}
}

func TestDiscussionMarkerIsLineScoped(t *testing.T) {
	f := report.Finding{RuleID: "STATIC_CONTEXT_LEAK", File: "app/X.kt", Line: 42}
	m := discussionMarker(f)
	if !strings.HasPrefix(m, discussionMarkerPrefix) || !strings.HasSuffix(m, "-->") {
		t.Fatalf("unexpected marker: %q", m)
	}
	if !strings.Contains(m, "app/X.kt:42") {
		t.Fatalf("marker should carry rule, file, and line: %q", m)
	}
	// A finding that moves lines must get a different marker, so the stale
	// thread is resolved and a fresh one is posted at the new position.
	f.Line = 99
	if discussionMarker(f) == m {
		t.Fatal("marker must distinguish findings by line")
	}
}

func TestMarkersInHandlesMultiple(t *testing.T) {
	body := discussionMarkerPrefix + " A @ f.kt -->\nfirst\n" + discussionMarkerPrefix + " B @ g.kt -->\nsecond"
	got := markersIn(body)
	if len(got) != 2 {
		t.Fatalf("got %d markers: %v", len(got), got)
	}
	if !strings.Contains(got[0], " A @ f.kt") || !strings.Contains(got[1], " B @ g.kt") {
		t.Fatalf("unexpected markers: %v", got)
	}
}

// TestDiscussionListingIsPaginated verifies the X-Next-Page walk: a thread
// that only exists on page 2 must still be recognized, or it gets re-posted.
func TestDiscussionListingIsPaginated(t *testing.T) {
	var posted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/merge_requests/5"):
			_, _ = io.WriteString(w, `{"diff_refs":{"base_sha":"base","head_sha":"head","start_sha":"start"}}`)

		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/discussions"):
			if r.URL.Query().Get("page") == "2" {
				_ = json.NewEncoder(w).Encode([]map[string]any{{
					"id": "d2",
					"notes": []map[string]any{{
						"body":       discussionMarkerPrefix + " STATIC_CONTEXT_LEAK @ app/X.kt:42 -->\nold thread",
						"resolvable": true,
						"resolved":   false,
					}},
				}})
				return
			}
			w.Header().Set("X-Next-Page", "2")
			filler := make([]map[string]any, 0, listPageSize)
			for i := 0; i < listPageSize; i++ {
				filler = append(filler, map[string]any{
					"id":    fmt.Sprintf("p1-%d", i),
					"notes": []map[string]any{{"body": "unrelated chat", "resolvable": true, "resolved": false}},
				})
			}
			_ = json.NewEncoder(w).Encode(filler)

		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/discussions"):
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			body, _ := payload["body"].(string)
			posted = append(posted, body)
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"id":"new"}`)

		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/notes"):
			_ = json.NewEncoder(w).Encode([]any{})

		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/notes"):
			_, _ = io.WriteString(w, `{"id":1}`)

		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	cfg := &Config{APIURL: srv.URL, ProjectID: "1", MRIID: "5", Token: "token", HeadSHA: "head"}

	res, err := Post(cfg, blockerReport(), PostOptions{ResolveStale: true})
	if err != nil {
		t.Fatalf("Post: %v", err)
	}
	// app/X.kt:42 already has a thread (page 2); only app/Y.kt:7 is new.
	if res.Posted != 1 {
		t.Fatalf("posted %d threads, want 1 (the page-2 thread must be recognized)", res.Posted)
	}
	for _, body := range posted {
		if strings.Contains(body, "app/X.kt") {
			t.Fatalf("re-posted a thread that already existed:\n%s", body)
		}
	}
}

// TestSummaryUpsertIsPaginated verifies the summary marker is found even when
// it sits beyond the first page of notes; otherwise every run appends a
// second summary instead of updating the first.
func TestSummaryUpsertIsPaginated(t *testing.T) {
	var puts, posts int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/merge_requests/5"):
			_, _ = io.WriteString(w, `{"diff_refs":{"base_sha":"base","head_sha":"head","start_sha":"start"}}`)

		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/discussions"):
			_ = json.NewEncoder(w).Encode([]any{})

		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/notes"):
			if r.URL.Query().Get("page") == "2" {
				_ = json.NewEncoder(w).Encode([]map[string]any{{
					"id":   999,
					"body": summaryMarker + "\n## 🛑 mr-guard: **blocked** — stale summary",
				}})
				return
			}
			w.Header().Set("X-Next-Page", "2")
			filler := make([]map[string]any, 0, listPageSize)
			for i := 0; i < listPageSize; i++ {
				filler = append(filler, map[string]any{"id": 1000 + i, "body": fmt.Sprintf("chat note %d", i)})
			}
			_ = json.NewEncoder(w).Encode(filler)

		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/notes/"):
			puts++
			_, _ = io.WriteString(w, `{"id":999}`)

		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/notes"):
			posts++
			_, _ = io.WriteString(w, `{"id":1000}`)

		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	cfg := &Config{APIURL: srv.URL, ProjectID: "1", MRIID: "5", Token: "token", HeadSHA: "head"}

	clean := report.New()
	clean.HeadRef = "deadbeefcafe"
	if _, err := Post(cfg, clean, PostOptions{ResolveStale: true}); err != nil {
		t.Fatalf("Post: %v", err)
	}
	if puts != 1 || posts != 0 {
		t.Fatalf("puts=%d posts=%d, want 1 and 0 (summary on page 2 must be updated in place)", puts, posts)
	}
}
