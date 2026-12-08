package gitlab

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"mr-guard/ast"
	"mr-guard/report"
)

const (
	// summaryMarker lets re-runs find and update their own note instead of
	// stacking a new one on every push.
	summaryMarker = "<!-- mr-guard:summary -->"
	// discussionMarkerPrefix tags each inline thread so the same finding is
	// not re-posted while the MR stays open.
	discussionMarkerPrefix = "<!-- mr-guard:"

	// listPageSize is the page size used when walking GitLab's list endpoints.
	listPageSize = 100
)

type Config struct {
	APIURL    string
	ProjectID string
	MRIID     string
	Token     string

	BaseSHA  string
	StartSHA string
	HeadSHA  string
}

type discussionPayload struct {
	Body     string        `json:"body"`
	Position discussionPos `json:"position"`
}

type discussionPos struct {
	BaseSHA      string `json:"base_sha"`
	StartSHA     string `json:"start_sha"`
	HeadSHA      string `json:"head_sha"`
	PositionType string `json:"position_type"`
	NewPath      string `json:"new_path"`
	NewLine      int    `json:"new_line"`
}

type client struct {
	cfg  *Config
	http *http.Client
}

func newClient(cfg *Config) *client {
	return &client{cfg: cfg, http: &http.Client{Timeout: 30 * time.Second}}
}

func (c *Config) endpoint(parts ...string) string {
	base := fmt.Sprintf("%s/projects/%s/merge_requests/%s",
		c.APIURL, url.PathEscape(c.ProjectID), url.PathEscape(c.MRIID))
	if len(parts) == 0 {
		return base
	}
	return base + "/" + strings.Join(parts, "/")
}

// ConfigFromEnv reads the standard GitLab CI merge-request variables.
func ConfigFromEnv() (*Config, error) {
	cfg := &Config{
		APIURL:    strings.TrimRight(os.Getenv("CI_API_V4_URL"), "/"),
		ProjectID: os.Getenv("CI_PROJECT_ID"),
		MRIID:     os.Getenv("CI_MERGE_REQUEST_IID"),
		Token:     os.Getenv("MR_GUARD_GITLAB_TOKEN"),
		BaseSHA:   os.Getenv("CI_MERGE_REQUEST_DIFF_BASE_SHA"),
		HeadSHA:   os.Getenv("CI_COMMIT_SHA"),
	}

	var missing []string
	for _, kv := range []struct{ name, val string }{
		{"CI_API_V4_URL", cfg.APIURL},
		{"CI_PROJECT_ID", cfg.ProjectID},
		{"CI_MERGE_REQUEST_IID", cfg.MRIID},
		{"MR_GUARD_GITLAB_TOKEN", cfg.Token},
	} {
		if kv.val == "" {
			missing = append(missing, kv.name)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("missing required GitLab CI env vars: %s", strings.Join(missing, ", "))
	}
	return cfg, nil
}

type mrInfo struct {
	DiffRefs struct {
		BaseSHA  string `json:"base_sha"`
		HeadSHA  string `json:"head_sha"`
		StartSHA string `json:"start_sha"`
	} `json:"diff_refs"`
}

// ResolveDiffRefs asks the MR API for the SHAs GitLab is currently using. Using
// CI_COMMIT_SHA alone breaks as soon as the MR is rebased or a pipeline is
// retried.
func (c *Config) ResolveDiffRefs() error {
	cl := newClient(c)
	var info mrInfo
	if err := cl.do(http.MethodGet, c.endpoint(), nil, &info); err != nil {
		return fmt.Errorf("fetch merge request: %w", err)
	}
	refs := info.DiffRefs
	if refs.BaseSHA != "" && refs.HeadSHA != "" {
		c.BaseSHA, c.HeadSHA = refs.BaseSHA, refs.HeadSHA
		c.StartSHA = refs.StartSHA
		if c.StartSHA == "" {
			c.StartSHA = c.BaseSHA
		}
		return nil
	}
	if c.BaseSHA == "" || c.HeadSHA == "" {
		return fmt.Errorf("merge request has no diff_refs and CI_MERGE_REQUEST_DIFF_BASE_SHA/CI_COMMIT_SHA are unset")
	}
	c.StartSHA = c.BaseSHA
	return nil
}

type PostOptions struct {
	// Repost re-creates threads that already exist.
	Repost bool
	// ResolveStale resolves mr-guard threads whose finding is gone.
	ResolveStale bool
}

type PostResult struct {
	Posted   int
	Resolved int
}

// Post publishes the review: an upserted summary note plus one inline
// discussion per confirmed finding that is not already on the MR. Threads whose
// finding no longer exists are resolved, so a MR that gets fixed does not keep
// a wall of stale red comments.
//
// Unverified candidates are never published as findings.
func Post(cfg *Config, rep *report.Report, opts PostOptions) (PostResult, error) {
	var res PostResult
	if err := cfg.ResolveDiffRefs(); err != nil {
		return res, err
	}

	cl := newClient(cfg)
	existing, err := cl.discussions()
	if err != nil {
		// Not fatal: worst case a duplicate thread appears.
		fmt.Fprintf(os.Stderr, "warning: cannot list existing discussions: %v\n", err)
		existing = nil
	}

	confirmed := confirmedFindings(rep.Findings)
	posted, err := cl.postInline(cfg, confirmed, existing, opts.Repost)
	res.Posted = posted
	if err != nil {
		return res, err
	}

	if opts.ResolveStale {
		resolved, err := cl.resolveStale(existing, confirmed)
		res.Resolved = resolved
		if err != nil {
			return res, err
		}
	}

	if err := upsertSummary(cfg, rep); err != nil {
		return res, err
	}
	return res, nil
}

func confirmedFindings(findings []report.Finding) []report.Finding {
	out := make([]report.Finding, 0, len(findings))
	for _, f := range findings {
		if f.Status == report.Confirmed {
			out = append(out, f)
		}
	}
	return out
}

// resolveStale closes threads whose marker is not in the current finding set.
func (c *client) resolveStale(existing []discussion, confirmed []report.Finding) (int, error) {
	current := make(map[string]bool, len(confirmed))
	for _, f := range confirmed {
		current[discussionMarker(f)] = true
	}

	resolved := 0
	for _, d := range existing {
		if !d.resolvable() || d.resolved() {
			continue
		}
		markers := d.markers()
		if len(markers) == 0 {
			continue // not one of ours
		}
		stillOpen := false
		for _, m := range markers {
			if current[m] {
				stillOpen = true
				break
			}
		}
		if stillOpen {
			continue
		}
		if err := c.resolve(d.ID); err != nil {
			return resolved, fmt.Errorf("resolve discussion %s: %w", d.ID, err)
		}
		resolved++
	}
	return resolved, nil
}

func (c *client) postInline(cfg *Config, confirmed []report.Finding, existing []discussion, repost bool) (int, error) {
	if len(confirmed) == 0 {
		return 0, nil
	}

	// Only unresolved threads count as "already commented", so a regression that
	// re-breaks a previously fixed finding gets a fresh thread.
	seen := map[string]bool{}
	if !repost {
		for _, d := range existing {
			if d.resolved() {
				continue
			}
			for _, m := range d.markers() {
				seen[m] = true
			}
		}
	}

	posted := 0
	for _, f := range confirmed {
		if f.Line < 1 {
			continue
		}
		marker := discussionMarker(f)
		if seen[marker] {
			continue
		}

		payload := discussionPayload{
			Body: formatMarkdownComment(f, marker),
			Position: discussionPos{
				BaseSHA:      cfg.BaseSHA,
				StartSHA:     cfg.StartSHA,
				HeadSHA:      cfg.HeadSHA,
				PositionType: "text",
				NewPath:      f.File,
				NewLine:      f.Line,
			},
		}
		var out map[string]any
		err := c.do(http.MethodPost, cfg.endpoint("discussions"), payload, &out)
		if err != nil && strings.Contains(err.Error(), "400") {
			// The line is not part of the current diff (for example the MR
			// moved under us). Degrade to a note so the finding still lands.
			if noteErr := c.createNote(formatMarkdownComment(f, marker)); noteErr != nil {
				return posted, noteErr
			}
			posted++
			continue
		}
		if err != nil {
			return posted, fmt.Errorf("post discussion for %s:%d: %w", f.File, f.Line, err)
		}
		posted++
	}
	return posted, nil
}

// discussionMarker tags a thread with the finding's rule, file, and line. The
// line is part of the identity: a finding that moves to another line gets its
// stale thread resolved and a fresh one posted at the new position, instead of
// leaving the old thread anchored where the finding no longer is.
func discussionMarker(f report.Finding) string {
	return fmt.Sprintf("%s %s @ %s:%d -->", discussionMarkerPrefix, f.RuleID, f.File, f.Line)
}

type discussionNote struct {
	Body       string `json:"body"`
	Resolvable bool   `json:"resolvable"`
	Resolved   bool   `json:"resolved"`
}

type discussion struct {
	ID    string           `json:"id"`
	Notes []discussionNote `json:"notes"`
}

// resolvable reports whether GitLab will let this thread be resolved (only diff
// discussions can be).
func (d discussion) resolvable() bool {
	for _, n := range d.Notes {
		if n.Resolvable {
			return true
		}
	}
	return false
}

// resolved is true when every resolvable note is already resolved.
func (d discussion) resolved() bool {
	for _, n := range d.Notes {
		if n.Resolvable && !n.Resolved {
			return false
		}
	}
	return true
}

func (d discussion) markers() []string {
	var out []string
	for _, n := range d.Notes {
		out = append(out, markersIn(n.Body)...)
	}
	return out
}

// discussions walks every page of the MR's discussion list; a single page
// would let threads on later pages be missed and re-posted.
func (c *client) discussions() ([]discussion, error) {
	var out []discussion
	page := 1
	for {
		var batch []discussion
		next, err := c.doWithNext(http.MethodGet, fmt.Sprintf("%s?per_page=%d&page=%d", c.cfg.endpoint("discussions"), listPageSize, page), nil, &batch)
		if err != nil {
			return nil, err
		}
		out = append(out, batch...)
		if next == "" || len(batch) == 0 {
			return out, nil
		}
		page++
	}
}

func (c *client) resolve(discussionID string) error {
	return c.do(http.MethodPut, c.cfg.endpoint("discussions", url.PathEscape(discussionID))+"?resolved=true", nil, nil)
}

// markersIn finds every mr-guard marker embedded in a note body.
func markersIn(body string) []string {
	var out []string
	for {
		start := strings.Index(body, discussionMarkerPrefix)
		if start < 0 {
			return out
		}
		rest := body[start:]
		end := strings.Index(rest, "-->")
		if end < 0 {
			return out
		}
		out = append(out, rest[:end+3])
		body = rest[end+3:]
	}
}

type noteRef struct {
	ID   int    `json:"id"`
	Body string `json:"body"`
}

func upsertSummary(cfg *Config, rep *report.Report) error {
	cl := newClient(cfg)
	body := formatSummary(rep)

	summary, err := cl.findSummaryNote()
	if err != nil {
		return err
	}
	if summary == nil {
		if err := cl.createNote(body); err != nil {
			return fmt.Errorf("create summary note: %w", err)
		}
		return nil
	}
	if summary.Body == body {
		return nil // already current; do not touch the MR timeline
	}
	path := cfg.endpoint("notes", strconv.Itoa(summary.ID))
	if err := cl.do(http.MethodPut, path, map[string]string{"body": body}, nil); err != nil {
		return fmt.Errorf("update summary note: %w", err)
	}
	return nil
}

// findSummaryNote walks every page of the note list looking for the upserted
// summary marker.
func (c *client) findSummaryNote() (*noteRef, error) {
	page := 1
	for {
		var batch []noteRef
		next, err := c.doWithNext(http.MethodGet, fmt.Sprintf("%s?per_page=%d&page=%d", c.cfg.endpoint("notes"), listPageSize, page), nil, &batch)
		if err != nil {
			return nil, fmt.Errorf("list merge request notes: %w", err)
		}
		for i := range batch {
			if strings.Contains(batch[i].Body, summaryMarker) {
				return &batch[i], nil
			}
		}
		if next == "" || len(batch) == 0 {
			return nil, nil
		}
		page++
	}
}

func (c *client) createNote(body string) error {
	return c.do(http.MethodPost, c.cfg.endpoint("notes"), map[string]string{"body": body}, nil)
}

func (c *client) do(method, endpoint string, body any, out any) error {
	_, err := c.doWithNext(method, endpoint, body, out)
	return err
}

// doWithNext performs the request and returns GitLab's X-Next-Page header,
// which list endpoints set when more pages follow.
func (c *client) doWithNext(method, endpoint string, body any, out any) (string, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return "", err
		}
		reader = bytes.NewReader(raw)
	}

	req, err := http.NewRequest(method, endpoint, reader)
	if err != nil {
		return "", err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("PRIVATE-TOKEN", c.cfg.Token)
	req.Header.Set("User-Agent", "mr-guard")

	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(raw), 300))
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return "", fmt.Errorf("decode response: %w", err)
		}
	}
	return resp.Header.Get("X-Next-Page"), nil
}

func formatSummary(rep *report.Report) string {
	var b strings.Builder
	b.WriteString(summaryMarker + "\n")

	blocking, advisory := rep.ConfirmedCount()
	unverified := rep.Stats.Unverified
	reason := ""
	if hint := rep.ReviewHint; hint != "" {
		reason = hint
	}

	switch {
	case blocking > 0:
		fmt.Fprintf(&b, "## 🛑 mr-guard: **blocked** — %d blocking, %d advisory\n\n", blocking, advisory)
	case advisory > 0:
		fmt.Fprintf(&b, "## ⚠️ mr-guard: **passing** — %d advisory finding(s), none blocking\n\n", advisory)
	case unverified > 0:
		fmt.Fprintf(&b, "## ⚠️ mr-guard: **inconclusive** — %d candidate(s) could not be reviewed\n\n", unverified)
	default:
		b.WriteString("## ✅ mr-guard: **clean** — no violations on the added lines\n\n")
	}

	if blocking > 0 {
		b.WriteString("These must be fixed before merge:\n\n")
		for _, f := range rep.Findings {
			if f.Status == report.Confirmed && f.Severity == ast.SeverityBlocker {
				fmt.Fprintf(&b, "- `%s` — `%s:%d`\n", f.RuleID, f.File, f.Line)
			}
		}
		b.WriteString("\n")
	}
	if advisory > 0 {
		b.WriteString("Advisory (does not block):\n\n")
		for _, f := range rep.Findings {
			if f.Status == report.Confirmed && f.Severity != ast.SeverityBlocker {
				fmt.Fprintf(&b, "- `%s` (%s) — `%s:%d`\n", f.RuleID, f.Severity, f.File, f.Line)
			}
		}
		b.WriteString("\n")
	}
	if unverified > 0 {
		fmt.Fprintf(&b, "> %d candidate(s) could not be reviewed because the reviewer was unavailable. They are **not** findings; the gate could not rule on them.\n\n", unverified)
	}
	if reason != "" {
		fmt.Fprintf(&b, "> 🔎 %s\n\n", reason)
	}

	fmt.Fprintf(&b, "<sub>%d changed file(s) · %d candidate(s) · %d hit(s) outside the diff ignored · %d model call(s) · `%s`</sub>\n",
		rep.Stats.FilesChanged, rep.Stats.Candidates, rep.Stats.OutOfDiff, rep.Stats.ModelCalls, shortSHA(rep.HeadRef))
	return b.String()
}

func formatMarkdownComment(f report.Finding, marker string) string {
	icon := "⚠️"
	if f.Severity == ast.SeverityBlocker {
		icon = "🛑"
	}

	var b strings.Builder
	b.WriteString(marker + "\n")
	fmt.Fprintf(&b, "%s **`mr-guard` %s: `%s`**\n\n", icon, f.Severity, f.RuleID)
	fmt.Fprintf(&b, "**Location:** `%s:%d`\n\n", f.File, f.Line)
	if f.Message != "" {
		fmt.Fprintf(&b, "**Rule:** %s\n\n", f.Message)
	}
	if f.Reason != "" {
		fmt.Fprintf(&b, "**Why this breaks:** %s\n\n", f.Reason)
	}
	if f.Pattern != "" {
		fmt.Fprintf(&b, "**Recommended pattern:** `%s`\n\n", f.Pattern)
	}
	if strings.TrimSpace(f.Refactor) != "" {
		fmt.Fprintf(&b, "**Suggested fix:**\n```%s\n%s\n```\n", fenceFor(f.File), strings.TrimSpace(f.Refactor))
	}
	if f.Cached {
		b.WriteString("\n_(verdict reused from a previous run — no model call)_\n")
	}
	return b.String()
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func fenceFor(file string) string {
	switch strings.ToLower(filepath.Ext(file)) {
	case ".kt", ".kts":
		return "kotlin"
	case ".java":
		return "java"
	case ".xml":
		return "xml"
	}
	return ""
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
