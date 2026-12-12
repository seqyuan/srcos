package inspect

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/seqyuan/srcos/internal/config"
	"github.com/seqyuan/srcos/internal/resource"
)

// The chooser page used to list every granted tool's workspace as an equal row,
// most of them empty (UI review G9). These cover the two facts that fix it.

func TestScopeUsageCountsEntries(t *testing.T) {
	f, _ := uploadFixture(t)
	home := config.HomeDir(f.configDir, "alice")
	for _, n := range []string{"a.txt", "b.txt"} {
		if err := os.WriteFile(filepath.Join(home, n), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.Reader.ScopeUsage("alice", ResourceScope{Kind: "home"}); got != 2 {
		t.Fatalf("home usage = %d, want 2", got)
	}
	// A workspace that was never used has no directory at all: that is 0, not an
	// error.
	if got := f.Reader.ScopeUsage("alice", ResourceScope{Kind: "workspace", Tool: "demo"}); got != 0 {
		t.Fatalf("unused workspace usage = %d, want 0", got)
	}
}

func TestRecentFilesBoundedAndLabelled(t *testing.T) {
	f, _ := uploadFixture(t)
	home := config.HomeDir(f.configDir, "alice")
	ws := filepath.Join(config.WorkspaceDir(f.configDir, "alice", "demo"), "out", "task-1")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(home, "old.txt")
	if err := os.WriteFile(old, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	fresh := filepath.Join(ws, "result.tsv")
	if err := os.WriteFile(fresh, []byte("a\tb\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	files := f.Reader.RecentFiles("alice", 8)
	if len(files) < 2 {
		t.Fatalf("files = %+v", files)
	}
	// Newest first, and both scopes represented.
	if files[0].Name != "result.tsv" {
		t.Fatalf("first = %+v, want the workspace file (newer)", files[0])
	}
	var sawHome bool
	for _, rf := range files {
		if rf.Scope == resource.ScopeHome {
			sawHome = true
		}
	}
	if !sawHome {
		t.Fatal("the home file is missing from the recent list")
	}

	// The address must be what /view accepts: relative to the scope root.
	for _, rf := range files {
		if rf.Scope != resource.ScopeWorkspace {
			continue
		}
		addr := rf.Addr()
		if addr == "" {
			t.Fatal("empty address")
		}
		parsed, err := resource.Parse(addr)
		if err != nil {
			t.Fatalf("Address() produced an unparsable address %q: %v", addr, err)
		}
		if parsed.Tool != "demo" || parsed.Path != "out/task-1/result.tsv" {
			t.Fatalf("address = %q (path=%q tool=%q)", addr, parsed.Path, parsed.Tool)
		}
	}
}

// The walk is bounded: a workspace with thousands of files must not make the
// page expensive.
func TestRecentFilesStopsAtTheEntryBudget(t *testing.T) {
	f, _ := uploadFixture(t)
	ws := config.WorkspaceDir(f.configDir, "alice", "demo")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		name := filepath.Join(ws, "f"+string(rune('a'+i%26))+string(rune('a'+i/26))+".txt")
		if err := os.WriteFile(name, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	files := f.Reader.RecentFiles("alice", 5)
	if len(files) > 5 {
		t.Fatalf("limit not honoured: %d files", len(files))
	}
}

// The job drop-box is platform bookkeeping, not the user's files: one job.json
// per submission would otherwise dominate "recent files".
func TestRecentFilesSkipsTheDropBox(t *testing.T) {
	f, _ := uploadFixture(t)
	jobs := config.JobsDir(f.configDir, "alice", "demo")
	if err := os.MkdirAll(jobs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jobs, "job.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, rf := range f.Reader.RecentFiles("alice", 8) {
		if rf.Name == "job.json" {
			t.Fatal("the job drop-box leaked into recent files")
		}
	}
}
