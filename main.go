package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"mr-guard/ast"
	"mr-guard/git"
	"mr-guard/gitlab"
	"mr-guard/llm"
	"mr-guard/report"
)

const version = "0.2.0"

type options struct {
	base, head     string
	rulesDir       string
	llmURL, model  string
	llmToken       string
	gitlab         bool
	failOn         string
	diffOnly       bool
	maxCandidates  int
	maxPerRuleFile int
	jobs           int
	requestTimeout time.Duration
	contextRadius  int
	noCache        bool
	cacheDir       string
	format         string
	allowDismiss   bool
	dryRun         bool
	suggestReview  bool
	repost         bool
	resolveStale   bool
	printVersion   bool
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	log.SetOutput(stderr)
	log.SetFlags(0)

	opts, err := parseFlags(args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return report.ExitClean
		}
		_, err := fmt.Fprintf(stderr, "mr-guard: %v\n", err)
		if err != nil {
			return 0
		}
		return report.ExitUnverifiable
	}
	if opts.printVersion {
		fmt.Fprintf(stdout, "mr-guard %s\n", version)
		return report.ExitClean
	}

	rep := report.New()
	rep.Version = version
	rep.BaseRef = opts.base
	rep.HeadRef = opts.head
	if sha, err := git.ResolveRef(opts.head); err == nil {
		rep.HeadRef = sha
	}
	if sha, err := git.ResolveRef(opts.base); err == nil {
		rep.BaseRef = sha
	}
	rep.Model = opts.model
	rep.DiffOnly = opts.diffOnly
	rep.DryRun = opts.dryRun
	rep.FailOn = opts.failOn

	// parseFlags has already rejected any value ast.ParseSeverity would reject.
	var minSeverity *ast.Severity
	if opts.failOn != "none" {
		sev, _ := ast.ParseSeverity(opts.failOn)
		minSeverity = &sev
	}

	start := time.Now()
	scanStart := time.Now()

	rulesRepo, err := ast.LoadRuleRepository(opts.rulesDir)
	if err != nil {
		return fail(rep, stdout, stderr, fmt.Errorf("load rules: %w", err), opts.format)
	}
	defer rulesRepo.Close()

	// 1. Work out exactly which lines this merge request adds.
	var changedFiles []string
	var ranges map[string]git.Ranges
	if opts.diffOnly {
		ranges, err = git.ChangedLines(opts.base, opts.head)
		if err != nil {
			return fail(rep, stdout, stderr, fmt.Errorf("read diff: %w", err), opts.format)
		}
		for file := range ranges {
			changedFiles = append(changedFiles, file)
		}
		sort.Strings(changedFiles)
	} else {
		changedFiles, err = git.ChangedFiles(opts.base, opts.head)
		if err != nil {
			return fail(rep, stdout, stderr, fmt.Errorf("read diff: %w", err), opts.format)
		}
	}
	rep.Stats.FilesChanged = len(changedFiles)
	if opts.suggestReview {
		rep.ReviewHint = reviewHint(changedFiles, rep.Findings)
	}

	if len(changedFiles) == 0 {
		// Nothing we understand changed: the common fast path, zero model calls.
		rep.Stats.ScanDurationMS = time.Since(scanStart).Milliseconds()
		rep.Stats.TotalDurationMS = time.Since(start).Milliseconds()
		return writeAndExit(rep, stdout, stderr, opts, minSeverity, nil)
	}

	// 2. Scan changed files against the AST rules.
	engine := ast.NewEngine()
	contents := make(map[string][]byte, len(changedFiles))
	var candidates []ast.Violation
	var dropped ast.DropStats

	for _, file := range changedFiles {
		content, err := git.GetFileAtRef(opts.head, file)
		if err != nil {
			log.Printf("warning: skipping %s: %v", file, err)
			continue
		}
		tree, _, lang, err := engine.ParseBytes(file, content)
		if err != nil {
			log.Printf("warning: cannot parse %s: %v", file, err)
			continue
		}
		violations, err := ast.AnalyzeTree(file, tree.RootNode(), content, lang, rulesRepo.SelectRules(file))
		if err != nil {
			log.Printf("warning: AST analysis failed for %s: %v", file, err)
			continue
		}
		rep.Stats.FilesScanned++
		contents[file] = content

		if opts.diffOnly {
			var skipped int
			violations, skipped = ast.FilterLines(violations, ranges[file].Contains)
			dropped.OutOfDiff += skipped
		}
		var dupes int
		violations, dupes = ast.Dedupe(violations)
		dropped.Duplicates += dupes
		candidates = append(candidates, violations...)
	}

	// 3. Cap per rule per file, then overall, so one pathological file cannot
	// burn the whole model budget.
	candidates, dropped.PerRuleCap = capPerRuleFile(candidates, opts.maxPerRuleFile, dropped.PerRuleCap)
	candidates, dropped.TotalCap = capTotal(candidates, opts.maxCandidates, dropped.TotalCap)

	rep.Stats.Candidates = len(candidates)
	rep.Stats.OutOfDiff = dropped.OutOfDiff
	rep.Stats.Duplicates = dropped.Duplicates
	rep.Stats.OverCap = dropped.PerRuleCap + dropped.TotalCap
	rep.Stats.ScanDurationMS = time.Since(scanStart).Milliseconds()

	if len(candidates) == 0 {
		rep.Stats.TotalDurationMS = time.Since(start).Milliseconds()
		return writeAndExit(rep, stdout, stderr, opts, minSeverity, nil)
	}

	// Dry run: show what the model would be asked, and call nothing.
	if opts.dryRun {
		findings := make([]report.Finding, 0, len(candidates))
		for _, v := range candidates {
			findings = append(findings, report.Finding{
				RuleID:   v.RuleID,
				Severity: v.Severity,
				File:     v.File,
				Line:     v.Line,
				Status:   report.Candidate,
				Message:  v.Message,
				Snippet:  v.ShortSnippet(8),
			})
		}
		rep.Findings = findings
		rep.Stats.TotalDurationMS = time.Since(start).Milliseconds()
		return writeAndExit(rep, stdout, stderr, opts, minSeverity, nil)
	}

	// 4. Adjudicate: one batched request per file, a few files in flight.
	reviewer := llm.NewClient(opts.llmURL, opts.model, opts.llmToken)
	reviewer.HTTPClient.Timeout = opts.requestTimeout
	if !opts.noCache && opts.cacheDir != "" {
		cache, err := llm.NewFileCache(opts.cacheDir)
		if err != nil {
			log.Printf("warning: verdict cache disabled: %v", err)
		} else {
			reviewer.Cache = cache
		}
	}

	batches := groupByFile(candidates)
	verdicts, reviewErrs := adjudicate(batches, contents, reviewer, opts)

	findings := buildFindings(candidates, batches, verdicts, opts.allowDismiss)
	rep.Findings = findings
	// Findings only exist now, so the blocking-finding branch of the review
	// hint can be evaluated only at this point.
	if opts.suggestReview {
		rep.ReviewHint = reviewHint(changedFiles, findings)
	}
	for _, f := range findings {
		switch f.Status {
		case report.Confirmed:
			rep.Stats.Confirmed++
			if f.Severity == ast.SeverityBlocker {
				rep.Stats.Blocking++
			}
		case report.Dismissed:
			rep.Stats.Dismissed++
		case report.Unverified:
			rep.Stats.Unverified++
		}
		if f.Cached {
			rep.Stats.CacheHits++
		}
	}
	rep.Stats.ModelCalls = reviewer.Calls()
	for _, err := range reviewErrs {
		log.Printf("warning: %v", err)
	}
	rep.Stats.TotalDurationMS = time.Since(start).Milliseconds()

	return writeAndExit(rep, stdout, stderr, opts, minSeverity, reviewErrs)
}

func writeAndExit(rep *report.Report, stdout, stderr io.Writer, opts *options, minSeverity *ast.Severity, reviewErrs []error) int {
	rep.Sort()

	// Never publish an unverified claim: only confirmed findings become inline
	// threads. The summary note is always upserted, so a previously red MR is
	// updated to green instead of keeping a stale verdict.
	if opts.gitlab {
		cfg, err := gitlab.ConfigFromEnv()
		if err != nil {
			rep.Error = fmt.Sprintf("GitLab reporting enabled but environment incomplete: %v", err)
			writeReport(rep, stdout, stderr, opts.format)
			return report.ExitUnverifiable
		}
		res, err := gitlab.Post(cfg, rep, gitlab.PostOptions{Repost: opts.repost, ResolveStale: opts.resolveStale})
		if err != nil {
			rep.Error = fmt.Sprintf("posting to GitLab failed: %v", err)
			writeReport(rep, stdout, stderr, opts.format)
			return report.ExitUnverifiable
		}
		if opts.format != "json" {
			msg := fmt.Sprintf("💬 [mr-guard] MR !%s updated: %d new inline discussion(s)", cfg.MRIID, res.Posted)
			if res.Resolved > 0 {
				msg += fmt.Sprintf(", %d stale thread(s) resolved", res.Resolved)
			}
			fmt.Fprintln(stderr, msg+" + summary note")
		}
	}

	// A completely failed review is an infrastructure problem, not a clean run.
	if len(reviewErrs) > 0 && rep.Stats.Unverified == len(rep.Findings) && rep.Stats.Confirmed == 0 && rep.Stats.Dismissed == 0 {
		rep.Error = "the reviewer could not be reached, so no verdict was reached; refusing to report success"
	}

	writeReport(rep, stdout, stderr, opts.format)
	return rep.ExitCode(minSeverity)
}

func writeReport(rep *report.Report, stdout, stderr io.Writer, format string) {
	if err := rep.Write(stdout, format); err != nil {
		fmt.Fprintf(stderr, "mr-guard: cannot render report: %v\n", err)
	}
}

func fail(rep *report.Report, stdout, stderr io.Writer, err error, format string) int {
	rep.Error = err.Error()
	writeReport(rep, stdout, stderr, format)
	fmt.Fprintf(stderr, "mr-guard: %v\n", err)
	return report.ExitUnverifiable
}

// groupByFile turns the flat candidate list into per-file batches, preserving
// the order of the candidate slice.
func groupByFile(vs []ast.Violation) []fileBatch {
	var out []fileBatch
	index := map[string]int{}
	for _, v := range vs {
		i, ok := index[v.File]
		if !ok {
			i = len(out)
			index[v.File] = i
			out = append(out, fileBatch{file: v.File})
		}
		out[i].items = append(out[i].items, v)
	}
	return out
}

type fileBatch struct {
	file  string
	items []ast.Violation
}

type batchResult struct {
	verdicts map[int]llm.ReviewResult
	err      error
}

func adjudicate(batches []fileBatch, contents map[string][]byte, reviewer *llm.Client, opts *options) (map[string]batchResult, []error) {
	ctx := context.Background()
	results := make(map[string]batchResult, len(batches))
	var mu sync.Mutex
	var errs []error

	workers := opts.jobs
	if workers < 1 {
		workers = 1
	}
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup

	for _, b := range batches {
		wg.Add(1)
		go func(b fileBatch) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			res, err := reviewer.VerifyBatch(ctx, b.file, b.items, contents[b.file], opts.contextRadius)
			mu.Lock()
			results[b.file] = batchResult{verdicts: res, err: err}
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", b.file, err))
			}
			mu.Unlock()
		}(b)
	}
	wg.Wait()
	return results, errs
}

// violationKey uniquely identifies a deduplicated violation. ast.Dedupe keys
// on the same fields, so no two candidates in one run share a key; including
// the snippet keeps two distinct violations on the same line bound to their
// own verdicts.
func violationKey(v ast.Violation) string {
	return fmt.Sprintf("%s\x00%d\x00%s\x00%s", v.File, v.Line, v.RuleID, v.CodeSnippet)
}

func buildFindings(candidates []ast.Violation, batches []fileBatch, results map[string]batchResult, allowDismiss bool) []report.Finding {
	// Map each candidate back to its position inside its file's batch.
	pos := make(map[string]int, len(candidates))
	for _, b := range batches {
		for i, v := range b.items {
			pos[violationKey(v)] = i
		}
	}

	findings := make([]report.Finding, 0, len(candidates))
	for _, v := range candidates {
		f := report.Finding{
			RuleID:   v.RuleID,
			Severity: v.Severity,
			File:     v.File,
			Line:     v.Line,
			Message:  v.Message,
			Snippet:  v.ShortSnippet(8),
		}
		res, batchOK := results[v.File]
		review, hasVerdict := res.verdicts[pos[violationKey(v)]]

		switch {
		case !batchOK || !hasVerdict || !review.Reviewed:
			f.Status = report.Unverified
		case review.IsFalsePositive:
			f.Reason = review.Reason
			if allowDismiss {
				f.Status = report.Dismissed
			} else {
				f.Status = report.Confirmed
				f.Pattern = review.Pattern
				f.Refactor = review.Refactor
				f.Reason = "reviewer suggested false positive, but dismissal is disabled: " + review.Reason
			}
			f.Cached = review.Cached
		default:
			f.Status = report.Confirmed
			f.Reason = review.Reason
			f.Pattern = review.Pattern
			f.Refactor = review.Refactor
			f.Cached = review.Cached
		}
		findings = append(findings, f)
	}
	return findings
}

// capPerRuleFile keeps the first N findings per (rule, file) pair.
func capPerRuleFile(vs []ast.Violation, max int, already int) ([]ast.Violation, int) {
	if max <= 0 {
		return vs, already
	}
	counts := map[string]int{}
	out := vs[:0]
	sort.SliceStable(vs, func(i, j int) bool {
		if vs[i].File != vs[j].File {
			return vs[i].File < vs[j].File
		}
		if vs[i].RuleID != vs[j].RuleID {
			return vs[i].RuleID < vs[j].RuleID
		}
		return vs[i].Line < vs[j].Line
	})
	for _, v := range vs {
		key := v.File + "\x00" + v.RuleID
		counts[key]++
		if counts[key] > max {
			already++
			continue
		}
		out = append(out, v)
	}
	return out, already
}

func capTotal(vs []ast.Violation, max int, already int) ([]ast.Violation, int) {
	if max <= 0 || len(vs) <= max {
		return vs, already
	}
	// Prefer the most severe candidates when the budget is tight.
	sort.SliceStable(vs, func(i, j int) bool {
		if vs[i].Severity != vs[j].Severity {
			return severityRank(vs[i].Severity) > severityRank(vs[j].Severity)
		}
		if vs[i].File != vs[j].File {
			return vs[i].File < vs[j].File
		}
		return vs[i].Line < vs[j].Line
	})
	return vs[:max], already + len(vs) - max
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

func parseFlags(args []string, stderr io.Writer) (*options, error) {
	opts := &options{}
	fs := flag.NewFlagSet("mr-guard", flag.ContinueOnError)
	fs.SetOutput(stderr)

	fs.StringVar(&opts.base, "base", "origin/main", "base git ref (or CI_MERGE_REQUEST_DIFF_BASE_SHA)")
	fs.StringVar(&opts.head, "head", "HEAD", "head git ref (or CI_COMMIT_SHA)")
	fs.StringVar(&opts.rulesDir, "rules", "./rules", "directory of JSON AST rule files")
	fs.StringVar(&opts.llmURL, "llm-url", envOr("MR_GUARD_LLM_URL", "http://127.0.0.1:11434/v1"), "OpenAI-compatible API base URL")
	fs.StringVar(&opts.model, "model", envOr("MR_GUARD_MODEL", "qwen2.5-coder"), "model ID to send to the endpoint")
	fs.StringVar(&opts.llmToken, "llm-token", "", "API bearer token (falls back to MR_GUARD_LLM_TOKEN, then OPENAI_API_KEY)")
	fs.BoolVar(&opts.gitlab, "gitlab", false, "post inline review discussions to the GitLab merge request")
	fs.StringVar(&opts.failOn, "fail-on", "blocker", "lowest severity that fails the build: blocker|warn|nit|none")
	fs.BoolVar(&opts.diffOnly, "diff-only", true, "only report violations on lines added by the diff")
	fs.IntVar(&opts.maxCandidates, "max-candidates", 25, "cap on candidates sent to the model (0 = no cap)")
	fs.IntVar(&opts.maxPerRuleFile, "max-per-rule-file", 3, "cap on candidates per rule per file (0 = no cap)")
	fs.IntVar(&opts.jobs, "jobs", 4, "concurrent model requests")
	fs.DurationVar(&opts.requestTimeout, "request-timeout", 90*time.Second, "per-request model timeout")
	fs.IntVar(&opts.contextRadius, "context-radius", 20, "lines of context sent around each candidate")
	fs.BoolVar(&opts.noCache, "no-cache", false, "disable the on-disk verdict cache")
	fs.StringVar(&opts.cacheDir, "cache-dir", defaultCacheDir(), "verdict cache directory")
	fs.StringVar(&opts.format, "format", "text", "output format: text|json")
	fs.BoolVar(&opts.allowDismiss, "allow-dismiss", true, "let the reviewer dismiss false positives (false = annotate only)")
	fs.BoolVar(&opts.dryRun, "dry-run", false, "list the candidates the model would receive, without calling it")
	fs.BoolVar(&opts.suggestReview, "suggest-review", true, "hint when the diff touches a security-sensitive surface")
	fs.BoolVar(&opts.repost, "repost", false, "re-post inline discussions that already exist on the MR")
	fs.BoolVar(&opts.resolveStale, "resolve-stale", true, "resolve threads whose finding no longer exists")
	fs.BoolVar(&opts.printVersion, "version", false, "print version and exit")

	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 {
		return nil, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}

	if opts.llmToken == "" {
		opts.llmToken = envOr("MR_GUARD_LLM_TOKEN", "")
	}
	if opts.llmToken == "" {
		opts.llmToken = os.Getenv("OPENAI_API_KEY")
	}
	if opts.failOn != "none" {
		if _, ok := ast.ParseSeverity(opts.failOn); !ok {
			return nil, fmt.Errorf("invalid -fail-on %q (want blocker|warn|nit|none)", opts.failOn)
		}
	}
	if opts.jobs < 1 {
		opts.jobs = 1
	}
	if opts.contextRadius < 0 {
		return nil, fmt.Errorf("-context-radius must be >= 0")
	}
	switch strings.ToLower(opts.format) {
	case "text", "json":
		opts.format = strings.ToLower(opts.format)
	default:
		return nil, fmt.Errorf("invalid -format %q (want text|json)", opts.format)
	}
	return opts, nil
}

// sensitiveSurfaces are path fragments that tend to carry security-relevant
// logic, where a full-codebase review is worth its cost even if no rule fired.
var sensitiveSurfaces = []struct{ needle, label string }{
	{"receiver", "a broadcast receiver"},
	{"service", "a service"},
	{"provider", "a content provider"},
	{"webview", "a WebView"},
	{"security", "security configuration"},
	{"crypto", "crypto code"},
	{"auth", "authentication code"},
	{"permission", "permission handling"},
	{"androidmanifest.xml", "the manifest"},
}

// reviewHint explains when paying for a full-context reviewer is a good idea.
func reviewHint(files []string, findings []report.Finding) string {
	var reasons []string

	blocking := 0
	for _, f := range findings {
		if f.Status == report.Confirmed && f.Severity == ast.SeverityBlocker {
			blocking++
		}
	}
	if blocking > 0 {
		reasons = append(reasons, fmt.Sprintf("%d blocking finding(s) to fix by hand", blocking))
	}

	var surfaces []string
	seen := map[string]bool{}
	for _, file := range files {
		lower := strings.ToLower(file)
		for _, s := range sensitiveSurfaces {
			if !seen[s.label] && strings.Contains(lower, s.needle) {
				seen[s.label] = true
				surfaces = append(surfaces, s.label)
			}
		}
	}
	if len(surfaces) > 0 {
		reasons = append(reasons, "it touches "+strings.Join(surfaces, ", "))
	}

	if len(reasons) == 0 {
		return ""
	}
	return "Consider a full-codebase review on this branch: " + strings.Join(reasons, "; ") + "."
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func defaultCacheDir() string {
	if v := strings.TrimSpace(os.Getenv("MR_GUARD_CACHE_DIR")); v != "" {
		return v
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "mr-guard", "verdicts")
	}
	return filepath.Join(base, "mr-guard", "verdicts")
}
