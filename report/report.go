package report

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"mr-guard/ast"
)

// Status is the adjudication outcome for one candidate violation.
type Status string

const (
	Confirmed  Status = "confirmed"
	Dismissed  Status = "dismissed"
	Unverified Status = "unverified"
	// Candidate is used by -dry-run: a rule fired on an added line, but no
	// model was asked. It never blocks a build.
	Candidate Status = "candidate"
)

// Exit codes are part of the tool's contract with CI.
const (
	ExitClean        = 0
	ExitBlocking     = 1
	ExitUnverifiable = 2
)

type Finding struct {
	RuleID   string       `json:"rule_id"`
	Severity ast.Severity `json:"severity"`
	File     string       `json:"file"`
	Line     int          `json:"line"`
	Status   Status       `json:"status"`
	Message  string       `json:"message,omitempty"`
	Snippet  string       `json:"snippet,omitempty"`
	Reason   string       `json:"reason,omitempty"`
	Pattern  string       `json:"suggested_pattern,omitempty"`
	Refactor string       `json:"suggested_fix,omitempty"`
	Cached   bool         `json:"cached,omitempty"`
}

type Stats struct {
	FilesScanned    int   `json:"files_scanned"`
	FilesChanged    int   `json:"files_changed"`
	Candidates      int   `json:"candidates"`
	OutOfDiff       int   `json:"dropped_out_of_diff"`
	Duplicates      int   `json:"dropped_duplicates"`
	OverCap         int   `json:"dropped_over_cap"`
	Confirmed       int   `json:"confirmed"`
	Dismissed       int   `json:"dismissed"`
	Unverified      int   `json:"unverified"`
	Blocking        int   `json:"blocking"`
	CacheHits       int   `json:"cache_hits"`
	ModelCalls      int   `json:"model_calls"`
	ScanDurationMS  int64 `json:"scan_duration_ms"`
	TotalDurationMS int64 `json:"total_duration_ms"`
}

type Report struct {
	Tool     string    `json:"tool"`
	Version  string    `json:"version"`
	BaseRef  string    `json:"base_ref"`
	HeadRef  string    `json:"head_ref"`
	Model    string    `json:"model,omitempty"`
	DiffOnly bool      `json:"diff_only"`
	DryRun   bool      `json:"dry_run,omitempty"`
	FailOn   string    `json:"fail_on"`
	Findings []Finding `json:"findings"`
	Stats    Stats     `json:"stats"`
	// ReviewHint is a human-facing nudge, for example when the diff touches a
	// security-sensitive surface and a full-codebase review is worth the cost.
	ReviewHint  string    `json:"review_hint,omitempty"`
	Error       string    `json:"error,omitempty"`
	GeneratedAt time.Time `json:"generated_at"`
}

// New returns an empty report. Version is left unset: main is the single
// source of the tool version and assigns it before rendering.
func New() *Report {
	return &Report{Tool: "mr-guard", GeneratedAt: time.Now().UTC()}
}

// Sort orders findings so the terminal and JSON output are deterministic:
// worst severity first, then file, then line.
func (r *Report) Sort() {
	sort.SliceStable(r.Findings, func(i, j int) bool {
		a, b := r.Findings[i], r.Findings[j]
		if a.Severity != b.Severity {
			return severityRank(a.Severity) > severityRank(b.Severity)
		}
		if a.File != b.File {
			return a.File < b.File
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		return a.RuleID < b.RuleID
	})
}

func severityRank(s ast.Severity) int {
	switch s {
	case ast.SeverityBlocker:
		return 3
	case ast.SeverityWarn:
		return 2
	case ast.SeverityNit:
		return 1
	}
	return 0
}

func (r *Report) ConfirmedCount() (blocking, advisory int) {
	for _, f := range r.Findings {
		if f.Status != Confirmed {
			continue
		}
		if f.Severity == ast.SeverityBlocker {
			blocking++
		} else {
			advisory++
		}
	}
	return
}

// ExitCode is 1 when a confirmed finding meets the fail-on threshold, 2 when
// the gate could not reach a verdict, and 0 otherwise. A nil threshold means
// "never fail on findings" (--fail-on=none).
func (r *Report) ExitCode(min *ast.Severity) int {
	var blocking bool
	for _, f := range r.Findings {
		if f.Status == Confirmed && min != nil && f.Severity.AtLeast(*min) {
			blocking = true
		}
	}
	if blocking {
		return ExitBlocking
	}
	if r.Stats.Unverified > 0 {
		return ExitUnverifiable
	}
	return ExitClean
}

func (r *Report) Write(w io.Writer, format string) error {
	switch strings.ToLower(format) {
	case "json":
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(r)
	case "text", "":
		r.writeText(w)
		return nil
	default:
		return fmt.Errorf("unknown format %q (want text or json)", format)
	}
}

func (r *Report) writeText(w io.Writer) {
	if r.Error != "" {
		fmt.Fprintf(w, "❌ [mr-guard] %s\n", r.Error)
	}

	if r.Stats.Candidates == 0 && r.Error == "" {
		fmt.Fprintf(w, "✅ [mr-guard] %d changed file(s) scanned in %s — no AST candidates, no model calls.\n",
			r.Stats.FilesScanned, time.Duration(r.Stats.ScanDurationMS)*time.Millisecond)
		return
	}

	var confirmed, dismissed, unverified, candidates []Finding
	for _, f := range r.Findings {
		switch f.Status {
		case Candidate:
			candidates = append(candidates, f)
		case Confirmed:
			confirmed = append(confirmed, f)
		case Dismissed:
			dismissed = append(dismissed, f)
		case Unverified:
			unverified = append(unverified, f)
		}
	}

	if len(candidates) > 0 {
		fmt.Fprintf(w, "\n🧪 [mr-guard] dry run: %d candidate(s) that would be sent to the model:\n", len(candidates))
		for i, f := range candidates {
			fmt.Fprintf(w, "  %2d. %-38s %s:%d  (%s)\n", i+1, f.RuleID, f.File, f.Line, f.Severity)
		}
	}

	if len(confirmed) > 0 {
		fmt.Fprintf(w, "\n❌ [mr-guard] %d confirmed violation(s):\n", len(confirmed))
		fmt.Fprintln(w, strings.Repeat("═", 78))
		for i, f := range confirmed {
			icon := "⚠️ "
			if f.Severity == ast.SeverityBlocker {
				icon = "🛑"
			}
			fmt.Fprintf(w, "\n%s [%d] %s — %s:%d  (%s)\n", icon, i+1, f.RuleID, f.File, f.Line, f.Severity)
			if snippet := strings.TrimSpace(f.Snippet); snippet != "" {
				for _, line := range strings.Split(snippet, "\n") {
					fmt.Fprintf(w, "    │ %s\n", line)
				}
			}
			if f.Reason != "" {
				fmt.Fprintf(w, "    Why it breaks: %s\n", f.Reason)
			}
			if f.Pattern != "" {
				fmt.Fprintf(w, "    Suggested pattern: %s\n", f.Pattern)
			}
			if strings.TrimSpace(f.Refactor) != "" {
				fmt.Fprintf(w, "    Refactor:\n")
				for _, line := range strings.Split(strings.TrimSpace(f.Refactor), "\n") {
					fmt.Fprintf(w, "      %s\n", line)
				}
			}
			if f.Cached {
				fmt.Fprintf(w, "    (cached verdict — no model call)\n")
			}
		}
	}

	if len(dismissed) > 0 {
		fmt.Fprintf(w, "\n⚪ [mr-guard] %d candidate(s) dismissed as false positives by the reviewer:\n", len(dismissed))
		for _, f := range dismissed {
			fmt.Fprintf(w, "   • %s — %s:%d: %s\n", f.RuleID, f.File, f.Line, oneLine(f.Reason))
		}
	}

	if len(unverified) > 0 {
		fmt.Fprintf(w, "\n⚠️  [mr-guard] %d candidate(s) could NOT be verified (model unavailable or incomplete answer):\n", len(unverified))
		for _, f := range unverified {
			fmt.Fprintf(w, "   • %s — %s:%d: %s\n", f.RuleID, f.File, f.Line, oneLine(f.Message))
		}
		fmt.Fprintln(w, "   These are NOT findings; the gate simply could not rule on them.")
	}

	fmt.Fprintf(w, "\n── summary ─────────────────────────────────────────────────────────────\n")
	fmt.Fprintf(w, "   scanned %d file(s) in %s · %d candidate(s) from %d AST hit(s)\n",
		r.Stats.FilesScanned, time.Duration(r.Stats.ScanDurationMS)*time.Millisecond, r.Stats.Candidates, r.Stats.Candidates+r.Stats.OutOfDiff+r.Stats.Duplicates+r.Stats.OverCap)
	if r.Stats.OutOfDiff+r.Stats.Duplicates+r.Stats.OverCap > 0 {
		fmt.Fprintf(w, "   dropped %d hit(s) outside the diff, %d duplicate(s), %d over the cap\n",
			r.Stats.OutOfDiff, r.Stats.Duplicates, r.Stats.OverCap)
	}
	fmt.Fprintf(w, "   confirmed %d (blocking %d) · dismissed %d · unverified %d · model calls %d · cache hits %d\n",
		r.Stats.Confirmed, r.Stats.Blocking, r.Stats.Dismissed, r.Stats.Unverified, r.Stats.ModelCalls, r.Stats.CacheHits)
	if r.ReviewHint != "" {
		fmt.Fprintf(w, "\n🔎 %s\n", r.ReviewHint)
	}
}

func oneLine(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "(no reason given)"
	}
	return strings.Join(strings.Fields(s), " ")
}
