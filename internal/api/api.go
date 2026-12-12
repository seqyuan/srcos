package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"

	"github.com/seqyuan/srcos/internal/agenttoken"
	"github.com/seqyuan/srcos/internal/audit"
	"github.com/seqyuan/srcos/internal/auth"
	"github.com/seqyuan/srcos/internal/config"
	"github.com/seqyuan/srcos/internal/environment"
	"github.com/seqyuan/srcos/internal/execute"
	"github.com/seqyuan/srcos/internal/grant"
	"github.com/seqyuan/srcos/internal/runtime"
	"github.com/seqyuan/srcos/internal/storage"
	"github.com/seqyuan/srcos/internal/tool"
)

// GrantChecker answers "may this user use this tool, and with how much".
//
// It is an interface rather than a concrete type so this package does not
// depend on how the policy is stored, and so a deployment can substitute a
// different model without touching the API surface.
type GrantChecker interface {
	Allowed(username, toolID string) bool
	QuotaFor(username, toolID string) grant.Quota
	IsAdmin(username string) bool
}

// RenderToolForm renders the generated fallback form for a tool. It is injected
// from the server so this package does not depend on the web layer. The quota
// arguments are the caller's ceiling and current consumption (read under the
// admission lock); usageKnown=false means the read failed and only the limit
// should be shown.
type RenderToolForm func(username string, t *tool.Tool, storages []storage.Storage, limit grant.Quota, usage grant.Usage, usageKnown bool) string

// Options carries the seams the API needs beyond the user registry.
//
// Every field is optional: an empty ToolsDir disables the tool endpoints, and a
// nil Storages makes /api/paths answer 503 rather than pretend.
type Options struct {
	// ConfigDir holds the runtime state (data/instances, data/ws, ...).
	ConfigDir string
	// ToolsDir is the tool package root.
	ToolsDir string
	// Storages is the StorageProvider behind /api/paths.
	Storages storage.Provider
	// Environments resolves a tool's `environment:` (config/environments.yaml).
	// It is handed to the write path so a submission's runner can mount it.
	Environments environment.Provider
	// Grants filters the catalogue and gates execution. Nil means "authorization
	// is not wired" (a single-user deployment); the server substitutes a
	// deny-by-default policy when a grants file is expected but absent.
	Grants GrantChecker
	// RenderToolForm renders a tool's generated form page.
	RenderToolForm RenderToolForm
	// AgentTokens authenticates `Authorization: Bearer` requests, i.e. programs
	// (agents, MCP clients) rather than browsers (ADR-019). Nil means token
	// authentication is not wired and only session cookies are accepted.
	AgentTokens *agenttoken.Store
	// Authenticator resolves a bearer credential when more than one store can
	// hold one (user tokens + instance tokens, A1). Nil falls back to
	// AgentTokens alone.
	Authenticator agenttoken.Authenticator
	// Policy is the authorization policy. Nil disables the management surface
	// (/api/admin/*): an admin is someone the policy says is one, so without a
	// policy there is no one to authorize.
	Policy *grant.Policy
	// PolicyPath is where the policy is persisted when the management surface
	// edits it. Empty means "edit in memory only", which is what a test wants.
	PolicyPath string
	// Runner is the supervisor, used by the management surface to stop any
	// user's instance and to sample what it is using.
	Runner *runtime.Runner
	// FlowsDir is the flow package root, for the admin console's canvas. Empty
	// disables the flow endpoints.
	FlowsDir string
	// Execute is the write path (submit / cancel / run_flow). Nil builds the
	// default controller from the other options, so a deployment gets it without
	// wiring anything extra.
	Execute *execute.Controller
	// Audit is the structured record of who did what (internal/audit). Nil is a
	// valid no-op. It is also handed to the Execute controller this handler
	// builds, so one recorder covers the whole request path.
	Audit *audit.Recorder
}

// Handler handles REST API requests for service management.
type Handler struct {
	Registry      *config.UserRegistry
	SessionSecret string
	opts          Options
	// policySaveMu serializes policy mutations with their persistence. It
	// makes "mutate live policy, then save" atomic per process and lets a
	// failed save roll back instead of leaving an unauthorized in-memory
	// change behind.
	policySaveMu sync.Mutex
}

// Executor exposes the write path. The gateway passes the same controller to
// the MCP server, so an agent's submission and a browser's submission are the
// same operation with the same checks (one implementation, two front-ends).
func (h *Handler) Executor() *execute.Controller { return h.opts.Execute }

// NewHandler creates a new API handler.
func NewHandler(registry *config.UserRegistry, sessionSecret string) *Handler {
	return NewHandlerWithOptions(registry, sessionSecret, Options{})
}

// NewHandlerWithOptions creates an API handler with the tool/storage seams wired.
func NewHandlerWithOptions(registry *config.UserRegistry, sessionSecret string, opts Options) *Handler {
	if opts.Execute == nil {
		// One controller per handler: the write path's quota check and drop-box
		// write must be serialized across requests, so it cannot be rebuilt per
		// call.
		opts.Execute = execute.New(execute.Options{
			ConfigDir:    opts.ConfigDir,
			ToolsDir:     opts.ToolsDir,
			FlowsDir:     opts.FlowsDir,
			Storages:     opts.Storages,
			Environments: opts.Environments,
			Grants:       opts.Grants,
			Supervisor:   opts.Runner,
			Audit:        opts.Audit,
		})
	}
	return &Handler{
		Registry:      registry,
		SessionSecret: sessionSecret,
		opts:          opts,
	}
}

// ServeHTTP implements http.Handler. Returns false if the request is not an API route.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) bool {
	path := r.URL.Path

	// Only handle known API routes
	// The management surface is handled first: it is admin-only, and its routes
	// would otherwise be claimed by the generic /api/jobs-style dispatch below.
	if strings.HasPrefix(path, "/api/admin/") || path == "/api/admin" {
		// CSRF guard for cookie-authenticated writes happens below with every
		// other API route (the check is shared, not repeated per surface).
		if r.Method != http.MethodGet && r.Method != http.MethodHead && !auth.SameOriginRequest(r) &&
			!agenttoken.HasBearerCredentials(r) {
			writeJSON(w, 403, map[string]string{"error": "cross-origin request rejected"})
			h.auditDeny(r, nil, "csrf", "cross-origin request rejected")
			return true
		}
		return h.adminHandler(w, r)
	}

	isAPI := path == "/api/services" ||
		path == "/api/services/layout" ||
		strings.HasPrefix(path, "/api/services/") ||
		path == "/api/tools" ||
		strings.HasPrefix(path, "/api/tools/") ||
		path == "/api/paths" ||
		path == "/api/jobs" ||
		strings.HasPrefix(path, "/api/jobs/") ||
		path == "/api/requests" ||
		strings.HasPrefix(path, "/api/requests/") ||
		strings.HasPrefix(path, "/api/flows/") ||
		path == "/api/tokens" ||
		strings.HasPrefix(path, "/api/tokens/") ||
		path == "/api/resources" ||
		path == "/api/resources/raw" ||
		path == "/api/resources/html" ||
		path == "/api/resources/upload"

	if !isAPI {
		return false
	}

	// CSRF guard: state-changing requests from browsers must carry an Origin
	// matching the gateway's own host. Browsers always send Origin on
	// POST/PUT/DELETE, so cross-site (and cross-host) pages are rejected.
	//
	// A bearer token is exempt: it is not an ambient credential (the browser
	// never attaches one by itself), so a cross-site page cannot ride on it,
	// and some MCP clients legitimately send their own Origin.
	if r.Method != http.MethodGet && r.Method != http.MethodHead &&
		!agenttoken.HasBearerCredentials(r) && !auth.SameOriginRequest(r) {
		writeJSON(w, 403, map[string]string{"error": "cross-origin request rejected"})
		h.auditDeny(r, nil, "csrf", "cross-origin request rejected")
		return true
	}

	ident, ok := h.identity(w, r)
	if !ok {
		return true
	}

	// Scope gate. A browser session is the person and carries every scope; an
	// agent token carries exactly what was issued, so a read-only token must not
	// reach the write surface (submit / start a service / cancel / run_flow).
	// The tool dimension of the decision is applied by execute, the one write
	// path.
	if ident.Agent && !isReadMethod(r.Method) && !ident.Has(agenttoken.ScopeSubmit) {
		log.Printf("[srcos] agent %s refused (read-only token): %s %s", ident.Describe(), r.Method, r.URL.Path)
		h.auditDeny(r, &ident, "scope", "agent token is read-only; writing requires the submit scope")
		writeJSON(w, 403, map[string]string{
			"error": "agent token is read-only (scope \"read\"); writing requires the \"submit\" scope",
		})
		return true
	}
	// The legacy service-card editor is a dashboard/configuration surface, not
	// an execution capability. `submit` is about runs; a program credential must
	// not be able to add a forwarder card, change a layout, or point a card at a
	// new local service. Reads stay available (a service list is the user's own
	// dashboard).
	if ident.Agent && !isReadMethod(r.Method) &&
		(path == "/api/services" || strings.HasPrefix(path, "/api/services/")) {
		log.Printf("[srcos] agent %s refused (service cards are session-only): %s %s", ident.Describe(), r.Method, r.URL.Path)
		h.auditDeny(r, &ident, "session", "service-card writes require a browser session; agent tokens cannot edit the dashboard")
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": "service-card writes require a browser session; agent tokens cannot edit the dashboard",
		})
		return true
	}
	username := ident.User

	switch {
	case path == "/api/services" && r.Method == "GET":
		h.handleListServices(w, r, username)
	case path == "/api/services" && r.Method == "POST":
		h.handleAddService(w, r, username)
	case path == "/api/services/layout" && r.Method == "PUT":
		h.handleUpdateLayout(w, r, username)
	case strings.HasPrefix(path, "/api/services/") && r.Method == "DELETE":
		id := strings.TrimPrefix(path, "/api/services/")
		h.handleDeleteService(w, username, id)
	case strings.HasPrefix(path, "/api/services/") && r.Method == "PUT":
		id := strings.TrimPrefix(path, "/api/services/")
		h.handleUpdateService(w, r, username, id)

	// Tool catalogue, machine-readable interface, and the path browser behind
	// the srcos-path-picker primitive control.
	case path == "/api/tools" && r.Method == "GET":
		h.handleListTools(w, username)
	// Starting a service is a write (submit scope + the tool allowlist); it
	// goes through execute, the one write path, exactly like a submission.
	case strings.HasPrefix(path, "/api/tools/") && r.Method == http.MethodPost && strings.HasSuffix(path, "/start"):
		id, ok := startServiceID(path)
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "not found"})
			return true
		}
		h.handleStartService(w, r, ident, id)
	// Restart is the same write class: submit scope + allowlist, decided in
	// execute (ADR-033).
	case strings.HasPrefix(path, "/api/tools/") && r.Method == http.MethodPost && strings.HasSuffix(path, "/restart"):
		id, ok := restartServiceID(path)
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "not found"})
			return true
		}
		h.handleRestartService(w, r, ident, id)
	case strings.HasPrefix(path, "/api/tools/") && r.Method == "GET":
		h.handleDescribeTool(w, username, strings.TrimPrefix(path, "/api/tools/"))
	case path == "/api/paths" && r.Method == "GET":
		h.handlePaths(w, r, username)

	// Tool-access requests (B3): a user asking for a tool they cannot use.
	case path == "/api/requests" && r.Method == "GET":
		h.handleListRequests(w, ident)
	case path == "/api/requests" && r.Method == "POST":
		h.handleCreateRequest(w, r, ident)

	// Submissions: the generated form, a tool's own UI, and the MCP submit tool
	// all funnel through the same validation and the same drop-box.
	case path == "/api/jobs" && r.Method == "POST":
		h.handleSubmitJob(w, r, ident)
	case path == "/api/jobs" && r.Method == "GET":
		h.handleListJobs(w, r, username)

	// One instance: state JSON, its log (plain tail or SSE with ?follow=1),
	// and the declared artifacts. All three are reads; the shape of each path
	// is fixed, so `/api/jobs/<id>/other` is a 404 rather than a lookup.
	case strings.HasPrefix(path, "/api/jobs/") && r.Method == "GET":
		switch {
		case strings.HasSuffix(path, "/logs"):
			id, ok := jobLogID(path)
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "not found"})
				return true
			}
			h.handleLogs(w, r, username, id)
		case strings.HasSuffix(path, "/artifacts"):
			id, ok := jobArtifactsID(path)
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "not found"})
				return true
			}
			h.handleJobArtifacts(w, r, username, id)
		default:
			id, ok := jobStatusID(path)
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "not found"})
				return true
			}
			h.handleJobStatus(w, r, username, id)
		}

	// Cancelling and rerunning are writes: they need the submit scope and the
	// tool allowlist, which execute checks.
	case strings.HasPrefix(path, "/api/jobs/") && r.Method == "POST":
		if id, ok := jobCancelID(path); ok {
			h.handleCancelInstance(w, r, ident, id)
			return true
		}
		if id, ok := jobRerunID(path); ok {
			h.handleRerunInstance(w, r, ident, id)
			return true
		}
		writeJSON(w, 404, map[string]string{"error": "not found"})
		return true

	// Credential management (ADR-019's self-service half). Session only: a
	// program must not be able to mint or revoke credentials.
	case path == "/api/tokens" && r.Method == "GET":
		h.handleListTokens(w, ident)
	case path == "/api/tokens" && r.Method == "POST":
		h.handleCreateToken(w, r, ident)
	case strings.HasPrefix(path, "/api/tokens/") && r.Method == "DELETE":
		h.handleRevokeToken(w, r, ident, strings.TrimPrefix(path, "/api/tokens/"))

	// Running a flow: the same write scope, checked per tool the flow uses.
	case strings.HasPrefix(path, "/api/flows/"):
		// Resume/cancel of one run (ADR-031); the run list itself is a page.
		if runID, action, ok := flowRunActionID(path); ok && r.Method == "POST" {
			h.handleFlowRunAction(w, r, ident, runID, action)
			return true
		}
		if r.Method != "POST" {
			writeJSON(w, 404, map[string]string{"error": "not found"})
			return true
		}
		id, ok := flowRunID(path)
		if !ok {
			// A non-action path under /api/flows/runs/ is a 404, not a flow id.
			writeJSON(w, 404, map[string]string{"error": "not found"})
			return true
		}
		h.handleRunFlow(w, r, ident, id)

	// The srcos:// resource protocol (ADR-011/016): one metadata answer, the
	// bytes, and the sandboxed HTML door kept separate.
	case path == "/api/resources" && r.Method == "GET":
		h.handleResource(w, r, username)
	case path == "/api/resources/raw" && (r.Method == "GET" || r.Method == "HEAD"):
		h.handleResourceRaw(w, r, username)
	// Upload is a write: submit scope (the gate above), the tool allowlist for
	// scope=workspace (execute/inspect), and the same Origin rule as every other
	// state-changing route. Bounded before multipart touches it.
	case path == "/api/resources/upload" && r.Method == http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, h.maxUploadBytes())
		h.handleResourceUpload(w, r, ident)
	case path == "/api/resources/html" && (r.Method == "GET" || r.Method == "HEAD"):
		h.handleResourceHTML(w, r, username)
	default:
		writeJSON(w, 404, map[string]string{"error": "not found"})
	}

	return true
}

// identity resolves who the request acts as: an agent token if one is
// presented, otherwise a browser session.
//
// A presented-but-invalid token is a hard failure rather than a fallback to
// the cookie: a program that sent a bad credential must be told so, not
// silently served as whatever browser session the caller happens to hold.
func (h *Handler) identity(w http.ResponseWriter, r *http.Request) (agenttoken.Identity, bool) {
	auth := h.opts.Authenticator
	if auth == nil {
		auth = h.opts.AgentTokens
	}
	if auth != nil {
		ident, err := auth.Authenticate(r)
		switch {
		case err == nil:
			// The store has already checked that the token's user still exists
			// (AttachUserCheck); what is left here is the audit line.
			//
			// The audit line for every accepted agent call (ADR-019). It records
			// the authentication event — who acted, as which user, with which
			// scopes — because that is the fact an auditor asks for. Whether the
			// call was then allowed is decided (and, when refused, logged) by the
			// scope gate below.
			log.Printf("[srcos] agent %s %s %s", ident.Describe(), r.Method, r.URL.Path)
			return ident, true
		case errors.Is(err, agenttoken.ErrNoCredential):
			// No credential: fall through to the session cookie.
		default:
			writeJSON(w, 401, map[string]string{"error": err.Error()})
			h.auditDeny(r, nil, "auth", err.Error())
			return agenttoken.Identity{}, false
		}
	}

	session := h.sessionFromCookies(r.Header.Get("Cookie"))
	if !session.Valid || session.UserID == "" {
		writeJSON(w, 401, map[string]string{"error": "Unauthorized"})
		h.auditDeny(r, nil, "auth", "no valid session or token")
		return agenttoken.Identity{}, false
	}
	return agenttoken.HumanIdentity(session.UserID), true
}

// isReadMethod reports whether an HTTP method only reads. Anything else is a
// write and needs a scope that can write.
func isReadMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	return false
}

// auditDeny records a refused request. It is called at each gate that turns a
// request away, because a denial is the most valuable thing an audit trail
// carries — it is what "who tried what, and why were they stopped" needs.
func (h *Handler) auditDeny(r *http.Request, ident *agenttoken.Identity, action, reason string) {
	if h.opts.Audit == nil {
		return
	}
	actor := audit.Actor{Kind: audit.KindAnonymous}
	if ident != nil {
		actor = ident.AuditActor()
	}
	h.opts.Audit.Record(audit.NewEvent(actor, action).
		WithRequest(r.Method, r.URL.Path, auth.ClientIP(r), r.UserAgent()).
		Denied(reason))
}

// auditChange records a configuration change — a grant, a group, an admin list,
// a credential. These are the mutations an auditor asks about after the fact:
// "who opened this tool to whom, and when".
func (h *Handler) auditChange(r *http.Request, actor agenttoken.Identity, action, targetType, targetID string, params map[string]any) {
	if h.opts.Audit == nil {
		return
	}
	h.opts.Audit.Record(audit.NewEvent(actor.AuditActor(), action).
		WithTarget(targetType, targetID, "").
		WithParams(params).
		WithRequest(r.Method, r.URL.Path, auth.ClientIP(r), r.UserAgent()).
		Allowed())
}

// currentSessionRev returns the per-account session revision derived from the
// user's current password hash.
func (h *Handler) currentSessionRev(username string) string {
	if !config.IsValidUsername(username) {
		return ""
	}
	uc := h.Registry.GetUserConfigForLogin(username)
	if uc == nil {
		return ""
	}
	return auth.SessionRev(uc.Auth.PasswordHash)
}

// sessionFromCookies validates the session cookie, binding it to the user's
// current password-hash revision so password changes revoke old sessions.
func (h *Handler) sessionFromCookies(cookieHeader string) auth.SessionResult {
	cookies := auth.ParseCookies(cookieHeader)
	token := cookies[auth.SessionCookieName]
	if token == "" {
		return auth.SessionResult{}
	}
	userID, _, _, err := auth.SessionTokenParts(token)
	if err != nil || userID == "" {
		return auth.SessionResult{}
	}
	return auth.ValidateSessionToken(token, h.SessionSecret, h.currentSessionRev(userID))
}

func (h *Handler) getConfigPath(username string) (string, error) {
	user := h.Registry.GetUser(username)
	if user == nil {
		return "", fmt.Errorf("user config not found")
	}
	return user.ConfigPath, nil
}

func (h *Handler) handleListServices(w http.ResponseWriter, r *http.Request, username string) {
	user := h.Registry.GetUser(username)
	if user == nil {
		writeJSON(w, 200, map[string]interface{}{"services": []interface{}{}, "writable": false})
		return
	}

	writable := isWritable(user.ConfigPath)
	writeJSON(w, 200, map[string]interface{}{
		"services": user.Config.Services,
		"writable": writable,
	})
}

func (h *Handler) handleAddService(w http.ResponseWriter, r *http.Request, username string) {
	var body addServiceBody
	if err := parseBody(r, &body); err != nil {
		writeBodyError(w, err)
		return
	}

	// Reject empty names and oversized fields so a stray request cannot
	// create a nonsense "service" card or bloat the dashboard page.
	name := strings.TrimSpace(body.Name)
	if name == "" {
		writeJSON(w, 400, map[string]string{"error": "name is required"})
		return
	}
	if len(name) > 200 || len(body.Description) > 500 || len(body.Category) > 100 {
		writeJSON(w, 400, map[string]string{"error": "field too long (name ≤ 200, description ≤ 500, category ≤ 100 chars)"})
		return
	}

	configPath, err := h.getConfigPath(username)
	if err != nil {
		writeJSON(w, 404, map[string]string{"error": err.Error()})
		return
	}
	if !isWritable(configPath) {
		writeJSON(w, 403, map[string]string{"error": "config is not writable"})
		return
	}

	// WebSocket defaults to true unless explicitly disabled.
	ws := true
	if body.WebSocket != nil {
		ws = *body.WebSocket
	}

	svc := config.ServiceConfig{
		ID:          config.SlugifyName(name),
		Name:        name,
		Description: body.Description,
		Host:        body.Host,
		Port:        body.Port,
		BackendPath: body.BackendPath,
		WebSocket:   ws,
		Category:    body.Category,
		BWLimit:     body.BWLimit,
	}
	if body.Path != "" {
		svc.Path = config.NormalizePath(body.Path)
	}
	// An empty Path means config.AddService auto-generates a unique one from
	// the (also unique-ified) ID.

	added, err := config.AddService(configPath, svc)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}

	h.Registry.Reload()
	writeJSON(w, 201, map[string]interface{}{"service": added})
}

func (h *Handler) handleUpdateLayout(w http.ResponseWriter, r *http.Request, username string) {
	var body layoutBody
	if err := parseBody(r, &body); err != nil {
		writeBodyError(w, err)
		return
	}

	configPath, err := h.getConfigPath(username)
	if err != nil {
		writeJSON(w, 404, map[string]string{"error": err.Error()})
		return
	}
	if !isWritable(configPath) {
		writeJSON(w, 403, map[string]string{"error": "config is not writable"})
		return
	}

	items := make([]config.LayoutItem, len(body.Items))
	for i, item := range body.Items {
		items[i] = config.LayoutItem{
			ID:       item.ID,
			Order:    item.Order,
			Category: item.Category,
		}
	}

	if err := config.UpdateServicesLayout(configPath, items); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}

	h.Registry.Reload()
	user := h.Registry.GetUser(username)
	services := []config.ServiceConfig{}
	if user != nil {
		services = user.Config.Services
	}
	writeJSON(w, 200, map[string]interface{}{"services": services})
}

func (h *Handler) handleDeleteService(w http.ResponseWriter, username, id string) {
	configPath, err := h.getConfigPath(username)
	if err != nil {
		writeJSON(w, 404, map[string]string{"error": err.Error()})
		return
	}
	if !isWritable(configPath) {
		writeJSON(w, 403, map[string]string{"error": "config is not writable"})
		return
	}

	if err := config.RemoveService(configPath, id); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}

	h.Registry.Reload()
	writeJSON(w, 200, map[string]string{"ok": "true"})
}

func (h *Handler) handleUpdateService(w http.ResponseWriter, r *http.Request, username, id string) {
	var body updateBody
	if err := parseBody(r, &body); err != nil {
		writeBodyError(w, err)
		return
	}

	// A provided name must be non-empty and bounded (mirrors handleAddService).
	if body.Name != nil {
		name := strings.TrimSpace(*body.Name)
		if name == "" {
			writeJSON(w, 400, map[string]string{"error": "name cannot be empty"})
			return
		}
		if len(name) > 200 {
			writeJSON(w, 400, map[string]string{"error": "name too long (≤ 200 chars)"})
			return
		}
	}
	// Description/category bounds apply even when name is not being changed.
	if (body.Description != nil && len(*body.Description) > 500) || (body.Category != nil && len(*body.Category) > 100) {
		writeJSON(w, 400, map[string]string{"error": "field too long (description ≤ 500, category ≤ 100 chars)"})
		return
	}

	configPath, err := h.getConfigPath(username)
	if err != nil {
		writeJSON(w, 404, map[string]string{"error": err.Error()})
		return
	}
	if !isWritable(configPath) {
		writeJSON(w, 403, map[string]string{"error": "config is not writable"})
		return
	}

	update := config.ServiceUpdate{
		Name:        body.Name,
		Description: body.Description,
		Host:        body.Host,
		Port:        body.Port,
		Path:        body.Path,
		BackendPath: body.BackendPath,
		WebSocket:   body.WebSocket,
		Category:    body.Category,
		BWLimit:     body.BWLimit,
	}

	if err := config.UpdateService(configPath, id, update); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}

	h.Registry.Reload()
	user := h.Registry.GetUser(username)
	var updated *config.ServiceConfig
	if user != nil {
		for _, s := range user.Config.Services {
			if s.ID == id {
				updated = &s
				break
			}
		}
	}
	writeJSON(w, 200, map[string]interface{}{"service": updated})
}

// Request body types

type addServiceBody struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Host        string `json:"host,omitempty"`
	Port        int    `json:"port"`
	Path        string `json:"path,omitempty"`
	BackendPath string `json:"backend_path,omitempty"`
	WebSocket   *bool  `json:"websocket,omitempty"`
	Category    string `json:"category,omitempty"`
	BWLimit     int64  `json:"bwlimit,omitempty"`
}

type layoutBody struct {
	Items []layoutItemBody `json:"items"`
}

type layoutItemBody struct {
	ID       string `json:"id"`
	Order    int    `json:"order"`
	Category string `json:"category,omitempty"`
}

type updateBody struct {
	Name        *string `json:"name,omitempty"`
	Description *string `json:"description,omitempty"`
	Host        *string `json:"host,omitempty"`
	Port        *int    `json:"port,omitempty"`
	Path        *string `json:"path,omitempty"`
	BackendPath *string `json:"backend_path,omitempty"`
	WebSocket   *bool   `json:"websocket,omitempty"`
	Category    *string `json:"category,omitempty"`
	BWLimit     *int64  `json:"bwlimit,omitempty"`
}

// Helpers

func writeJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
}

// maxBodySize caps JSON request bodies. Bodies larger than this are rejected
// with 413 instead of being silently truncated mid-JSON.
const maxBodySize = 1 << 16 // 64KB

var errBodyTooLarge = fmt.Errorf("request body too large (max 64KB)")

func parseBody(r *http.Request, v interface{}) error {
	if r.Body == nil {
		return fmt.Errorf("missing body")
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxBodySize+1))
	if err != nil {
		return fmt.Errorf("read body: %w", err)
	}
	if len(data) > maxBodySize {
		return errBodyTooLarge
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	// UseNumber keeps large integer parameters exact. A tool's `int` input may
	// legitimately carry a database id or a genomic coordinate; float64 silently
	// rounds anything above 2^53.
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	return nil
}

// writeBodyError maps a parseBody error to the right HTTP status: 413 for
// oversized bodies, 400 otherwise.
func writeBodyError(w http.ResponseWriter, err error) {
	if errors.Is(err, errBodyTooLarge) {
		writeJSON(w, 413, map[string]string{"error": "request body too large"})
		return
	}
	writeJSON(w, 400, map[string]string{"error": err.Error()})
}

func isWritable(path string) bool {
	return config.IsWritable(path)
}
