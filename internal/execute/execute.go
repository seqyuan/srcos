// Package execute is the write path: the operations that make the platform do
// something — submit a run, cancel one, run a flow.
//
// It exists for the same reason package inspect does: two front-ends need the
// same answers (ADR-018). The REST API and the MCP server must not each decide
// what a valid submission is, when a quota is exceeded, or which tool a
// credential may drive; a second implementation would drift, and the drift
// would be a security bug here (one front-end checking the submit allowlist and
// the other not).
//
// The authorization model it enforces is two-dimensional (ADR-019 phase 2,
// roadmap §8 #9):
//
//   - **by user** — the owner's Grant policy decides which tools exist for
//     them, and their aggregate quota still applies. A token can never widen
//     this (ADR-019's subset rule).
//   - **by tool** — an agent token may carry a submit allowlist; a tool outside
//     it is refused even when the user is granted that tool.
//
// Validation, quotas and the job drop-box are therefore decided in exactly one
// place, and the front-ends only spell the answer (HTTP status / JSON-RPC).
package execute

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/seqyuan/srcos/internal/agenttoken"
	"github.com/seqyuan/srcos/internal/audit"
	"github.com/seqyuan/srcos/internal/config"
	"github.com/seqyuan/srcos/internal/environment"
	"github.com/seqyuan/srcos/internal/flow"
	"github.com/seqyuan/srcos/internal/flowrun"
	"github.com/seqyuan/srcos/internal/grant"
	"github.com/seqyuan/srcos/internal/inspect"
	"github.com/seqyuan/srcos/internal/job"
	"github.com/seqyuan/srcos/internal/runtime"
	"github.com/seqyuan/srcos/internal/runtime/sge"
	"github.com/seqyuan/srcos/internal/safefs"
	"github.com/seqyuan/srcos/internal/storage"
	"github.com/seqyuan/srcos/internal/tool"
)

// Error classes, mirroring inspect's: the front-ends map them onto their own
// vocabulary, and the classification is decided here so the two cannot
// disagree about what "not found" means.
var (
	// ErrNotFound: the thing does not exist, or the caller may not know that it
	// does (unknown and unauthorized stay one class, as on the read side).
	ErrNotFound = errors.New("not found")
	// ErrForbidden: the caller is known and this is refused (no submit scope, a
	// tool outside the allowlist, a quota exceeded, a tool not granted).
	ErrForbidden = errors.New("not permitted")
	// ErrBadRequest: the request is wrong (missing argument, a tool that is a
	// service, a job that fails the tool's own interface).
	ErrBadRequest = errors.New("invalid request")
	// ErrUnavailable: this deployment has no such subsystem (no tool directory,
	// no flow directory, no runner).
	ErrUnavailable = errors.New("not configured on this host")
	// ErrConflict: the request is well-formed but a live instance is running a
	// different submission and the caller did not ask to replace it (ADR-033).
	ErrConflict = errors.New("conflict")
)

// Grants is the authorization policy as the write path needs it: "may this user
// use this tool" and "how much may they take".
type Grants interface {
	Allowed(username, toolID string) bool
	QuotaFor(username, toolID string) grant.Quota
}

// Options wires a controller to one deployment.
//
// Every field is optional except the directories: a nil Grants means
// authorization is not wired (single-user deployment), and a nil Storages means
// tools declaring requires_storages fail loudly rather than silently.
type Options struct {
	// ConfigDir holds runtime state (data/instances, data/ws, the job drop-box).
	ConfigDir string
	// ToolsDir is the tool package root. Empty disables every operation.
	ToolsDir string
	// FlowsDir is the flow package root. Empty disables run_flow.
	FlowsDir string
	// Storages is the StorageProvider the runtime mounts.
	Storages storage.Provider
	// Environments resolves a tool's `environment:` to a host prefix and its
	// variables (config/environments.yaml).
	Environments environment.Provider
	// Grants is the policy. Nil means every tool is usable.
	Grants Grants
	// Supervisor stops instances: the gateway's own runner, which owns the
	// routing table and the port pool, so a cancel withdraws the route and
	// releases the port instead of leaving them to the next scan tick. Nil
	// falls back to a per-user runner (correct, just less tidy for services).
	Supervisor *runtime.Runner
	// NewRunner builds the runner that *starts* a unit for one user. Nil builds
	// the default local-backend runner.
	NewRunner func(user string) (*runtime.Runner, error)
	// Audit is the structured record of who did what (internal/audit). Nil is a
	// valid no-op, which is what a test or a single-user deployment wants.
	Audit *audit.Recorder
}

// Controller performs the write operations.
type Controller struct {
	opts   Options
	reader *inspect.Reader

	// mu serializes the quota check with the drop-box write. Without it a burst
	// of submissions each reads the same "nothing running yet" and all pass a
	// quota meant to admit one.
	mu sync.Mutex

	// quotaMu guards reserved, the in-process reservations that make "check
	// quota, then start" atomic across the queue, services and flows. A
	// reservation covers the window before the instance record is visible; the
	// record itself is the authority after that. mu and quotaMu have a single
	// lock order: mu -> quotaMu (never the reverse).
	quotaMu  sync.Mutex
	reserved map[string]map[*quotaReservation]struct{}
	// wake tells the task queue that work is waiting. Set by NewQueue; nil in a
	// deployment that does not drain (the CLI, tests), where a submission simply
	// waits for whoever reads the drop-box.
	wake func()
}

// New builds a controller.
func New(opts Options) *Controller {
	return &Controller{
		opts: opts,
		reader: &inspect.Reader{
			ConfigDir: opts.ConfigDir,
			ToolsDir:  opts.ToolsDir,
			Storages:  opts.Storages,
			Grants:    grantsFor(opts.Grants),
		},
		reserved: map[string]map[*quotaReservation]struct{}{},
	}
}

// grantsFor narrows the policy to what the read side needs (it only asks
// "allowed"); keeping one object means the two cannot diverge.
func grantsFor(g Grants) inspect.Grants {
	if g == nil {
		return nil
	}
	return g
}

// ─────────────────────────────────────────────────────────────────────────
// submit
// ─────────────────────────────────────────────────────────────────────────

// SubmitRequest is one submission: the job.json fields plus addressing.
type SubmitRequest struct {
	Tool      string            `json:"tool"`
	Name      string            `json:"name"`
	Params    map[string]any    `json:"params"`
	Resources *tool.Resources   `json:"resources"`
	Outputs   []string          `json:"outputs"`
	Tags      map[string]string `json:"tags"`
	// IdempotencyKey, when set, pins this submission to one job directory: a
	// retry with the same key returns the first submission's outcome instead of
	// starting a second run. It is namespaced by (user, tool), and a *different*
	// attempt needs a different key — the key means "this exact request".
	IdempotencyKey string `json:"idempotencyKey,omitempty"`
	// RerunOf, when set, is the instance this submission repeats (ADR-030).
	// It is an audit fact only: it never relaxes validation, and the params
	// come from the caller (the rerun path reads them from the platform record).
	RerunOf string `json:"-"`
}

// SubmitResult is what a caller gets back. The instance is queued at this
// point: the gateway's task loop starts it within moments (or at startup, if
// SRCOS was down when it was submitted).
type SubmitResult struct {
	JobID string `json:"jobId"`
	Dir   string `json:"dir"`
	Tool  string `json:"tool"`
	// InstanceID is the queued run's id, to poll with srcos_task_status / GET
	// /api/jobs/<id>/logs.
	InstanceID string `json:"instanceId,omitempty"`
	State      string `json:"state,omitempty"`
}

// Submit validates a job against its tool, checks the quota, and drops it into
// the queue — where the gateway's task loop picks it up and runs it.
//
// The queue is the same drop-box `srcos job submit` writes to (ADR-004: 目录即
// 队列), so a run submitted by an agent is an ordinary task with an ordinary
// record, log and artifacts.
func (c *Controller) Submit(ident agenttoken.Identity, req SubmitRequest) (res *SubmitResult, err error) {
	toolID := strings.TrimSpace(req.Tool)
	var t *tool.Tool
	replayed := false
	defer func() {
		ev := audit.NewEvent(ident.AuditActor(), "submit").
			WithTarget("tool", toolID, versionOf(t)).
			WithDigest(digestOf(t)).
			WithParams(req.Params)
		if replayed {
			if ev.Params == nil {
				ev.Params = map[string]string{}
			}
			ev.Params["idempotent_replay"] = "true"
		}
		if res != nil {
			refs := map[string]string{"job": res.JobID, "instance": res.InstanceID}
			if req.RerunOf != "" {
				refs["rerun_of"] = req.RerunOf
			}
			ev = ev.WithRefs(refs)
		}
		c.recordAudit(ev, err)
	}()
	if toolID == "" {
		return nil, fmt.Errorf("%w: tool is required", ErrBadRequest)
	}
	if !ident.CanSubmitTool(toolID) {
		return nil, fmt.Errorf("%w: this credential may not submit to tool %s%s", ErrForbidden, toolID, allowlistHint(ident))
	}
	t, err = c.visibleTool(ident.User, toolID)
	if err != nil {
		return nil, err
	}
	if t.Kind != tool.KindTask {
		return nil, fmt.Errorf("%w: tool %s is a %s; services are started, not submitted", ErrBadRequest, t.ID, t.Kind)
	}

	j := &job.Job{
		SchemaVersion: 1,
		Name:          strings.TrimSpace(req.Name),
		Params:        req.Params,
		Tags:          req.Tags,
		Outputs:       req.Outputs,
		Resources:     req.Resources,
	}
	if j.Name == "" {
		j.Name = t.Name
	}
	// Fill the platform's default outputs before writing job.json, so the
	// submission directory is self-describing (ADR-032). The runtime still
	// computes effective outputs for old submissions that predate this.
	j.Outputs = job.EffectiveOutputs(j, t)
	if err := job.Validate(j, t); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadRequest, err)
	}
	if err := runtime.ValidatePathParams(t, j, c.opts.Storages); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadRequest, err)
	}

	// Idempotency is checked before the quota: a retry of a request that
	// already ran must return its outcome even if the user is now at the
	// ceiling. A replay is not a new consumption.
	pinnedID := ""
	if key := strings.TrimSpace(req.IdempotencyKey); key != "" {
		pinnedID = job.IdempotentID(ident.User, t.ID, key)
		dir := filepath.Join(config.JobsDir(c.opts.ConfigDir, ident.User, t.ID), pinnedID)
		if _, serr := os.Stat(filepath.Join(dir, "job.json")); serr == nil {
			replayed = true
			return c.replay(ident.User, t.ID, pinnedID, dir), nil
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	// Quota after validation, so a request is first checked against what the
	// tool is willing to run with and then against what this user may consume.
	// It bounds *simultaneous* runs: a queued job does not count (see
	// State.ConsumesResources), so a user may queue more work than they can run
	// at once — which is what a queue is for — while the drain checks the same
	// ceiling again before each start.
	if err := c.checkQuota(ident.User, t, j); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrForbidden, err)
	}

	jobID, dir, err := job.SubmitAs(c.opts.ConfigDir, ident.User, t.ID, j, pinnedID)
	if err != nil {
		if errors.Is(err, job.ErrJobExists) {
			// Another concurrent request with the same key won the create.
			replayed = true
			return c.replay(ident.User, t.ID, pinnedID, dir), nil
		}
		return nil, err
	}
	loaded := &job.Loaded{ID: jobID, Dir: dir, Path: filepath.Join(dir, "job.json"), Job: j}
	instID := runtime.InstanceID(ident.User, t.ID, jobID)
	c.writePending(ident.User, t, loaded, instID)

	// Start now rather than at the next poll. The queue owns every start, so
	// this is a hint, not a second execution path: if the gateway is down, the
	// file waits and the first pass after startup runs it.
	if c.wake != nil {
		c.wake()
	}
	auditLine(ident, "submit", fmt.Sprintf("tool=%s@%s job=%s", t.ID, t.Version, jobID))
	return &SubmitResult{
		JobID:      jobID,
		Dir:        dir,
		Tool:       t.ID,
		InstanceID: instID,
		State:      string(runtime.StatePending),
	}, nil
}

// replay builds the answer for a submission whose idempotency key already
// names a job. The state comes from the instance record, so a retry sees
// whatever the first run became (pending, running, succeeded, failed).
func (c *Controller) replay(user, toolID, jobID, dir string) *SubmitResult {
	instID := runtime.InstanceID(user, toolID, jobID)
	state := string(runtime.StatePending)
	if rec, err := runtime.LoadInstance(runtime.InstancePath(c.opts.ConfigDir, instID)); err == nil {
		state = string(rec.State)
	}
	return &SubmitResult{JobID: jobID, Dir: dir, Tool: toolID, InstanceID: instID, State: state}
}

// writePending records the queued instance before anything runs, so the id the
// caller is handed resolves immediately. Without it an agent's first status
// poll — which happens right after submit — would be told "no such instance".
//
// A `pending` record is also what tells the task queue this submission is work
// to start, as opposed to history (see Queue.nextJob).
//
// It must not overwrite a record the runner already advanced: Submit wakes the
// queue, and the queue can start (and write `running`) before this function
// runs. The update therefore goes through UpdateInstance's lock and leaves a
// non-pending record untouched; that is a race the caller does not need to see
// as an error, because the submission itself succeeded.
func (c *Controller) writePending(user string, t *tool.Tool, loaded *job.Loaded, instanceID string) {
	paths := runtime.PathsFor(c.opts.ConfigDir, user, t.ID, loaded.ID)
	now := time.Now().UTC()
	inst := &runtime.Instance{
		ID:        instanceID,
		User:      user,
		Tool:      t.ID,
		Kind:      string(t.Kind),
		JobName:   loaded.Job.Name,
		State:     runtime.StatePending,
		Backend:   string(t.Backend),
		Sandbox:   string(t.Sandbox),
		LogPath:   paths.LogPath,
		WorkDir:   paths.JobDir,
		Outputs:   job.EffectiveOutputs(loaded.Job, t),
		Tags:      loaded.Job.Tags,
		StartedAt: now,
	}
	runtime.RecordSubmissionFacts(inst, t, loaded.Job)
	path := runtime.InstancePath(c.opts.ConfigDir, instanceID)
	_, _, err := runtime.UpdateInstance(path, func(cur *runtime.Instance) error {
		if cur.State != "" && cur.State != runtime.StatePending {
			// The runner (or a settle) already owns this record. Keep it.
			return runtime.ErrInstanceChanged
		}
		*cur = *inst
		return nil
	})
	if err != nil {
		log.Printf("[srcos] submit %s: could not write the pending record: %v", instanceID, err)
	}
}

// ─────────────────────────────────────────────────────────────────────────
// cancel
// ─────────────────────────────────────────────────────────────────────────

// CancelResult reports what was stopped.
type CancelResult struct {
	InstanceID string `json:"instanceId"`
	State      string `json:"state"`
}

// Cancel stops one of the caller's instances.
//
// It is idempotent on purpose: cancelling something that already finished is
// not an error, it is the caller's intent already satisfied — an agent that
// retries a cancel must not get a confusing failure.
func (c *Controller) Cancel(ctx context.Context, ident agenttoken.Identity, needle string) (res *CancelResult, err error) {
	needle = strings.TrimSpace(needle)
	var targetTool string
	defer func() {
		ev := audit.NewEvent(ident.AuditActor(), "cancel").WithTarget("tool", targetTool, "")
		if res != nil {
			ev = ev.WithRefs(map[string]string{"instance": res.InstanceID})
		}
		c.recordAudit(ev, err)
	}()
	if needle == "" {
		return nil, fmt.Errorf("%w: an instance id is required", ErrBadRequest)
	}
	// The lookup is user-scoped: another user's instance is "not found", never
	// "forbidden" (the read side's rule).
	view, others, err := c.reader.Instance(ident.User, needle)
	if err != nil {
		if len(others) > 0 {
			return nil, fmt.Errorf("%w: %v (candidates: %s)", ErrBadRequest, err, strings.Join(others, ", "))
		}
		return nil, translate(err)
	}
	targetTool = view.Tool
	if !ident.CanSubmitTool(view.Tool) {
		return nil, fmt.Errorf("%w: this credential may not control tool %s%s", ErrForbidden, view.Tool, allowlistHint(ident))
	}

	inst, err := runtime.LoadInstance(runtime.InstancePath(c.opts.ConfigDir, view.ID))
	if err != nil {
		return nil, fmt.Errorf("%w: instance %s", ErrNotFound, view.ID)
	}
	if inst.State.Terminal() {
		return &CancelResult{InstanceID: inst.ID, State: string(inst.State)}, nil
	}
	// No tool lookup and no grant check: cancelling your own running instance
	// must keep working after the tool is un-granted or its package removed (the
	// same rule the read side applies to logs and artifacts). Stopping needs only
	// the instance record.
	runner, err := c.supervisor(ident.User)
	if err != nil {
		return nil, err
	}
	if err := runner.StopService(ctx, inst); err != nil {
		return nil, err
	}
	auditLine(ident, "cancel", fmt.Sprintf("instance=%s tool=%s", inst.ID, inst.Tool))
	return &CancelResult{InstanceID: inst.ID, State: string(inst.State)}, nil
}

// ─────────────────────────────────────────────────────────────────────────
// rerun a finished task
// ─────────────────────────────────────────────────────────────────────────

// Rerun resubmits a finished task with its recorded submission facts (ADR-030).
//
// It is not a second execution path: it rebuilds a SubmitRequest from the
// platform-owned instance record and calls Submit, so Grant, submit scope,
// quota and job.Validate all apply exactly as to a fresh submission. The
// params come from the record (raw, server-side) — never from the redacted
// view a page displays, and never from the tool-writable job.json.
//
// Three refusals keep the semantics honest:
//   - a non-terminal instance is still running; cancelling or waiting is the
//     answer, not a second copy;
//   - a flow node belongs to its flow scheduler (Tags["run"]); repeating it
//     outside the DAG would break resume/retry bookkeeping — use flow resume;
//   - a script submission's work.sh lives in the tool-writable workspace, so
//     a rerun would execute a possibly-modified script.
func (c *Controller) Rerun(ident agenttoken.Identity, needle string) (*SubmitResult, error) {
	needle = strings.TrimSpace(needle)
	if needle == "" {
		return nil, fmt.Errorf("%w: an instance id is required", ErrBadRequest)
	}
	// User-scoped lookup: another user's instance is "not found", never
	// "forbidden" (the read side's rule, same as Cancel).
	view, others, err := c.reader.Instance(ident.User, needle)
	if err != nil {
		if len(others) > 0 {
			return nil, fmt.Errorf("%w: %v (candidates: %s)", ErrBadRequest, err, strings.Join(others, ", "))
		}
		return nil, translate(err)
	}
	inst, err := runtime.LoadInstance(runtime.InstancePath(c.opts.ConfigDir, view.ID))
	if err != nil {
		return nil, fmt.Errorf("%w: instance %s", ErrNotFound, view.ID)
	}
	if inst.Kind != string(tool.KindTask) {
		return nil, fmt.Errorf("%w: instance %s is a %s; services are restarted from their tool page", ErrBadRequest, inst.ID, inst.Kind)
	}
	if !inst.State.Terminal() {
		return nil, fmt.Errorf("%w: instance %s is %s; only finished tasks can be rerun", ErrBadRequest, inst.ID, inst.State)
	}
	if inst.Tags["run"] != "" {
		return nil, fmt.Errorf("%w: instance %s is a flow node; retry it with flow resume so the DAG stays consistent", ErrBadRequest, inst.ID)
	}
	if inst.ScriptSubmission {
		return nil, fmt.Errorf("%w: instance %s was submitted with a script; its work.sh is tool-writable, so resubmit it explicitly", ErrBadRequest, inst.ID)
	}
	if inst.Params == nil {
		return nil, fmt.Errorf("%w: instance %s has no recorded params (submitted before ADR-030); resubmit via the tool form", ErrBadRequest, inst.ID)
	}

	req := SubmitRequest{
		Tool:    inst.Tool,
		Name:    inst.JobName,
		Params:  inst.Params,
		Outputs: inst.Outputs,
		Tags:    inst.Tags,
		RerunOf: inst.ID,
	}
	// Restore the resources the run actually asked for (they were validated
	// against the tool and the grant then; Submit re-validates them now).
	if inst.RequestedCPU > 0 || inst.RequestedMemory != "" || inst.RequestedWalltime != "" {
		req.Resources = &tool.Resources{CPU: inst.RequestedCPU, Memory: inst.RequestedMemory, Walltime: inst.RequestedWalltime}
	}
	// A fresh key per call: two deliberate reruns are two runs. The key still
	// protects a retried *request* (a double-clicked button resending the same
	// body is not the case here — each POST is a new attempt by design).
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, fmt.Errorf("rerun key: %w", err)
	}
	req.IdempotencyKey = "rerun-" + hex.EncodeToString(b[:])
	return c.Submit(ident, req)
}

// ─────────────────────────────────────────────────────────────────────────
// flow runs: cancel / resume from the web (ADR-031)
// ─────────────────────────────────────────────────────────────────────────

// FlowRunAction is the result of a web-side resume/cancel.
type FlowRunAction struct {
	RunID   string `json:"runId"`
	Action  string `json:"action"`
	State   string `json:"state,omitempty"`
	Stopped int    `json:"stopped,omitempty"`
	Note    string `json:"note,omitempty"`
}

// flowRunnerFor builds the flow executor for one user, wired exactly like
// runFlow's: same runner, same admission, same policy.
func (c *Controller) flowRunnerFor(user string, concurrency int) (*flowrun.Runner, error) {
	runner, err := c.runnerFor(user)
	if err != nil {
		return nil, err
	}
	return flowrun.New(flowrun.Options{
		ConfigDir:   c.opts.ConfigDir,
		DataDir:     config.DataDir(c.opts.ConfigDir),
		ToolsDir:    c.opts.ToolsDir,
		FlowsDir:    c.opts.FlowsDir,
		User:        user,
		Runner:      runner,
		Policy:      policyFor(c.opts.Grants),
		Concurrency: concurrency,
		Admit: func(ctx context.Context, u flow.Unit) (*flowrun.Admission, error) {
			if u.Tool == nil {
				return nil, fmt.Errorf("%w: flow unit has no tool", ErrBadRequest)
			}
			res, err := c.admit(user, u.Tool, &job.Job{Params: u.Params}, "")
			if err != nil {
				return nil, err
			}
			return &flowrun.Admission{Release: res.Release, Bind: res.Bind}, nil
		},
		Log: func(format string, a ...any) { log.Printf("[srcos] flow "+format, a...) },
	}), nil
}

// CancelFlow stops a run the caller owns: the same three steps as `flow cancel`
// (flag, stop in-flight jobs, mark the record), in the same order.
func (c *Controller) CancelFlow(ident agenttoken.Identity, runID string) (res *FlowRunAction, err error) {
	runID = strings.TrimSpace(runID)
	defer func() {
		ev := audit.NewEvent(ident.AuditActor(), "cancel_flow")
		if res != nil {
			ev = ev.WithTarget("flow", runID, "").WithRefs(map[string]string{"run": res.RunID})
		}
		c.recordAudit(ev, err)
	}()
	if !flow.ValidRunID(runID) {
		return nil, fmt.Errorf("%w: invalid run id", ErrBadRequest)
	}
	dataDir := config.DataDir(c.opts.ConfigDir)
	record, err := flowrun.LoadRunRecord(dataDir, ident.User, runID)
	if err != nil {
		return nil, fmt.Errorf("%w: run %s", ErrNotFound, runID)
	}
	// Same scope rule as running: cancelling a run means stopping the tools it
	// uses, so the credential needs submit for each of them.
	if strings.TrimSpace(c.opts.FlowsDir) == "" {
		return nil, fmt.Errorf("%w: no flow directory is configured", ErrUnavailable)
	}
	f, ferr := flow.Find(c.opts.FlowsDir, record.FlowID)
	if ferr != nil {
		// A removed flow must not block cancelling its runs: the record's job
		// ids are enough to stop them.
		f = &flow.Flow{ID: record.FlowID}
	}
	for _, node := range f.Nodes {
		toolID := node.Tool
		if at := strings.IndexByte(toolID, '@'); at >= 0 {
			toolID = toolID[:at]
		}
		if !ident.CanSubmitTool(toolID) {
			return nil, fmt.Errorf("%w: this credential may not control flow %s: it uses tool %s%s", ErrForbidden, f.ID, toolID, allowlistHint(ident))
		}
	}
	ex, rerr := c.flowRunnerFor(ident.User, 0)
	if rerr != nil {
		return nil, rerr
	}
	if werr := flow.RequestCancel(dataDir, flow.CancelPath(dataDir, ident.User, runID)); werr != nil {
		return nil, fmt.Errorf("could not write the cancel flag: %w", werr)
	}
	stopped, serr := ex.StopRun(context.Background(), f, runID)
	if record.State == flow.RunRunning {
		record.State = flow.RunCancelled
		record.EndedAt = time.Now().UTC()
		if err := flow.SaveRun(dataDir, flow.RecordPath(dataDir, ident.User, runID), record); err != nil {
			return nil, err
		}
	}
	out := &FlowRunAction{RunID: runID, Action: "cancel", State: record.State, Stopped: stopped}
	if serr != nil {
		out.Note = "cancel was requested, but some jobs could not be stopped: " + serr.Error()
	}
	return out, nil
}

// ResumeFlow continues a run from its archived sample table, exactly as
// `flow resume` does, including the shared refusal rule (live owner, cancel
// flag).
func (c *Controller) ResumeFlow(ident agenttoken.Identity, runID string) (res *FlowRunAction, err error) {
	runID = strings.TrimSpace(runID)
	defer func() {
		ev := audit.NewEvent(ident.AuditActor(), "resume_flow")
		if res != nil {
			ev = ev.WithTarget("flow", runID, "").WithRefs(map[string]string{"run": res.RunID})
		}
		c.recordAudit(ev, err)
	}()
	if !flow.ValidRunID(runID) {
		return nil, fmt.Errorf("%w: invalid run id", ErrBadRequest)
	}
	if strings.TrimSpace(c.opts.FlowsDir) == "" {
		return nil, fmt.Errorf("%w: no flow directory is configured", ErrUnavailable)
	}
	dataDir := config.DataDir(c.opts.ConfigDir)
	record, err := flowrun.LoadRunRecord(dataDir, ident.User, runID)
	if err != nil {
		return nil, fmt.Errorf("%w: run %s", ErrNotFound, runID)
	}
	if reason := flowrun.ResumeBlocked(dataDir, record); reason != "" {
		return nil, fmt.Errorf("%w: %s", ErrBadRequest, reason)
	}
	f, err := flow.Find(c.opts.FlowsDir, record.FlowID)
	if err != nil {
		return nil, fmt.Errorf("%w: flow %s", ErrNotFound, record.FlowID)
	}
	if err := f.ValidateAgainst(toolResolver(c.opts.ToolsDir)); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadRequest, err)
	}
	for _, t := range flowTools(f) {
		if !ident.CanSubmitTool(t) {
			return nil, fmt.Errorf("%w: this credential may not resume flow %s: it uses tool %s%s", ErrForbidden, f.ID, t, allowlistHint(ident))
		}
	}
	samples, err := flow.LoadSamples(flow.RunDir(dataDir, ident.User, runID) + "/" + flow.SamplesCopyName)
	if err != nil {
		return nil, fmt.Errorf("%w: the run's archived sample table is unreadable: %v", ErrBadRequest, err)
	}
	ex, rerr := c.flowRunnerFor(ident.User, 0)
	if rerr != nil {
		return nil, rerr
	}
	units, _, err := ex.Plan(f, samples, record.Params, runID)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadRequest, err)
	}
	// The resume outlives this request for the same reason a submission does.
	go func() {
		if rerr := ex.Run(context.Background(), f, units, record, samples, flow.RunDir(dataDir, ident.User, runID)); rerr != nil {
			log.Printf("[srcos] flow resume %s failed: %v", runID, rerr)
		}
	}()
	return &FlowRunAction{RunID: runID, Action: "resume", State: record.State}, nil
}

// ─────────────────────────────────────────────────────────────────────────
// start a service
// ─────────────────────────────────────────────────────────────────────────

// StartServiceRequest is one service instantiation: which tool, and the
// parameters it runs with.
type StartServiceRequest struct {
	Tool   string            `json:"tool"`
	Name   string            `json:"name"`
	Params map[string]any    `json:"params"`
	Tags   map[string]string `json:"tags"`
	// Resources may only *lower* the tool's ceiling (job.Validate enforces it),
	// exactly as for a task: a service holds its resources for as long as it
	// runs, so the user may want to shrink one that is too hungry.
	Resources *tool.Resources `json:"resources,omitempty"`
	// Replace asks to stop a live predecessor even when the submission differs
	// (ADR-033). Without it, a different submission against a live instance is
	// a conflict, not a silent kill; an identical submission is always a no-op.
	Replace bool `json:"replace,omitempty"`
	// restartOf, when set, marks this start as an explicit restart of that
	// instance: audit only (instance.restarted + restart_of). RestartService
	// sets it after rebuilding the submission from the record.
	restartOf string
}

// StartServiceResult is a service that has been started. State is running when
// the healthcheck passed; a tool that came up and then failed is reported with
// its own state and error rather than as a transport error, because "it
// started and died" is information the caller needs.
type StartServiceResult struct {
	InstanceID string `json:"instanceId"`
	Tool       string `json:"tool"`
	State      string `json:"state"`
	Error      string `json:"error,omitempty"`
	RoutePath  string `json:"routePath,omitempty"`
	Endpoint   string `json:"endpoint,omitempty"`
	// NoOp reports that the identical submission was already running and the
	// existing instance was returned untouched (ADR-033).
	NoOp bool `json:"noOp,omitempty"`
}

// StartService instantiates a long-running service tool for the caller.
//
// It is the self-service half of the service lifecycle (the admin console and
// `srcos svc start` are the operator half), and it applies exactly the same
// authorization a submission does:
//
//   - the tool must be within the caller's Grant (visibleTool),
//   - the credential must carry submit scope for it (CanSubmitTool), so a
//     read-only agent token cannot start a service,
//   - the aggregate quota still applies (a service holds its resources for as
//     long as it runs).
//
// A service is one live instance per (user, tool). What a start means against
// a live predecessor is decided by runtime.DecideStart (ADR-033): identical
// submission → no-op, different submission → 409 unless replace=true, and
// replace → stop old, start new (the converge-on-one rule, which also frees
// the quota slot the replacement needs). The runner is the gateway's own (via
// Supervisor.ForUser): a second runner would hand the same port to two
// instances.
func (c *Controller) StartService(ctx context.Context, ident agenttoken.Identity, req StartServiceRequest) (res *StartServiceResult, err error) {
	toolID := strings.TrimSpace(req.Tool)
	var t *tool.Tool
	noOp := false
	defer func() {
		action := "instance.started"
		if req.restartOf != "" {
			action = "instance.restarted"
		} else if noOp {
			action = "instance.start_noop"
		}
		ev := audit.NewEvent(ident.AuditActor(), action).
			WithTarget("tool", toolID, versionOf(t)).
			WithDigest(digestOf(t)).
			WithParams(req.Params)
		refs := map[string]string{}
		if res != nil {
			refs["instance"] = res.InstanceID
		}
		if req.restartOf != "" {
			refs["restart_of"] = req.restartOf
		}
		if len(refs) > 0 {
			ev = ev.WithRefs(refs)
		}
		c.recordAudit(ev, err)
	}()
	if toolID == "" {
		return nil, fmt.Errorf("%w: tool is required", ErrBadRequest)
	}
	if !ident.CanSubmitTool(toolID) {
		return nil, fmt.Errorf("%w: this credential may not start tool %s%s", ErrForbidden, toolID, allowlistHint(ident))
	}
	t, err = c.visibleTool(ident.User, toolID)
	if err != nil {
		return nil, err
	}
	if t.Kind != tool.KindService {
		return nil, fmt.Errorf("%w: tool %s is a %s; tasks are submitted, not started", ErrBadRequest, t.ID, t.Kind)
	}

	j := &job.Job{
		SchemaVersion: 1,
		Name:          strings.TrimSpace(req.Name),
		Params:        req.Params,
		Tags:          req.Tags,
		Resources:     req.Resources,
	}
	if j.Name == "" {
		j.Name = t.Name
	}
	if verr := job.Validate(j, t); verr != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadRequest, verr)
	}
	if verr := runtime.ValidatePathParams(t, j, c.opts.Storages); verr != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadRequest, verr)
	}

	runner, err := c.startRunner(ident.User)
	if err != nil {
		return nil, err
	}

	// Serialize the whole replacement of this (user, tool) service — stop old,
	// quota check and the start itself — so a second concurrent start (a double
	// click, an agent retry) waits for the first instead of stopping its
	// in-flight instance. The lock lives on the runner (shared via ForUser), so
	// the admin console takes the same one; a CLI start in another process is
	// not serialized (the record + periodic reconcile are the cross-process
	// backstop).
	unlock := runner.LockStart(ident.User, t.ID)
	defer unlock()

	// Serialize the stop-then-quota decision with other write-path operations:
	// the predecessor holds the quota slot the replacement needs, and two
	// concurrent starts must not both pass the check. The start itself is *not*
	// under c.mu — it blocks on the healthcheck for up to a minute — but it is
	// under the per-(user,tool) start lock taken above.
	c.mu.Lock()
	prevPath := runtime.InstancePath(c.opts.ConfigDir, runtime.InstanceID(ident.User, t.ID, ""))
	prev, _ := runtime.LoadInstance(prevPath)
	switch runtime.DecideStart(prev, j, t, req.Replace) {
	case runtime.StartNoOp:
		c.mu.Unlock()
		noOp = true
		return &StartServiceResult{
			InstanceID: prev.ID,
			Tool:       t.ID,
			State:      string(prev.State),
			Error:      prev.Error,
			RoutePath:  prev.RoutePath,
			Endpoint:   prev.Endpoint,
			NoOp:       true,
		}, nil
	case runtime.StartConflict:
		c.mu.Unlock()
		return nil, fmt.Errorf("%w: %s already has a live instance running with different parameters; "+
			"pass replace=true to replace it, or restart it unchanged via POST /api/tools/%s/restart", ErrConflict, t.ID, t.ID)
	case runtime.StartReplace:
		if prev != nil && !prev.State.Terminal() {
			_ = runner.StopService(ctx, prev)
		}
	}
	reservation, qerr := c.admit(ident.User, t, j, runtime.InstanceID(ident.User, t.ID, ""))
	if qerr != nil {
		c.mu.Unlock()
		return nil, fmt.Errorf("%w: %v", ErrForbidden, qerr)
	}
	c.mu.Unlock()
	// The reservation covers the healthcheck window; once StartService has
	// written the running/failed record, the record itself is the authority.
	defer reservation.Release()

	// The unit's lifetime is not the HTTP request's. A client timeout or a
	// closed browser tab must not healthcheck-cancel a service systemd has
	// already started; the request context governs only the response. Keep a
	// bounded detached context so a genuinely stuck start still ends.
	startCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Minute)
	defer cancel()
	inst, err := runner.StartServiceWithStarted(startCtx, t, j, reservation.Release)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	auditLine(ident, "instance.started", fmt.Sprintf("tool=%s instance=%s state=%s", t.ID, inst.ID, inst.State))
	return &StartServiceResult{
		InstanceID: inst.ID,
		Tool:       t.ID,
		State:      string(inst.State),
		Error:      inst.Error,
		RoutePath:  inst.RoutePath,
		Endpoint:   inst.Endpoint,
	}, nil
}

// RestartService replaces a service's process with a fresh one built from its
// recorded submission (ADR-033). The record is the platform-owned authority
// (ADR-030): restart never reads the tool-writable workspace. It is an
// explicit request for a new process, so it replaces even when the parameters
// are identical — unlike a plain start, which would no-op. A stopped instance
// can be restarted too ("start it again with the last parameters"); without
// a record there is nothing to rebuild, and the caller is told to start first.
func (c *Controller) RestartService(ctx context.Context, ident agenttoken.Identity, toolID string) (*StartServiceResult, error) {
	toolID = strings.TrimSpace(toolID)
	if toolID == "" {
		return nil, fmt.Errorf("%w: tool is required", ErrBadRequest)
	}
	prev, err := runtime.LoadInstance(runtime.InstancePath(c.opts.ConfigDir, runtime.InstanceID(ident.User, toolID, "")))
	if err != nil {
		return nil, fmt.Errorf("%w: no instance record for %s; start it first", ErrNotFound, toolID)
	}
	j := runtime.JobFromRecord(prev)
	// Authorization, validation and quota are re-applied by StartService — a
	// restart is a start, not a way around them.
	return c.StartService(ctx, ident, StartServiceRequest{
		Tool:      toolID,
		Name:      j.Name,
		Params:    j.Params,
		Tags:      j.Tags,
		Resources: j.Resources,
		Replace:   true,
		restartOf: prev.ID,
	})
}

// ─────────────────────────────────────────────────────────────────────────
// run flow
// ─────────────────────────────────────────────────────────────────────────

// FlowRunRequest is one flow execution. Samples are the table's CSV text: an
// agent has no filesystem, and the table is small (it is a sample list, not
// data).
type FlowRunRequest struct {
	Flow        string            `json:"flow"`
	Samples     string            `json:"samples"`
	Params      map[string]string `json:"params"`
	Concurrency int               `json:"concurrency"`
}

// FlowRunResult is what the caller gets: the run id to watch with
// `srcos flow status` / the run record.
type FlowRunResult struct {
	RunID     string   `json:"runId"`
	Flow      string   `json:"flow"`
	Version   string   `json:"version"`
	Jobs      int      `json:"jobs"`
	Samples   int      `json:"samples"`
	Nodes     int      `json:"nodes"`
	State     string   `json:"state"`
	ToolsUsed []string `json:"toolsUsed,omitempty"`
}

// RunFlow expands a flow over a sample table and starts it in the background.
//
// The tool dimension of the submit authorization is applied to **every** tool
// the flow will use: a token narrowed to one pipeline must not be able to launder
// a different tool through a composed flow. The user dimension (grants, quotas)
// is enforced by the flow runner per node.
func (c *Controller) RunFlow(ident agenttoken.Identity, req FlowRunRequest) (res *FlowRunResult, err error) {
	defer func() {
		ev := audit.NewEvent(ident.AuditActor(), "run_flow").WithTarget("flow", req.Flow, "")
		if res != nil {
			ev = ev.WithTarget("flow", req.Flow, res.Version).
				WithRefs(map[string]string{"run": res.RunID})
		}
		c.recordAudit(ev, err)
	}()
	if strings.TrimSpace(c.opts.FlowsDir) == "" {
		return nil, fmt.Errorf("%w: no flow directory is configured", ErrUnavailable)
	}
	flowID := strings.TrimSpace(req.Flow)
	if flowID == "" {
		return nil, fmt.Errorf("%w: flow is required", ErrBadRequest)
	}
	if !flow.ValidFlowID(flowID) {
		return nil, fmt.Errorf("%w: invalid flow id %q", ErrBadRequest, flowID)
	}
	f, err := flow.Find(c.opts.FlowsDir, flowID)
	if err != nil {
		return nil, fmt.Errorf("%w: flow %s", ErrNotFound, flowID)
	}
	if err := f.ValidateAgainst(toolResolver(c.opts.ToolsDir)); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadRequest, err)
	}

	// Every tool the flow names must be within the credential's submit scope.
	for _, t := range flowTools(f) {
		if !ident.CanSubmitTool(t) {
			return nil, fmt.Errorf("%w: this credential may not run flow %s: it uses tool %s%s",
				ErrForbidden, f.ID, t, allowlistHint(ident))
		}
	}

	if req.Concurrency > flowrun.MaxConcurrency {
		return nil, fmt.Errorf("%w: concurrency %d exceeds the host ceiling %d", ErrBadRequest, req.Concurrency, flowrun.MaxConcurrency)
	}
	samples, err := flow.ParseSamples(req.Samples)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadRequest, err)
	}
	runner, err := c.runnerFor(ident.User)
	if err != nil {
		return nil, err
	}
	ex := flowrun.New(flowrun.Options{
		ConfigDir:   c.opts.ConfigDir,
		DataDir:     config.DataDir(c.opts.ConfigDir),
		ToolsDir:    c.opts.ToolsDir,
		FlowsDir:    c.opts.FlowsDir,
		User:        ident.User,
		Runner:      runner,
		Policy:      policyFor(c.opts.Grants),
		Concurrency: req.Concurrency,
		// The gateway admits each unit through the same quota lock as the task
		// queue and service starts; a flow cannot race a submission past the
		// aggregate ceiling.
		Admit: func(ctx context.Context, u flow.Unit) (*flowrun.Admission, error) {
			if u.Tool == nil {
				return nil, fmt.Errorf("%w: flow unit has no tool", ErrBadRequest)
			}
			res, err := c.admit(ident.User, u.Tool, &job.Job{Params: u.Params}, "")
			if err != nil {
				return nil, err
			}
			return &flowrun.Admission{Release: res.Release, Bind: res.Bind}, nil
		},
		Log: func(format string, a ...any) { log.Printf("[srcos] flow "+format, a...) },
	})

	units, _, err := ex.Plan(f, samples, req.Params, "")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadRequest, err)
	}
	if len(units) == 0 {
		return nil, fmt.Errorf("%w: the sample table expands to no work", ErrBadRequest)
	}
	runID := units[0].Tags["run"]
	record := &flow.Run{
		FlowID:      f.ID,
		FlowVersion: f.Version,
		User:        ident.User,
		ID:          runID,
		Params:      req.Params,
		State:       flow.RunRunning,
		StartedAt:   time.Now().UTC(),
	}
	runDir := flow.RunDir(config.DataDir(c.opts.ConfigDir), ident.User, runID)
	// Archive the definition this run was started from (ADR-031). It goes to
	// data/flow-defs (NOT the run directory, which is mounted read-write into
	// sandboxes): the archive is a monitoring fact the tools cannot rewrite.
	// A failure is logged, not fatal: the run itself is still valid, and the
	// page will honestly say "definition not archived".
	if aerr := flow.ArchiveFlow(flow.FlowDefsRoot(config.DataDir(c.opts.ConfigDir)), ident.User, runID, f); aerr != nil {
		log.Printf("[srcos] flow %s: could not archive the definition: %v", runID, aerr)
	}
	// Persist the record before returning so the run is immediately visible to
	// `flow status` and to the resume path (Run re-saves it as it progresses).
	// The directory has to exist first: the record is written atomically through
	// a temp file beside it.
	if err := safefs.MkdirAllBeneath(config.DataDir(c.opts.ConfigDir), runDir, 0o755); err != nil {
		return nil, err
	}
	recordPath := flow.RecordPath(config.DataDir(c.opts.ConfigDir), ident.User, runID)
	if err := flow.SaveRun(config.DataDir(c.opts.ConfigDir), recordPath, record); err != nil {
		return nil, err
	}

	// The run outlives this call for the same reason a task does.
	go func() {
		if err := ex.Run(context.Background(), f, units, record, samples, runDir); err != nil {
			log.Printf("[srcos] flow run %s failed: %v", runID, err)
			return
		}
		log.Printf("[srcos] flow run %s finished: %s", runID, record.State)
	}()

	auditLine(ident, "run_flow", fmt.Sprintf("flow=%s@%s run=%s jobs=%d", f.ID, f.Version, runID, len(units)))
	return &FlowRunResult{
		RunID:     runID,
		Flow:      f.ID,
		Version:   f.Version,
		Jobs:      len(units),
		Samples:   len(samples.Rows),
		Nodes:     len(flow.NodeIDs(units)),
		State:     string(flow.RunRunning),
		ToolsUsed: flowTools(f),
	}, nil
}

// ─────────────────────────────────────────────────────────────────────────
// helpers
// ─────────────────────────────────────────────────────────────────────────

// visibleTool resolves a tool the user is authorized to use, mapping the read
// side's errors onto this package's classes.
func (c *Controller) visibleTool(user, toolID string) (*tool.Tool, error) {
	if strings.TrimSpace(c.opts.ToolsDir) == "" {
		return nil, fmt.Errorf("%w: no tool directory is configured", ErrUnavailable)
	}
	t, err := c.reader.VisibleManifest(user, toolID)
	if err != nil {
		return nil, translate(err)
	}
	return t, nil
}

// translate maps an inspect error class onto the equivalent here, so the
// front-ends keep one mapping (inspect's) for both read and write.
func translate(err error) error {
	switch {
	case errors.Is(err, inspect.ErrBadRequest):
		return fmt.Errorf("%w: %v", ErrBadRequest, err)
	case errors.Is(err, inspect.ErrForbidden):
		return fmt.Errorf("%w: %v", ErrForbidden, err)
	case errors.Is(err, inspect.ErrNotFound):
		return fmt.Errorf("%w: %v", ErrNotFound, err)
	case errors.Is(err, inspect.ErrUnavailable):
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	default:
		return err
	}
}

// checkQuota enforces the user's aggregate ceiling for a tool.
//
// The two ceilings are independent: the tool's declarations say "this is the
// most this analysis can use", the grant's quota says "this is the most you
// may take".
func (c *Controller) checkQuota(user string, t *tool.Tool, j *job.Job) error {
	c.quotaMu.Lock()
	defer c.quotaMu.Unlock()
	return c.checkQuotaLocked(user, t, j)
}

func (c *Controller) checkQuotaLocked(user string, t *tool.Tool, j *job.Job) error {
	if c.opts.Grants == nil {
		return nil
	}
	q := c.opts.Grants.QuotaFor(user, t.ID)
	if q.IsZero() {
		return nil
	}
	want := usageOf(t, j)
	used, err := c.usageForLocked(user, t.ID)
	if err != nil {
		return err
	}
	return grant.CheckQuota(q, used, want)
}

// usageFor sums what a user is *currently consuming* of one tool, including
// in-process reservations that have not reached an instance record yet.
func (c *Controller) usageFor(user, toolID string) (grant.Usage, error) {
	c.quotaMu.Lock()
	defer c.quotaMu.Unlock()
	return c.usageForLocked(user, toolID)
}

// UsageFor is the exported read of the same consumption admission uses: same
// lock, same reservation set (UI review P0-3). A page showing quota must not
// compute its own numbers, or they would disagree with the decision that
// admits or refuses a run.
func (c *Controller) UsageFor(user, toolID string) (grant.Usage, error) {
	return c.usageFor(user, toolID)
}

func (c *Controller) usageForLocked(user, toolID string) (grant.Usage, error) {
	all, err := runtime.ListInstances(c.opts.ConfigDir)
	if err != nil {
		return grant.Usage{}, err
	}
	var u grant.Usage
	live := map[string]bool{}
	for _, inst := range all {
		if inst.User != user || inst.Tool != toolID || !inst.State.ConsumesResources() {
			continue
		}
		live[inst.ID] = true
		u.Instances++
		u.CPU += inst.CPURequest()
		u.Memory += inst.MemoryRequestBytes()
	}
	for r := range c.reserved[user+"\x00"+toolID] {
		if r.instanceID != "" && live[r.instanceID] {
			continue // the record is already the authority for this unit
		}
		u.Instances += r.usage.Instances
		u.CPU += r.usage.CPU
		u.Memory += r.usage.Memory
	}
	return u, nil
}

// usageOf is what one more unit would consume.
func usageOf(t *tool.Tool, j *job.Job) grant.Usage {
	eff := job.EffectiveResources(j, t)
	want := grant.Usage{Instances: 1, CPU: eff.CPU}
	if eff.Memory != "" {
		if b, err := tool.ParseMemory(eff.Memory); err == nil {
			want.Memory = b
		}
	}
	return want
}

// quotaReservation holds quota until the instance record becomes the
// authority. Release is idempotent: every start path has several failure exits.
type quotaReservation struct {
	c     *Controller
	key   string
	usage grant.Usage
	once  sync.Once
	// instanceID is set as soon as it is known (the queue and service start
	// paths know it immediately; a flow unit binds it after submit). Once the
	// record with this id is consuming resources, the reservation is no longer
	// added: the record and the reservation would otherwise charge the same
	// unit twice.
	instanceID string
}

// Reservation is the quota handle returned by AdmitFor.
type Reservation = quotaReservation

// Bind attaches the instance id to the reservation. It is called by the flow
// runner after the job id exists.
func (r *quotaReservation) Bind(instanceID string) {
	if r == nil || instanceID == "" {
		return
	}
	r.c.quotaMu.Lock()
	r.instanceID = instanceID
	r.c.quotaMu.Unlock()
}

func (r *quotaReservation) Release() {
	if r == nil {
		return
	}
	r.once.Do(func() {
		r.c.quotaMu.Lock()
		defer r.c.quotaMu.Unlock()
		if set := r.c.reserved[r.key]; set != nil {
			delete(set, r)
			if len(set) == 0 {
				delete(r.c.reserved, r.key)
			}
		}
	})
}

// admit checks the quota and reserves the unit in one critical section. Every
// path that actually starts work (queue, service, flow unit) uses it, so two
// concurrent starts cannot both pass the check and then both write a record.
func (c *Controller) admit(user string, t *tool.Tool, j *job.Job, instanceID string) (*quotaReservation, error) {
	c.quotaMu.Lock()
	defer c.quotaMu.Unlock()
	if c.opts.Grants != nil && !c.opts.Grants.Allowed(user, t.ID) {
		return nil, fmt.Errorf("user %s is not authorized for tool %s", user, t.ID)
	}
	if err := c.checkQuotaLocked(user, t, j); err != nil {
		return nil, err
	}
	key := user + "\x00" + t.ID
	r := &quotaReservation{c: c, key: key, usage: usageOf(t, j), instanceID: instanceID}
	if c.reserved[key] == nil {
		c.reserved[key] = map[*quotaReservation]struct{}{}
	}
	c.reserved[key][r] = struct{}{}
	return r, nil
}

// AdmitFor is the exported admission hook for callers outside the package
// (the admin console starting a service on behalf of a user). The flow runner
// uses the Unbound/Bind pair through its own Admit option.
func (c *Controller) AdmitFor(user string, t *tool.Tool, j *job.Job, instanceID string) (*Reservation, error) {
	return c.admit(user, t, j, instanceID)
}

// runnerFor builds the runner that starts a unit for one user. Tasks do not
// need the port pool or the routing table (the port pool's absence is even
// asserted by prepare), so a bare local runner is complete for them.
//
// When the gateway passed its own supervisor, reuse it through ForUser: the
// supervisor already carries the deployment's storages, named environments,
// scheduler backends and audit recorder. Building a second runner from this
// package's options would silently drop any seam the caller did not repeat
// here (the environment provider was exactly that bug).
func (c *Controller) runnerFor(user string) (*runtime.Runner, error) {
	if c.opts.Supervisor != nil {
		return c.opts.Supervisor.ForUser(user), nil
	}
	if c.opts.NewRunner != nil {
		return c.opts.NewRunner(user)
	}
	if strings.TrimSpace(c.opts.ToolsDir) == "" {
		return nil, fmt.Errorf("%w: no tool directory is configured", ErrUnavailable)
	}
	backends := map[string]runtime.Backend{"local": &runtime.Local{}}
	// The scheduler, when the site declares one. This fallback has no port pool,
	// so an SGE service fails with a clear error; SGE tasks work.
	if strings.TrimSpace(c.opts.ConfigDir) != "" {
		if b, ok, err := sge.FromStateFile(c.opts.ConfigDir); err != nil {
			log.Printf("[srcos] sge backend disabled: %v", err)
		} else if ok {
			backends["sge"] = b
		}
	}
	return runtime.NewRunner(runtime.Options{
		ConfigDir:    c.opts.ConfigDir,
		ToolsDir:     c.opts.ToolsDir,
		User:         user,
		Storages:     c.opts.Storages,
		Environments: c.opts.Environments,
		Audit:        c.opts.Audit,
		Backends:     backends,
	}), nil
}

// supervisor is the runner used to *stop* things: it must be the gateway's own,
// because it holds the routing table and the port pool a service release
// needs.
func (c *Controller) supervisor(user string) (*runtime.Runner, error) {
	if c.opts.Supervisor != nil {
		return c.opts.Supervisor, nil
	}
	return c.runnerFor(user)
}

// startRunner is the runner used to *start* a service. Unlike supervisor it
// carries the user (the instance is theirs) while still sharing the gateway's
// port pool and routing table — `ForUser` is a shallow copy for exactly this.
// A deployment without a Supervisor falls back to the per-user runner, which
// for a service has no port pool and fails loudly rather than handing out a
// port it does not own.
func (c *Controller) startRunner(user string) (*runtime.Runner, error) {
	if c.opts.Supervisor != nil {
		return c.opts.Supervisor.ForUser(user), nil
	}
	return c.runnerFor(user)
}

// policyFor exposes the grant policy to the flow runner, which checks each node
// ("a flow must not run a tool its user is not authorized to use").
func policyFor(g Grants) *grant.Policy {
	if p, ok := g.(*grant.Policy); ok {
		return p
	}
	return nil
}

// toolResolver is the lookup flow validation needs: a tool by id, with an exact
// version match when the flow pinned one.
func toolResolver(toolsDir string) func(id, version string) (*tool.Tool, error) {
	return func(id, version string) (*tool.Tool, error) {
		t, err := tool.Find(toolsDir, id)
		if err != nil {
			return nil, fmt.Errorf("unknown tool %s", id)
		}
		if version != "" && t.Version != version {
			return nil, fmt.Errorf("tool %s is version %s here, but the flow asks for %s", id, t.Version, version)
		}
		return t, nil
	}
}

// flowTools lists the distinct tool ids a flow uses, version stripped. It is
// what the submit allowlist is checked against.
func flowTools(f *flow.Flow) []string {
	seen := map[string]bool{}
	var out []string
	for _, n := range f.Nodes {
		id := n.Tool
		if at := strings.IndexByte(id, '@'); at >= 0 {
			id = id[:at]
		}
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// allowlistHint explains a refusal in the token's own terms, so an operator
// reading the error knows where to look.
func allowlistHint(ident agenttoken.Identity) string {
	if !ident.Agent {
		return ""
	}
	if len(ident.SubmitTools) == 0 {
		return " (its scopes: " + ident.Scopes.String() + ")"
	}
	return " (its submit allowlist: " + strings.Join(ident.SubmitTools, ",") + ")"
}

// auditLine writes the log line an auditor greps for: who, what, which tool and version,
// which instance. The REST/MCP layers already log every accepted agent request;
// this records the *act*, which is the fact that survives.
func auditLine(ident agenttoken.Identity, action, detail string) {
	log.Printf("[srcos] audit %s: %s %s", action, ident.Describe(), detail)
}

// recordAudit writes one write-path act to the structured audit stream. A nil
// recorder is a no-op, so a deployment without one (a test) needs no branch.
func (c *Controller) recordAudit(ev audit.Event, err error) {
	if err != nil {
		ev = ev.Denied(err.Error())
	} else {
		ev = ev.Allowed()
	}
	c.opts.Audit.Record(ev)
}

func versionOf(t *tool.Tool) string {
	if t == nil {
		return ""
	}
	return t.Version
}

// digestOf is the tool package's content hash, when one is known: the version
// says which release someone claims, the digest says which bytes ran.
func digestOf(t *tool.Tool) string {
	if t == nil {
		return ""
	}
	return t.Digest
}
