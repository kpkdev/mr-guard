package git

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
)

func TestParseHunkHeader(t *testing.T) {
	cases := []struct {
		in         string
		start, cnt int
		wantErr    bool
	}{
		{"@@ -1,3 +1,4 @@ func main() {", 1, 4, false},
		{"@@ -10 +12 @@", 12, 1, false},
		{"@@ -0,0 +1,58 @@", 1, 58, false},
		{"@@ -5,2 +4,0 @@", 4, 0, false},
		{"no hunk here", 0, 0, true},
	}
	for _, tc := range cases {
		start, cnt, err := parseHunkHeader(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("%q: expected error", tc.in)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", tc.in, err)
			continue
		}
		if start != tc.start || cnt != tc.cnt {
			t.Errorf("%q = (%d,%d), want (%d,%d)", tc.in, start, cnt, tc.start, tc.cnt)
		}
	}
}

func TestMergeRanges(t *testing.T) {
	cases := []struct {
		in   Ranges
		want Ranges
	}{
		{Ranges{{5, 6}, {1, 2}}, Ranges{{1, 2}, {5, 6}}},
		{Ranges{{1, 3}, {4, 8}}, Ranges{{1, 8}}},
		{Ranges{{10, 12}, {1, 2}}, Ranges{{1, 2}, {10, 12}}},
		{Ranges{{1, 1}, {1, 1}}, Ranges{{1, 1}}},
	}
	for _, tc := range cases {
		if got := mergeRanges(tc.in); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("mergeRanges(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestRangeContains(t *testing.T) {
	rs := Ranges{{3, 5}, {10, 10}}
	for _, line := range []int{3, 4, 5, 10} {
		if !rs.Contains(line) {
			t.Errorf("ranges should contain line %d", line)
		}
	}
	for _, line := range []int{0, 2, 6, 9, 11} {
		if rs.Contains(line) {
			t.Errorf("ranges should not contain line %d", line)
		}
	}
}

func TestUnquotePath(t *testing.T) {
	if got := unquotePath(`"a/b c.kt"`); got != "a/b c.kt" {
		t.Errorf("unquotePath = %q", got)
	}
	if got := unquotePath("plain/x.kt"); got != "plain/x.kt" {
		t.Errorf("unquotePath = %q", got)
	}
}

func gitOrSkip(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
}

func runGitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestChangedLinesIgnoresContext(t *testing.T) {
	gitOrSkip(t)
	dir := t.TempDir()
	runGitIn(t, dir, "init", "-q", "-b", "main")

	write := func(rel, body string) {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write("app/src/Leaky.kt", "line1\nline2\nline3\nline4\n")
	runGitIn(t, dir, "add", "-A")
	runGitIn(t, dir, "commit", "-qm", "base")
	base := revParse(t, dir, "HEAD")

	// Change only line 4: with -U0 nothing else may be reported.
	write("app/src/Leaky.kt", "line1\nline2\nline3\nline4 changed\n")
	runGitIn(t, dir, "commit", "-aqm", "change line 4")
	head := revParse(t, dir, "HEAD")

	prev, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(prev) }()

	ranges, err := ChangedLines(base, head)
	if err != nil {
		t.Fatalf("ChangedLines: %v", err)
	}
	got := ranges["app/src/Leaky.kt"]
	want := Ranges{{4, 4}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ranges = %v, want %v", got, want)
	}
	if got.Contains(1) || got.Contains(3) {
		t.Fatal("untouched lines must not be in the diff ranges")
	}
}

func TestChangedLinesIncludesNewFiles(t *testing.T) {
	gitOrSkip(t)
	dir := t.TempDir()
	runGitIn(t, dir, "init", "-q", "-b", "main")

	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitIn(t, dir, "add", "-A")
	runGitIn(t, dir, "commit", "-qm", "base")
	base := revParse(t, dir, "HEAD")

	if err := os.WriteFile(filepath.Join(dir, "New.kt"), []byte("one\ntwo\nthree\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitIn(t, dir, "add", "-A")
	runGitIn(t, dir, "commit", "-qm", "add file")
	head := revParse(t, dir, "HEAD")

	prev, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(prev) }()

	ranges, err := ChangedLines(base, head)
	if err != nil {
		t.Fatalf("ChangedLines: %v", err)
	}
	if want := (Ranges{{1, 3}}); !reflect.DeepEqual(ranges["New.kt"], want) {
		t.Fatalf("new file ranges = %v, want %v", ranges["New.kt"], want)
	}
}

func revParse(t *testing.T, dir, ref string) string {
	t.Helper()
	cmd := exec.Command("git", "rev-parse", ref)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("rev-parse %s: %v", ref, err)
	}
	return string(out[:len(out)-1])
}

func TestResolveRefNormalisesSymbolicRefs(t *testing.T) {
	gitOrSkip(t)
	dir := t.TempDir()
	runGitIn(t, dir, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitIn(t, dir, "add", "-A")
	runGitIn(t, dir, "commit", "-qm", "one")

	prev, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(prev) }()

	fromHead, err := ResolveRef("HEAD")
	if err != nil {
		t.Fatalf("ResolveRef(HEAD): %v", err)
	}
	fromBranch, err := ResolveRef("main")
	if err != nil {
		t.Fatalf("ResolveRef(main): %v", err)
	}
	if fromHead != fromBranch {
		t.Fatalf("HEAD=%q and main=%q should resolve to the same commit", fromHead, fromBranch)
	}
	if len(fromHead) != 40 {
		t.Fatalf("expected a full SHA, got %q", fromHead)
	}
	if _, err := ResolveRef("no-such-ref"); err == nil {
		t.Fatal("expected an error for an unknown ref")
	}
}
