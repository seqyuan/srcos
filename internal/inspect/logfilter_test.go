package inspect

import (
	"strings"
	"testing"
)

// The log filter is a pure function over a tail: pin the rules, including the
// two that a fuzzy implementation would get wrong (case, and what counts as an
// error line).

func TestLogFilterLines(t *testing.T) {
	tail := "start\nTick 1\nERROR: boom\nwarning: careful\nTraceback (most recent call last)\nend\n"

	t.Run("query is case-insensitive substring", func(t *testing.T) {
		res := LogFilter{Query: "tick"}.Lines(tail)
		if res.Matches != 1 || res.Total != 6 {
			t.Fatalf("matches=%d total=%d", res.Matches, res.Total)
		}
		if !strings.Contains(res.Text, "Tick 1") || strings.Contains(res.Text, "ERROR") {
			t.Fatalf("text = %q", res.Text)
		}
	})

	t.Run("errors only keeps the failure-shaped lines", func(t *testing.T) {
		res := LogFilter{ErrorsOnly: true}.Lines(tail)
		if res.Matches != 2 {
			t.Fatalf("matches = %d (%q)", res.Matches, res.Text)
		}
		if !strings.Contains(res.Text, "ERROR: boom") || !strings.Contains(res.Text, "Traceback") {
			t.Fatalf("text = %q", res.Text)
		}
		// "warning:" is not an error: showing it would widen the set the user
		// did not ask for.
		if strings.Contains(res.Text, "warning") {
			t.Fatal("a warning line leaked into the error set")
		}
	})

	t.Run("both filters intersect", func(t *testing.T) {
		res := LogFilter{Query: "BOOM", ErrorsOnly: true}.Lines(tail)
		if res.Matches != 1 || !strings.Contains(res.Text, "ERROR: boom") {
			t.Fatalf("matches=%d text=%q", res.Matches, res.Text)
		}
	})

	t.Run("no match is an empty answer, not the whole log", func(t *testing.T) {
		res := LogFilter{Query: "nothing-here"}.Lines(tail)
		if res.Matches != 0 || res.Text != "" {
			t.Fatalf("matches=%d text=%q", res.Matches, res.Text)
		}
	})

	t.Run("an empty filter keeps everything and reports no counts", func(t *testing.T) {
		res := LogFilter{}.Lines(tail)
		if res.Total != 6 || res.Matches != 6 {
			t.Fatalf("total=%d matches=%d", res.Total, res.Matches)
		}
	})

	t.Run("truncation is surfaced", func(t *testing.T) {
		trunc := "... (5 earlier lines omitted)\nERROR: x\n"
		res := LogFilter{ErrorsOnly: true}.Lines(trunc)
		if !res.Truncated {
			t.Fatal("a truncated tail must say so")
		}
	})
}

func TestLogFilterZero(t *testing.T) {
	if !(LogFilter{}).IsZero() {
		t.Fatal("empty filter is not zero")
	}
	if (LogFilter{Query: "  "}).IsZero() != true {
		t.Fatal("whitespace query must be treated as empty")
	}
	if (LogFilter{ErrorsOnly: true}).IsZero() {
		t.Fatal("errors-only is a filter")
	}
}
