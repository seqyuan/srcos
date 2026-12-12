package web

import (
	"fmt"
	"strings"
	"testing"
)

// DashboardPage renders through fmt.Sprintf, so a stray single '%' anywhere in
// dashboard.html silently consumes the next argument: the page then shows the
// nav links where the site title belongs and every field shifts by one. It is
// invisible in code review and obvious on screen, so it is pinned here.
func TestDashboardTemplateHasNoUnescapedVerbs(t *testing.T) {
	// The template's own placeholders are exactly the verbs we intend.
	want := strings.Count(dashboardTpl, "%s")
	got := countFormatVerbs(dashboardTpl)
	if got != want {
		t.Fatalf("dashboard.html has %d format verbs but only %d are %%s placeholders: a stray %%%% is being read as a verb", got, want)
	}
}

// countFormatVerbs counts every %-directive the way fmt.Sprintf sees it.
func countFormatVerbs(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] != '%' {
			continue
		}
		if i+1 < len(s) && s[i+1] == '%' {
			i++ // an escaped percent is not a verb
			continue
		}
		n++
	}
	return n
}

// The rendered page must put each value in its own place: the title in <h1>,
// the nav in the header, the platform block above the card grid.
func TestDashboardArgumentsLandInTheirSlots(t *testing.T) {
	page := DashboardPage("Site", "alice", nil, true, false, false, DashboardPlatform{}, nil)
	if !strings.Contains(page, "<h1>Site</h1>") {
		t.Fatalf("the title is not in <h1>: %s", excerpt(page, "<header", 220))
	}
	if strings.Contains(page, "<h1><a") {
		t.Fatal("nav links leaked into the title slot (argument shift)")
	}
}

func excerpt(s, from string, n int) string {
	i := strings.Index(s, from)
	if i < 0 {
		return fmt.Sprintf("(%q not found)", from)
	}
	end := i + n
	if end > len(s) {
		end = len(s)
	}
	return s[i:end]
}
