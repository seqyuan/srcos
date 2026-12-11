package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/seqyuan/srcos/internal/runtime"
)

// The creation paths must reject phantom users: the queue only drains
// registered accounts, so accepting work for one would be a silent dead end.
func TestCheckUserExists(t *testing.T) {
	dir := t.TempDir()
	usersDir := filepath.Join(dir, "users")
	if err := os.MkdirAll(usersDir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := "auth:\n  password_hash: \"" + strings.Repeat("1", 64) + "\"\nservices: []\n"
	if err := os.WriteFile(filepath.Join(usersDir, "alice.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := checkUserExists(dir, "alice"); err != nil {
		t.Fatalf("registered user rejected: %v", err)
	}
	err := checkUserExists(dir, "ghost")
	if err == nil {
		t.Fatal("phantom user accepted; the queue would never drain its work")
	}
	if !strings.Contains(err.Error(), "srcos user ghost") {
		t.Fatalf("error must point at the fix, got: %v", err)
	}
	// An unreadable config is the same dead end: the registry skips it.
	if err := os.WriteFile(filepath.Join(usersDir, "broken.yaml"), []byte("auth: ["), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkUserExists(dir, "broken"); err == nil {
		t.Fatal("unreadable user config accepted")
	}
}

func listFixture() []*runtime.Instance {
	return []*runtime.Instance{
		{ID: "alice-demo-a", User: "alice", Tool: "demo", Kind: "task"},
		{ID: "alice-web-b", User: "alice", Tool: "web", Kind: "service"},
		{ID: "bob-demo-c", User: "bob", Tool: "demo", Kind: "task"},
		{ID: "bob-web-d", User: "bob", Tool: "web", Kind: "service"},
	}
}

func ids(insts []*runtime.Instance) []string {
	out := make([]string, 0, len(insts))
	for _, i := range insts {
		out = append(out, i.ID)
	}
	return out
}

func TestFilterInstances(t *testing.T) {
	cases := []struct {
		name string
		user string
		tool string
		want []string
	}{
		{"no filter keeps everything", "", "", []string{"alice-demo-a", "alice-web-b", "bob-demo-c", "bob-web-d"}},
		{"user only", "alice", "", []string{"alice-demo-a", "alice-web-b"}},
		{"tool only", "", "demo", []string{"alice-demo-a", "bob-demo-c"}},
		{"both narrow to one", "bob", "web", []string{"bob-web-d"}},
		{"no match is empty, not everything", "carol", "", nil},
		{"unknown tool is empty", "", "ghost", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ids(filterInstances(listFixture(), c.user, c.tool))
			if len(got) != len(c.want) {
				t.Fatalf("got %v, want %v", got, c.want)
			}
			for i := range got {
				if got[i] != c.want[i] {
					t.Fatalf("got %v, want %v", got, c.want)
				}
			}
		})
	}
}

// The table's column width has to follow the *filtered* set: on a multi-user
// deployment another user's much longer id must not widen this user's table.
// runJobList's only way in is filterInstances, so the invariant is pinned here.
func TestFilterInstancesLeavesNoStaleRows(t *testing.T) {
	insts := listFixture()
	insts = append(insts, &runtime.Instance{
		ID: "verylongusername-verylongtoolid-with-a-long-slug-and-hex", User: "zoe", Tool: "verylongtoolid",
	})
	filtered := filterInstances(insts, "alice", "")
	for _, i := range filtered {
		if i.User != "alice" {
			t.Fatalf("filter leaked %q", i.ID)
		}
	}
	if len(filtered) != 2 {
		t.Fatalf("alice has 2 instances, got %d", len(filtered))
	}
}
