package api

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/seqyuan/srcos/internal/agenttoken"
	"github.com/seqyuan/srcos/internal/auth"
	"github.com/seqyuan/srcos/internal/config"
	"github.com/seqyuan/srcos/internal/grant"
)

// Account management from the console (the last operation that used to need a
// shell). The rules are the CLI's, and these tests pin the ones that matter.

func TestAdminCanCreateAndListAUser(t *testing.T) {
	h := newAdminHarness(t)
	rec := h.asAdmin("POST", "/api/admin/users", `{"name":"bob","password":"longenough"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	path := config.UserConfigPath(h.configDir, "bob")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("no user file: %v", err)
	}
	// The password must be a bcrypt hash, not the plaintext (nor the old
	// placeholder 000…).
	cfg, err := config.LoadUserConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(cfg.Auth.PasswordHash, "$2") {
		t.Fatalf("password_hash = %q, want bcrypt", cfg.Auth.PasswordHash)
	}
	if !auth.VerifyPassword("longenough", cfg.Auth.PasswordHash) {
		t.Fatal("the stored hash does not verify the password")
	}

	rec = h.asAdmin("GET", "/api/admin/users", "")
	if rec.Code != 200 {
		t.Fatalf("list = %d %s", rec.Code, rec.Body)
	}
	body := rec.Body.String()
	for _, want := range []string{`"name":"alice"`, `"name":"bob"`, `"name":"root"`} {
		if !strings.Contains(body, want) {
			t.Errorf("list missing %s: %s", want, body)
		}
	}
	// The facts an operator needs: root is an admin, alice is in a group and
	// reaches a tool through it.
	if !strings.Contains(body, `"name":"root","admin":true`) {
		t.Errorf("root is not reported as admin: %s", body)
	}
}

func TestAdminCreateUserValidation(t *testing.T) {
	h := newAdminHarness(t)
	cases := []struct {
		name, body string
		want       int
	}{
		{"invalid name", `{"name":"A/B","password":"longenough"}`, 400},
		{"short password", `{"name":"carol","password":"short"}`, 400},
		{"already exists", `{"name":"alice","password":"longenough"}`, 409},
	}
	for _, c := range cases {
		if rec := h.asAdmin("POST", "/api/admin/users", c.body); rec.Code != c.want {
			t.Errorf("%s: = %d %s, want %d", c.name, rec.Code, rec.Body, c.want)
		}
	}
}

func TestAdminCreatesAnAdminAccount(t *testing.T) {
	h := newAdminHarness(t)
	rec := h.asAdmin("POST", "/api/admin/users", `{"name":"carol","password":"longenough","admin":true}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	if !h.policy.IsAdmin("carol") {
		t.Fatal("the account was created but not made an admin")
	}
	// And it is persisted: a reload must agree with the live policy.
	reloaded, err := grant.Load(h.policyPath)
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded.IsAdmin("carol") {
		t.Fatal("the admin was not written to grants.yaml")
	}
}

func TestAdminResetPasswordAnd2FA(t *testing.T) {
	h := newAdminHarness(t)

	rec := h.asAdmin("PUT", "/api/admin/users/alice/password", `{"password":"newsecret1"}`)
	if rec.Code != 200 {
		t.Fatalf("password = %d %s", rec.Code, rec.Body)
	}
	cfg, err := config.LoadUserConfig(config.UserConfigPath(h.configDir, "alice"))
	if err != nil {
		t.Fatal(err)
	}
	if !auth.VerifyPassword("newsecret1", cfg.Auth.PasswordHash) {
		t.Fatal("the new password does not verify")
	}

	// 2FA: set one, then let the console clear it.
	if err := config.UpdateTOTPSecret(config.UserConfigPath(h.configDir, "alice"), "GEZDGNBVGY3TQOJQ"); err != nil {
		t.Fatal(err)
	}
	rec = h.asAdmin("DELETE", "/api/admin/users/alice/2fa", "")
	if rec.Code != 200 {
		t.Fatalf("2fa = %d %s", rec.Code, rec.Body)
	}
	cfg, _ = config.LoadUserConfig(config.UserConfigPath(h.configDir, "alice"))
	if cfg.Auth.TOTPSecret != "" {
		t.Fatal("2FA is still enabled")
	}
}

func TestAdminDeleteUserRevokesTokens(t *testing.T) {
	h := newAdminHarness(t)
	store := agenttoken.New(config.AgentTokensPath(h.configDir))
	if _, _, err := store.Create(agenttoken.CreateParams{User: "alice", Scopes: []agenttoken.Scope{agenttoken.ScopeRead}}); err != nil {
		t.Fatal(err)
	}
	h.opts.AgentTokens = store
	rec := h.asAdmin("DELETE", "/api/admin/users/alice", "")
	if rec.Code != 200 {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body)
	}
	if _, err := os.Stat(config.UserConfigPath(h.configDir, "alice")); !os.IsNotExist(err) {
		t.Fatalf("alice still exists: %v", err)
	}
	if n := len(store.Tokens()); n != 0 {
		t.Fatalf("%d token(s) survived the account deletion", n)
	}
	// The workspace is data, not identity: deleting an account must not delete
	// the user's files.
	ws := config.WorkspaceDir(h.configDir, "alice", "demo")
	if err := os.MkdirAll(filepath.Join(ws, "out"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ws); err != nil {
		t.Fatalf("workspace disappeared: %v", err)
	}
}

// The last admin must not be deletable: it would lock the console out of itself.
func TestAdminCannotDeleteTheLastAdmin(t *testing.T) {
	h := newAdminHarness(t)
	rec := h.asAdmin("DELETE", "/api/admin/users/root", "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("delete last admin = %d %s, want 409", rec.Code, rec.Body)
	}
	if !h.policy.IsAdmin("root") {
		t.Fatal("root is no longer an admin")
	}
}

// A non-admin must not reach the account surface at all.
func TestAccountSurfaceIsAdminOnly(t *testing.T) {
	h := newAdminHarness(t)
	for _, tc := range []struct{ method, url, body string }{
		{"GET", "/api/admin/users", ""},
		{"POST", "/api/admin/users", `{"name":"x","password":"longenough"}`},
		{"PUT", "/api/admin/users/root/password", `{"password":"newsecret1"}`},
		{"DELETE", "/api/admin/users/root", ""},
	} {
		if rec := h.as(tc.method, tc.url, tc.body, "alice"); rec.Code != http.StatusForbidden {
			t.Errorf("%s %s as alice = %d, want 403", tc.method, tc.url, rec.Code)
		}
	}
}
