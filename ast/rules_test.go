package ast

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func loadRepo(t *testing.T) *RuleRepository {
	t.Helper()
	repo, err := LoadRuleRepository(filepath.Join("..", "rules"))
	if err != nil {
		t.Fatalf("load rules: %v", err)
	}
	t.Cleanup(repo.Close)
	return repo
}

func TestRuleRepositoryIsValid(t *testing.T) {
	repo := loadRepo(t)
	if got, want := repo.Count(), 111; got != want {
		t.Fatalf("rule count = %d, want %d", got, want)
	}
	for _, set := range [][]Rule{repo.KotlinRules, repo.JavaRules, repo.LayoutRules, repo.ManifestRules} {
		for _, r := range set {
			if r.Severity == "" {
				t.Errorf("%s has no severity", r.ID)
			}
			if r.Compiled == nil {
				t.Errorf("%s has no compiled query", r.ID)
			}
		}
	}
}

type hit struct {
	Line   int
	RuleID string
}

func scanFixture(t *testing.T, repo *RuleRepository, path string) []Violation {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	engine := NewEngine()
	tree, _, lang, err := engine.ParseBytes(path, content)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	vs, err := AnalyzeTree(path, tree.RootNode(), content, lang, repo.SelectRules(path))
	if err != nil {
		t.Fatalf("analyse %s: %v", path, err)
	}
	vs, _ = Dedupe(vs)
	sort.Slice(vs, func(i, j int) bool {
		if vs[i].Line != vs[j].Line {
			return vs[i].Line < vs[j].Line
		}
		return vs[i].RuleID < vs[j].RuleID
	})
	return vs
}

func asHits(vs []Violation) []hit {
	out := make([]hit, 0, len(vs))
	for _, v := range vs {
		out = append(out, hit{Line: v.Line, RuleID: v.RuleID})
	}
	return out
}

// TestFixtureFindings pins the exact rule/line pairs each fixture must produce.
// If a query or the XML capture strategy regresses (for example by matching an
// ancestor element again), this fails.
func TestFixtureFindings(t *testing.T) {
	cases := []struct {
		name string
		file string
		want []hit
	}{
		{
			name: "kotlin",
			file: filepath.Join("..", "testdata", "kotlin", "Leaky.kt"),
			want: []hit{
				{6, "HANDLER_CALLBACKS_NOT_REMOVED"},
				{7, "HANDLER_NO_LOOPER"},
			},
		},
		{
			name: "pending intents",
			file: filepath.Join("..", "testdata", "kotlin", "PendingIntents.kt"),
			want: []hit{
				{8, "PENDING_INTENT_NOT_IMMUTABLE"},
				{11, "PENDING_INTENT_MUTABLE"},
			},
		},
		{
			name: "java",
			file: filepath.Join("..", "testdata", "java", "Leaky.java"),
			want: []hit{
				{6, "JAVA_WEBVIEW_NO_DESTROY"},
				{7, "JAVA_STATIC_CONTEXT_FIELD"},
				{12, "JAVA_SYSTEM_OUT_PRINTLN"},
			},
		},
		{
			name: "layout",
			file: filepath.Join("..", "testdata", "layout", "screen.xml"),
			want: []hit{
				{12, "LAYOUT_HARDCODED_TEXT"},
				{13, "LAYOUT_HARDCODED_COLOR"},
				{14, "LAYOUT_MISSING_CONTENT_DESCRIPTION"},
				{17, "LAYOUT_CLICKABLE_WITHOUT_FOCUSABLE"},
				{25, "LAYOUT_HARDCODED_DIMEN"},
				{27, "LAYOUT_OVERDRAW_NESTED_WEIGHTS"},
				{33, "LAYOUT_RADIO_GROUP_MISSING_ORIENTATION"},
			},
		},
		{
			name: "manifest",
			file: filepath.Join("..", "testdata", "manifest", "AndroidManifest.xml"),
			want: []hit{
				{5, "MANIFEST_QUERY_ALL_PACKAGES"},
				{6, "MANIFEST_EXTERNAL_STORAGE_PERMISSION"},
				{8, "MANIFEST_ALLOW_BACKUP"},
				{8, "MANIFEST_CLEARTEXT_TRAFFIC"},
				{8, "MANIFEST_DEBUGGABLE"},
				{20, "MANIFEST_EXPORTED_COMPONENT_NO_PERMISSION"},
			},
		},
		{
			name: "network security config",
			file: filepath.Join("..", "testdata", "network", "network_security_config.xml"),
			want: []hit{{3, "NETWORK_CONFIG_CLEARTEXT"}},
		},
	}

	repo := loadRepo(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := asHits(scanFixture(t, repo, tc.file))
			if len(got) != len(tc.want) {
				t.Fatalf("got %d findings %v, want %d %v", len(got), got, len(tc.want), tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("finding %d = %+v, want %+v", i, got[i], tc.want[i])
				}
			}
		})
	}
}

// TestLayoutCaptureIsAttributeScoped guards the bug where `(element) @el` plus
// an unanchored regex reported every ancestor of the offending node.
func TestLayoutCaptureIsAttributeScoped(t *testing.T) {
	repo := loadRepo(t)
	for _, v := range scanFixture(t, repo, filepath.Join("..", "testdata", "layout", "screen.xml")) {
		if v.RuleID != "LAYOUT_HARDCODED_TEXT" {
			continue
		}
		if v.Line != 12 {
			t.Fatalf("LAYOUT_HARDCODED_TEXT reported at line %d, want the attribute line 12", v.Line)
		}
		if strings.Contains(v.CodeSnippet, "<LinearLayout") {
			t.Fatalf("LAYOUT_HARDCODED_TEXT captured an element instead of the attribute: %q", v.CodeSnippet)
		}
	}
}

// TestBrokenRuleFailsLoudly covers the silent degradation where an invalid
// regex used to be dropped, widening the rule to match everything.
func TestBrokenRuleFailsLoudly(t *testing.T) {
	dir := t.TempDir()
	copyRules(t, dir)

	path := filepath.Join(dir, "android_kotlin_rules.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rules []map[string]any
	if err := json.Unmarshal(raw, &rules); err != nil {
		t.Fatal(err)
	}
	rules[0]["Query"] = rules[0]["Query"].(string) + "\n(#match? @prop \"[a-\")\n"
	out, err := json.MarshalIndent(rules, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, out, 0o644); err != nil {
		t.Fatal(err)
	}

	_, err = LoadRuleRepository(dir)
	if err == nil {
		t.Fatal("expected an error for an invalid predicate regex, got nil")
	}
	if !strings.Contains(err.Error(), rules[0]["ID"].(string)) {
		t.Fatalf("error should name the offending rule, got: %v", err)
	}
}

func TestUnknownCaptureInPredicateIsRejected(t *testing.T) {
	dir := t.TempDir()
	copyRules(t, dir)

	path := filepath.Join(dir, "android_manifest_rules.json")
	raw, _ := os.ReadFile(path)
	var rules []map[string]any
	if err := json.Unmarshal(raw, &rules); err != nil {
		t.Fatal(err)
	}
	rules[0]["Query"] = "(start_tag) @tag\n(#match? @nope \"x\")"
	out, _ := json.MarshalIndent(rules, "", "  ")
	if err := os.WriteFile(path, out, 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := LoadRuleRepository(dir); err == nil || !strings.Contains(err.Error(), "@nope") {
		t.Fatalf("expected an unknown-capture error, got %v", err)
	}
}

func TestInvalidSeverityIsRejected(t *testing.T) {
	dir := t.TempDir()
	copyRules(t, dir)

	path := filepath.Join(dir, "android_java_rules.json")
	raw, _ := os.ReadFile(path)
	var rules []map[string]any
	if err := json.Unmarshal(raw, &rules); err != nil {
		t.Fatal(err)
	}
	rules[0]["Severity"] = "catastrophic"
	out, _ := json.MarshalIndent(rules, "", "  ")
	if err := os.WriteFile(path, out, 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := LoadRuleRepository(dir); err == nil || !strings.Contains(err.Error(), "catastrophic") {
		t.Fatalf("expected an invalid-severity error, got %v", err)
	}
}

func copyRules(t *testing.T, dst string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join("..", "rules"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("..", "rules", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, e.Name()), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFilterLinesAndDedupe(t *testing.T) {
	vs := []Violation{
		{RuleID: "A", File: "f.kt", Line: 1},
		{RuleID: "A", File: "f.kt", Line: 1},
		{RuleID: "A", File: "f.kt", Line: 99},
	}
	kept, dropped := FilterLines(vs, func(line int) bool { return line < 50 })
	if len(kept) != 2 || dropped != 1 {
		t.Fatalf("FilterLines = %d kept, %d dropped; want 2, 1", len(kept), dropped)
	}
	kept, dupes := Dedupe(kept)
	if len(kept) != 1 || dupes != 1 {
		t.Fatalf("Dedupe = %d kept, %d dupes; want 1, 1", len(kept), dupes)
	}

	// Two distinct violations that merely share a line are separate findings;
	// only byte-identical hits collapse.
	kept, dupes = Dedupe([]Violation{
		{RuleID: "A", File: "f.kt", Line: 1, CodeSnippet: `android:text="hi"`},
		{RuleID: "A", File: "f.kt", Line: 1, CodeSnippet: `android:text="bye"`},
		{RuleID: "A", File: "f.kt", Line: 1, CodeSnippet: `android:text="hi"`},
	})
	if len(kept) != 2 || dupes != 1 {
		t.Fatalf("Dedupe = %d kept, %d dupes; want 2, 1", len(kept), dupes)
	}
}

func TestShortSnippetTruncates(t *testing.T) {
	v := Violation{CodeSnippet: strings.Repeat("line\n", 30)}
	out := v.ShortSnippet(3)
	if len(strings.Split(out, "\n")) != 4 {
		t.Fatalf("ShortSnippet should keep 3 lines plus a marker, got:\n%s", out)
	}
	if !strings.Contains(out, "more lines") {
		t.Fatalf("ShortSnippet should say how much it hid, got:\n%s", out)
	}
}
