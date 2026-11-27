package git

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const gitTimeout = 60 * time.Second

// LineRange is an inclusive range of line numbers in the new (head) revision.
type LineRange struct {
	Start int
	End   int
}

func (r LineRange) Contains(line int) bool {
	return line >= r.Start && line <= r.End
}

func (r LineRange) String() string {
	if r.Start == r.End {
		return strconv.Itoa(r.Start)
	}
	return fmt.Sprintf("%d-%d", r.Start, r.End)
}

// Ranges returns the sorted, merged line ranges touched by this file's diff.
type Ranges []LineRange

func (rs Ranges) Contains(line int) bool {
	for _, r := range rs {
		if r.Contains(line) {
			return true
		}
	}
	return false
}

func (rs Ranges) Strings() []string {
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, r.String())
	}
	return out
}

func runGit(args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gitTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "git", args...)
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("git %s timed out after %s", strings.Join(args, " "), gitTimeout)
		}
		return nil, fmt.Errorf("git %s failed (%s): %w", strings.Join(args, " "), strings.TrimSpace(stderr.String()), err)
	}
	return out.Bytes(), nil
}

// ChangedFiles returns Added/Copied/Modified/Renamed files between baseRef and headRef.
func ChangedFiles(baseRef, headRef string) ([]string, error) {
	diffRange := fmt.Sprintf("%s...%s", baseRef, headRef)
	out, err := runGit("diff", "--name-only", "--no-color", "--diff-filter=ACMR", diffRange)
	if err != nil {
		return nil, err
	}

	var files []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		trimmed := unquotePath(strings.TrimSpace(line))
		if trimmed != "" && isSupportedExtension(trimmed) {
			files = append(files, trimmed)
		}
	}
	return files, nil
}

// ChangedLines parses `git diff -U0` into the set of lines the merge request
// actually adds, per file. This is what keeps mr-guard from reporting on code
// the author never touched.
func ChangedLines(baseRef, headRef string) (map[string]Ranges, error) {
	diffRange := fmt.Sprintf("%s...%s", baseRef, headRef)
	out, err := runGit("diff", "--unified=0", "--no-color", "--no-ext-diff", "--diff-filter=ACMR", diffRange)
	if err != nil {
		return nil, err
	}

	result := map[string]Ranges{}
	var current string

	for _, line := range strings.Split(string(out), "\n") {
		switch {
		case strings.HasPrefix(line, "+++ "):
			path := strings.TrimPrefix(line, "+++ ")
			// "/dev/null" appears for deletions, which we filter out anyway.
			if path == "/dev/null" {
				current = ""
				continue
			}
			path = strings.TrimPrefix(path, "b/")
			current = unquotePath(path)
			if !isSupportedExtension(current) {
				current = ""
			}
		case strings.HasPrefix(line, "@@ "):
			if current == "" {
				continue
			}
			start, count, err := parseHunkHeader(line)
			if err != nil {
				return nil, fmt.Errorf("parse hunk %q in %s: %w", line, current, err)
			}
			if count == 0 {
				continue // pure deletion: no new lines to review
			}
			result[current] = append(result[current], LineRange{Start: start, End: start + count - 1})
		}
	}

	for path, ranges := range result {
		result[path] = mergeRanges(ranges)
	}
	return result, nil
}

// parseHunkHeader reads the "+newStart,newCount" half of
// "@@ -oldStart,oldCount +newStart,newCount @@ optional section".
func parseHunkHeader(line string) (start, count int, err error) {
	plus := strings.Index(line, "+")
	if plus < 0 {
		return 0, 0, fmt.Errorf("no new-file range")
	}
	rest := line[plus+1:]
	if end := strings.Index(rest, " "); end >= 0 {
		rest = rest[:end]
	}
	startPart, countPart, hasCount := strings.Cut(rest, ",")
	start, err = strconv.Atoi(startPart)
	if err != nil {
		return 0, 0, err
	}
	count = 1
	if hasCount {
		count, err = strconv.Atoi(countPart)
		if err != nil {
			return 0, 0, err
		}
	}
	// A zero-count hunk has a start point "after" the previous line; callers
	// skip it, so the value is irrelevant.
	return start, count, nil
}

func mergeRanges(ranges Ranges) Ranges {
	if len(ranges) < 2 {
		return ranges
	}
	sort.Slice(ranges, func(i, j int) bool { return ranges[i].Start < ranges[j].Start })
	merged := Ranges{ranges[0]}
	for _, r := range ranges[1:] {
		last := &merged[len(merged)-1]
		if r.Start <= last.End+1 {
			if r.End > last.End {
				last.End = r.End
			}
			continue
		}
		merged = append(merged, r)
	}
	return merged
}

// ResolveRef turns a symbolic ref (HEAD, a branch name, a short SHA) into a full
// commit SHA. Reports and MR notes key off this so passing "-head HEAD" and
// "-head <sha>" produce identical output instead of rewriting the note.
func ResolveRef(ref string) (string, error) {
	out, err := runGit("rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", ref, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// GetFileAtRef retrieves the exact file bytes at headRef without touching the
// working tree.
func GetFileAtRef(headRef, filePath string) ([]byte, error) {
	spec := fmt.Sprintf("%s:%s", headRef, filePath)
	out, err := runGit("show", "--no-color", spec)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", spec, err)
	}
	return out, nil
}

// unquotePath undoes git's C-style quoting of paths with spaces or non-ASCII
// characters ("a/b c.kt").
func unquotePath(p string) string {
	if len(p) >= 2 && strings.HasPrefix(p, `"`) && strings.HasSuffix(p, `"`) {
		if unquoted, err := strconv.Unquote(p); err == nil {
			return unquoted
		}
	}
	return p
}

func isSupportedExtension(filePath string) bool {
	switch strings.ToLower(filepath.Ext(filePath)) {
	case ".kt", ".kts", ".java", ".xml":
		return true
	default:
		return false
	}
}
