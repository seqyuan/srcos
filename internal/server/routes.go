package server

import (
	"context"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/seqyuan/srcos/internal/config"
	"github.com/seqyuan/srcos/internal/flowrun"
	"github.com/seqyuan/srcos/internal/grant"
	"github.com/seqyuan/srcos/internal/route"
	"github.com/seqyuan/srcos/internal/runtime"
	"github.com/seqyuan/srcos/internal/tool"
	"github.com/seqyuan/srcos/internal/web"
)

// This file is the proxy layer's half of ADR-003/ADR-019's division of labour:
// the orchestration layer publishes endpoints, the proxy layer reads them. They
// meet in the routing table and nowhere else — nothing here starts, stops or
// inspects a container, and nothing in package runtime knows HTTP exists.
//
// The table is a *cache*, not a source of truth: instance records on disk are
// the truth (AGENTS.md: 文件系统即数据库), and `svc start` runs in a different
// process than the gateway. So the table is rebuilt from the records at startup
// and on every scan tick, and a lookup that misses does one targeted record
// load before giving up — which is what makes a service started a second ago
// reachable now, without polling faster than the scan loop.

// reconcile brings the instance records and the routing table in line with
// reality at startup.
//
// A gateway restart must not take every running service offline: the records
// say what was running, the backends can say whether it still is, and only
// Reconcile can tell the two apart. Without a supervisor runner there is
// nothing to probe with, so this degrades to publishing what the records claim
// (which is what a read-only deployment can honestly do).
// reconcileFlowRuns marks flow runs whose owner process died as interrupted.
//
// A flow scheduler is a goroutine in the process that ran it. If that process
// is gone, the record on disk still says `running` while nothing will ever
// advance it. The gateway owns the restart boundary, so it settles those
// records; `flow resume` is the explicit way to continue the work.
func (s *Server) reconcileFlowRuns() {
	if s.registry == nil {
		return
	}
	dataDir := config.DataDir(config.DirOf(s.registry))
	for _, u := range s.registry.ListUsers() {
		ids, err := flowrun.ReconcileInterrupted(dataDir, u.Username)
		if err != nil {
			log.Printf("[srcos] flow run reconcile for %s: %v", u.Username, err)
			continue
		}
		for _, id := range ids {
			log.Printf("[srcos] flow run %s: its owner is gone; marked interrupted", id)
		}
	}
}

func (s *Server) reconcile() {
	if s.runner != nil {
		adopted, orphaned, err := s.runner.Reconcile(context.Background())
		if err != nil {
			log.Printf("[srcos] reconcile: %v", err)
		}
		if len(adopted) > 0 || len(orphaned) > 0 {
			log.Printf("[srcos] reconcile: adopted %d %v, orphaned %d %v", len(adopted), adopted, len(orphaned), orphaned)
		}
	}
	s.syncRoutes()
	s.sweepInstanceCredentials()
}

// sweepInstanceCredentials revokes instance credentials whose instance is gone
// (A1).
//
// A crash deletes nothing, so without this "the credential's lifetime is the
// instance's" would quietly stop being true. Explicit stops already revoke on
// the way out; this is the backstop for the way that has no way out.
func (s *Server) sweepInstanceCredentials() {
	if s.runtimeTokens == nil {
		return
	}
	tokens := s.runtimeTokens.InstanceTokens()
	if len(tokens) == 0 {
		return
	}
	live := map[string]bool{}
	if insts, err := runtime.ListInstances(config.DirOf(s.registry)); err == nil {
		for _, inst := range insts {
			if !inst.State.Terminal() {
				live[inst.ID] = true
			}
		}
	}
	for _, t := range tokens {
		if live[t.Instance] {
			continue
		}
		if _, err := s.runtimeTokens.RevokeInstance(t.Instance); err != nil {
			log.Printf("[srcos] instance credential sweep: %v", err)
			continue
		}
		// The credential is revoked; its file is dead weight. Use the same
		// per-instance path as mint, never a shared one (a user may host
		// several agent services at once).
		_ = os.Remove(config.InstanceTokenPath(config.DirOf(s.registry), t.Instance))
		log.Printf("[srcos] revoked the credential of dead instance %s", t.Instance)
	}
}

// listInstances is the record snapshot the scan tick shares with every
// lifecycle consumer.
//
// The tick's result is also published to the snapshot /-/metrics reads: a tick
// wants a fresh listing, and doing it here means one scan serves both the
// lifecycle work and any number of concurrent scrapes.
//
// A read failure is logged and yields ok=false: the tick is best-effort, and
// one failed listing must not read as "nothing is live" (which would drop every
// route). The next tick retries.
func (s *Server) listInstances() ([]*runtime.Instance, bool) {
	insts, _, err := s.instances.refresh()
	if err != nil {
		log.Printf("[srcos] list instances: %v", err)
		return nil, false
	}
	return insts, true
}

// reconcileTasks settles task records whose process is gone.
//
// It runs on every scan tick, not only at startup: a restart normally happens
// while the task is still running (systemd owns the process, not the gateway),
// so the moment the truth becomes knowable is when that process dies — possibly
// minutes after the gateway came back.
func (s *Server) reconcileTasks(insts []*runtime.Instance) {
	if s.runner == nil {
		return
	}
	adopted, settled, err := s.runner.ReconcileTasks(context.Background(), insts)
	if err != nil {
		log.Printf("[srcos] tasks reconcile: %v", err)
	}
	if len(adopted) > 0 {
		log.Printf("[srcos] tasks reconcile: %d still running %v", len(adopted), adopted)
	}
	// Report the state the record actually ended in: a backend that records its
	// own verdict (systemd) settles with the real outcome, and saying "no
	// verdict" for those would be its own small lie.
	for _, id := range settled {
		rec, err := runtime.LoadInstance(runtime.InstancePath(config.DirOf(s.registry), id))
		switch {
		case err != nil:
			log.Printf("[srcos] tasks reconcile: settled %s", id)
		case rec.Error != "":
			log.Printf("[srcos] tasks reconcile: settled %s as %s (%s)", id, rec.State, rec.Error)
		default:
			log.Printf("[srcos] tasks reconcile: settled %s as %s (exit %d)", id, rec.State, rec.ExitCode)
		}
	}
}

// reconcileServices settles service records whose process is definitively gone.
//
// reconcile (the startup pass) decides adopt-vs-orphan once; without this, a
// service that dies *after* startup — a crashed unit whose restart budget is
// spent, a backend that exited cleanly under `restart: on-failure` — would keep
// saying "running" and keep a route to a port nothing listens on, while every
// request got a 502. Running the strict liveness check on the scan tick is
// what makes the record honest for the life of the gateway, not just at boot.
func (s *Server) reconcileServices(insts []*runtime.Instance) {
	if s.runner == nil {
		return
	}
	orphaned, err := s.runner.ReconcileServices(context.Background(), insts)
	if err != nil {
		log.Printf("[srcos] services reconcile: %v", err)
	}
	if len(orphaned) == 0 {
		return
	}
	for _, id := range orphaned {
		log.Printf("[srcos] services reconcile: settled %s as stopped (the process is gone)", id)
	}
	// Drop the routes immediately rather than waiting a tick: the record is no
	// longer routable, and a stale entry keeps sending traffic at a dead port.
	s.syncRoutes()
}

// reloadPolicyIfChanged re-reads grants.yaml when its modification time moved.
//
// It exists so the two ways an operator edits authorization behave the same:
// through the console (mutated in place, effective immediately) and by hand
// (`vim config/grants.yaml`, which used to need a restart). The reload replaces
// the live policy's contents in place, so every holder keeps working.
func (s *Server) reloadPolicyIfChanged() {
	policy, ok := s.grants.(*grant.Policy)
	if !ok || s.grantsPath == "" {
		return
	}
	info, err := os.Stat(s.grantsPath)
	if err != nil {
		return
	}
	s.policyMu.Lock()
	defer s.policyMu.Unlock()
	if !info.ModTime().After(s.policyMtime) {
		return
	}
	fresh, err := grant.Load(s.grantsPath)
	if err != nil {
		log.Printf("[srcos] grants.yaml: %v (keeping the policy in memory)", err)
		// Remember the attempt so a broken file is reported once, not on every
		// scan tick.
		s.policyMtime = info.ModTime()
		return
	}
	s.policyMtime = info.ModTime()
	policy.ReplaceWith(fresh)
	log.Printf("[srcos] authorization policy reloaded from %s (admins %v, %d grant(s))",
		s.grantsPath, fresh.Admins, len(fresh.Grants))
}

// reapServices enforces the lifecycle ceilings once and reports what it stopped
// (each entry names the reason).
//
// The reaper stops services that exceeded maxLifetime or sat idle past idleTTL;
// "idle" is decided from the proxy's own observations plus (for an open
// WebSocket) the live connection count, so a service someone is working in is
// never reclaimed, however quiet it looks. A maxLifetime ceiling is not
// negotiable: it is the tool author's statement of how long a run may take.
func (s *Server) reapServices(insts []*runtime.Instance) []string {
	if s.reaper == nil {
		return nil
	}
	stopped, err := s.reaper.Sweep(context.Background(), time.Now(), insts)
	if err != nil {
		log.Printf("[srcos] reap: %v", err)
	}
	for _, id := range stopped {
		log.Printf("[srcos] reaped %s", id)
	}
	if len(stopped) > 0 {
		s.syncRoutes()
	}
	return stopped
}

// renewServices pushes out scheduler-imposed walltimes on live services
// (SGE's h_rt) so a long-running service is not killed by the scheduler while
// the platform still wants it (ADR-015).
func (s *Server) renewServices(insts []*runtime.Instance) {
	if s.runner == nil {
		return
	}
	renewed, err := s.runner.RenewServices(context.Background(), insts)
	if err != nil {
		log.Printf("[srcos] renew: %v", err)
	}
	for _, id := range renewed {
		log.Printf("[srcos] renewed %s", id)
	}
}

// warnExpiringLeases records a warning for services close to their scheduler
// ceiling (SGE's h_rt) that renewal has not moved, so the operator gets advance
// notice instead of a service that vanishes.
func (s *Server) warnExpiringLeases(insts []*runtime.Instance) {
	if s.runner == nil {
		return
	}
	warnings, err := s.runner.WarnExpiringLeases(context.Background(), insts)
	if err != nil {
		log.Printf("[srcos] lease warning: %v", err)
	}
	for _, w := range warnings {
		log.Printf("[srcos] lease expiring for %s: %s", w.InstanceID, w.Reason)
	}
}

// syncRoutes rebuilds the dynamic routing table from the instance records.
//
// It lists for itself: the callers that use this form (the startup reconcile,
// and the sync just after a settlement) have written a record and need the
// freshest state, not the tick's snapshot. The scan tick calls syncRoutesFrom
// with the snapshot it already holds.
func (s *Server) syncRoutes() {
	if s.routes == nil {
		return
	}
	insts, err := runtime.ListInstances(config.DirOf(s.registry))
	if err != nil {
		log.Printf("[srcos] routes: %v", err)
		return
	}
	s.syncRoutesFrom(insts)
}

// syncRoutesFrom rebuilds the routing table from a record snapshot.
//
// Two directions matter equally: a live service must become reachable, and a
// service that stopped (or died) must stop being reachable. A stale entry is
// worse than a missing one: it keeps sending traffic to a loopback port the OS
// may have handed to something else entirely.
func (s *Server) syncRoutesFrom(insts []*runtime.Instance) {
	if s.routes == nil {
		return
	}
	live := map[string]bool{}
	for _, inst := range insts {
		var fallback *runtime.IngressRoute
		if !inst.Ingress.Configured && s.toolsDir != "" {
			// A record written before ingress settings were persisted: recover
			// them from the tool package. New records carry them themselves, so
			// the common path does not read a manifest per instance per tick.
			if t, err := tool.Find(s.toolsDir, inst.Tool); err == nil {
				ing := runtime.IngressForTool(t)
				fallback = &ing
			}
		}
		e, ok := routeEntryFrom(inst, fallback)
		if !ok {
			continue
		}
		if err := s.routes.Put(e); err != nil {
			// A record we cannot route is a configuration problem, not a
			// request problem: report it and keep serving the rest.
			log.Printf("[srcos] routes: instance %s: %v", inst.ID, err)
			continue
		}
		live[route.Key(e.User, e.Tool)] = true
	}

	// Drop entries whose instance is gone or no longer serving. Deleting by
	// instance id (not by key) keeps the ownership fence: a successor's route
	// is never removed by the reaper of its predecessor.
	for _, e := range s.routes.List() {
		if !live[route.Key(e.User, e.Tool)] {
			s.routes.DeleteInstance(e.User, e.Tool, e.InstanceID)
		}
	}
}

// routeEntryFrom renders an instance record as a route, or reports that it is
// not routable (a task, or a service that is not serving).
//
// The frontend path is *derived* (user + tool), never read from the record: a
// hand-edited file must not be able to move a service to another user's URL
// space, which is where the route cookies and the <base> rewriting point.
func routeEntryFrom(inst *runtime.Instance, fallback *runtime.IngressRoute) (route.Entry, bool) {
	if inst.Kind != string(tool.KindService) {
		return route.Entry{}, false
	}
	if inst.State != runtime.StateRunning && inst.State != runtime.StateIdle {
		return route.Entry{}, false
	}
	target, err := route.ParseTarget(inst.Endpoint)
	if err != nil {
		return route.Entry{}, false
	}
	ing := inst.Ingress
	if !ing.Configured && fallback != nil {
		ing = *fallback
	}
	ws := true
	if ing.WebSocket != nil {
		ws = *ing.WebSocket
	}
	return route.Entry{
		User:       inst.User,
		Tool:       inst.Tool,
		InstanceID: inst.ID,
		Path:       route.DefaultPath(inst.User, inst.Tool),
		Target:     target,
		// Service instances are proxied with WebSocket support unless the tool
		// explicitly turned it off (the default is on: an app server usually
		// needs it). The value now comes from the record, not a hardcoded true,
		// so a scan tick cannot re-enable an upgrade the tool disabled.
		WebSocket:   ws,
		BWLimit:     ing.BWLimit,
		BackendPath: ing.BackendPath,
		State:       string(inst.State),
	}, true
}

// publishInstanceRoute loads one instance record and publishes its route.
//
// This is the cache-miss path: `srcos svc start` runs in another process, so
// the gateway learns about a new service either from the scan tick or from
// here. One targeted load (a stat plus a small YAML parse) is cheaper than
// scanning on every request, and it removes the "I just started it and the link
// 404s" window entirely.
func (s *Server) publishInstanceRoute(user, toolID string) (route.Entry, bool) {
	inst, err := runtime.LoadInstance(runtime.InstancePath(config.DirOf(s.registry), runtime.InstanceID(user, toolID, "")))
	if err != nil {
		return route.Entry{}, false
	}
	var fallback *runtime.IngressRoute
	if !inst.Ingress.Configured && s.toolsDir != "" {
		if t, terr := tool.Find(s.toolsDir, inst.Tool); terr == nil {
			ing := runtime.IngressForTool(t)
			fallback = &ing
		}
	}
	e, ok := routeEntryFrom(inst, fallback)
	if !ok {
		return route.Entry{}, false
	}
	if err := s.routes.Put(e); err != nil {
		log.Printf("[srcos] routes: instance %s: %v", inst.ID, err)
		return route.Entry{}, false
	}
	return e, true
}

// instanceMatch resolves an instance-backed service from a /proxy/<user>/<tool>
// path, returning the static-card shape the rest of the proxy pipeline takes.
//
// A path naming another user never matches: the table is keyed by (user, tool)
// and the request's user segment must be the authenticated one.
func (s *Server) instanceMatch(requestPath, sessionUser string) *config.ServiceMatch {
	if s.routes == nil {
		return nil
	}
	user := config.UsernameFromProxyPath(requestPath)
	if user == "" || user != sessionUser {
		return nil
	}
	toolID := toolFromProxyPath(requestPath, user)
	if toolID == "" {
		return nil
	}
	rest := strings.TrimPrefix(requestPath, "/proxy/"+user+"/")

	e, ok := s.routes.Get(user, toolID)
	if !ok {
		e, ok = s.publishInstanceRoute(user, toolID)
		if !ok {
			return nil
		}
	}

	remaining := rest[len(toolID):]
	if remaining == "" {
		remaining = "/"
	}
	return &config.ServiceMatch{
		Username:      user,
		Service:       serviceForEntry(e),
		RemainingPath: remaining,
	}
}

// serviceForEntry renders a route in the shape the forwarding pipeline takes.
//
// Instance-backed and card-backed services therefore share one path through the
// proxy: base rewriting, route cookies, WebSocket support and bandwidth limits
// are written once and apply to both.
func serviceForEntry(e route.Entry) *config.ServiceConfig {
	return &config.ServiceConfig{
		ID:          e.Tool,
		Name:        e.Tool,
		Host:        e.Target.Host,
		Port:        e.Target.Port,
		Path:        strings.TrimPrefix(e.Path, "/proxy/"+e.User),
		WebSocket:   e.WebSocket,
		BWLimit:     e.BWLimit,
		BackendPath: e.BackendPath,
	}
}

// serviceActivityHeader explains the file to whoever opens it.
const serviceActivityHeader = "# SRCOS 服务实例活跃时间（运行态，由网关写入）\n" +
	"# 记录每个实例最近一次被访问的时间；`svc reap`（在网关或 CLI 里）读它判断 idleTTL。\n" +
	"# 与实例记录分开：记录由启动/停止它的人写（可能是另一个进程），\n" +
	"# 而心跳若改写记录，可能用陈旧的 running 覆盖掉一次状态变更。\n" +
	"# 按实例降频（首次访问即时落盘），崩溃最多丢掉最后 30 秒。\n\n"

// toolFromProxyPath extracts the tool segment of /proxy/<user>/<tool>/...
// ("" for any other shape, including the legacy /proxy<path> form).
func toolFromProxyPath(requestPath, username string) string {
	rest, ok := strings.CutPrefix(requestPath, "/proxy/"+username+"/")
	if !ok || rest == "" {
		return ""
	}
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		rest = rest[:i]
	}
	return rest
}

// serveInstanceStatus explains why a service instance is not serving.
//
// A request that reaches no route because its instance is still coming up (or
// has died) deserves better than a bare 404: "it is starting, here is what it
// has printed so far" is the difference between a platform and a port
// forwarder. A failure gets the reason instead of a 502 with no explanation.
//
// It answers for the explicit /proxy/<user>/<tool>/... path only, and only with
// a page when the client asked for HTML: a program gets the honest status code
// and one line of text, because an SPA's fetch of a JSON endpoint must not be
// handed a progress page.
func (s *Server) serveInstanceStatus(w http.ResponseWriter, r *http.Request, username, toolID string) bool {
	configDir := config.DirOf(s.registry)
	inst, err := runtime.LoadInstance(runtime.InstancePath(configDir, runtime.InstanceID(username, toolID, "")))
	if err != nil {
		return false // no such instance: not this page's business
	}
	// A running instance that reached no route has a broken endpoint or an
	// unpublished route; the outcome is a 404 either way, and inventing a page
	// for it would hide the problem.
	if inst.State == runtime.StateRunning || inst.State == runtime.StateIdle {
		return false
	}

	transient := inst.State == runtime.StateStarting || inst.State == runtime.StatePending ||
		inst.State == runtime.StateSubmitted || inst.State == runtime.StateStopping

	status := http.StatusBadGateway
	retryAfter := 0
	headline := "this service instance is not running"
	if transient {
		status = http.StatusServiceUnavailable
		retryAfter = 3
		headline = "this service instance is starting"
	}
	if inst.Error != "" {
		headline = inst.Error
	} else {
		headline = "state: " + string(inst.State)
	}
	w.Header().Set("Cache-Control", "no-store")
	if retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	}
	if !wantsHTML(r) {
		http.Error(w, headline, status)
		return true
	}

	st := web.ServiceStatus{
		User:      username,
		Instance:  inst.ID,
		Tool:      inst.Tool,
		State:     string(inst.State),
		Error:     inst.Error,
		Endpoint:  inst.Endpoint,
		StartedAt: inst.StartedAt.Local().Format("2006-01-02 15:04:05"),
		Retry:     retryAfter,
	}
	// The log is SRCOS's own copy of what the tool printed; it is the only way
	// to see *why* a start is slow or a service died.
	if tail, err := s.reader().Logs(username, inst.ID, 60); err == nil {
		st.Log = tail
	}
	sendHTML(w, status, web.ServiceStatusPage(s.siteTitle, st))
	return true
}

// wantsHTML reports whether a client is asking for a page (a browser
// navigation) rather than data.
func wantsHTML(r *http.Request) bool {
	return r.Method == http.MethodGet && strings.Contains(r.Header.Get("Accept"), "text/html")
}

// touchActivity records that an instance was used and returns its instance id
// ("" for a static card).
//
// Only instance-backed routes are tracked: SRCOS does not manage a static
// card's lifetime, so it has no reason to know when one was visited.
func (s *Server) touchActivity(username string, svc *config.ServiceConfig) string {
	if s.serviceActivity == nil || username == "" || svc == nil || s.routes == nil {
		return ""
	}
	e, ok := s.routes.Get(username, svc.ID)
	if !ok {
		return ""
	}
	if err := s.serviceActivity.Touch(e.InstanceID, time.Now()); err != nil {
		// A failed heartbeat must never fail the request it describes.
		log.Printf("[srcos] activity: %v", err)
	}
	return e.InstanceID
}

// dropDeadRoute removes a route whose target just refused a connection.
//
// The table is a cache of the records, so a service stopped by another process
// stays in it until the next scan tick — and every request in between would
// dial a port that is gone. Dropping the entry on the failure turns that into
// one 502 followed by the truth (the record says stopped, so the next request
// is a 404), while a service that is merely restarting is republished on the
// next miss, because its record still says running.
func (s *Server) dropDeadRoute(username string, svc *config.ServiceConfig) {
	if s.routes == nil || username == "" || svc == nil {
		return
	}
	e, ok := s.routes.Get(username, svc.ID)
	if !ok {
		return // a static card, or already dropped
	}
	// Only drop the entry we actually tried to dial: a successor instance on a
	// new port must keep its route.
	if e.Target.Host != svc.Host || e.Target.Port != svc.Port {
		return
	}
	if s.routes.DeleteInstance(e.User, e.Tool, e.InstanceID) {
		log.Printf("[srcos] routes: dropped %s (%s) after a failed dial: the instance is gone or stopping",
			e.InstanceID, e.Path)
	}
}

// barePathRoute resolves a bare gateway path (e.g. /websvc/index.html) to an
// instance-backed service, so an instance is reachable by its own short URL the
// same way a static card is. It returns the canonical /proxy/... redirect
// target.
//
// This is the instance half of redirectBareService: a user should not have to
// remember which kind of service they are looking at.
func (s *Server) barePathRoute(requestPath, username string) (string, bool) {
	if s.routes == nil {
		return "", false
	}
	rest := strings.TrimPrefix(requestPath, "/")
	if rest == "" {
		return "", false
	}
	toolID := rest
	tail := ""
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		toolID, tail = rest[:i], rest[i:]
	}
	if toolID == "" {
		return "", false
	}
	if _, ok := s.routes.Get(username, toolID); !ok {
		if _, ok := s.publishInstanceRoute(username, toolID); !ok {
			return "", false
		}
	}
	return route.DefaultPath(username, toolID) + tail, true
}

// matchRouteForUser maps a path (a Referer, or a route cookie) to the backend
// that should serve it: a live instance first, then a static card.
//
// Instances come first because they are live, while a card is a hand-written
// pointer that may name a port nothing listens on any more. That is also what
// package route documents ("the proxy reads it before falling back to the
// static card list").
func (s *Server) matchRouteForUser(path, username string) *config.ServiceMatch {
	if m := s.instanceMatch(path, username); m != nil {
		return m
	}
	match := s.registry.FindService(path)
	if match == nil {
		match = s.registry.FindLegacyService(path, username)
	}
	if match == nil {
		return nil
	}
	if pathUser := config.UsernameFromProxyPath(path); pathUser != "" && pathUser != username {
		return nil
	}
	return match
}
