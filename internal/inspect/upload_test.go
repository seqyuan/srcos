package inspect

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/seqyuan/srcos/internal/config"
	"github.com/seqyuan/srcos/internal/resource"
)

// uploadFixture builds on the package fixture: alice's home and the demo
// workspace exist, and there is one read-only storage ("data") plus one
// read-write one ("scratch"). The write path's scope rules are the read side's,
// so the fixture has to be the read side's too.
func uploadFixture(t *testing.T) (*fixture, string) {
	t.Helper()
	f := newFixture(t, allowOnly(t, "demo"))
	for _, d := range []string{
		config.HomeDir(f.configDir, "alice"),
		config.WorkspaceDir(f.configDir, "alice", "demo"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return f, f.configDir
}

func TestUploadNameSanitizing(t *testing.T) {
	ok := []string{"report.txt", "样本表.csv", "a b.tsv", ".hidden"}
	for _, n := range ok {
		if _, err := SanitizeUploadName(n); err != nil {
			t.Errorf("%q was rejected: %v", n, err)
		}
	}
	// A slash-shaped name is reduced to its base rather than rejected: some
	// clients send a relative path, and the base is the safe reading.
	if got, err := SanitizeUploadName("a/b.txt"); err != nil || got != "b.txt" {
		t.Errorf("a/b.txt → %q, %v; want b.txt", got, err)
	}
	// A backslash is *not* a separator on POSIX, so such a name is ambiguous and
	// refused rather than silently reinterpreted.
	bad := []string{"", ".", "..", `a\b.txt`, "-rf", string([]byte{'a', 0x01})}
	for _, n := range bad {
		if _, err := SanitizeUploadName(n); err == nil {
			t.Errorf("%q was accepted", n)
		}
	}
	if _, err := SanitizeUploadName(strings.Repeat("x", 256)); err == nil {
		t.Error("an over-long name was accepted")
	}
}

func TestUploadIntoHome(t *testing.T) {
	f, configDir := uploadFixture(t)
	r := f.Reader
	target, err := r.PrepareUpload("alice", ResourceRequest{Scope: resource.ScopeHome, Path: ""}, UploadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	res, err := target.Write(strings.NewReader("hello\n"), "notes.txt", false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Bytes != 6 || !strings.HasSuffix(res.SandboxPath, "/notes.txt") {
		t.Fatalf("result = %+v", res)
	}
	// The host path never appears in the answer.
	if strings.Contains(res.SandboxPath, configDir) {
		t.Fatal("the sandbox path leaked a host path")
	}
	data, err := os.ReadFile(filepath.Join(config.HomeDir(configDir, "alice"), "notes.txt"))
	if err != nil || string(data) != "hello\n" {
		t.Fatalf("file = %q, %v", data, err)
	}
	// 0644: never executable.
	fi, _ := os.Stat(filepath.Join(config.HomeDir(configDir, "alice"), "notes.txt"))
	if fi.Mode().Perm() != 0o644 {
		t.Fatalf("mode = %v, want 0644", fi.Mode().Perm())
	}
}

func TestUploadIntoWorkspaceRequiresGrantAndTool(t *testing.T) {
	f, _ := uploadFixture(t)
	r := f.Reader
	if _, err := r.PrepareUpload("alice", ResourceRequest{Scope: resource.ScopeWorkspace, Path: ""}, UploadOptions{}); err == nil {
		t.Fatal("scope=workspace without a tool must be refused")
	}
	// With the tool named, the destination resolves through the same
	// VisibleManifest gate the reader uses.
	if _, err := r.PrepareUpload("bob", ResourceRequest{Scope: resource.ScopeWorkspace, Tool: "demo", Path: ""}, UploadOptions{}); err == nil {
		t.Fatal("a user without the tool must not get its workspace")
	}
}

func TestUploadRefusesReadOnlyStorage(t *testing.T) {
	f, _ := uploadFixture(t)
	r := f.Reader
	_, err := r.PrepareUpload("alice", ResourceRequest{Scope: "data", Path: "ref"}, UploadOptions{})
	if err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("err = %v, want a read-only refusal", err)
	}
}

func TestUploadCollisionNeedsOverwrite(t *testing.T) {
	f, _ := uploadFixture(t)
	r := f.Reader
	target, err := r.PrepareUpload("alice", ResourceRequest{Scope: resource.ScopeHome}, UploadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := target.Write(strings.NewReader("one"), "dup.txt", false); err != nil {
		t.Fatal(err)
	}
	if _, err := target.Write(strings.NewReader("two"), "dup.txt", false); err == nil {
		t.Fatal("a second upload silently replaced the first")
	} else if !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("err = %v", err)
	}
	if _, err := target.Write(strings.NewReader("two"), "dup.txt", true); err != nil {
		t.Fatalf("overwrite failed: %v", err)
	}
}

// A planted symlink must never be followed or replaced: that is the whole
// reason this path uses Lstat + O_NOFOLLOW.
func TestUploadRefusesSymlinkTarget(t *testing.T) {
	f, configDir := uploadFixture(t)
	r := f.Reader
	home := config.HomeDir(configDir, "alice")
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "notes.txt")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	target, err := r.PrepareUpload("alice", ResourceRequest{Scope: resource.ScopeHome}, UploadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, overwrite := range []bool{false, true} {
		if _, err := target.Write(strings.NewReader("pwned"), "notes.txt", overwrite); err == nil {
			t.Fatalf("overwrite=%v followed a symlink", overwrite)
		}
	}
	if data, _ := os.ReadFile(outside); string(data) != "secret" {
		t.Fatalf("the file outside the mount was modified: %q", data)
	}
}

func TestUploadRejectsTraversal(t *testing.T) {
	f, _ := uploadFixture(t)
	r := f.Reader
	for _, p := range []string{"../..", "..", "a/../../b", "/etc"} {
		if _, err := r.PrepareUpload("alice", ResourceRequest{Scope: resource.ScopeHome, Path: p}, UploadOptions{}); err == nil {
			t.Errorf("traversal %q was accepted", p)
		}
	}
}

func TestUploadOversizeLeavesNothing(t *testing.T) {
	f, configDir := uploadFixture(t)
	r := f.Reader
	target, err := r.PrepareUpload("alice", ResourceRequest{Scope: resource.ScopeHome}, UploadOptions{MaxBytes: 10})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := target.Write(strings.NewReader(strings.Repeat("x", 64)), "big.txt", false); err == nil {
		t.Fatal("an oversize upload was accepted")
	}
	// A failed upload must not leave a truncated file behind.
	if _, err := os.Stat(filepath.Join(config.HomeDir(configDir, "alice"), "big.txt")); !os.IsNotExist(err) {
		t.Fatal("a partial file was left behind")
	}
}

// A file address means "into its directory" — the viewer's URL may point at a
// file, and "upload next to this file" is the natural reading.
func TestUploadIntoAFileAddressUsesItsDirectory(t *testing.T) {
	f, configDir := uploadFixture(t)
	r := f.Reader
	home := config.HomeDir(configDir, "alice")
	if err := os.MkdirAll(filepath.Join(home, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "sub", "existing.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	target, err := r.PrepareUpload("alice", ResourceRequest{Scope: resource.ScopeHome, Path: "sub/existing.txt"}, UploadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := target.Write(strings.NewReader("y"), "new.txt", false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, "sub", "new.txt")); err != nil {
		t.Fatalf("the file landed outside the address's directory: %v", err)
	}
}
