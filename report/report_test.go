package report

import (
	"bytes"
	"strings"
	"testing"

	"mr-guard/ast"
)

func TestExitCodeSeverityThreshold(t *testing.T) {
	blocker := ast.SeverityBlocker
	warn := ast.SeverityWarn
	nit := ast.SeverityNit

	cases := []struct {
		name     string
		findings []Finding
		min      *ast.Severity
		want     int
	}{
		{"clean", nil, &blocker, ExitClean},
		{"blocker blocks", []Finding{{Status: Confirmed, Severity: ast.SeverityBlocker}}, &blocker, ExitBlocking},
		{"warn does not block on blocker threshold", []Finding{{Status: Confirmed, Severity: ast.SeverityWarn}}, &blocker, ExitClean},
		{"warn blocks on warn threshold", []Finding{{Status: Confirmed, Severity: ast.SeverityWarn}}, &warn, ExitBlocking},
		{"nit needs nit threshold", []Finding{{Status: Confirmed, Severity: ast.SeverityNit}}, &warn, ExitClean},
		{"nit blocks on nit threshold", []Finding{{Status: Confirmed, Severity: ast.SeverityNit}}, &nit, ExitBlocking},
		{"dismissed never blocks", []Finding{{Status: Dismissed, Severity: ast.SeverityBlocker}}, &blocker, ExitClean},
		{"unverified is exit 2", []Finding{{Status: Unverified, Severity: ast.SeverityBlocker}}, &blocker, ExitUnverifiable},
		{"fail-on none never blocks", []Finding{{Status: Confirmed, Severity: ast.SeverityBlocker}}, nil, ExitClean},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := New()
			r.Findings = tc.findings
			for _, f := range tc.findings {
				if f.Status == Unverified {
					r.Stats.Unverified++
				}
			}
			if got := r.ExitCode(tc.min); got != tc.want {
				t.Fatalf("ExitCode = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestTextReportMentionsDismissalsAndUnverified(t *testing.T) {
	r := New()
	r.Stats = Stats{
		FilesScanned: 1,
		Candidates:   3,
		Confirmed:    1,
		Dismissed:    1,
		Unverified:   1,
		Blocking:     1,
	}
	r.Findings = []Finding{
		{RuleID: "A", Status: Confirmed, Severity: ast.SeverityBlocker, File: "f.kt", Line: 1, Reason: "real", Snippet: "code()"},
		{RuleID: "B", Status: Dismissed, Severity: ast.SeverityWarn, File: "f.kt", Line: 2, Reason: "safe here"},
		{RuleID: "C", Status: Unverified, Severity: ast.SeverityWarn, File: "f.kt", Line: 3, Message: "could not check"},
	}
	r.Sort()

	var buf bytes.Buffer
	if err := r.Write(&buf, "text"); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{"confirmed violation", "dismissed as false positives", "could NOT be verified", "blocking", "safe here"} {
		if !strings.Contains(out, want) {
			t.Errorf("report missing %q:\n%s", want, out)
		}
	}
}

func TestJSONReportIsStable(t *testing.T) {
	r := New()
	r.Findings = []Finding{
		{RuleID: "LOW", Status: Confirmed, Severity: ast.SeverityNit, File: "b.kt", Line: 5},
		{RuleID: "HIGH", Status: Confirmed, Severity: ast.SeverityBlocker, File: "a.kt", Line: 9},
	}
	r.Sort()
	if r.Findings[0].RuleID != "HIGH" {
		t.Fatalf("findings should be sorted by severity first, got %s", r.Findings[0].RuleID)
	}

	var buf bytes.Buffer
	if err := r.Write(&buf, "json"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), `"rule_id": "HIGH"`) {
		t.Fatalf("unexpected JSON:\n%s", buf.String())
	}
}

func TestEmptyRunSaysNoModelCalls(t *testing.T) {
	r := New()
	var buf bytes.Buffer
	if err := r.Write(&buf, "text"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "no model calls") {
		t.Fatalf("clean run should state that no model was called:\n%s", buf.String())
	}
}
