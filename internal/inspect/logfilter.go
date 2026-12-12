package inspect

import (
	"regexp"
	"strings"
)

// Log filtering: `Logs` answers "the last N lines", which is the wrong answer
// when a 200k-line job failed somewhere in the middle. This file adds the two
// questions an operator actually asks — "where is this string" and "what went
// wrong" — as one server-side pass over the same bounded tail.
//
// Both are filters, not searches over the whole file: the read is still bounded
// by TailLog (8 MiB / MaxLogTail lines), so a pathological log cannot make this
// endpoint expensive. A filter that would need the full file is a `?download=1`
// away.

// LogErrorPattern is what "只看出错行" means, in one place. The list is
// deliberately small and literal: a fuzzy "looks like an error" heuristic would
// hide lines the user expected, and showing a wrong line is worse than showing
// none. `-i` semantics: matched case-insensitively.
var logErrorPattern = regexp.MustCompile(`(?i)(\berror\b|\bfail(ed|ure)?\b|\btraceback\b|\bexception\b|\bfatal\b|\bpanic\b|\bcannot\b|\bdenied\b)`)

// LogFilter narrows a log answer.
type LogFilter struct {
	// Query keeps lines containing this substring (case-insensitive).
	Query string
	// ErrorsOnly keeps lines matching logErrorPattern.
	ErrorsOnly bool
}

// IsZero reports whether the filter keeps everything.
func (f LogFilter) IsZero() bool {
	return strings.TrimSpace(f.Query) == "" && !f.ErrorsOnly
}

// Keep reports whether one line passes.
func (f LogFilter) Keep(line string) bool {
	if f.ErrorsOnly && !logErrorPattern.MatchString(line) {
		return false
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		if !strings.Contains(strings.ToLower(line), strings.ToLower(q)) {
			return false
		}
	}
	return true
}

// LogSearchResult is a filtered tail. Matches is how many lines passed, Total
// how many were examined — the page needs both to say "23 of 200 lines".
type LogSearchResult struct {
	Text    string
	Matches int
	Total   int
	// Truncated is true when the tail itself was cut at the front (the log is
	// longer than the tail window), so "23 of 200" is honestly "23 of the last
	// 200".
	Truncated bool
}

// Lines applies a filter to a tail.
func (f LogFilter) Lines(tail string) LogSearchResult {
	res := LogSearchResult{}
	if tail == "" {
		return res
	}
	trimmed := strings.TrimSuffix(tail, "\n")
	lines := strings.Split(trimmed, "\n")
	res.Total = len(lines)
	var kept []string
	for _, line := range lines {
		if f.Keep(line) {
			kept = append(kept, line)
		}
	}
	res.Matches = len(kept)
	res.Text = strings.Join(kept, "\n")
	if res.Text != "" {
		res.Text += "\n"
	}
	// TailLog prefixes "earlier lines omitted" when the file is longer than the
	// window; surface it rather than let the user believe they saw everything.
	res.Truncated = strings.Contains(tail, "earlier lines omitted")
	return res
}

// LogsFiltered is Logs plus the filter. The record lookup and the tail bounds
// are identical, so the filtered and unfiltered answers cannot disagree about
// which file they read.
func (r *Reader) LogsFiltered(username, needle string, tail int, f LogFilter) (*LogSearchResult, error) {
	tailText, err := r.Logs(username, needle, tail)
	if err != nil {
		return nil, err
	}
	res := f.Lines(tailText)
	if f.IsZero() {
		// Unfiltered: report the tail as-is, and do not pretend the counts
		// describe the whole file.
		res.Matches, res.Total = 0, 0
		res.Text = tailText
	}
	return &res, nil
}
