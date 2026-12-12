package api

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/seqyuan/srcos/internal/agenttoken"
	"github.com/seqyuan/srcos/internal/audit"
	"github.com/seqyuan/srcos/internal/config"
	"github.com/seqyuan/srcos/internal/execute"
	"github.com/seqyuan/srcos/internal/grant"
	"github.com/seqyuan/srcos/internal/inspect"
	"github.com/seqyuan/srcos/internal/runtime"
	"github.com/seqyuan/srcos/internal/tool"
)

// This file is the management surface: the things an operator does, rather than
// the things a user does. It is the API half of the admin page, and it is a
// front-end over exactly the operations the CLI performs — `grant set`,
// `svc stop` — so the two cannot drift into different meanings of "granted".
//
// Everything here is admin-only, and "admin" is the *policy's* answer
// (grant.Policy.IsAdmin), not a flag carried by the request.
//
// Writes mutate the live policy in place and then persist it, in that order:
// the change takes effect on this gateway immediately (which is what an
// operator expects after clicking 保存), and a failed save is reported instead
// of being swallowed — "the change was not saved" is something the operator has
// to know before relying on it.

// adminHandler serves /api/admin/*. It returns true when it claimed the request.
func (h *Handler) adminHandler(w http.ResponseWriter, r *http.Request) bool {
	path := strings.TrimPrefix(r.URL.Path, "/api/admin")
	if !strings.HasPrefix(path, "/") {
		return false
	}
	if h.opts.Policy == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "the management surface is not configured on this host",
		})
		return true
	}

	ident, ok := h.requireAdmin(w, r)
	if !ok {
		return true
	}
	// Administering the platform is not an execution capability. The agent
	// scope set has no admin scope, so allowing a bearer token here would make
	// "admin + submit" (or even an instance token minted with read) a policy
	// administrator. Keep the management surface session-only, like /api/tokens.
	if ident.Agent {
		log.Printf("[srcos] agent %s refused (management is session-only): %s %s", ident.Describe(), r.Method, r.URL.Path)
		h.auditDeny(r, &ident, "session", "the management surface requires a browser session; agent tokens cannot administer it")
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": "the management surface requires a browser session; agent tokens cannot administer it",
		})
		return true
	}
	username := ident.User

	// Flows have their own file (the management surface's write half is the
	// canvas): /api/admin/flows...
	if strings.HasPrefix(path, "/flows") {
		h.adminFlows(w, r)
		return true
	}

	switch {
	case path == "/instances" && r.Method == http.MethodGet:
		instances, err := h.adminInstances(r)
		if err != nil {
			writeJSON(w, ErrorStatus(err), map[string]string{"error": err.Error()})
			return true
		}
		writeJSON(w, 200, map[string]any{"instances": instances})

	case path == "/instances" && r.Method == http.MethodPost:
		h.adminStartInstance(w, r, username)

	case strings.HasPrefix(path, "/instances/") && strings.HasSuffix(path, "/stop") && r.Method == http.MethodPost:
		h.adminStopInstance(w, r, username, strings.TrimSuffix(strings.TrimPrefix(path, "/instances/"), "/stop"))

	case strings.HasPrefix(path, "/instances/") && strings.HasSuffix(path, "/logs") && r.Method == http.MethodGet:
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/instances/"), "/logs")
		tail := 0
		if raw := strings.TrimSpace(r.URL.Query().Get("tail")); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil {
				tail = n
			}
		}
		log, err := h.reader().AdminLogs(id, tail)
		if err != nil {
			writeJSON(w, ErrorStatus(err), map[string]string{"error": err.Error()})
			return true
		}
		writeJSON(w, 200, map[string]any{"instance": id, "log": log})

	case path == "/tools" && r.Method == http.MethodGet:
		tools, err := h.adminTools()
		if err != nil {
			writeJSON(w, ErrorStatus(err), map[string]string{"error": err.Error()})
			return true
		}
		writeJSON(w, 200, map[string]any{"tools": tools})

	case path == "/audit" && r.Method == http.MethodGet:
		h.adminAudit(w, r)

	case path == "/requests" && r.Method == http.MethodGet:
		h.adminListRequests(w, r)

	case strings.HasPrefix(path, "/requests/") && strings.HasSuffix(path, "/approve") && r.Method == http.MethodPost:
		h.adminApproveRequest(w, r, username, strings.TrimSuffix(strings.TrimPrefix(path, "/requests/"), "/approve"))

	case strings.HasPrefix(path, "/requests/") && strings.HasSuffix(path, "/deny") && r.Method == http.MethodPost:
		h.adminDenyRequest(w, r, username, strings.TrimSuffix(strings.TrimPrefix(path, "/requests/"), "/deny"))

	case strings.HasPrefix(path, "/grants/") && r.Method == http.MethodPut:
		h.adminSetGrant(w, r, username, strings.TrimPrefix(path, "/grants/"))

	case strings.HasPrefix(path, "/grants/") && r.Method == http.MethodDelete:
		h.adminRemoveGrant(w, r, username, strings.TrimPrefix(path, "/grants/"))

	case path == "/groups" && r.Method == http.MethodGet:
		policy := h.opts.Policy.Snapshot()
		writeJSON(w, 200, map[string]any{"groups": policy.Groups, "admins": policy.Admins})

	case path == "/groups" && r.Method == http.MethodPut:
		h.adminSetGroup(w, r, username)

	case path == "/admins" && r.Method == http.MethodPut:
		h.adminSetAdmins(w, r, username)

	// Account lifecycle (create / delete / password / 2FA). Browser session
	// only: a credential must not be able to mint another credential.
	case path == "/users":
		h.handleAdminUsers(w, r, username)

	case strings.HasPrefix(path, "/users/"):
		h.handleAdminUser(w, r, username, strings.TrimPrefix(path, "/users/"))

	case path == "/policy" && r.Method == http.MethodGet:
		policy := h.opts.Policy.Snapshot()
		writeJSON(w, 200, map[string]any{
			"admins":        policy.Admins,
			"groups":        policy.Groups,
			"default_allow": policy.DefaultAllow,
			"grants":        policy.Grants,
		})

	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	}
	return true
}

// requireAdmin resolves the identity and refuses anyone the policy does not
// call an admin.
func (h *Handler) requireAdmin(w http.ResponseWriter, r *http.Request) (agenttoken.Identity, bool) {
	ident, ok := h.identity(w, r)
	if !ok {
		return agenttoken.Identity{}, false
	}
	if !h.opts.Policy.IsAdmin(ident.User) {
		// 403, not 404: an authenticated user is allowed to know that a
		// management surface exists and that it is not theirs.
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": "this is an administrator-only surface",
		})
		return agenttoken.Identity{}, false
	}
	return ident, true
}

// ─────────────────────────────────────────────────────────────────────────
// 实例
// ─────────────────────────────────────────────────────────────────────────

// adminInstances is the data behind the instance table (and behind the page,
// which calls this same method).
//
// The filters are the query string's business, so they are applied here rather
// than pushed into the read model: `inspect` answers "what instances are there",
// and the API decides which slice of that answer a caller asked for.
func (h *Handler) adminInstances(r *http.Request) ([]inspect.AdminInstance, error) {
	var sampler inspect.UsageSampler
	if h.opts.Runner != nil {
		sampler = h.opts.Runner
	}
	all, err := h.reader().AdminInstances(r.Context(), sampler)
	if err != nil {
		return nil, err
	}
	kindFilter := strings.TrimSpace(r.URL.Query().Get("kind"))
	toolFilter := strings.TrimSpace(r.URL.Query().Get("tool"))
	if kindFilter == "" && toolFilter == "" {
		return all, nil
	}
	out := make([]inspect.AdminInstance, 0, len(all))
	for _, v := range all {
		if kindFilter != "" && v.Inst.Kind != kindFilter {
			continue
		}
		if toolFilter != "" && v.Inst.Tool != toolFilter {
			continue
		}
		out = append(out, v)
	}
	return out, nil
}

// adminStopInstance force-stops any user's instance.
//
// "Force" means what it says: no confirmation from the owner, because the
// operator is responding to something the owner may not know about (a runaway
// service eating a login node). The record is updated by the same StopService
// the reaper uses, so what the owner sees stays truthful.
// adminStartInstance starts a service for a user on an operator's behalf.
//
// The console could already stop an instance but not start one, which left
// "start a service" as a CLI-only act. It reuses the gateway's own runner via
// ForUser so there is one port pool and one routing table — a second runner
// would hand the same port to two instances.
func (h *Handler) adminStartInstance(w http.ResponseWriter, r *http.Request, username string) {
	if h.opts.Runner == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "this gateway has no supervisor, so it cannot start instances",
		})
		return
	}
	var body struct {
		User    string `json:"user"`
		Tool    string `json:"tool"`
		Replace bool   `json:"replace"`
	}
	if err := parseBody(r, &body); err != nil {
		writeBodyError(w, err)
		return
	}
	user, toolID := strings.TrimSpace(body.User), strings.TrimSpace(body.Tool)
	if user == "" || toolID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "user and tool are required"})
		return
	}
	if h.Registry.GetUser(user) == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such user: " + user})
		return
	}
	t, err := h.manifestForAdmin(toolID)
	if err != nil {
		writeJSON(w, ErrorStatus(err), map[string]string{"error": err.Error()})
		return
	}
	if t.Kind != tool.KindService {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "tool " + t.ID + " is a task; tasks are submitted, not started",
		})
		return
	}
	// The operator may start a service *for* a user, but not grant it: access
	// is still the user's Grant, and "why can alice use this" must point at a
	// line in grants.yaml. Grant the tool first, then start it.
	if h.opts.Policy != nil && !h.opts.Policy.Allowed(user, t.ID) {
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": "user " + user + " has no grant for tool " + t.ID + "; grant it first",
		})
		return
	}

	runner := h.opts.Runner.ForUser(user)
	// Hold the (user, tool) start lock across the whole replacement, so a
	// concurrent start — from this console or the user's own page — waits instead
	// of stopping an in-flight instance. ForUser shares the lock table with the
	// execute.Controller path.
	unlock := runner.LockStart(user, t.ID)
	defer unlock()
	// The same decision as the self-service path (ADR-033), so "same params is
	// a no-op" holds here too. The admin console starts with defaults (nil job
	// compares as the empty submission); the console's button is an explicit
	// operator act and sends replace=true, preserving the converge-on-one
	// behavior operators expect. An API caller that omits replace gets the
	// safe semantics: no-op when identical, 409 when different.
	prev, _ := runtime.LoadInstance(runtime.InstancePath(h.opts.ConfigDir, runtime.InstanceID(user, t.ID, "")))
	switch runtime.DecideStart(prev, nil, t, body.Replace) {
	case runtime.StartNoOp:
		h.auditChange(r, agenttoken.HumanIdentity(username), "instance.start_noop", "instance", prev.ID, map[string]any{
			"tool":  t.ID,
			"owner": user,
		})
		writeJSON(w, http.StatusOK, map[string]any{"instance": inspect.ViewOfInstance(prev), "noOp": true})
		return
	case runtime.StartConflict:
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "a live instance is running with different parameters; pass replace=true to replace it",
		})
		return
	case runtime.StartReplace:
		if prev != nil && !prev.State.Terminal() {
			_ = runner.StopService(r.Context(), prev)
		}
	}

	// Quota is the user's ceiling, not the operator's: starting on their behalf
	// still consumes their allowance. Admission happens *after* stopping the
	// predecessor (the replacement frees its slot), and the reservation is
	// released as soon as the record says `starting`.
	var reservation *execute.Reservation
	if h.opts.Execute != nil {
		reservation, err = h.opts.Execute.AdmitFor(user, t, nil, runtime.InstanceID(user, t.ID, ""))
		if err != nil {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		defer reservation.Release()
	}
	var onStarted func()
	if reservation != nil {
		onStarted = reservation.Release
	}
	startCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 15*time.Minute)
	defer cancel()
	inst, err := runner.StartServiceWithStarted(startCtx, t, nil, onStarted)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	h.auditChange(r, agenttoken.HumanIdentity(username), "instance.started", "instance", inst.ID, map[string]any{
		"tool":  t.ID,
		"owner": user,
	})
	writeJSON(w, http.StatusCreated, map[string]any{"instance": inspect.ViewOfInstance(inst)})
}

func (h *Handler) adminStopInstance(w http.ResponseWriter, r *http.Request, username, id string) {
	if h.opts.Runner == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "this gateway has no supervisor, so it cannot stop instances",
		})
		return
	}
	inst, err := h.reader().AdminInstance(id)
	if err != nil {
		writeJSON(w, ErrorStatus(err), map[string]string{"error": err.Error()})
		return
	}
	if err := h.opts.Runner.StopService(r.Context(), inst); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	// Re-read: StopService records the terminal state and duration, and the
	// caller is looking at the result of its own action.
	saved, err := h.reader().AdminInstance(id)
	if err != nil {
		saved = inst
	}
	// Stopping someone else's instance is an operator act on another user's
	// work: it is exactly what an audit trail exists to record.
	h.auditChange(r, agenttoken.HumanIdentity(username), "instance.stopped", "instance", id, map[string]any{
		"tool":  inst.Tool,
		"owner": inst.User,
	})
	writeJSON(w, 200, map[string]any{"instance": inspect.ViewOfInstance(saved)})
}

// manifestForAdmin loads a tool package for an admin action. It deliberately
// skips the grant check: an operator acting on someone else's instance is not
// "using" the tool, and a tool that was un-granted must still be stoppable.
func (h *Handler) manifestForAdmin(id string) (*tool.Tool, error) {
	if h.opts.ToolsDir == "" {
		return nil, fmt.Errorf("no tool directory is configured on this host")
	}
	t, err := tool.Find(h.opts.ToolsDir, id)
	if err != nil {
		return nil, fmt.Errorf("tool %s: %w", id, err)
	}
	return t, nil
}

// ─────────────────────────────────────────────────────────────────────────
// 工具与授权
// ─────────────────────────────────────────────────────────────────────────

func (h *Handler) adminTools() ([]inspect.AdminTool, error) {
	return h.reader().AdminTools(h.opts.Policy)
}

// grantBody is the wire shape of a grant, mirroring `srcos grant set`.
type grantBody struct {
	Users        []string `json:"users"`
	Groups       []string `json:"groups"`
	Public       bool     `json:"public"`
	Requestable  bool     `json:"requestable"`
	MaxCPU       int      `json:"maxCpu"`
	MaxMemory    string   `json:"maxMemory"`
	MaxInstances int      `json:"maxInstances"`
}

// adminSetGrant replaces one tool's grant, exactly as `srcos grant set` does.
func (h *Handler) adminSetGrant(w http.ResponseWriter, r *http.Request, username, toolID string) {
	if strings.TrimSpace(toolID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a tool id is required"})
		return
	}
	var body grantBody
	if err := parseBody(r, &body); err != nil {
		writeBodyError(w, err)
		return
	}
	policy := h.opts.Policy
	// A grant naming a group that does not exist would silently deny the very
	// user the operator meant to admit (the CLI refuses for the same reason).
	for _, grp := range body.Groups {
		if !containsString(policy.GroupNames(), grp) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf(
				"unknown group %q (existing: %v)", grp, policy.GroupNames())})
			return
		}
	}
	if !body.Public && len(body.Users) == 0 && len(body.Groups) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "this grant would admit nobody — " +
			"name users/groups/public, or DELETE the grant to deny everyone"})
		return
	}

	g := grant.Grant{
		Tool:        toolID,
		Users:       body.Users,
		Groups:      body.Groups,
		Public:      body.Public,
		Requestable: body.Requestable,
		Quota: grant.Quota{
			MaxCPU:       body.MaxCPU,
			MaxMemory:    body.MaxMemory,
			MaxInstances: body.MaxInstances,
		},
	}
	if err := h.mutatePolicy(func() { policy.SetGrant(g) }); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	h.auditChange(r, agenttoken.HumanIdentity(username), "grant.set", "grant", toolID, map[string]any{
		"users":       strings.Join(g.Users, ","),
		"groups":      strings.Join(g.Groups, ","),
		"public":      g.Public,
		"requestable": g.Requestable,
	})
	writeJSON(w, 200, map[string]any{"grant": g})
}

func (h *Handler) adminRemoveGrant(w http.ResponseWriter, r *http.Request, username, toolID string) {
	found := false
	for _, g := range h.opts.Policy.Snapshot().Grants {
		if g.Tool == toolID {
			found = true
			break
		}
	}
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no grant for " + toolID})
		return
	}
	if err := h.mutatePolicy(func() { h.opts.Policy.RemoveGrant(toolID) }); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	h.auditChange(r, agenttoken.HumanIdentity(username), "grant.remove", "grant", toolID, nil)
	writeJSON(w, 200, map[string]string{"ok": "true"})
}

// adminSetGroup replaces a group's membership; an empty list removes the group
// (and with it every grant that named it, which the console warns about).
func (h *Handler) adminSetGroup(w http.ResponseWriter, r *http.Request, username string) {
	var body struct {
		Name  string   `json:"name"`
		Users []string `json:"users"`
	}
	if err := parseBody(r, &body); err != nil {
		writeBodyError(w, err)
		return
	}
	if strings.TrimSpace(body.Name) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a group name is required"})
		return
	}
	if len(body.Users) == 0 {
		// Removing a group that grants still name it would leave grants that
		// admit nobody — a silent revocation. Say so, and let the operator
		// decide by emptying or by removing the grants first.
		var stillUsed []string
		for _, g := range h.opts.Policy.Snapshot().Grants {
			if containsString(g.Groups, body.Name) {
				stillUsed = append(stillUsed, g.Tool)
			}
		}
		if len(stillUsed) > 0 {
			writeJSON(w, http.StatusConflict, map[string]string{"error": fmt.Sprintf(
				"group %q is still named by the grants of %v — remove or edit those first", body.Name, stillUsed)})
			return
		}
	}
	if err := h.mutatePolicy(func() { h.opts.Policy.SetGroup(body.Name, body.Users) }); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	h.auditChange(r, agenttoken.HumanIdentity(username), "group.set", "group", body.Name, map[string]any{
		"users": strings.Join(body.Users, ","),
	})
	writeJSON(w, 200, map[string]any{"groups": h.opts.Policy.Snapshot().Groups})
}

// adminSetAdmins replaces the admin list.
func (h *Handler) adminSetAdmins(w http.ResponseWriter, r *http.Request, username string) {
	var body struct {
		Admins []string `json:"admins"`
	}
	if err := parseBody(r, &body); err != nil {
		writeBodyError(w, err)
		return
	}
	// A policy with no admins has nobody who can put one back: that is a
	// lockout, not a configuration. (Editing grants.yaml by hand can still do
	// it, which is the documented escape hatch.)
	if len(body.Admins) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a policy with no admins has nobody " +
			"who can manage it — edit config/grants.yaml by hand if that is really what you want"})
		return
	}
	if err := h.mutatePolicy(func() { h.opts.Policy.SetAdmins(body.Admins) }); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	h.auditChange(r, agenttoken.HumanIdentity(username), "admins.set", "policy", "admins", map[string]any{
		"admins": strings.Join(body.Admins, ","),
	})
	writeJSON(w, 200, map[string]any{"admins": h.opts.Policy.Snapshot().Admins})
}

// adminAudit answers the audit stream as JSON, so a script (or a future
// dashboard) can filter it without scrolling a page. The /admin/audit page
// reads through the same query.
func (h *Handler) adminAudit(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filter := audit.Filter{
		User:     strings.TrimSpace(q.Get("user")),
		Action:   strings.TrimSpace(q.Get("action")),
		Decision: strings.TrimSpace(q.Get("decision")),
	}
	if since := strings.TrimSpace(q.Get("since")); since != "" {
		at, err := audit.ParseSince(since)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		filter.Since = at
	}
	events, err := audit.Query(config.DataDir(h.opts.ConfigDir), filter)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	limit := 0
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			limit = n
		}
	}
	if limit > 0 && len(events) > limit {
		events = events[len(events)-limit:]
	}
	if events == nil {
		events = []audit.Event{} // JSON [] rather than null
	}
	writeJSON(w, 200, map[string]any{"events": events, "count": len(events)})
}

// mutatePolicy applies a mutation to the live policy, persists it, and rolls
// back if the save fails. The lock covers the snapshot, mutation and save, so
// two concurrent admin edits cannot persist one over the other's snapshot.
func (h *Handler) mutatePolicy(fn func()) error {
	h.policySaveMu.Lock()
	defer h.policySaveMu.Unlock()
	prev := h.opts.Policy.Snapshot()
	fn()
	if err := h.savePolicy(); err != nil {
		h.opts.Policy.ReplaceWith(prev)
		return err
	}
	return nil
}

// savePolicy persists the live policy.
func (h *Handler) savePolicy() error {
	if h.opts.PolicyPath == "" {
		return nil
	}
	if err := grant.Save(h.opts.PolicyPath, h.opts.Policy); err != nil {
		return fmt.Errorf("could not save the authorization policy: %w", err)
	}
	return nil
}

func containsString(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}
