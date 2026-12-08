package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"mr-guard/ast"
	"mr-guard/report"
)

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// repoBuilder creates a throwaway git repository with a base and a head commit.
type repoBuilder struct {
	t    *testing.T
	dir  string
	base string
}

func newRepo(t *testing.T, files map[string]string) *repoBuilder {
	t.Helper()
	requireGit(t)
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main")
	rb := &repoBuilder{t: t, dir: dir}
	rb.write(files)
	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "commit", "-qm", "base")
	rb.base = gitIn(t, dir, "rev-parse", "HEAD")
	return rb
}

func (rb *repoBuilder) write(files map[string]string) {
	rb.t.Helper()
	for rel, body := range files {
		full := filepath.Join(rb.dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			rb.t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			rb.t.Fatal(err)
		}
	}
}

// commit applies changes and returns the new HEAD SHA.
func (rb *repoBuilder) commit(files map[string]string) string {
	rb.t.Helper()
	rb.write(files)
	gitIn(rb.t, rb.dir, "add", "-A")
	gitIn(rb.t, rb.dir, "commit", "-qm", "change")
	return gitIn(rb.t, rb.dir, "rev-parse", "HEAD")
}

// stubLLM serves a canned verdict for every item the prompt mentions.
func stubLLM(t *testing.T, falsePositive bool, status int) (*httptest.Server, *int32) {
	t.Helper()
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		body, _ := io.ReadAll(r.Body)
		if status != http.StatusOK {
			http.Error(w, "boom", status)
			return
		}

		var req struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("stub: bad request body: %v", err)
		}
		items := strings.Count(req.Messages[len(req.Messages)-1].Content, "### Item ")

		var verdicts []map[string]any
		for i := 0; i < items; i++ {
			verdicts = append(verdicts, map[string]any{
				"index":             i,
				"is_false_positive": falsePositive,
				"reason":            "stub verdict",
				"gof_pattern":       "Dependency Injection",
				"refactored_code":   "// fixed",
			})
		}
		content := mustJSON(map[string]any{"verdicts": verdicts})
		payload, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{{
				"message": map[string]any{"role": "assistant", "content": string(content)},
			}},
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
	}))
	t.Cleanup(srv.Close)
	return srv, &requests
}

func mustJSON(v any) []byte {
	out, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return out
}

func runCLI(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errBuf bytes.Buffer
	code = run(args, &out, &errBuf)
	return code, out.String(), errBuf.String()
}

func rulesDir(t *testing.T) string {
	t.Helper()
	abs, err := filepath.Abs("rules")
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

const preExistingLeak = `package com.example

import android.content.Context

object Holder {
    lateinit var ctx: Context
}

class Leaky {
    fun newThing() = 42
}
`

// TestPreExistingViolationIsNotReported is the regression test for the original
// behaviour where the whole file was scanned and authors were blamed for code
// their MR never touched.
func TestPreExistingViolationIsNotReported(t *testing.T) {
	rb := newRepo(t, map[string]string{"app/src/Leaky.kt": preExistingLeak})
	head := rb.commit(map[string]string{
		"app/src/Leaky.kt": strings.Replace(preExistingLeak, "fun newThing() = 42", "fun newThing() = 43", 1),
	})
	srv, requests := stubLLM(t, false, http.StatusOK)

	rules := rulesDir(t)
	t.Chdir(rb.dir)
	code, stdout, stderr := runCLI(t,
		"-base", rb.base, "-head", head,
		"-rules", rules,
		"-llm-url", srv.URL,
		"-no-cache",
	)

	if code != report.ExitClean {
		t.Fatalf("exit = %d, want %d\nstdout:\n%s\nstderr:\n%s", code, report.ExitClean, stdout, stderr)
	}
	if got := atomic.LoadInt32(requests); got != 0 {
		t.Fatalf("model was called %d time(s) for an MR that only touched a safe line", got)
	}
	if strings.Contains(stdout, "Confirmed") {
		t.Fatalf("pre-existing violation leaked into the report:\n%s", stdout)
	}
}

// TestReportsViolationOnAddedLine is the happy path: the offending line is part
// of the diff, so it is reported and blocks the merge.
func TestReportsViolationOnAddedLine(t *testing.T) {
	rb := newRepo(t, map[string]string{"app/src/Leaky.kt": preExistingLeak})
	head := rb.commit(map[string]string{
		"app/src/Leaky.kt": strings.Replace(preExistingLeak, "fun newThing() = 42", "fun newThing() = 42\n\n    fun added() {\n        System.out.println(\"x\")\n    }", 1),
	})
	srv, _ := stubLLM(t, false, http.StatusOK)

	rules := rulesDir(t)
	t.Chdir(rb.dir)
	code, stdout, stderr := runCLI(t,
		"-base", rb.base, "-head", head,
		"-rules", rules,
		"-llm-url", srv.URL,
		"-no-cache",
		"-fail-on", "nit",
	)

	if code != report.ExitBlocking {
		t.Fatalf("exit = %d, want %d\nstdout:\n%s\nstderr:\n%s", code, report.ExitBlocking, stdout, stderr)
	}
	if !strings.Contains(stdout, "PRINTLN_IN_PRODUCTION") {
		t.Fatalf("expected the added println to be reported:\n%s", stdout)
	}
	if strings.Contains(stdout, "STATIC_CONTEXT_LEAK") {
		t.Fatalf("pre-existing static context leak must not be reported:\n%s", stdout)
	}
}

// TestModelFailureIsNotSuccess covers the "LLM down means everything is
// confirmed" bug: the gate must not claim success when it could not verify.
func TestModelFailureIsNotSuccess(t *testing.T) {
	rb := newRepo(t, map[string]string{"app/src/Leaky.kt": "class A { fun f() = 1 }\n"})
	head := rb.commit(map[string]string{
		"app/src/Leaky.kt": "class A { fun f() = 1 }\n\nobject Leak {\n    lateinit var ctx: android.content.Context\n}\n",
	})
	srv, _ := stubLLM(t, false, http.StatusInternalServerError)

	rules := rulesDir(t)
	t.Chdir(rb.dir)
	code, stdout, stderr := runCLI(t,
		"-base", rb.base, "-head", head,
		"-rules", rules,
		"-llm-url", srv.URL,
		"-no-cache",
	)

	if code != report.ExitUnverifiable {
		t.Fatalf("exit = %d, want %d (unverifiable)\nstdout:\n%s\nstderr:\n%s", code, report.ExitUnverifiable, stdout, stderr)
	}
	if strings.Contains(stdout, "Confirmed") {
		t.Fatalf("an unreachable reviewer must not produce confirmed findings:\n%s", stdout)
	}
	if !strings.Contains(stdout, "could NOT be verified") {
		t.Fatalf("report should list unverified candidates:\n%s", stdout)
	}
}

// TestDismissedFalsePositiveKeepsExitZero covers the adjudication path.
func TestDismissedFalsePositiveKeepsExitZero(t *testing.T) {
	rb := newRepo(t, map[string]string{"app/src/Leaky.kt": preExistingLeak})
	head := rb.commit(map[string]string{
		"app/src/Leaky.kt": strings.Replace(preExistingLeak, "fun newThing() = 42", "fun newThing() = 42\n\nobject Leaky2 {\n    lateinit var ctx: android.content.Context\n}", 1),
	})
	srv, _ := stubLLM(t, true, http.StatusOK)

	rules := rulesDir(t)
	t.Chdir(rb.dir)
	code, stdout, _ := runCLI(t,
		"-base", rb.base, "-head", head,
		"-rules", rules,
		"-llm-url", srv.URL,
		"-no-cache",
	)

	if code != report.ExitClean {
		t.Fatalf("exit = %d, want 0\n%s", code, stdout)
	}
	if !strings.Contains(stdout, "dismissed") {
		t.Fatalf("expected the dismissal to be reported:\n%s", stdout)
	}
}

// TestOneRequestPerFile verifies the batching that replaced one HTTP call per
// violation.
func TestOneRequestPerFile(t *testing.T) {
	rb := newRepo(t, map[string]string{"app/src/Leaky.kt": "class A { fun f() = 1 }\n"})
	head := rb.commit(map[string]string{
		"app/src/Leaky.kt": "class A { fun f() = 1 }\n\n" +
			"object One {\n    lateinit var ctx: android.content.Context\n}\n\n" +
			"object Two {\n    lateinit var ctx: android.content.Context\n}\n",
	})
	srv, requests := stubLLM(t, true, http.StatusOK)

	rules := rulesDir(t)
	t.Chdir(rb.dir)
	code, stdout, stderr := runCLI(t,
		"-base", rb.base, "-head", head,
		"-rules", rules,
		"-llm-url", srv.URL,
		"-no-cache",
	)
	if code != report.ExitClean {
		t.Fatalf("exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if got := atomic.LoadInt32(requests); got != 1 {
		t.Fatalf("made %d model requests for one file, want 1 batched request", got)
	}
}

func TestJSONOutput(t *testing.T) {
	// The base already contains a leak, so exactly one of the two candidates is
	// inside the diff and the other must be recorded as out-of-diff.
	rb := newRepo(t, map[string]string{"app/src/Leaky.kt": preExistingLeak})
	head := rb.commit(map[string]string{
		"app/src/Leaky.kt": strings.Replace(preExistingLeak, "fun newThing() = 42",
			"fun newThing() = 42\n\nobject Leak {\n    lateinit var ctx: android.content.Context\n}", 1),
	})
	srv, _ := stubLLM(t, false, http.StatusOK)

	rules := rulesDir(t)
	t.Chdir(rb.dir)
	code, stdout, stderr := runCLI(t,
		"-base", rb.base, "-head", head,
		"-rules", rules,
		"-llm-url", srv.URL,
		"-no-cache",
		"-format", "json",
	)
	if code != report.ExitBlocking {
		t.Fatalf("exit = %d, want %d\nstderr:\n%s", code, report.ExitBlocking, stderr)
	}

	var parsed report.Report
	if err := json.Unmarshal([]byte(stdout), &parsed); err != nil {
		t.Fatalf("stdout is not valid JSON: %v\n%s", err, stdout)
	}
	if len(parsed.Findings) != 1 {
		t.Fatalf("got %d findings, want 1: %+v", len(parsed.Findings), parsed.Findings)
	}
	f := parsed.Findings[0]
	if f.RuleID != "STATIC_CONTEXT_LEAK" || f.Status != report.Confirmed || f.Severity != "blocker" {
		t.Fatalf("unexpected finding: %+v", f)
	}
	if parsed.Stats.OutOfDiff == 0 {
		t.Fatalf("stats should record the pre-existing hit that was filtered out: %+v", parsed.Stats)
	}
}

func TestPerRuleFileCapAndSummary(t *testing.T) {
	var b strings.Builder
	b.WriteString("class A { fun f() = 1 }\n\n")
	for i := 0; i < 6; i++ {
		fmt.Fprintf(&b, "object Leak%d {\n    lateinit var ctx: android.content.Context\n}\n\n", i)
	}
	rb := newRepo(t, map[string]string{"app/src/Leaky.kt": "class A { fun f() = 1 }\n"})
	head := rb.commit(map[string]string{"app/src/Leaky.kt": b.String()})
	srv, requests := stubLLM(t, true, http.StatusOK)

	rules := rulesDir(t)
	t.Chdir(rb.dir)
	code, stdout, stderr := runCLI(t,
		"-base", rb.base, "-head", head,
		"-rules", rules,
		"-llm-url", srv.URL,
		"-no-cache",
		"-max-per-rule-file", "2",
	)
	if code != report.ExitClean {
		t.Fatalf("exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if got := atomic.LoadInt32(requests); got != 1 {
		t.Fatalf("made %d requests, want 1", got)
	}
	if !strings.Contains(stdout, "over the cap") {
		t.Fatalf("summary should mention capped candidates:\n%s", stdout)
	}
}

func TestUnknownFlagFormatIsRejected(t *testing.T) {
	if code, _, _ := runCLI(t, "-format", "yaml"); code != report.ExitUnverifiable {
		t.Fatalf("exit = %d, want %d for an invalid format", code, report.ExitUnverifiable)
	}
}

// TestDryRunCallsNoModel is the calibration workflow: it must never reach the
// network, and must never fail the build.
func TestDryRunCallsNoModel(t *testing.T) {
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		http.Error(w, "should not be called", http.StatusInternalServerError)
	}))
	defer srv.Close()

	rb := newRepo(t, map[string]string{"app/src/Leaky.kt": "class A { fun f() = 1 }\n"})
	head := rb.commit(map[string]string{
		"app/src/Leaky.kt": "class A { fun f() = 1 }\n\nobject Leak {\n    lateinit var ctx: android.content.Context\n}\n",
	})

	rules := rulesDir(t)
	t.Chdir(rb.dir)
	code, stdout, stderr := runCLI(t,
		"-base", rb.base, "-head", head,
		"-rules", rules,
		"-llm-url", srv.URL,
		"-no-cache",
		"-dry-run",
		"-fail-on", "blocker",
	)

	if code != report.ExitClean {
		t.Fatalf("exit = %d, want 0 in a dry run\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if got := atomic.LoadInt32(&requests); got != 0 {
		t.Fatalf("dry run made %d model request(s)", got)
	}
	if !strings.Contains(stdout, "dry run") || !strings.Contains(stdout, "STATIC_CONTEXT_LEAK") {
		t.Fatalf("dry run should list the candidate:\n%s", stdout)
	}
	if strings.Contains(stdout, "Confirmed") {
		t.Fatalf("dry run must not claim a confirmed verdict:\n%s", stdout)
	}
}

func TestReviewHint(t *testing.T) {
	cases := []struct {
		name     string
		files    []string
		findings []report.Finding
		want     string // substring, "" means no hint
	}{
		{"nothing interesting", []string{"app/src/ui/HomeScreen.kt"}, nil, ""},
		{"receiver", []string{"app/src/receiver/BootReceiver.kt"}, nil, "broadcast receiver"},
		{"manifest", []string{"app/src/main/AndroidManifest.xml"}, nil, "manifest"},
		{
			"blocking finding",
			[]string{"app/src/ui/HomeScreen.kt"},
			[]report.Finding{{Status: report.Confirmed, Severity: ast.SeverityBlocker}},
			"blocking finding",
		},
		{
			"dismissed does not count",
			[]string{"app/src/ui/HomeScreen.kt"},
			[]report.Finding{{Status: report.Dismissed, Severity: ast.SeverityBlocker}},
			"",
		},
		{
			"multiple surfaces are deduped",
			[]string{"app/src/receiver/A.kt", "app/src/receiver/B.kt"},
			nil,
			"broadcast receiver",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := reviewHint(tc.files, tc.findings)
			if tc.want == "" {
				if got != "" {
					t.Fatalf("expected no hint, got %q", got)
				}
				return
			}
			if !strings.Contains(got, tc.want) {
				t.Fatalf("hint %q does not mention %q", got, tc.want)
			}
		})
	}
}

// TestReviewHintFiresForConfirmedBlocker is the wiring test for the hint: the
// blocking-finding branch can only be evaluated after adjudication, so it must
// show up in the report of a run that actually confirmed a blocker.
func TestReviewHintFiresForConfirmedBlocker(t *testing.T) {
	rb := newRepo(t, map[string]string{"app/src/Leaky.kt": preExistingLeak})
	head := rb.commit(map[string]string{
		"app/src/Leaky.kt": strings.Replace(preExistingLeak, "fun newThing() = 42", "fun newThing() = 42\n\nobject Leak {\n    lateinit var ctx: android.content.Context\n}", 1),
	})
	srv, _ := stubLLM(t, false, http.StatusOK)

	rules := rulesDir(t)
	t.Chdir(rb.dir)
	code, stdout, stderr := runCLI(t,
		"-base", rb.base, "-head", head,
		"-rules", rules,
		"-llm-url", srv.URL,
		"-no-cache",
	)
	if code != report.ExitBlocking {
		t.Fatalf("exit = %d, want %d\n%s", code, report.ExitBlocking, stderr)
	}
	// The fixture path carries no sensitive-surface needle, so the hint can
	// only come from the confirmed blocking finding.
	if !strings.Contains(stdout, "blocking finding") {
		t.Fatalf("a confirmed blocker should raise the full-codebase review hint:\n%s", stdout)
	}
}

// TestSameLineViolationsAreAllReported pins the fix where two distinct
// violations sharing a line (two bad attributes on one line) collapsed into a
// single finding.
func TestSameLineViolationsAreAllReported(t *testing.T) {
	clean := "<?xml version=\"1.0\" encoding=\"utf-8\"?>\n<FrameLayout xmlns:android=\"http://schemas.android.com/apk/res/android\">\n    <View android:layout_width=\"match_parent\" android:layout_height=\"match_parent\" />\n</FrameLayout>\n"
	dirty := "<?xml version=\"1.0\" encoding=\"utf-8\"?>\n<FrameLayout xmlns:android=\"http://schemas.android.com/apk/res/android\">\n    <View android:background=\"#FF0000\" android:tint=\"#00FF00\" />\n</FrameLayout>\n"

	rb := newRepo(t, map[string]string{"res/layout/colors.xml": clean})
	head := rb.commit(map[string]string{"res/layout/colors.xml": dirty})
	srv, _ := stubLLM(t, false, http.StatusOK)

	rules := rulesDir(t)
	t.Chdir(rb.dir)
	code, stdout, stderr := runCLI(t,
		"-base", rb.base, "-head", head,
		"-rules", rules,
		"-llm-url", srv.URL,
		"-no-cache",
		"-format", "json",
	)
	if code != report.ExitClean {
		t.Fatalf("exit = %d, want %d (both findings are nits)\n%s", code, report.ExitClean, stderr)
	}

	var parsed report.Report
	if err := json.Unmarshal([]byte(stdout), &parsed); err != nil {
		t.Fatalf("stdout is not valid JSON: %v\n%s", err, stdout)
	}
	if len(parsed.Findings) != 2 {
		t.Fatalf("got %d findings, want 2 (one per offending attribute): %+v", len(parsed.Findings), parsed.Findings)
	}
	for _, f := range parsed.Findings {
		if f.RuleID != "LAYOUT_HARDCODED_COLOR" || f.Status != report.Confirmed || f.Line != 3 {
			t.Fatalf("unexpected finding: %+v", f)
		}
	}
}

// A clean MR must not produce a hint just because it exists.
func TestCleanMRHasNoReviewHintInOutput(t *testing.T) {
	rb := newRepo(t, map[string]string{"app/src/ui/Screen.kt": "class Screen { fun f() = 1 }\n"})
	head := rb.commit(map[string]string{"app/src/ui/Screen.kt": "class Screen { fun f() = 2 }\n"})

	rules := rulesDir(t)
	t.Chdir(rb.dir)
	code, stdout, stderr := runCLI(t, "-base", rb.base, "-head", head, "-rules", rules, "-no-cache")
	if code != report.ExitClean {
		t.Fatalf("exit = %d\n%s\n%s", code, stdout, stderr)
	}
	if strings.Contains(stdout, "full-codebase review") {
		t.Fatalf("clean non-sensitive MR should not hint:\n%s", stdout)
	}
}
