package web

import (
	"strings"
	"testing"
	"time"

	"github.com/seqyuan/srcos/internal/inspect"
)

// The resource chooser was a flat list where most workspaces were empty (UI
// review G9). The page now separates "has something" from "never used", counts
// entries, and shows what changed lately.

func chooserScopes() ([]inspect.ResourceScope, map[string]int) {
	scopes := []inspect.ResourceScope{
		{Scope: "home", Name: "我的 home", Kind: "home", Mode: "rw"},
		{Scope: "workspace", Name: "工作区 · used", Kind: "workspace", Tool: "used", Mode: "rw"},
		{Scope: "workspace", Name: "工作区 · never", Kind: "workspace", Tool: "never", Mode: "rw"},
		{Scope: "data", Name: "共享数据", Kind: "storage", Mode: "ro"},
	}
	usage := map[string]int{
		"home\x00home\x00":                3,
		"workspace\x00workspace\x00used":  7,
		"workspace\x00workspace\x00never": 0,
	}
	return scopes, usage
}

func TestResourceChooserCollapsesEmptyWorkspaces(t *testing.T) {
	scopes, usage := chooserScopes()
	page := ResourceScopesPage("SRCOS", scopes, nil, usage)

	if !strings.Contains(page, "空工作区（1）") {
		t.Error("empty workspaces are not collapsed")
	}
	// The used workspace is listed normally, with its count.
	if !strings.Contains(page, "7 项") {
		t.Error("a populated workspace has no entry count")
	}
	// The empty one is inside the <details>, so the main list is not buried.
	details := page[strings.Index(page, `<details class="rv-empty-scopes"`):]
	if !strings.Contains(details, "工作区 · never") {
		t.Error("the empty workspace left the page entirely (it should be collapsed, not hidden)")
	}
	main := page[:strings.Index(page, `<details class="rv-empty-scopes"`)]
	if strings.Contains(main, "工作区 · never") {
		t.Error("the empty workspace is still in the main list")
	}
}

func TestResourceChooserShowsRecentFiles(t *testing.T) {
	scopes, usage := chooserScopes()
	recent := []inspect.RecentFile{
		{Scope: "workspace", Tool: "used", SandboxPath: "/workspace/out/r.tsv", Name: "r.tsv", Size: 12, ModTime: time.Now()},
		{Scope: "home", SandboxPath: "/home/alice/notes.md", Name: "notes.md", Size: 3, ModTime: time.Now()},
	}
	page := ResourceScopesPage("SRCOS", scopes, recent, usage)
	for _, want := range []string{"最近文件", "r.tsv", "notes.md", "工作区 · used", "home"} {
		if !strings.Contains(page, want) {
			t.Errorf("chooser missing %q", want)
		}
	}
	// The links have to be viewer addresses, or the section is decoration.
	if !strings.Contains(page, "/view?src=") {
		t.Error("recent files are not linked into the viewer")
	}
}

// Without recent files the section is omitted rather than rendered empty.
func TestResourceChooserWithoutRecentFiles(t *testing.T) {
	scopes, usage := chooserScopes()
	page := ResourceScopesPage("SRCOS", scopes, nil, usage)
	if strings.Contains(page, "最近文件") {
		t.Error("an empty recent-files section was rendered")
	}
}

// Narrow screens get horizontal scrolling tables rather than squeezed ones.
// The rules live in base.css; this pins that they exist, because a stylesheet is
// exactly the kind of thing a refactor drops silently.
func TestNarrowScreenRulesExist(t *testing.T) {
	for _, want := range []string{
		"@media (max-width: 720px)",
		"overflow-x: auto",
		".tk-table, .adm, .fl-table, .rv-dir { min-width:",
	} {
		if !strings.Contains(baseCSS, want) {
			t.Errorf("base.css no longer contains %q", want)
		}
	}
}
