package ast

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	sitter "github.com/smacker/go-tree-sitter"
	"github.com/smacker/go-tree-sitter/html"
	"github.com/smacker/go-tree-sitter/java"
	"github.com/smacker/go-tree-sitter/kotlin"
)

// Severity controls whether a finding can block a merge.
type Severity string

const (
	SeverityBlocker Severity = "blocker"
	SeverityWarn    Severity = "warn"
	SeverityNit     Severity = "nit"
)

var severityRank = map[Severity]int{
	SeverityBlocker: 3,
	SeverityWarn:    2,
	SeverityNit:     1,
}

// ParseSeverity validates a severity string. "none" is accepted for --fail-on only and
// is rejected here.
func ParseSeverity(s string) (Severity, bool) {
	sev := Severity(strings.ToLower(strings.TrimSpace(s)))
	if _, ok := severityRank[sev]; ok {
		return sev, true
	}
	return "", false
}

// AtLeast reports whether s is at least as severe as min.
func (s Severity) AtLeast(min Severity) bool {
	return severityRank[s] >= severityRank[min]
}

// Violation is a single AST hit, before any LLM adjudication.
type Violation struct {
	RuleID      string   `json:"rule_id"`
	File        string   `json:"file"`
	Line        int      `json:"line"`
	CodeSnippet string   `json:"code_snippet"`
	Message     string   `json:"message"`
	Severity    Severity `json:"severity"`
}

// ShortSnippet renders at most maxLines of the matched node, which keeps
// whole-class captures from flooding the terminal, the MR comment and the prompt.
func (v Violation) ShortSnippet(maxLines int) string {
	lines := strings.Split(strings.TrimRight(v.CodeSnippet, "\n"), "\n")
	if len(lines) <= maxLines {
		return strings.Join(lines, "\n")
	}
	truncated := append([]string{}, lines[:maxLines]...)
	return strings.Join(truncated, "\n") + fmt.Sprintf("\n… (%d more lines)", len(lines)-maxLines)
}

type RegexPredicate struct {
	CaptureName string
	Pattern     *regexp.Regexp
	Negate      bool
}

type Rule struct {
	ID       string   `json:"ID"`
	Message  string   `json:"Message"`
	Severity Severity `json:"Severity"`
	// Report narrows which captures become findings. Structural queries need
	// extra captures as predicate context (an ancestor element, a sibling
	// attribute); without this they would emit one finding per capture.
	Report     []string         `json:"Report,omitempty"`
	RawQuery   string           `json:"Query"`
	CleanQuery string           `json:"-"`
	Predicates []RegexPredicate `json:"-"`
	Compiled   *sitter.Query    `json:"-"`
	SourceFile string           `json:"-"`
}

func (r *Rule) Close() {
	if r.Compiled != nil {
		r.Compiled.Close()
		r.Compiled = nil
	}
}

type RuleRepository struct {
	KotlinRules   []Rule
	JavaRules     []Rule
	LayoutRules   []Rule
	ManifestRules []Rule
}

func (r *RuleRepository) Close() {
	for _, set := range [][]Rule{r.KotlinRules, r.JavaRules, r.LayoutRules, r.ManifestRules} {
		for i := range set {
			set[i].Close()
		}
	}
}

var predicateLineRe = regexp.MustCompile(`^\s*\(#(not-)?match\?\s+@([A-Za-z0-9_-]+)\s+"((?:\\.|[^"\\])*)"\)\s*$`)

// ruleFiles maps a rules JSON file to the tree-sitter language its queries are
// written against. Keeping this table in one place means a rule can never be
// validated against the wrong grammar.
var ruleFiles = []struct {
	File string
	Lang func() *sitter.Language
}{
	{"android_kotlin_rules.json", kotlin.GetLanguage},
	{"android_java_rules.json", java.GetLanguage},
	{"android_layout_rules.json", html.GetLanguage},
	{"android_manifest_rules.json", html.GetLanguage},
}

// LoadRuleRepository loads every rule file and validates it. Any malformed rule
// is a hard error: a rule whose regex fails to compile used to be silently
// dropped, which turned a precise rule into a match-everything rule.
func LoadRuleRepository(rulesDir string) (*RuleRepository, error) {
	repo := &RuleRepository{}
	sets := []*[]Rule{&repo.KotlinRules, &repo.JavaRules, &repo.LayoutRules, &repo.ManifestRules}

	var errs []error
	for i, rf := range ruleFiles {
		rules, err := loadJSONRules(filepath.Join(rulesDir, rf.File), rf.Lang())
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for j := range rules {
			rules[j].SourceFile = rf.File
		}
		*sets[i] = rules
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}

	if err := repo.Validate(); err != nil {
		return nil, err
	}
	return repo, nil
}

func loadJSONRules(path string, lang *sitter.Language) ([]Rule, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var rules []Rule
	if err := json.Unmarshal(raw, &rules); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if len(rules) == 0 {
		return nil, fmt.Errorf("%s contains no rules", path)
	}

	var errs []error
	for i := range rules {
		r := &rules[i]
		where := fmt.Sprintf("%s: rule #%d (%s)", path, i+1, r.ID)
		if r.ID == "" {
			errs = append(errs, fmt.Errorf("%s: missing ID", where))
			continue
		}
		where = fmt.Sprintf("%s: rule %s", path, r.ID)
		if strings.TrimSpace(r.Message) == "" {
			errs = append(errs, fmt.Errorf("%s: missing Message", where))
		}
		if strings.TrimSpace(string(r.Severity)) == "" {
			// Rules predating the severity field get the conservative default.
			r.Severity = SeverityWarn
		}
		if _, ok := ParseSeverity(string(r.Severity)); !ok {
			errs = append(errs, fmt.Errorf("%s: invalid Severity %q (want blocker|warn|nit)", where, r.Severity))
			continue
		}
		if strings.TrimSpace(r.RawQuery) == "" {
			errs = append(errs, fmt.Errorf("%s: missing Query", where))
			continue
		}

		clean, preds, err := splitPredicates(r.RawQuery)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", where, err))
			continue
		}
		r.CleanQuery = clean
		r.Predicates = preds

		if !strings.Contains(clean, "@") {
			errs = append(errs, fmt.Errorf("%s: query has no captures, so it can never report a violation", where))
			continue
		}
		for _, p := range preds {
			if !strings.Contains(clean, "@"+p.CaptureName) {
				errs = append(errs, fmt.Errorf("%s: predicate references @%s, which the query never captures", where, p.CaptureName))
			}
		}
		for _, name := range r.Report {
			if !strings.Contains(clean, "@"+name) {
				errs = append(errs, fmt.Errorf("%s: Report names @%s, which the query never captures", where, name))
			}
		}

		q, err := sitter.NewQuery([]byte(clean), lang)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: query does not compile: %w", where, err))
			continue
		}
		r.Compiled = q
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return rules, nil
}

// splitPredicates pulls the hand-rolled (#match? @cap "...") lines out of a
// query, because go-tree-sitter does not evaluate predicates for us.
func splitPredicates(raw string) (string, []RegexPredicate, error) {
	var (
		clean []string
		preds []RegexPredicate
		errs  []error
	)
	for _, line := range strings.Split(raw, "\n") {
		m := predicateLineRe.FindStringSubmatch(line)
		if m == nil {
			clean = append(clean, line)
			continue
		}
		unescaped := strings.ReplaceAll(m[3], `\\`, `\`)
		unescaped = strings.ReplaceAll(unescaped, `\"`, `"`)
		re, err := regexp.Compile(unescaped)
		if err != nil {
			errs = append(errs, fmt.Errorf("invalid predicate regex for @%s: %w", m[2], err))
			continue
		}
		preds = append(preds, RegexPredicate{
			Negate:      m[1] == "not-",
			CaptureName: m[2],
			Pattern:     re,
		})
	}
	if len(errs) > 0 {
		return "", nil, errors.Join(errs...)
	}
	return strings.Join(clean, "\n"), preds, nil
}

// Validate checks cross-cutting invariants: unique IDs, compiled queries and a
// populated rule set per language.
func (r *RuleRepository) Validate() error {
	seen := map[string]string{}
	var errs []error

	sets := []struct {
		name  string
		rules []Rule
	}{
		{"kotlin", r.KotlinRules},
		{"java", r.JavaRules},
		{"layout", r.LayoutRules},
		{"manifest", r.ManifestRules},
	}
	for _, set := range sets {
		if len(set.rules) == 0 {
			errs = append(errs, fmt.Errorf("%s rule set is empty", set.name))
		}
		for i := range set.rules {
			rule := &set.rules[i]
			if prev, dup := seen[rule.ID]; dup {
				errs = append(errs, fmt.Errorf("duplicate rule ID %s in %s (already defined in %s)", rule.ID, rule.SourceFile, prev))
				continue
			}
			seen[rule.ID] = rule.SourceFile
			if rule.Compiled == nil {
				errs = append(errs, fmt.Errorf("%s (%s) was not compiled", rule.ID, rule.SourceFile))
			}
		}
	}
	return errors.Join(errs...)
}

func (r *RuleRepository) Count() int {
	return len(r.KotlinRules) + len(r.JavaRules) + len(r.LayoutRules) + len(r.ManifestRules)
}

func (r *RuleRepository) SelectRules(filePath string) []Rule {
	ext := strings.ToLower(filepath.Ext(filePath))
	baseName := strings.ToLower(filepath.Base(filePath))

	switch ext {
	case ".kt", ".kts":
		return r.KotlinRules
	case ".java":
		return r.JavaRules
	case ".xml":
		if baseName == "androidmanifest.xml" {
			return r.ManifestRules
		}
		// Android network security config and manifest fragments live next to
		// res/xml; anything under a layout/menu/drawable path is a view file.
		if strings.EqualFold(baseName, "network_security_config.xml") {
			return r.ManifestRules
		}
		return r.LayoutRules
	default:
		return nil
	}
}

// AnalyzeTree runs every applicable rule over one syntax tree.
func AnalyzeTree(filePath string, root *sitter.Node, content []byte, lang *sitter.Language, rules []Rule) ([]Violation, error) {
	if root == nil {
		return nil, errors.New("nil syntax tree root")
	}
	var violations []Violation

	for i := range rules {
		rule := &rules[i]
		query := rule.Compiled
		if query == nil {
			q, err := sitter.NewQuery([]byte(rule.CleanQuery), lang)
			if err != nil {
				return nil, fmt.Errorf("rule %s: %w", rule.ID, err)
			}
			defer q.Close()
			query = q
		}

		cursor := sitter.NewQueryCursor()
		cursor.Exec(query, root)
		for {
			match, ok := cursor.NextMatch()
			if !ok {
				break
			}
			if !matchesAllPredicates(query, match, content, rule.Predicates) {
				continue
			}
			for _, capture := range match.Captures {
				if !rule.reportsCapture(query.CaptureNameForId(capture.Index)) {
					continue
				}
				node := capture.Node
				violations = append(violations, Violation{
					RuleID:      rule.ID,
					File:        filePath,
					Line:        int(node.StartPoint().Row) + 1,
					CodeSnippet: node.Content(content),
					Message:     rule.Message,
					Severity:    rule.Severity,
				})
			}
		}
		cursor.Close()
	}
	return violations, nil
}

// reportsCapture decides whether a capture becomes a finding. An empty Report
// list means "report every capture", which is what single-capture rules want.
func (r *Rule) reportsCapture(name string) bool {
	if len(r.Report) == 0 {
		return true
	}
	for _, want := range r.Report {
		if want == name {
			return true
		}
	}
	return false
}

func matchesAllPredicates(q *sitter.Query, m *sitter.QueryMatch, content []byte, preds []RegexPredicate) bool {
	if len(preds) == 0 {
		return true
	}
	for _, pred := range preds {
		var targetText string
		foundCapture := false
		for _, c := range m.Captures {
			if q.CaptureNameForId(c.Index) == pred.CaptureName {
				targetText = c.Node.Content(content)
				foundCapture = true
				break
			}
		}
		if !foundCapture {
			// Multi-pattern rules share one predicate list; a capture that is
			// absent from this match is not a failure. Rule-time validation
			// guarantees the capture exists somewhere in the query.
			continue
		}
		matched := pred.Pattern.MatchString(targetText)
		if pred.Negate == matched {
			return false
		}
	}
	return true
}

// DropStats counts why candidates were dropped, so the summary can explain the
// difference between "no hits" and "hits we deliberately ignored".
type DropStats struct {
	OutOfDiff  int
	Duplicates int
	PerRuleCap int
	TotalCap   int
}

// FilterLines keeps only violations for which keep(line) is true. It returns
// the number of dropped hits so the caller can report them.
func FilterLines(vs []Violation, keep func(line int) bool) ([]Violation, int) {
	out := make([]Violation, 0, len(vs))
	dropped := 0
	for _, v := range vs {
		if keep(v.Line) {
			out = append(out, v)
			continue
		}
		dropped++
	}
	return out, dropped
}

// Dedupe collapses byte-identical violations — same rule, same line, same
// captured node — which is what nested-element and multi-capture queries
// produce. Distinct matches that merely share a line (two bad attributes on
// one line) are kept: they are separate violations.
func Dedupe(vs []Violation) ([]Violation, int) {
	seen := make(map[string]struct{}, len(vs))
	out := make([]Violation, 0, len(vs))
	for _, v := range vs {
		key := v.File + "\x00" + v.RuleID + "\x00" + strconv.Itoa(v.Line) + "\x00" + v.CodeSnippet
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, v)
	}
	return out, len(vs) - len(out)
}
