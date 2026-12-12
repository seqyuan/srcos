package api

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"sort"
	"strings"

	"github.com/seqyuan/srcos/internal/audit"
	"github.com/seqyuan/srcos/internal/auth"
	"github.com/seqyuan/srcos/internal/config"
	"github.com/seqyuan/srcos/internal/grant"
)

// This file is the account half of the management surface: list / create /
// delete registered users, reset a password, disable 2FA.
//
// Before this existed the only way to do any of it was the CLI, which meant an
// operator who had the console open still needed a shell on the host — the one
// remaining operation with no browser path (the UI review's JupyterHub
// comparison). The rules are the CLI's, unchanged:
//
//   - **Browser session only.** Agent tokens have no admin scope at all; an
//     account operation from a token would be a credential minting credentials.
//   - **Same files, same helpers.** Accounts are config/users/<name>.yaml,
//     written through config.EnsureUserConfig / UpdatePasswordHash /
//     UpdateTOTPSecret, so the CLI and the console cannot disagree about what
//     an account is.
//   - **Deleting an account revokes its tokens** (a token must not outlive the
//     account), and refuses to delete the last admin (that locks everyone out).
//   - **Every mutation is audited** with the actor being the admin who did it.
//
// Passwords travel in the request body over the same channel as the login form.
// The platform is a single-origin gateway; a deployment that terminates TLS does
// so in front of it (docs/reverse-proxy-tls.md), which covers this path too.

// AdminUser is one account as the console lists it.
type AdminUser struct {
	Name        string `json:"name"`
	Admin       bool   `json:"admin"`
	TwoFA       bool   `json:"twoFA"`
	Services    int    `json:"services"`
	GroupCount  int    `json:"groupCount"`
	GrantCount  int    `json:"grantCount"`
	ConfigPath  string `json:"configPath,omitempty"`
	ConfigError string `json:"configError,omitempty"`
}

type createUserBody struct {
	Name     string `json:"name"`
	Password string `json:"password"`
	Admin    bool   `json:"admin"`
}

type passwordBody struct {
	Password string `json:"password"`
}

// adminUsers lists every registered account with the facts an operator needs:
// whether it is an admin, whether 2FA is on, and how it is wired into the
// policy (groups and direct grants).
func (h *Handler) adminUsers() ([]AdminUser, error) {
	dir := config.UsersDir(h.configDir())
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	policy := h.opts.Policy
	out := make([]AdminUser, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ".yaml")
		if !config.IsValidUsername(name) {
			continue
		}
		u := AdminUser{Name: name}
		cfg, cerr := config.LoadUserConfig(config.UserConfigPath(h.configDir(), name))
		if cerr != nil {
			// A broken file is something the operator can fix from here (delete
			// and recreate), so list it rather than hide it.
			u.ConfigError = cerr.Error()
			u.ConfigPath = config.UserConfigPath(h.configDir(), name)
			out = append(out, u)
			continue
		}
		u.Services = len(cfg.Services)
		u.TwoFA = cfg.Auth.TOTPSecret != ""
		if policy != nil {
			u.Admin = policy.IsAdmin(name)
			u.GroupCount = len(policy.GroupsOf(name))
			u.GrantCount = policy.GrantCountOf(name)
		}
		out = append(out, u)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out, nil
}

// handleAdminUsers serves GET /api/admin/users and POST /api/admin/users.
func (h *Handler) handleAdminUsers(w http.ResponseWriter, r *http.Request, actor string) {
	switch r.Method {
	case http.MethodGet:
		users, err := h.adminUsers()
		if err != nil {
			writeJSON(w, ErrorStatus(err), map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"users": users})
		return
	case http.MethodPost:
		var body createUserBody
		if err := parseBody(r, &body); err != nil {
			writeBodyError(w, err)
			return
		}
		h.createUser(w, actor, body)
		return
	}
	writeJSON(w, 405, map[string]string{"error": "method not allowed"})
}

func (h *Handler) createUser(w http.ResponseWriter, actor string, body createUserBody) {
	name := strings.TrimSpace(body.Name)
	if !config.IsValidUsername(name) {
		writeJSON(w, 400, map[string]string{"error": fmt.Sprintf("invalid username %q (lowercase letters, digits, dot, dash, underscore)", body.Name)})
		return
	}
	if len(body.Password) < 8 {
		writeJSON(w, 400, map[string]string{"error": "the password must be at least 8 characters"})
		return
	}
	path := config.UserConfigPath(h.configDir(), name)
	if _, err := os.Stat(path); err == nil {
		writeJSON(w, 409, map[string]string{"error": fmt.Sprintf("user %s already exists", name)})
		return
	}
	if err := config.EnsureUserConfig(path); err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	if err := config.UpdatePasswordHash(path, auth.HashPassword(body.Password)); err != nil {
		// Do not leave a half-created account with the placeholder hash.
		_ = os.Remove(path)
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	if body.Admin {
		if err := h.addAdmin(actor, name); err != nil {
			_ = os.Remove(path)
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
	}
	h.auditAdmin("user.create", actor, name, map[string]string{"admin": fmt.Sprint(body.Admin)})
	log.Printf("[srcos] admin %s created user %s (admin=%v)", actor, name, body.Admin)
	writeJSON(w, 201, map[string]any{"name": name, "admin": body.Admin})
}

// handleAdminUser resolves /api/admin/users/<name>[/password|/2fa].
func (h *Handler) handleAdminUser(w http.ResponseWriter, r *http.Request, actor, rest string) {
	name, action, _ := strings.Cut(rest, "/")
	if !config.IsValidUsername(name) {
		writeJSON(w, 404, map[string]string{"error": "not found"})
		return
	}
	path := config.UserConfigPath(h.configDir(), name)
	if _, err := os.Stat(path); err != nil {
		writeJSON(w, 404, map[string]string{"error": fmt.Sprintf("user %s does not exist", name)})
		return
	}
	switch {
	case action == "" && r.Method == http.MethodDelete:
		h.deleteUser(w, actor, name, path)
	case action == "password" && r.Method == http.MethodPut:
		var body passwordBody
		if err := parseBody(r, &body); err != nil {
			writeBodyError(w, err)
			return
		}
		if len(body.Password) < 8 {
			writeJSON(w, 400, map[string]string{"error": "the password must be at least 8 characters"})
			return
		}
		if err := config.UpdatePasswordHash(path, auth.HashPassword(body.Password)); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		// A password reset invalidates nothing by itself (sessions are signed
		// cookies with their own TTL); say so rather than imply otherwise.
		h.auditAdmin("user.password", actor, name, nil)
		log.Printf("[srcos] admin %s reset the password of %s", actor, name)
		writeJSON(w, 200, map[string]any{"name": name, "passwordReset": true,
			"note": "existing browser sessions keep working until their TTL expires"})
	case action == "2fa" && r.Method == http.MethodDelete:
		if err := config.UpdateTOTPSecret(path, ""); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		h.auditAdmin("user.2fa_reset", actor, name, nil)
		log.Printf("[srcos] admin %s disabled 2FA for %s", actor, name)
		writeJSON(w, 200, map[string]any{"name": name, "twoFA": false})
	default:
		writeJSON(w, 404, map[string]string{"error": "not found"})
	}
}

// deleteUser removes the account and its program credentials.
func (h *Handler) deleteUser(w http.ResponseWriter, actor, name, path string) {
	// Refuse to remove the last admin: that locks the console out of itself, and
	// the CLI hint is not something an operator should have to discover.
	if policy := h.opts.Policy; policy != nil && policy.IsAdmin(name) && len(policy.Admins) <= 1 {
		writeJSON(w, 409, map[string]string{"error": "refusing to delete the last admin: add another admin first"})
		return
	}
	revoked := 0
	if store := h.opts.AgentTokens; store != nil {
		if removed, err := store.RevokeAllFor(name); err == nil {
			revoked = len(removed)
		} else {
			// The account deletion is what was asked for; a stale token is
			// fail-closed by the store's user-exists check.
			log.Printf("[srcos] could not revoke tokens of %s: %v", name, err)
		}
	}
	if err := os.Remove(path); err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	h.auditAdmin("user.delete", actor, name, map[string]string{"revokedTokens": fmt.Sprint(revoked)})
	log.Printf("[srcos] admin %s deleted user %s (%d token(s) revoked)", actor, name, revoked)
	writeJSON(w, 200, map[string]any{"name": name, "deleted": true, "revokedTokens": revoked})
}

// addAdmin appends a user to the policy's admin list and persists it.
func (h *Handler) addAdmin(actor, name string) error {
	policy := h.opts.Policy
	if policy == nil {
		return fmt.Errorf("no policy is configured")
	}
	if policy.IsAdmin(name) {
		return nil
	}
	prev := append([]string(nil), policy.Admins...)
	policy.Admins = append(policy.Admins, name)
	if err := grant.Save(h.opts.PolicyPath, policy); err != nil {
		policy.Admins = prev // in-memory and on-disk must not disagree
		return err
	}
	h.auditAdmin("admins.add", actor, name, nil)
	return nil
}

// auditAdmin records one account mutation. The actor is the administrator, so
// "who created alice" is answerable from the stream alone.
func (h *Handler) auditAdmin(action, actor, target string, extra map[string]string) {
	rec := h.opts.Audit
	if rec == nil {
		return
	}
	ev := audit.NewEvent(audit.Actor{User: actor, Kind: audit.KindSession}, action).
		WithTarget("user", target, "")
	if len(extra) > 0 {
		for k, v := range extra {
			if ev.Params == nil {
				ev.Params = map[string]string{}
			}
			ev.Params[k] = v
		}
	}
	rec.Record(ev)
}
