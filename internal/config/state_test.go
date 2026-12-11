package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIsValidHeaderName(t *testing.T) {
	cases := []struct {
		name string
		want bool
	}{
		{"", false},
		{"X-Authenticated-User", true},
		{"Remote_User", true},
		{"X-Custom-User", true},
		{"a.b-c_d", true},     // token chars: . - _ all legal
		{"Bad Header", false}, // space is not a token char
		{"Header\nInjection", false},
		{"头", false},   // non-ASCII
		{"X:Y", false}, // colon is not a token char
	}
	for _, tc := range cases {
		if got := IsValidHeaderName(tc.name); got != tc.want {
			t.Errorf("IsValidHeaderName(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A generated session secret must be persisted atomically; if the write fails,
// LoadState must say so instead of returning a config whose secret changes on
// every start (which would invalidate every session).
func TestLoadStateReturnsThePersistError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to a read-only directory")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "state.yaml")
	if err := os.WriteFile(path, []byte("server:\n  port: 8080\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	if _, err := LoadState(path); err == nil {
		t.Fatal("LoadState must return the failure to persist a generated secret")
	}
}

// state.yaml holds the session secret, so every writer must leave it 0600 and
// parseable — including the atomic helper used for updates.
func TestWriteStateFileIsAtomicAndPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config", "state.yaml")
	if err := PersistServerConfig(path, "127.0.0.1", 8443, "", "SRCOS", "", ""); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := fi.Mode().Perm(); mode != 0o600 {
		t.Fatalf("state.yaml mode = %04o, want 0600", mode)
	}
	st, err := ParseStateFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Server.Port != 8443 || st.Server.Title != "SRCOS" {
		t.Fatalf("persisted state = %+v", st.Server)
	}
}

// saveRawConfig must report a write failure instead of silently losing a
// password/TOTP update.
func TestSaveRawConfigReturnsWriteErrors(t *testing.T) {
	base := t.TempDir()
	notADir := filepath.Join(base, "file")
	if err := os.WriteFile(notADir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := saveRawConfig(filepath.Join(notADir, "user.yaml"), map[string]interface{}{"a": 1}); err == nil {
		t.Fatal("saveRawConfig must fail when the config directory cannot be created")
	}
}
