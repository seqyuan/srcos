package runtime

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/seqyuan/srcos/internal/audit"
	"github.com/seqyuan/srcos/internal/config"
	"github.com/seqyuan/srcos/internal/environment"
	"github.com/seqyuan/srcos/internal/job"
	"github.com/seqyuan/srcos/internal/portpool"
	"github.com/seqyuan/srcos/internal/route"
	"github.com/seqyuan/srcos/internal/safefs"
	"github.com/seqyuan/srcos/internal/sandbox"
	"github.com/seqyuan/srcos/internal/storage"
	"github.com/seqyuan/srcos/internal/tool"
)

// Ports is the shared loopback port pool. A Runner needs one to start
// services; tasks do not use it.
type Ports interface {
	Acquire(owner string) (int, error)
	Release(port int)
	Reserve(port int, owner string) error
}

// ForUser returns a runner that starts units as `user` while sharing this
// runner's port pool, routing table, backends, storage provider and audit
// recorder (a shallow copy is enough: those fields are pointers or interfaces).
//
// It exists for the gateway, whose own runner deliberately carries no user
// (reconcile and the reaper act on records, not on behalf of an actor, and
// package runtime refuses to start a unit without one). An operator asking the
// console to start a service for a user needs a runner that does — but *not* a
// second port pool, which would hand the same port to two instances.
func (r *Runner) ForUser(user string) *Runner {
	if r == nil {
		return nil
	}
	clone := *r
	clone.opts.User = user
	return &clone
}

// SetPorts installs the port pool after construction (the pool is shared with
// the reconciler, which is built later).
func (r *Runner) SetPorts(p Ports) { r.ports = p }

// startLocks is the per-(user, tool) lock table behind LockStart. It is a
// pointer on Runner because ForUser clones the struct by value: a value would be
// copied, which is both wrong and a vet error.
type startLocks struct {
	mu sync.Mutex
	m  map[string]*sync.Mutex
}

func newStartLocks() *startLocks { return &startLocks{m: map[string]*sync.Mutex{}} }

// LockStart serializes "replace the live service for (user, tool)" and returns
// the unlock.
//
// A service is one live instance per (user, tool), so two concurrent starts must
// not interleave their stop-then-start: the second would stop the first's
// in-flight instance and the first would then fail its healthcheck. The caller
// holds the lock across the whole sequence (stop old → quota → start), which is
// why this is not done inside StartService itself.
//
// ForUser clones share the table, so the gateway's execute and admin paths take
// the same lock. A CLI `svc start` in another process builds its own runner and
// is not serialized with the gateway — the instance record plus the periodic
// reconcile remain the cross-process backstop.
func (r *Runner) LockStart(user, toolID string) func() {
	if r == nil || r.starts == nil {
		return func() {}
	}
	key := user + "/" + toolID
	r.starts.mu.Lock()
	mu, ok := r.starts.m[key]
	if !ok {
		mu = &sync.Mutex{}
		r.starts.m[key] = mu
	}
	r.starts.mu.Unlock()
	mu.Lock()
	return mu.Unlock
}

// ports is nil until SetPorts; starting a service without it is a wiring bug,
// so it is reported clearly rather than panicking.
func (r *Runner) portPool() (Ports, error) {
	if r.ports == nil {
		return nil, errors.New("no port pool configured: service instances need one to be reachable")
	}
	return r.ports, nil
}

// ─────────────────────────────────────────────────────────────────────────
// 公共准备
// ─────────────────────────────────────────────────────────────────────────

// prepared is the resolved, validated shape both flavours need.
type prepared struct {
	tool     *tool.Tool
	paths    Paths
	view     PathView
	spec     *sandbox.Spec
	limiter  Limiter
	storages []storage.Storage
	// env is the unit's environment, without the port: a service appends
	// SRCOS_PORT once the pool has handed one over, and only then can a
	// declarative command be resolved.
	env []string
	// jobDir is a task's submission directory (a work.sh dropped there wins over
	// the tool's own declaration).
	jobDir string
	// jobCommand is a submission-time argv from job.json, which wins over
	// everything the tool declares.
	jobCommand []string
}

// argvFor resolves the unit's argv against its (now complete) environment.
//
// It is lazy because a declarative command may reference ${SRCOS_PORT}, which
// only exists after the port pool has answered.
func (p *prepared) argvFor(t *tool.Tool) ([]string, error) {
	if len(p.jobCommand) > 0 {
		return p.jobCommand, nil
	}
	return ResolveArgv(t, p.view, p.jobDir, p.env)
}

// jobCommandOf is job.json's explicit argv, if the submission carried one.
func jobCommandOf(j *job.Job) []string {
	if j == nil {
		return nil
	}
	return j.Command
}

// prepare resolves everything that does not depend on the backend: directories,
// templates, mount table, argv and resource limits.
//
// It is separate from start so that a failure here is reported before any
// port is taken or any unit is launched.
func (r *Runner) prepare(t *tool.Tool, j *job.Job, jobID string) (*prepared, error) {
	// A runner without a user can reconcile and reap records (they carry their
	// own user), but it must not start a unit: that would invent a workspace
	// path for nobody, and the instance would be unowned.
	if r.opts.User == "" {
		return nil, errors.New("this runner has no user: it can reconcile and reap instances, but not start them")
	}
	if len(t.RequiresStorages) > 0 && r.opts.Storages == nil {
		return nil, fmt.Errorf("tool %s requires storages %v but no StorageProvider is configured",
			t.ID, t.RequiresStorages)
	}

	// The named environment: its root is mounted read-only (in mountSpec) and
	// its variables go between the platform defaults and the tool's own. An
	// undeclared reference is a hard error — the alternative is a unit that
	// starts and then cannot find its interpreter.
	var envEnv []string
	if t.Environment != "" {
		if r.opts.Environments == nil {
			return nil, fmt.Errorf("tool %s declares environment %q but no environment provider is configured on this host",
				t.ID, t.Environment)
		}
		e, ok := r.opts.Environments.Get(t.Environment)
		if !ok {
			return nil, fmt.Errorf("tool %s declares environment %q, which is not declared in %s",
				t.ID, t.Environment, config.EnvironmentsPath(r.opts.ConfigDir))
		}
		envEnv = e.Env
	}

	paths := PathsFor(r.opts.ConfigDir, r.opts.User, t.ID, jobID)
	if err := paths.EnsureDirs(t); err != nil {
		return nil, err
	}

	view := NewPathView(t.Sandbox, paths, config.GatewayAPIBase(r.opts.ConfigDir), envEnv)

	spec, err := r.mountSpec(t, paths)
	if err != nil {
		return nil, err
	}
	outputs := job.EffectiveOutputs(j, t)
	if j != nil {
		if err := ValidateOutputMounts(spec, outputs, view.Degraded); err != nil {
			return nil, err
		}
	}

	res := t.Res()
	if j != nil {
		res = job.EffectiveResources(j, t)
	}
	env := view.Env(t, j)
	env = append(env, outputEnv(t, outputs, spec, view.Degraded)...)
	return &prepared{
		tool:       t,
		paths:      paths,
		view:       view,
		spec:       spec,
		env:        env,
		jobDir:     paths.JobDir,
		jobCommand: jobCommandOf(j),
		limiter:    BuildLimiter(res),
	}, nil
}

// mountSpec builds the sandbox view for one unit.
func (r *Runner) mountSpec(t *tool.Tool, p Paths) (*sandbox.Spec, error) {
	spec, err := BuildSpec(t, p, r.opts.Storages)
	if err != nil {
		return nil, err
	}
	// The named environment's root: read-only, at its own host path. Added here
	// rather than inside BuildSpec because the read side never resolves into it
	// (see environment.MountsFor).
	if t.Environment != "" && r.opts.Environments != nil {
		if e, ok := r.opts.Environments.Get(t.Environment); ok {
			if err := environment.MountsFor(spec, []environment.Environment{e}); err != nil {
				return nil, err
			}
		}
	}
	return spec, nil
}

// BuildSpec is the mount table for one unit: builtin (workspace, virtual home,
// tool package) → environment → data storages.
//
// Every entry is an exact path. Binding a parent would hand the sandbox
// everything under it that is group-readable (see package sandbox docs).
//
// It is exported because the read-only side needs the same mapping to turn a
// sandbox path back into a host path (an instance's artifacts, a file read):
// the mount table is the single definition of "what a tool can see", and a
// second implementation would be a second answer to a security question.
func BuildSpec(t *tool.Tool, p Paths, storages storage.Provider) (*sandbox.Spec, error) {
	spec := &sandbox.Spec{}
	for _, m := range []sandbox.Mount{
		{HostPath: p.Workspace, SandboxPath: sandbox.PathWorkspace, Mode: sandbox.ReadWrite, Origin: "builtin"},
		{HostPath: p.Home, SandboxPath: sandbox.HomePath(p.User), Mode: sandbox.ReadWrite, Origin: "builtin"},
		{HostPath: p.FlowRuns, SandboxPath: sandbox.PathFlow, Mode: sandbox.ReadWrite, Origin: "builtin"},
		{HostPath: t.PackageRootDir(), SandboxPath: sandbox.PathTool, Mode: sandbox.ReadOnly, Origin: "tool"},
	} {
		if err := spec.Add(m); err != nil {
			return nil, err
		}
	}

	// Environment mounts: host paths the tool author declared (conda trees,
	// module prefixes, .sif overlays). Read-only, and deliberately allowed to
	// be coarse because they hold no user data (AGENTS.md: 环境与数据要分开).
	for _, rm := range t.ROMounts {
		if !strings.HasPrefix(rm.SandboxPath, "/") {
			return nil, fmt.Errorf("ro_mounts: sandbox_path %q must be absolute", rm.SandboxPath)
		}
		if sandbox.SandboxPathIsReserved(rm.SandboxPath) {
			return nil, fmt.Errorf("ro_mounts: sandbox_path %q is inside a read-only system directory "+
				"(/usr /bin /lib* are bound read-only, so bubblewrap cannot create a mount point there) — "+
				"mount into %s instead, which is first on the sandbox PATH", rm.SandboxPath, sandbox.PathToolBin)
		}
		if _, err := os.Stat(rm.Host); err != nil {
			return nil, fmt.Errorf("ro_mounts: host %q is not readable: %w", rm.Host, err)
		}
		if err := spec.Add(sandbox.Mount{
			HostPath: rm.Host, SandboxPath: rm.SandboxPath, Mode: sandbox.ReadOnly, Origin: "env",
		}); err != nil {
			return nil, err
		}
	}

	// Data storages: the closure of ADR-020. What the tool declares here is
	// exactly what a `type: path` parameter may select from, so the three sets
	// stay identical by construction.
	if len(t.RequiresStorages) > 0 {
		if storages == nil {
			return nil, fmt.Errorf("tool %s requires storages %v but no StorageProvider is configured",
				t.ID, t.RequiresStorages)
		}
		sts, err := storages.ForTool(t.RequiresStorages)
		if err != nil {
			return nil, err
		}
		if err := storage.MountsFor(spec, sts); err != nil {
			return nil, err
		}
	}
	return spec, nil
}

// canProbeByName reports whether the backend can answer liveness from the
// deterministic unit name before Start returns. It is what makes a pre-start
// `starting` record safe: a later reconcile can find the unit instead of
// leaving a phantom record (or treating exit 0 as success).
func canProbeByName(b Backend) bool {
	p, ok := b.(interface{ CanProbeByName() bool })
	return ok && p.CanProbeByName()
}

// preRecordStarting reports whether RunTask may persist a `starting` record
// before Start returns.
//
//   - systemd local: the unit name is deterministic, so ReconcileTasks can ask
//     systemd ("is the unit there?" / "what is its verdict?").
//   - degraded local: the pid does not exist yet, so the record cannot name the
//     process. Writing it anyway is still the safer failure mode: a crashed
//     launcher leaves a record nobody can advance, which ReconcileTasks settles
//     as *unknown* (terminal) instead of leaving `pending` for the task queue to
//     read as "never ran" and execute a second time.
//   - sge / external: the unit identity only exists after a remote round-trip,
//     and a duplicate qsub is a real duplicate computation. Recovering from that
//     needs a submission-side marker, which is out of scope (docs/handoff.md).
func preRecordStarting(b Backend) bool {
	if canProbeByName(b) {
		return true
	}
	return b.Name() == "local"
}

// ─────────────────────────────────────────────────────────────────────────
// task
// ─────────────────────────────────────────────────────────────────────────

// RunTask executes a submitted job to completion.
//
// A non-zero exit from the tool is *data*, not an error: it is recorded on the
// instance and returned with a nil error. Callers distinguish "SRCOS could not
// run this" (error) from "the tool ran and failed" (state == failed).
func (r *Runner) RunTask(ctx context.Context, t *tool.Tool, loaded *job.Loaded) (*Instance, error) {
	return r.RunTaskWithStarted(ctx, t, loaded, nil)
}

// RunTaskWithStarted is RunTask with a callback invoked once the instance
// record says the unit is running. It exists for the quota admission layer: a
// reservation must stop counting the moment the record can count instead, or
// a single run would consume two quota slots.
func (r *Runner) RunTaskWithStarted(ctx context.Context, t *tool.Tool, loaded *job.Loaded, onStarted func()) (*Instance, error) {
	if t.Kind != tool.KindTask {
		return nil, fmt.Errorf("tool %s is kind %s; RunTask only handles %s", t.ID, t.Kind, tool.KindTask)
	}
	if loaded.ID == "" {
		return nil, errors.New("job has no id (the job directory name)")
	}

	prep, err := r.prepare(t, loaded.Job, loaded.ID)
	if err != nil {
		return nil, err
	}

	inst := &Instance{
		ID:         InstanceID(r.opts.User, t.ID, loaded.ID),
		User:       r.opts.User,
		Tool:       t.ID,
		ToolDigest: t.Digest,
		Kind:       string(t.Kind),
		JobName:    loaded.Job.Name,
		State:      StatePending,
		Backend:    string(t.Backend),
		Sandbox:    string(t.Sandbox),
		LogPath:    prep.paths.LogPath,
		WorkDir:    prep.paths.JobDir,
		Outputs:    job.EffectiveOutputs(loaded.Job, t),
		Tags:       loaded.Job.Tags,
		StartedAt:  time.Now().UTC(),
	}
	RecordSubmissionFacts(inst, t, loaded.Job)
	fail := func(format string, a ...any) *Instance {
		inst.State = StateFailed
		inst.Error = fmt.Sprintf(format, a...)
		inst.EndedAt = time.Now().UTC()
		latest, applied, uerr := UpdateInstance(prep.paths.RecordPath, func(cur *Instance) error {
			if cur.State == StateStopped {
				return ErrInstanceChanged
			}
			*cur = *inst
			return nil
		})
		if uerr == nil {
			if !applied {
				return latest
			}
			inst = latest
		}
		return inst
	}

	backend, err := r.backendFor(t)
	if err != nil {
		return fail("%v", err), nil
	}

	argv, err := prep.argvFor(t)
	if err != nil {
		return fail("%v", err), nil
	}
	req := StartRequest{
		Tool:       t,
		Job:        loaded.Job,
		Spec:       prep.spec,
		Paths:      prep.paths,
		View:       prep.view,
		Argv:       argv,
		Cwd:        prep.view.Cwd(),
		Env:        prep.env,
		Limiter:    prep.limiter,
		UnitName:   UnitName(inst.ID),
		LogPath:    prep.paths.LogPath,
		InstanceID: inst.ID,
	}

	// Persist the fact that a launch is under way before launching.
	//
	// With a deterministic unit name this also records the name, so a process
	// that dies between Start and the `running` write can be settled from
	// systemd's own verdict. Without one (degraded local) only `starting` is
	// written: the record then names no process, which is exactly what
	// ReconcileTasks needs in order to settle the submission as "launch outcome
	// unknown" instead of letting the queue run it a second time.
	if preRecordStarting(backend) {
		if canProbeByName(backend) {
			inst.UnitName = req.UnitName
			inst.BackendRef = req.UnitName
		}
		inst.State = StateStarting
		latest, applied, uerr := UpdateInstance(prep.paths.RecordPath, func(cur *Instance) error {
			if cur.State == StateStopped {
				return ErrInstanceChanged
			}
			*cur = *inst
			return nil
		})
		if uerr != nil {
			return nil, uerr
		}
		if !applied {
			return latest, nil
		}
		inst = latest
	}
	h, err := backend.Start(ctx, req)
	if err != nil {
		return fail("%v", err), nil
	}
	inst.BackendRef = h.Ref()
	if pr, ok := h.(PidReporter); ok {
		// A task needs the same treatment a service gets: without a user
		// systemd, the recorded pid (with the start time that pins the
		// incarnation) is the only way to stop it later — which is what
		// `flow cancel` and the admin console need.
		inst.PID, inst.PIDStart = pr.ChildPID()
	}
	inst.Command = h.Command()
	inst.Limiter = h.Limiter()
	inst.Mounts = renderMounts(prep.spec)
	inst.RequestedCPU, inst.RequestedMemory = requestedResources(t, loaded.Job)
	inst.State = StateRunning
	inst.LastActiveAt = inst.StartedAt
	latest, applied, uerr := UpdateInstance(prep.paths.RecordPath, func(cur *Instance) error {
		if cur.State == StateStopped {
			return ErrInstanceChanged
		}
		*cur = *inst
		return nil
	})
	if uerr != nil {
		_ = h.Stop(ctx)
		return nil, uerr
	}
	if !applied {
		// A stop landed while the backend was starting; do not resurrect the
		// record, and make sure the unit does not outlive it.
		_ = h.Stop(ctx)
		return latest, nil
	}
	inst = latest
	if onStarted != nil {
		onStarted()
	}

	// Degraded local (no user systemd) has neither RuntimeMaxSec nor a scheduler
	// h_rt: enforce walltime with a watchdog so a runaway task cannot outlive its
	// ceiling. systemd local and SGE enforce it themselves (P0-4 / h_rt), so the
	// watchdog is only for the plain-child path.
	var timedOut atomic.Bool
	var watchdog *time.Timer
	if local, ok := backend.(*Local); ok && !local.useSystemd() {
		if secs := walltimeSeconds(t, loaded.Job); secs > 0 {
			watchdog = time.AfterFunc(time.Duration(secs)*time.Second, func() {
				timedOut.Store(true)
				_ = h.Stop(context.Background())
			})
		}
	}

	status := h.Wait(ctx)
	if watchdog != nil {
		watchdog.Stop()
	}

	// A deliberate stop is the authority. `Cancel` / `flow cancel` / the reaper
	// run in another goroutine (or another process) and write `stopped` while this
	// waiter is blocked; letting the exit status overwrite it would report a
	// deliberate kill as a crash. The record is the shared decision point between
	// the two, so it is read back instead of assumed — and the stopped record is
	// returned as-is, because it already carries the ending.
	if persisted, err := LoadInstance(prep.paths.RecordPath); err == nil && persisted.State == StateStopped {
		return persisted, nil
	}

	finished := time.Now().UTC()
	switch {
	case ctx.Err() != nil:
		inst.ExitCode = status.Code
		inst.State = StateFailed
		inst.Error = "cancelled: " + ctx.Err().Error()
	default:
		applyExitStatus(inst, status)
		annotateWalltimeTimeout(inst, finished)
		if timedOut.Load() && inst.State == StateFailed {
			inst.Error = "exceeded walltime " + job.EffectiveResources(loaded.Job, t).Walltime
		}
	}

	// A doneWhen probe defers the real verdict: exit 0 then only means
	// "submitted", and success is decided by the probe (ADR-006). The job may
	// override the tool's declaration; a tool-level probe is the normal case for
	// a submitter whose work.sh only queues child jobs.
	probe := loaded.Job.DoneWhen
	if probe == nil && prep.tool.Completion != nil {
		probe = prep.tool.Completion.DoneWhen
	}
	if probe != nil && probe.Type == tool.DoneWhenExitCode {
		probe = nil
	}
	if probe != nil && inst.State == StateSucceeded {
		host, _, rerr := prep.spec.Resolve(probe.Path)
		if rerr != nil {
			inst.State = StateFailed
			inst.Error = fmt.Sprintf("doneWhen path %q: %v", probe.Path, rerr)
		} else {
			timeout := probeTimeout(prep.tool, loaded.Job)
			inst.State = StateSubmitted
			inst.DoneWhen = probe
			inst.DoneWhenHost = host
			inst.DoneWhenDeadline = time.Now().Add(timeout)
			// The process is over, but the unit is not done. Persisting the
			// intermediate state is what lets a restarted gateway keep waiting
			// instead of mistaking exit 0 for success (ADR-006).
			inst.EndedAt = time.Time{}
			inst.Duration = ""
			latest, applied, uerr := UpdateInstance(prep.paths.RecordPath, func(cur *Instance) error {
				if cur.State == StateStopped {
					return ErrInstanceChanged
				}
				*cur = *inst
				return nil
			})
			if uerr != nil {
				return nil, uerr
			}
			if !applied {
				return latest, nil
			}
			inst = latest
			err := r.waitForProbe(ctx, probe, host, timeout, prep.paths.RecordPath)
			if errors.Is(err, errProbeStopped) {
				if persisted, lerr := LoadInstance(prep.paths.RecordPath); lerr == nil {
					return persisted, nil
				}
				return inst, nil
			}
			finished = time.Now().UTC()
			if err != nil {
				inst.State = StateFailed
				inst.Error = err.Error()
			} else {
				inst.State = StateSucceeded
				inst.Error = ""
			}
		}
	}

	inst.EndedAt = finished
	inst.Duration = inst.EndedAt.Sub(inst.StartedAt).Round(time.Millisecond).String()

	// The probe can run for hours. A stop may have landed after our last poll
	// but before this save; the record is the authority, so do not overwrite it.
	if persisted, err := LoadInstance(prep.paths.RecordPath); err == nil && persisted.State == StateStopped {
		return persisted, nil
	}

	inst.Outputs = r.reportOutputs(prep.spec, job.EffectiveOutputs(loaded.Job, t), prep.view.Degraded)
	latest, applied, uerr = UpdateInstance(prep.paths.RecordPath, func(cur *Instance) error {
		if cur.State == StateStopped {
			return ErrInstanceChanged
		}
		*cur = *inst
		return nil
	})
	if uerr != nil {
		return nil, uerr
	}
	if !applied {
		return latest, nil
	}
	inst = latest
	r.auditInstance(inst, "instance.done", map[string]any{"state": string(inst.State), "exit": inst.ExitCode})
	return inst, nil
}

// errProbeStopped is the sentinel waitForProbe returns when the instance record
// says the user (or the reaper) stopped it while the probe was still polling.
var errProbeStopped = errors.New("instance stopped while waiting for the completion probe")

// probeTimeout is how long an unsatisfied probe may hold the instance.
//
// doneWhenTimeout is the tool author's explicit answer; the tool's walltime is
// the natural upper bound when it is absent. The 12h fallback exists only for a
// manifest that declares neither (legacy packages).
func probeTimeout(t *tool.Tool, j *job.Job) time.Duration {
	if t != nil && t.Completion != nil {
		if d := durationOr(t.Completion.DoneWhenTimeout, 0); d > 0 {
			return d
		}
	}
	if t != nil {
		res := t.Res()
		if j != nil {
			res = job.EffectiveResources(j, t)
		}
		if secs, err := tool.ParseWalltimeOrZero(res.Walltime); err == nil && secs > 0 {
			return time.Duration(secs) * time.Second
		}
	}
	return 12 * time.Hour
}

// waitForProbe polls a doneWhen probe until it is satisfied.
//
// The instance record is checked on every tick: the waiter's context is the
// queue's (background), so a deliberate stop in another process/goroutine is
// signalled through the record, not through cancellation.
// probePollEvery is how often a doneWhen probe is re-evaluated. A variable so
// tests can shrink it.
var probePollEvery = 2 * time.Second

func (r *Runner) waitForProbe(ctx context.Context, dw *tool.DoneWhen, host string, timeout time.Duration, recordPath string) error {
	if dw == nil || dw.Type == tool.DoneWhenExitCode || host == "" {
		return nil
	}
	deadline := time.Now().Add(timeout)
	t := time.NewTicker(probePollEvery)
	defer t.Stop()
	for {
		if persisted, err := LoadInstance(recordPath); err == nil {
			switch persisted.State {
			case StateStopped, StateStopping:
				return errProbeStopped
			}
		}
		if probeSatisfied(dw.Type, host) {
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("doneWhen probe %s(%s) not satisfied within %s", dw.Type, dw.Path, timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

func probeSatisfied(kind tool.DoneWhenType, host string) bool {
	fi, err := os.Stat(host)
	switch kind {
	case tool.DoneWhenFileExists:
		return err == nil
	case tool.DoneWhenDirNonEmpty:
		if err != nil || !fi.IsDir() {
			return false
		}
		entries, err := os.ReadDir(host)
		return err == nil && len(entries) > 0
	default:
		// Registration rejects unknown types; this is defence in depth, not a
		// fallback that can turn a typo into success.
		return false
	}
}

// ─────────────────────────────────────────────────────────────────────────
// service
// ─────────────────────────────────────────────────────────────────────────

// StartService brings up a long-running unit, waits for its healthcheck, and
// publishes a route for the proxy.
//
// The order matters: the port is acquired before the process starts (so the
// tool can bind it), the route is published only after the healthcheck passes
// (so the proxy never forwards into a half-started process), and every failure
// path releases the port.
func (r *Runner) StartService(ctx context.Context, t *tool.Tool, j *job.Job) (*Instance, error) {
	return r.StartServiceWithStarted(ctx, t, j, nil)
}

// StartServiceWithStarted is StartService with a callback invoked once the
// record says `starting` (the first state that consumes resources). The
// admission layer uses it to release its reservation before the healthcheck.
// saveUnlessStopped writes inst unless a deliberate stop has already won. The
// returned record is the on-disk truth; applied=false means the caller must not
// resurrect the unit or its other side effects.
func (r *Runner) saveUnlessStopped(path string, inst *Instance) (*Instance, bool, error) {
	return UpdateInstance(path, func(cur *Instance) error {
		if cur.State == StateStopped {
			return ErrInstanceChanged
		}
		*cur = *inst
		return nil
	})
}

// saveUnlessStoppedGeneration is the service variant: a service may replace a
// record left by a previous, already-stopped generation (same instance id), but
// must not resurrect the current generation after a cancel. StartedAt tells the
// two apart: a stop of this start has the same (or later) start time.
func (r *Runner) saveUnlessStoppedGeneration(path string, inst *Instance) (*Instance, bool, error) {
	return UpdateInstance(path, func(cur *Instance) error {
		if cur.State == StateStopped && !cur.StartedAt.Before(inst.StartedAt) {
			return ErrInstanceChanged
		}
		*cur = *inst
		return nil
	})
}

func (r *Runner) StartServiceWithStarted(ctx context.Context, t *tool.Tool, j *job.Job, onStarted func()) (*Instance, error) {
	if t.Kind != tool.KindService {
		return nil, fmt.Errorf("tool %s is kind %s; StartService only handles %s", t.ID, t.Kind, tool.KindService)
	}
	if t.Ingress == nil {
		return nil, fmt.Errorf("tool %s declares kind: service without ingress", t.ID)
	}
	pool, err := r.portPool()
	if err != nil {
		return nil, err
	}

	prep, err := r.prepare(t, j, "")
	if err != nil {
		return nil, err
	}

	inst := newServiceInstance(t, prep, j)
	minted := false
	fail := func(format string, a ...any) *Instance {
		inst.State = StateFailed
		inst.Error = fmt.Sprintf(format, a...)
		inst.EndedAt = time.Now().UTC()
		if minted {
			r.revokeInstanceCredential(inst)
		}
		latest, applied, uerr := r.saveUnlessStoppedGeneration(prep.paths.RecordPath, inst)
		if uerr == nil {
			if !applied {
				return latest
			}
			inst = latest
		}
		return inst
	}

	// An external backend runs nothing: forwarding has no argv, no port pool,
	// no credential and no ownership (design §3).
	if t.Backend == tool.BackendExternal {
		return r.startExternal(ctx, t, j, prep, onStarted)
	}

	// Mint the credential before the unit starts. It has to be mounted into the
	// instance's namespace, so it must exist before bwrap/apptainer is invoked.
	// The host file lives outside every shared mount; only this instance sees it.
	if t.Agent != nil {
		if err := r.issueAgentToken(t, inst); err != nil {
			return fail("agent credential: %v", err), nil
		}
		minted = true
		tokenPath := config.InstanceTokenPath(r.opts.ConfigDir, inst.ID)
		if prep.view.Degraded {
			// No namespace to bind into; the file's host path is the only option.
			prep.env = append(prep.env, "SRCOS_AGENT_TOKEN_FILE="+tokenPath)
		} else {
			if err := prep.spec.Add(sandbox.Mount{
				HostPath: tokenPath, SandboxPath: sandbox.PathAgentToken,
				Mode: sandbox.ReadOnly, Origin: "credential",
			}); err != nil {
				return fail("agent credential mount: %v", err), nil
			}
			prep.env = append(prep.env, "SRCOS_AGENT_TOKEN_FILE="+sandbox.PathAgentToken)
		}
	}

	backend, err := r.backendFor(t)
	if err != nil {
		return fail("%v", err), nil
	}

	port, err := pool.Acquire(inst.ID)
	if err != nil {
		return fail("no free port: %v", err), nil
	}
	// Every exit from here on either releases the port or keeps the instance.
	keepPort := false
	released := false
	defer func() {
		if !released && !keepPort {
			pool.Release(port)
		}
	}()
	inst.Endpoint = route.Target{Host: "127.0.0.1", Port: port}.String()

	// The tool is told which port to bind; without this the port pool and the
	// tool would have to agree by convention. The environment is completed first
	// because a declarative command may reference it as ${SRCOS_PORT}.
	prep.env = append(prep.env, "SRCOS_PORT="+strconv.Itoa(port))
	argv, err := prep.argvFor(t)
	if err != nil {
		return fail("resolve command: %v", err), nil
	}

	req := StartRequest{
		Tool:         t,
		Job:          j,
		Spec:         prep.spec,
		Paths:        prep.paths,
		View:         prep.view,
		Argv:         argv,
		Cwd:          prep.view.Cwd(),
		Env:          prep.env,
		Limiter:      prep.limiter,
		UnitName:     UnitName(inst.ID),
		LogPath:      prep.paths.LogPath,
		InstanceID:   inst.ID,
		WantEndpoint: true,
	}

	// Local units get a persisted name before Start, for the same crash window
	// as a task. Only backends that can probe by name are pre-recorded; the
	// degraded pid path is not known yet.
	if canProbeByName(backend) {
		inst.UnitName = req.UnitName
		inst.BackendRef = req.UnitName
		inst.State = StateStarting
		latest, applied, uerr := r.saveUnlessStoppedGeneration(prep.paths.RecordPath, inst)
		if uerr != nil {
			if minted {
				r.revokeInstanceCredential(inst)
			}
			return nil, uerr
		}
		if !applied {
			if minted {
				r.revokeInstanceCredential(inst)
			}
			return latest, nil
		}
		inst = latest
	}
	h, err := backend.Start(ctx, req)
	if err != nil {
		return fail("%v", err), nil
	}
	inst.BackendRef = h.Ref()
	if pr, ok := h.(PidReporter); ok {
		// Degraded mode: SRCOS owns the process, so its pid — with the start
		// time that pins the incarnation — is what a later `svc stop`, or a
		// reaper running in another process, has to work with.
		inst.PID, inst.PIDStart = pr.ChildPID()
	}
	inst.Command = h.Command()
	inst.Limiter = h.Limiter()
	// A backend that publishes its own endpoint is authoritative about where it
	// is reachable: the local pool's guess does not apply (an SGE job tunnels to
	// a compute node; an external backend is declared elsewhere). The pool
	// reservation is handed back rather than held for a port nothing listens on.
	if h.WantEndpoint() {
		ep, ok := h.Endpoint()
		if !ok {
			_ = h.Stop(context.Background())
			return fail("backend %s did not publish an endpoint", backend.Name()), nil
		}
		inst.Endpoint = ep.String()
		pool.Release(port)
		released = true
	}
	inst.Mounts = renderMounts(prep.spec)
	inst.RequestedCPU, inst.RequestedMemory = requestedResources(t, j)
	if secs := walltimeSeconds(t, j); secs > 0 {
		// The scheduler's own ceiling, when the tool declares one: the seed the
		// renewal pass compares against. It lives on the record so a restart
		// keeps renewing a service that outlives the gateway.
		inst.LeaseExpiresAt = inst.StartedAt.Add(time.Duration(secs) * time.Second)
	}
	inst.State = StateStarting
	latest, applied, uerr := r.saveUnlessStoppedGeneration(prep.paths.RecordPath, inst)
	if uerr != nil {
		_ = h.Stop(context.Background())
		if minted {
			r.revokeInstanceCredential(inst)
		}
		return nil, uerr
	}
	if !applied {
		_ = h.Stop(context.Background())
		if minted {
			r.revokeInstanceCredential(inst)
		}
		return latest, nil
	}
	inst = latest
	if onStarted != nil {
		onStarted()
	}

	if err := r.healthcheck(ctx, t, h, port, prep); err != nil {
		_ = h.Stop(context.Background())
		return fail("healthcheck: %v", err), nil
	}

	// The pool probes a candidate by binding and closing it, so between that
	// close and the service's own bind another process of the same OS user can
	// take the port. The healthcheck cannot tell the difference: it only asks
	// "does something answer?", and the gateway would then forward this
	// instance's /proxy traffic to the squatter — same origin, so a hijacked
	// session rather than a mere collision. The last step before publishing the
	// route is therefore to prove that every listener on the port is a process
	// this instance started.
	//
	// A backend that publishes its own endpoint (SGE, external) owns the port's
	// fate elsewhere and never used the pool this way; external services are
	// started by startExternal, which never gets here.
	//
	// Boundary: this closes the *startup* window. A listener added later —
	// SO_REUSEPORT allows one while we hold the listen socket — is invisible to
	// a start-time check; that needs socket activation, which the tool contract
	// does not have.
	if !h.WantEndpoint() {
		if err := verifyListeningOwners(inst, h, port); err != nil {
			_ = h.Stop(context.Background())
			return fail("%v", err), nil
		}
	}

	inst.State = StateRunning
	inst.Healthcheck = "ok"
	latest, applied, uerr = r.saveUnlessStoppedGeneration(prep.paths.RecordPath, inst)
	if uerr != nil {
		_ = h.Stop(context.Background())
		if minted {
			r.revokeInstanceCredential(inst)
		}
		return nil, uerr
	}
	if !applied {
		_ = h.Stop(context.Background())
		if minted {
			r.revokeInstanceCredential(inst)
		}
		return latest, nil
	}
	inst = latest

	target, err := route.ParseTarget(inst.Endpoint)
	if err != nil {
		_ = h.Stop(context.Background())
		return fail("%v", err), nil
	}
	if err := r.publishRoute(t, inst, target); err != nil {
		_ = h.Stop(context.Background())
		return fail("publish route: %v", err), nil
	}

	keepPort = true
	return inst, nil
}

// newServiceInstance is the record both service paths start from — the one
// SRCOS instantiates and the one it forwards to. They differ in where the
// endpoint comes from, not in what an instance *is*.
func newServiceInstance(t *tool.Tool, prep *prepared, j *job.Job) *Instance {
	// The caller's display name wins: the form's "任务名" and `svc start -n`
	// are facts about this instance, not about the tool. Falling back to the
	// tool name keeps unnamed starts readable.
	name := t.Name
	if j != nil && strings.TrimSpace(j.Name) != "" {
		name = j.Name
	}
	inst := &Instance{
		ID:         InstanceID(prep.paths.User, t.ID, ""),
		User:       prep.paths.User,
		Tool:       t.ID,
		ToolDigest: t.Digest,
		Kind:       string(t.Kind),
		JobName:    name,
		State:      StatePending,
		Backend:    string(t.Backend),
		Sandbox:    string(t.Sandbox),
		LogPath:    prep.paths.LogPath,
		WorkDir:    prep.paths.Workspace,
		RoutePath:  route.DefaultPath(prep.paths.User, t.ID),
		StartedAt:  time.Now().UTC(),
		Ingress:    IngressForTool(t),
	}
	inst.LastActiveAt = inst.StartedAt
	if j != nil {
		inst.Tags = j.Tags
	}
	RecordSubmissionFacts(inst, t, j)
	return inst
}

// RecordSubmissionFacts copies the submission's identity into the record at
// submit/start time (ADR-030): the params, the tool's version label as it was
// then, the effective walltime, and whether this was a script submission.
// The record is platform-owned (not mounted into the sandbox), so display and
// rerun read it instead of the tool-writable job.json.
func RecordSubmissionFacts(inst *Instance, t *tool.Tool, j *job.Job) {
	if t != nil {
		inst.ToolVersion = t.Version
	}
	if j == nil {
		return
	}
	inst.Params = j.Params
	inst.ScriptSubmission = len(j.Command) > 0
	if t != nil {
		inst.RequestedWalltime = job.EffectiveResources(j, t).Walltime
	}
}

// startExternal forwards to a backend that already runs (design §3).
//
// It shares everything it can with StartService — the record, the healthcheck,
// the route — and differs only where "nothing is started" matters: no port
// pool, no argv, no credential, and no ownership.
func (r *Runner) startExternal(ctx context.Context, t *tool.Tool, j *job.Job, prep *prepared, onStarted func()) (*Instance, error) {
	inst := newServiceInstance(t, prep, j)
	fail := func(format string, a ...any) *Instance {
		inst.State = StateFailed
		inst.Error = fmt.Sprintf(format, a...)
		inst.EndedAt = time.Now().UTC()
		latest, applied, uerr := UpdateInstance(prep.paths.RecordPath, func(cur *Instance) error {
			if cur.State == StateStopped {
				return ErrInstanceChanged
			}
			*cur = *inst
			return nil
		})
		if uerr == nil {
			if !applied {
				return latest
			}
			inst = latest
		}
		return inst
	}

	backend, err := r.backendFor(t)
	if err != nil {
		return fail("%v", err), nil
	}
	h, err := backend.Start(ctx, StartRequest{
		Tool:         t,
		Job:          j,
		Spec:         prep.spec,
		Paths:        prep.paths,
		View:         prep.view,
		LogPath:      prep.paths.LogPath,
		InstanceID:   inst.ID,
		WantEndpoint: true,
	})
	if err != nil {
		return fail("%v", err), nil
	}
	target, ok := h.Endpoint()
	if !ok {
		return fail("backend %s did not publish an endpoint", backend.Name()), nil
	}
	inst.Endpoint = target.String()
	inst.Limiter = h.Limiter()
	inst.State = StateStarting
	latest, applied, uerr := r.saveUnlessStoppedGeneration(prep.paths.RecordPath, inst)
	if uerr != nil {
		return nil, uerr
	}
	if !applied {
		// A deliberate stop already won before the healthcheck began.
		return latest, nil
	}
	inst = latest
	if onStarted != nil {
		onStarted()
	}

	// Fail fast if the stop landed between the record write and the probe:
	// waiting out the healthcheck of an instance nobody wants is pure delay.
	if cur, lerr := LoadInstance(prep.paths.RecordPath); lerr == nil &&
		cur.State == StateStopped && !cur.StartedAt.Before(inst.StartedAt) {
		return cur, nil
	}

	path, timeout, grace := healthcheckSpec(t)
	if grace > timeout {
		timeout = grace
	}
	if err := probeHTTP(ctx, target, path, timeout, h); err != nil {
		return fail("healthcheck: %v", err), nil
	}

	inst.State = StateRunning
	inst.Healthcheck = "ok"
	if err := r.publishRoute(t, inst, target); err != nil {
		return fail("publish route: %v", err), nil
	}
	latest, applied, uerr = r.saveUnlessStoppedGeneration(prep.paths.RecordPath, inst)
	if uerr != nil {
		if r.opts.Routes != nil {
			r.opts.Routes.DeleteInstance(inst.User, inst.Tool, inst.ID)
		}
		return nil, uerr
	}
	if !applied {
		// The stop won during the healthcheck: withdraw the route just published
		// and report the on-disk truth. Resurrecting it here is exactly the race
		// the generation guard exists to prevent (local/SGE already had it).
		if r.opts.Routes != nil {
			r.opts.Routes.DeleteInstance(inst.User, inst.Tool, inst.ID)
		}
		return latest, nil
	}
	inst = latest
	r.auditInstance(inst, "instance.forwarded", map[string]any{"endpoint": target.String()})
	return inst, nil
}

// publishRoute puts one instance into the routing table the proxy reads.
func (r *Runner) publishRoute(t *tool.Tool, inst *Instance, target route.Target) error {
	if r.opts.Routes == nil {
		return nil
	}
	return r.opts.Routes.Put(route.Entry{
		User:        inst.User,
		Tool:        inst.Tool,
		InstanceID:  inst.ID,
		Path:        inst.RoutePath,
		Target:      target,
		WebSocket:   t.Ingress.WebSocketEnabled(),
		BWLimit:     t.Ingress.BWLimit,
		BackendPath: t.Ingress.BackendPath,
		State:       string(inst.State),
	})
}

// issueAgentToken mints the credential a hosted agent uses (A1).
//
// The plaintext is written to a host path outside every shared mount; the
// caller bind-mounts it read-only at sandbox.PathAgentToken for this instance
// only. The path is handed to the tool as SRCOS_AGENT_TOKEN_FILE, never as a
// secret environment value.
func (r *Runner) issueAgentToken(t *tool.Tool, inst *Instance) error {
	if t.Agent == nil {
		return nil
	}
	if r.opts.AgentTokens == nil {
		return errors.New("this tool hosts an agent but no agent-token store is wired on this host")
	}
	plaintext, err := r.opts.AgentTokens.MintInstance(inst.User, inst.ID, t.Agent.MCP, t.Agent.Tools)
	if err != nil {
		return err
	}
	path := config.InstanceTokenPath(r.opts.ConfigDir, inst.ID)
	root := config.DataDir(r.opts.ConfigDir)
	if err := safefs.MkdirAllBeneath(root, filepath.Dir(path), 0o700); err != nil {
		_, _ = r.opts.AgentTokens.RevokeInstance(inst.ID)
		return err
	}
	if err := safefs.WriteFileBeneath(root, path, []byte(plaintext+"\n"), 0o600); err != nil {
		_, _ = r.opts.AgentTokens.RevokeInstance(inst.ID)
		return err
	}
	r.auditInstance(inst, "agenttoken.mint", map[string]any{
		"scopes": strings.Join(t.Agent.MCP, ","),
		"tools":  strings.Join(t.Agent.Tools, ","),
	})
	return nil
}

// healthcheck polls the instance's ingress until it answers, because a process
// that has started is not a service that is ready (Jupyter needs 5-15s).
func (r *Runner) healthcheck(ctx context.Context, t *tool.Tool, h Handle, port int, prep *prepared) error {
	path, timeout, grace := healthcheckSpec(t)
	if grace > timeout {
		timeout = grace
	}

	// A backend that publishes its own endpoint (SGE, over a rendezvous file)
	// is authoritative: the local port pool's guess does not apply on a
	// compute node.
	if h.WantEndpoint() {
		ep, ok := h.Endpoint()
		if !ok {
			return errors.New("backend did not publish an endpoint")
		}
		return probeHTTP(ctx, ep, path, timeout, h)
	}
	return probeHTTP(ctx, route.Target{Host: "127.0.0.1", Port: port}, path, timeout, h)
}

// healthcheckSpec is the probe path, deadline and startup grace a tool
// declares. A grace larger than the timeout extends the total wait: a Shiny app
// that loads R packages for three minutes should declare timeout: 60s plus
// startup_grace: 180s, not pretend its first probe can succeed in 60s.
func healthcheckSpec(t *tool.Tool) (string, time.Duration, time.Duration) {
	path := "/"
	timeout := 120 * time.Second
	var grace time.Duration
	if t != nil && t.Ingress != nil {
		hc := t.Ingress.Healthcheck
		if hc == nil {
			return path, timeout, grace
		}
		if hc.Path != "" {
			path = hc.Path
		}
		timeout = durationOr(hc.Timeout, timeout)
		grace = durationOr(hc.StartupGrace, 0)
	}
	return path, timeout, grace
}

// durationOr parses either a Go duration ("60s", "3m") or the H:MM:SS
// walltime spelling. Tool examples use both, and silently falling back on one
// spelling is how a declared 180s grace used to become the 120s default.
func durationOr(raw string, fallback time.Duration) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d
	}
	if secs, err := tool.ParseWalltime(raw); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	return fallback
}

func probeHTTP(ctx context.Context, target route.Target, path string, timeout time.Duration, h Handle) error {
	url := "http://" + target.String() + path
	client := &http.Client{Timeout: 5 * time.Second}
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		if !h.Alive() {
			return fmt.Errorf("process exited before it became ready (last probe: %v)", lastErr)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err == nil {
			resp.Body.Close()
			// Any HTTP answer means the server is listening and speaking; a
			// 401/403 is a login page, which is a perfectly healthy service.
			return nil
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return fmt.Errorf("not ready after %s: %v", timeout, lastErr)
}

// StopService stops a service instance and withdraws its route.
func (r *Runner) StopService(ctx context.Context, inst *Instance) error {
	original := inst
	path := InstancePath(r.opts.ConfigDir, inst.ID)
	if !inst.State.Terminal() {
		inst.State = StateStopping
		latest, _, uerr := UpdateInstance(path, func(cur *Instance) error {
			if cur.State.Terminal() {
				return ErrInstanceChanged
			}
			cur.State = StateStopping
			return nil
		})
		if uerr == nil {
			inst = latest
		}
	}

	// Withdraw the route first: a request arriving mid-stop should get a
	// "starting" page, not a 502 into a dying process.
	if r.opts.Routes != nil {
		r.opts.Routes.DeleteInstance(inst.User, inst.Tool, inst.ID)
	}

	var err error
	if b, ok := r.opts.Backends[inst.Backend]; ok {
		if stopper, ok := b.(UnitStopper); ok {
			err = stopper.StopUnit(ctx, inst)
		}
	}
	r.releaseInstancePort(inst)

	inst.State = StateStopped
	inst.EndedAt = time.Now().UTC()
	inst.Duration = inst.EndedAt.Sub(inst.StartedAt).Round(time.Millisecond).String()
	if err != nil {
		inst.Error = "stop: " + err.Error()
	}
	// The credential's lifetime is the instance's: revoke it on the way out,
	// whichever way the instance is leaving (explicit stop, the reaper, an admin
	// stopping someone else's service).
	r.revokeInstanceCredential(inst)
	// Do not turn a run that finished while we were stopping it into "stopped":
	// the waiter's terminal verdict is the authority, and this write must lose.
	latest, _, uerr := UpdateInstance(path, func(cur *Instance) error {
		if cur.State.Terminal() {
			return ErrInstanceChanged
		}
		*cur = *inst
		return nil
	})
	if uerr != nil {
		return uerr
	}
	// UpdateInstance returns the record it read/wrote; the caller still holds
	// the original pointer and uses it for the response, so copy the outcome
	// back (a deliberate stop must report "stopped", not "stopping").
	*original = *latest
	return nil
}

// revokeInstanceCredential ends the credential minted for one instance (A1).
//
// The credential's lifetime is the instance's, and an instance can end without
// StopService running (a crash, or a periodic reconcile that found the process
// gone), so the revoke lives here rather than inside StopService alone. A
// missing credential is not an error: an instance without `agent:` never had
// one.
func (r *Runner) revokeInstanceCredential(inst *Instance) {
	if r.opts.AgentTokens == nil || inst == nil {
		return
	}
	if _, err := r.opts.AgentTokens.RevokeInstance(inst.ID); err != nil {
		log.Printf("[srcos] revoke instance credential %s: %v", inst.ID, err)
		return
	}
	tokenPath := config.InstanceTokenPath(r.opts.ConfigDir, inst.ID)
	_ = os.Remove(tokenPath)
	_ = os.Remove(filepath.Dir(tokenPath)) // only succeeds when empty; best effort
	r.auditInstance(inst, "agenttoken.revoke", nil)
}

// UnitStopper is implemented by backends that can stop a unit without holding
// the live Handle: the reaper, `svc stop`, and startup reconciliation all run
// in a process that may not be the one that started the unit (and after a
// restart, no process holds it at all).
//
// It receives the whole record because a backend may not have a name to work
// with: in the degraded mode there is no unit, only the pid SRCOS started.
type UnitStopper interface {
	StopUnit(ctx context.Context, inst *Instance) error
}

// UnitRenewer is implemented by backends whose unit has a scheduler-imposed
// ceiling that the platform can push out instead of accepting as the end of
// the unit (SGE's `h_rt`, renewed with `qalter`).
//
// It receives the record because the renewal runs on the scan tick, in the
// gateway process, which does not hold the live Handle. The backend updates
// inst.LeaseExpiresAt in place when it renews; the caller persists the record.
type UnitRenewer interface {
	UnitRenew(ctx context.Context, inst *Instance, t *tool.Tool) (bool, error)
}

// UnitReattacher is implemented by backends that must re-establish runtime
// state the platform owns before an instance can be routed again after a
// restart (an SGE service's ssh -L tunnel is a child process, not something a
// record can describe).
//
// Returning an error means the instance cannot be adopted: the caller settles
// it and withdraws the route, and the backend is responsible for not leaving a
// running unit behind with no way to reach it.
type UnitReattacher interface {
	ReattachUnit(ctx context.Context, inst *Instance) error
}

// UnitLeaseWarner is implemented by backends that can tell whether a unit is
// close to a ceiling the platform cannot move (or has failed to move). It
// returns a human-readable reason and whether a warning is due; the caller owns
// deduplication and the record.
type UnitLeaseWarner interface {
	LeaseWarning(inst *Instance) (string, bool)
}

// LeaseWarning is one service that is close to its scheduler ceiling.
type LeaseWarning struct {
	InstanceID string
	Reason     string
}

// ─────────────────────────────────────────────────────────────────────────
// 回收
// ─────────────────────────────────────────────────────────────────────────

// Reaper enforces service lifecycle limits.
//
// Idle reaping is intentionally conservative: HPC queue wait makes a restart
// expensive, so the reaper only stops a service that is genuinely idle, and
// never one with an open WebSocket (a notebook the user left open is not idle
// even if it is quiet).
type Reaper struct {
	Runner *Runner
	// ActiveWS reports whether an instance currently has live connections.
	ActiveWS func(instanceID string) bool
	// LastActive returns the newest observed activity for an instance, or the
	// zero time when the caller has none to offer.
	//
	// It exists because the *record* only knows when the instance started:
	// activity is only observable where the traffic is, which is the proxy (the
	// gateway's, or a second process's). Without this, idleTTL would measure
	// "time since start" and a notebook someone has been working in all
	// afternoon would be reaped mid-thought.
	LastActive func(instanceID string) time.Time
}

// reloadForWrite re-reads a record the scan tick may act on.
//
// The tick's snapshot is shared and read-only (see ScanLoop): a consumer that
// mutates a record must not touch the snapshot element, or a later consumer
// would persist this one's half-finished state the next time it calls
// SaveInstance. Re-reading is also how a consumer sees a record another process
// settled since the snapshot was taken. A record that is gone is skipped — the
// same tolerance PruneInstances has.
func (r *Runner) reloadForWrite(id string) (*Instance, bool) {
	inst, err := LoadInstance(InstancePath(r.opts.ConfigDir, id))
	if err != nil {
		return nil, false
	}
	return inst, true
}

// isReconcilableService reports whether a record is a live service the periodic
// reconcile may settle. `external` is skipped: SRCOS does not own that process,
// so a momentarily unreachable upstream must not be recorded as dead.
func isReconcilableService(inst *Instance) bool {
	return inst.Kind == string(tool.KindService) &&
		!inst.State.Terminal() &&
		inst.Backend != string(tool.BackendExternal)
}

// isRenewableService reports whether a record is a live service whose scheduler
// lease renewal may apply.
func isRenewableService(inst *Instance) bool {
	return inst.Kind == string(tool.KindService) && !inst.State.Terminal()
}

// isLeaseWarnCandidate reports whether a record is a live service that declares
// a scheduler deadline worth warning about.
func isLeaseWarnCandidate(inst *Instance) bool {
	return isRenewableService(inst) && !inst.LeaseExpiresAt.IsZero()
}

// startSettleGrace is how long a task may sit in `starting` before
// ReconcileTasks is willing to settle it.
//
// A live launcher advances the record to `running` in milliseconds, but a scan
// tick can land in between — and for the windows the platform cannot see (a
// unit systemd has not created yet) every probe says "dead". Two minutes is an
// upper bound on that window, not a normal delay: it only ever applies to a
// record whose launcher died. SGE does not take this path (preRecordStarting is
// false there).
const startSettleGrace = 2 * time.Minute

// needsTaskReconcile reports whether a record is a task that had a process:
// `pending` is a queue position (the task queue owns it), and terminal states
// are already decided.
func needsTaskReconcile(inst *Instance) bool {
	if inst.Kind != string(tool.KindTask) {
		return false
	}
	switch inst.State {
	case StatePending, StateSucceeded, StateFailed, StateStopped:
		return false
	}
	return true
}

// Sweep performs one pass and returns the instances it stopped.
//
// insts is a shared read-only snapshot (see ScanLoop); every candidate is
// re-read before it is acted on.
func (rp *Reaper) Sweep(ctx context.Context, now time.Time, insts []*Instance) ([]string, error) {
	if rp.Runner.ports == nil {
		return nil, errors.New("reaper needs the port pool to release ports")
	}
	var stopped []string
	var problems []string
	for _, snap := range insts {
		if !isReapable(snap) {
			continue
		}
		inst, ok := rp.Runner.reloadForWrite(snap.ID)
		if !ok || !isReapable(inst) {
			continue
		}
		t, err := findTool(rp.Runner.opts.ToolsDir, inst.Tool)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", inst.ID, err))
			continue
		}
		if t.Lifecycle == nil {
			continue
		}

		reason := ""
		if maxLife := parseDurationOr(t.Lifecycle.MaxLifetime, 0); maxLife > 0 &&
			now.Sub(inst.StartedAt) > maxLife {
			reason = "maxLifetime exceeded"
		}
		if reason == "" {
			idleTTL := parseDurationOr(t.Lifecycle.IdleTTL, 0)
			// A backend on a cluster queues for minutes to hours, so idle
			// reaping is opt-in there (ADR-015).
			if t.Backend != tool.BackendSGE && idleTTL > 0 {
				lastActive := inst.LastActiveAt
				if rp.LastActive != nil {
					if observed := rp.LastActive(inst.ID); observed.After(lastActive) {
						lastActive = observed
					}
				}
				if !lastActive.IsZero() && now.Sub(lastActive) > idleTTL {
					if rp.ActiveWS != nil && rp.ActiveWS(inst.ID) {
						continue // open WebSocket: not idle, whatever the clock says
					}
					reason = "idle past idleTTL"
				}
			}
		}
		if reason == "" {
			continue
		}
		if err := rp.Runner.StopService(ctx, inst); err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", inst.ID, err))
			continue
		}
		stopped = append(stopped, inst.ID+" ("+reason+")")
		rp.Runner.auditInstance(inst, "instance.reaped", map[string]any{"reason": reason})
	}
	if len(problems) > 0 {
		return stopped, errors.New(strings.Join(problems, "; "))
	}
	return stopped, nil
}

// Reconcile brings the records and the routing table back in line with reality
// after a SRCOS restart.
//
// It is the counterpart of the reaper: the reaper ends things that should be
// gone, Reconcile adopts things that are still there. Without it, a restart
// would either lose every live service's route or leave orphan processes with
// no record.
func (r *Runner) Reconcile(ctx context.Context) (adopted, orphaned []string, err error) {
	if r.ports == nil {
		return nil, nil, errors.New("reconcile needs the port pool")
	}
	insts, err := ListInstances(r.opts.ConfigDir)
	if err != nil {
		return nil, nil, err
	}
	var problems []string
	for _, inst := range insts {
		if inst.Kind != string(tool.KindService) {
			continue
		}
		// The tool package has to still exist: reconcile needs its record to be
		// meaningful, and a missing package is a problem worth reporting rather
		// than something to silently adopt.
		if _, terr := findTool(r.opts.ToolsDir, inst.Tool); terr != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", inst.ID, terr))
			continue
		}
		_, port, perr := splitEndpoint(inst.Endpoint)
		if perr != nil {
			continue
		}

		// Prefer the stricter "definitively gone" question when the backend can
		// answer it: UnitAlive calls an `activating` unit dead, and orphaning a
		// service systemd is restarting would withdraw a route that is about to
		// come back. A backend that only implements UnitAlive (external) keeps
		// its old behavior.
		alive := false
		var backend Backend
		if b, ok := r.opts.Backends[inst.Backend]; ok {
			backend = b
			if goner, ok := b.(UnitGoner); ok {
				alive = !goner.UnitGone(ctx, inst)
			} else if prober, ok := b.(UnitProber); ok {
				alive = prober.UnitAlive(ctx, inst)
			}
		}

		switch {
		case alive && !inst.State.Terminal():
			// A backend that owns runtime state the platform cannot rebuild must
			// re-establish it before the instance is routed again: an SGE service's
			// ssh -L tunnel is a child process that may or may not have outlived the
			// gateway. On failure the instance is settled, not adopted, so traffic
			// is never sent at a dead loopback port.
			if reattacher, ok := backend.(UnitReattacher); ok {
				if rerr := reattacher.ReattachUnit(ctx, inst); rerr != nil {
					inst.State = StateStopped
					inst.EndedAt = time.Now().UTC()
					inst.Error = "found unreachable during startup reconcile: " + rerr.Error()
					latest, _, _ := UpdateInstance(InstancePath(r.opts.ConfigDir, inst.ID), func(cur *Instance) error {
						if cur.State.Terminal() {
							return ErrInstanceChanged
						}
						*cur = *inst
						return nil
					})
					inst = latest
					r.releaseInstancePort(inst)
					if r.opts.Routes != nil {
						r.opts.Routes.DeleteInstance(inst.User, inst.Tool, inst.ID)
					}
					orphaned = append(orphaned, inst.ID)
					r.auditInstance(inst, "instance.orphaned", map[string]any{"error": inst.Error})
					continue
				}
			}
			// Still running: re-pin its port so it is not handed to a second
			// instance, and re-publish the route the in-memory table lost.
			if r.ports != nil {
				if err := r.ports.Reserve(port, inst.ID); err != nil {
					problems = append(problems, fmt.Sprintf("%s: %v", inst.ID, err))
					continue
				}
			}
			if r.opts.Routes != nil {
				_ = r.opts.Routes.Put(route.Entry{
					User:       inst.User,
					Tool:       inst.Tool,
					InstanceID: inst.ID,
					Path:       inst.RoutePath,
					Target:     route.Target{Host: "127.0.0.1", Port: port},
					WebSocket:  true,
					State:      string(inst.State),
				})
			}
			adopted = append(adopted, inst.ID)
			r.auditInstance(inst, "instance.adopted", nil)

		case !alive && !inst.State.Terminal():
			// The record says running but nothing is: mark it stopped so the
			// user sees the truth instead of a card that 502s.
			//
			// Unlike ReconcileServices this releases the port before the write,
			// which is safe only because of *when* it runs: the startup pass owns
			// the process-wide port pool (nothing else has acquired from it yet),
			// so there is no second writer for a failed save to confuse. The
			// periodic pass has no such guarantee and writes first.
			inst.State = StateStopped
			inst.EndedAt = time.Now().UTC()
			inst.Error = "found stopped during startup reconcile"
			latest, _, _ := UpdateInstance(InstancePath(r.opts.ConfigDir, inst.ID), func(cur *Instance) error {
				if cur.State.Terminal() {
					return ErrInstanceChanged
				}
				*cur = *inst
				return nil
			})
			inst = latest
			r.releaseInstancePort(inst)
			if r.opts.Routes != nil {
				r.opts.Routes.DeleteInstance(inst.User, inst.Tool, inst.ID)
			}
			orphaned = append(orphaned, inst.ID)
			r.auditInstance(inst, "instance.orphaned", map[string]any{"error": inst.Error})
		}
	}
	sort.Strings(adopted)
	sort.Strings(orphaned)
	if len(problems) > 0 {
		err = errors.New(strings.Join(problems, "; "))
	}
	return adopted, orphaned, err
}

// ReconcileServices settles *service* records whose process is definitively
// gone.
//
// Reconcile (the startup pass) decides adopt-vs-orphan once; this is its
// periodic counterpart. It asks the stricter UnitGone question, so a unit
// systemd is restarting is left alone rather than orphaned, and it runs on the
// scan tick so a service that dies *after* startup does not leave a record
// saying "running" forever — with a route republished to a port nothing listens
// on. A task has ReconcileTasks for the same reason; a service had only the
// startup pass.
//
// `external` is skipped: SRCOS does not own that process, so a momentarily
// unreachable upstream (a restart, a brief outage) must not be recorded as a
// dead instance — that would withdraw a route the operator relies on.
//
// A backend is considered when it can answer the question one of two ways: the
// strict UnitGone check (a unit systemd is restarting is not gone), or — for a
// backend that owns runtime state the record cannot describe — UnitReattacher,
// where re-establishing the state (an SGE ssh tunnel) is the same question. A
// backend that can do neither is skipped rather than guessed at.
func (r *Runner) ReconcileServices(ctx context.Context, insts []*Instance) (orphaned []string, err error) {
	var problems []string
	for _, snap := range insts {
		if !isReconcilableService(snap) {
			continue
		}
		inst, ok := r.reloadForWrite(snap.ID)
		if !ok || !isReconcilableService(inst) {
			continue
		}
		b, ok := r.opts.Backends[inst.Backend]
		if !ok {
			continue
		}

		// Two ways a backend answers "is this service still reachable": the
		// strict UnitGone question (a systemd unit that is restarting is not
		// gone), or — for a backend that owns runtime state the record cannot
		// describe, like an SGE ssh tunnel — by trying to re-establish it. A
		// tunnel that survived needs nothing; one that did not is settled here
		// rather than left routing traffic at a dead loopback port until the
		// next gateway restart.
		dead := false
		var deadErr error
		if goner, ok := b.(UnitGoner); ok {
			dead = goner.UnitGone(ctx, inst)
		} else if reattacher, ok := b.(UnitReattacher); ok {
			deadErr = reattacher.ReattachUnit(ctx, inst)
			dead = deadErr != nil
		} else {
			continue
		}
		if !dead {
			continue
		}

		// The record is the cross-process decision point, so it is written first
		// and only if it is still the generation this tick looked at: another
		// process may have stopped or restarted the service while this tick was
		// talking to the backend, and a full-record overwrite would resurrect a
		// dead generation (route back to the old port, new PID/port lost).
		//
		// Persisting before touching the port and the route is the same rule in
		// the other direction: a port released for a record that is still
		// `running` would be handed to a second instance on the next tick.
		latest, applied, serr := UpdateInstance(InstancePath(r.opts.ConfigDir, inst.ID), func(cur *Instance) error {
			if cur.State.Terminal() || !cur.StartedAt.Equal(inst.StartedAt) {
				return ErrInstanceChanged
			}
			cur.State = StateStopped
			cur.EndedAt = time.Now().UTC()
			if !cur.StartedAt.IsZero() {
				cur.Duration = cur.EndedAt.Sub(cur.StartedAt).Round(time.Millisecond).String()
			}
			if cur.Error == "" {
				if deadErr != nil {
					cur.Error = "unreachable: " + deadErr.Error()
				} else {
					cur.Error = "the process is gone; settled by the periodic service reconcile"
				}
			}
			return nil
		})
		if serr != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", inst.ID, serr))
			continue
		}
		if !applied {
			// Someone else already decided (a stop, a restart, another tick).
			// Their record is the truth: leave the record, its port, its route
			// and its credential alone.
			continue
		}
		inst = latest
		r.releaseInstancePort(inst)
		if r.opts.Routes != nil {
			r.opts.Routes.DeleteInstance(inst.User, inst.Tool, inst.ID)
		}
		r.revokeInstanceCredential(inst)
		orphaned = append(orphaned, inst.ID)
		r.auditInstance(inst, "instance.orphaned", map[string]any{"error": inst.Error})
	}
	sort.Strings(orphaned)
	if len(problems) > 0 {
		err = errors.New(strings.Join(problems, "; "))
	}
	return orphaned, err
}

// RenewServices pushes out the scheduler's own ceiling on live services.
//
// On a cluster the walltime (`h_rt`) is what ends a long-running service, not a
// SRCOS timer: idle reaping is off there because queue wait is expensive
// (ADR-015). Without this, a notebook someone is actively using would be killed
// by SGE at its declared walltime. A backend that can renew is asked to; the
// moved lease is persisted so the next tick does not renew again for the same
// window.
//
// It is a no-op for every backend that does not implement UnitRenewer.
func (r *Runner) RenewServices(ctx context.Context, insts []*Instance) (renewed []string, err error) {
	var problems []string
	for _, snap := range insts {
		if !isRenewableService(snap) {
			continue
		}
		inst, ok := r.reloadForWrite(snap.ID)
		if !ok || !isRenewableService(inst) {
			continue
		}
		b, ok := r.opts.Backends[inst.Backend]
		if !ok {
			continue
		}
		renewer, ok := b.(UnitRenewer)
		if !ok {
			continue
		}
		t, terr := findTool(r.opts.ToolsDir, inst.Tool)
		if terr != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", inst.ID, terr))
			continue
		}
		did, rerr := renewer.UnitRenew(ctx, inst, t)
		if rerr != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", inst.ID, rerr))
			continue
		}
		if !did {
			continue
		}
		// Only the lease field is written: what the renewer learned is the
		// scheduler's new ceiling, not the service's lifecycle. A whole-record
		// overwrite would roll back a `stopping`/`stopped` written while the
		// qalter round-trip was in flight.
		latest, applied, serr := UpdateInstance(InstancePath(r.opts.ConfigDir, inst.ID), func(cur *Instance) error {
			if cur.State.Terminal() || !cur.StartedAt.Equal(inst.StartedAt) {
				return ErrInstanceChanged
			}
			cur.LeaseExpiresAt = inst.LeaseExpiresAt
			return nil
		})
		if serr != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", inst.ID, serr))
			continue
		}
		if !applied {
			continue // stopped or replaced meanwhile: not ours to renew
		}
		inst = latest
		renewed = append(renewed, inst.ID)
		r.auditInstance(inst, "instance.renewed", map[string]any{
			"until": inst.LeaseExpiresAt.UTC().Format(time.RFC3339),
		})
	}
	sort.Strings(renewed)
	if len(problems) > 0 {
		err = errors.New(strings.Join(problems, "; "))
	}
	return renewed, err
}

// WarnExpiringLeases records a warning for services close to a scheduler ceiling
// that SRCOS has not pushed out.
//
// On a cluster idle reaping is off (queue wait is expensive), so h_rt is what
// ends a service. Renewal usually moves it, but when renewal is disabled — or
// has stalled — the operator needs advance notice rather than a service that
// vanishes. One warning per deadline: a renewal changes the deadline and
// re-arms it.
func (r *Runner) WarnExpiringLeases(ctx context.Context, insts []*Instance) (warnings []LeaseWarning, err error) {
	var problems []string
	for _, snap := range insts {
		if !isLeaseWarnCandidate(snap) {
			continue
		}
		inst, ok := r.reloadForWrite(snap.ID)
		if !ok || !isLeaseWarnCandidate(inst) {
			continue
		}
		b, ok := r.opts.Backends[inst.Backend]
		if !ok {
			continue
		}
		warner, ok := b.(UnitLeaseWarner)
		if !ok {
			continue
		}
		reason, due := warner.LeaseWarning(inst)
		if !due || inst.LeaseWarnedDeadline.Equal(inst.LeaseExpiresAt) {
			continue
		}
		// Only the "already warned about this deadline" marker is written, for
		// the same reason as RenewServices: the tick must not overwrite a
		// lifecycle decision another process made in the meantime.
		warnDeadline := inst.LeaseExpiresAt
		latest, applied, serr := UpdateInstance(InstancePath(r.opts.ConfigDir, inst.ID), func(cur *Instance) error {
			if cur.State.Terminal() || !cur.StartedAt.Equal(inst.StartedAt) {
				return ErrInstanceChanged
			}
			cur.LeaseWarnedDeadline = warnDeadline
			return nil
		})
		if serr != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", inst.ID, serr))
			continue
		}
		if !applied {
			continue
		}
		inst = latest
		warnings = append(warnings, LeaseWarning{InstanceID: inst.ID, Reason: reason})
		r.auditInstance(inst, "instance.lease_expiring", map[string]any{
			"reason":  reason,
			"expires": inst.LeaseExpiresAt.UTC().Format(time.RFC3339),
		})
	}
	sort.Slice(warnings, func(i, j int) bool { return warnings[i].InstanceID < warnings[j].InstanceID })
	if len(problems) > 0 {
		err = errors.New(strings.Join(problems, "; "))
	}
	return warnings, err
}

// ReconcileTasks settles task records that no live process backs any more.
//
// A task's verdict (exit code, duration) is written by the SRCOS process that
// started it. If that process is gone — a restart, a crash — nobody will ever
// write it, and without this the record would say "running" forever: a lie in
// the UI *and* a quota leak, because a running instance counts against its
// user's ceiling.
//
// It runs on the scan tick rather than only at startup, because the process
// usually outlives the restart: the truth only becomes knowable when it dies.
//
// The verdict itself is asked of the backend (TaskProber): a systemd unit
// records its own exit status in a file on stop, so a run interrupted by a
// restart is settled with its real outcome. Only a backend that cannot answer
// leaves the record as `stopped` with an explanation — never as a guess.
func (r *Runner) ReconcileTasks(ctx context.Context, insts []*Instance) (adopted, settled []string, err error) {
	for _, snap := range insts {
		if !needsTaskReconcile(snap) {
			continue
		}
		inst, ok := r.reloadForWrite(snap.ID)
		if !ok || !needsTaskReconcile(inst) {
			continue
		}

		// A submitted task has already exited; what is still pending is the
		// completion probe. Its verdict must never come from the exit status.
		if inst.State == StateSubmitted {
			settledNow, serr := r.reconcileSubmittedTask(inst)
			if serr != nil {
				err = serr
				continue
			}
			if settledNow {
				settled = append(settled, inst.ID)
			}
			continue
		}

		// A `starting` record written moments ago belongs to a live launcher.
		// Settling it here would kill a task that has just been launched — and
		// with the unit not created yet, every probe would say "dead". Report it
		// as adopted and leave the record alone.
		if inst.State == StateStarting && time.Since(inst.StartedAt) < startSettleGrace {
			adopted = append(adopted, inst.ID)
			continue
		}

		// Nothing will ever advance this record. The degraded local path writes
		// `starting` before Start returns without naming a process (no unit, no
		// pid), so a crash in that window leaves the launch outcome genuinely
		// unknown — the child may well be running. A terminal state that says so
		// is the honest answer, and it is also the safe one: leaving the record
		// in a non-terminal state would let the task queue treat the submission as
		// never attempted and run it again, truncating the log and racing on the
		// same outputs.
		if inst.State == StateStarting && inst.PID == 0 && inst.BackendRef == "" {
			inst.State = StateStopped
			inst.Error = "launch outcome unknown: SRCOS stopped before recording the process, so this task " +
				"may or may not have run (log: " + inst.LogPath + "). It was not re-run automatically; " +
				"re-run explicitly with `srcos job run --force` if you need a fresh run."
		}

		alive := false
		if b, ok := r.opts.Backends[inst.Backend]; ok {
			if prober, ok := b.(UnitProber); ok {
				alive = prober.UnitAlive(ctx, inst)
			}
		}
		if alive {
			// Still running after the restart: leave it alone. A later tick will
			// see it die and settle it then.
			adopted = append(adopted, inst.ID)
			continue
		}

		inst.EndedAt = time.Now().UTC()
		if !inst.StartedAt.IsZero() {
			inst.Duration = inst.EndedAt.Sub(inst.StartedAt).Round(time.Millisecond).String()
		}

		// Ask the backend for the run's own account of how it ended before
		// concluding that there is none: a unit records its exit status itself
		// (ADR-022), so the common case after a restart is a real verdict — not
		// an apology.
		verdict, haveVerdict := ExitStatus{}, false
		if b, ok := r.opts.Backends[inst.Backend]; ok {
			if prober, ok := b.(TaskProber); ok {
				verdict, haveVerdict = prober.TaskExit(ctx, inst)
			}
		}
		if haveVerdict {
			applyExitStatus(inst, verdict)
			annotateWalltimeTimeout(inst, inst.EndedAt)
		} else {
			inst.State = StateStopped
			if inst.Error == "" {
				inst.Error = "no verdict: the process is gone, and neither systemd nor a waiter recorded " +
					"an exit status. The log and any outputs are still there; re-run with " +
					"`srcos job run --force` if you need a fresh verdict."
			}
		}
		latest, applied, serr := UpdateInstance(InstancePath(r.opts.ConfigDir, inst.ID), func(cur *Instance) error {
			if cur.State.Terminal() {
				return ErrInstanceChanged
			}
			*cur = *inst
			return nil
		})
		if serr != nil {
			err = serr
			continue
		}
		inst = latest
		if !applied {
			continue // a deliberate stop won the race
		}
		settled = append(settled, inst.ID)
		r.auditInstance(inst, "instance.settled", map[string]any{"state": string(inst.State), "exit": inst.ExitCode})
	}
	sort.Strings(adopted)
	sort.Strings(settled)
	return adopted, settled, err
}

// reconcileSubmittedTask advances a task that is waiting on a doneWhen probe.
//
// The wait normally lives in RunTask, but that waiter dies with the process. A
// record in `submitted` therefore has to be advanced by the scan tick: success
// only when the probe is actually satisfied, failure at the persisted deadline,
// and never "exit 0 means success".
func (r *Runner) reconcileSubmittedTask(inst *Instance) (bool, error) {
	now := time.Now().UTC()
	settled := false
	switch {
	case inst.DoneWhen == nil || inst.DoneWhenHost == "":
		inst.State = StateFailed
		inst.Error = "submitted task has no usable completion probe (re-run with `srcos job run --force` after fixing the declaration)"
		settled = true
	case probeSatisfied(inst.DoneWhen.Type, inst.DoneWhenHost):
		inst.State = StateSucceeded
		inst.Error = ""
		settled = true
	case inst.DoneWhenDeadline.IsZero():
		inst.State = StateFailed
		inst.Error = "submitted task has no probe deadline (re-run with `srcos job run --force`)"
		settled = true
	case now.After(inst.DoneWhenDeadline):
		inst.State = StateFailed
		inst.Error = fmt.Sprintf("doneWhen probe %s(%s) not satisfied before %s",
			inst.DoneWhen.Type, inst.DoneWhen.Path, inst.DoneWhenDeadline.Format(time.RFC3339))
		settled = true
	}
	if !settled {
		return false, nil // still waiting: leave the quota held and the record honest
	}
	inst.EndedAt = now
	if !inst.StartedAt.IsZero() {
		inst.Duration = inst.EndedAt.Sub(inst.StartedAt).Round(time.Millisecond).String()
	}
	latest, applied, err := UpdateInstance(InstancePath(r.opts.ConfigDir, inst.ID), func(cur *Instance) error {
		if cur.State.Terminal() {
			return ErrInstanceChanged
		}
		*cur = *inst
		return nil
	})
	if err != nil {
		return false, err
	}
	if !applied {
		return false, nil
	}
	inst = latest
	r.auditInstance(inst, "instance.settled", map[string]any{"state": string(inst.State), "exit": inst.ExitCode})
	return true, nil
}

// applyExitStatus writes how a run ended onto its record.
//
// It is shared by the waiter (RunTask) and the reconciler (ReconcileTasks), so a
// task settled after a restart is described exactly like one settled live — the
// wording of a failure is part of what a user reads, and two spellings of it
// would be two facts.
func applyExitStatus(inst *Instance, status ExitStatus) {
	inst.ExitCode = status.Code
	if status.Code == 0 {
		inst.State = StateSucceeded
		inst.Error = ""
		return
	}
	inst.State = StateFailed
	inst.Error = fmt.Sprintf("tool exited with code %d", status.Code)
	if status.Code < 0 && status.Err != nil {
		inst.Error = status.Err.Error()
	}
}

// annotateWalltimeTimeout turns a walltime kill into a readable verdict.
//
// systemd's own account is the authority: a unit killed by RuntimeMaxSec has
// Result=timeout, and a unit that failed for any other reason does not — so a
// task that happens to fail near its walltime boundary is not mislabeled. The
// elapsed-time heuristic is only a fallback for hosts where the property
// cannot be read. Degraded local (no unit name) enforces nothing here; its
// watchdog labels its own kills.
func annotateWalltimeTimeout(inst *Instance, finished time.Time) {
	if inst.State != StateFailed || inst.Kind != string(tool.KindTask) || inst.Backend != string(tool.BackendLocal) {
		return
	}
	secs, err := tool.ParseWalltimeOrZero(inst.RequestedWalltime)
	if err != nil || secs <= 0 {
		return
	}
	exceeded := "exceeded walltime " + inst.RequestedWalltime
	if inst.UnitName == "" {
		return
	}
	if result, ok := systemdUnitResult(inst.UnitName); ok {
		if result == "timeout" {
			inst.Error = exceeded
		}
		return
	}
	if !inst.StartedAt.IsZero() && finished.Sub(inst.StartedAt) >= time.Duration(secs)*time.Second {
		inst.Error = exceeded
	}
}

// auditInstance records one lifecycle decision the platform made about an
// instance (ADR-024). The actor is the instance's user with kind "system": an
// auditor reading "why did alice's service disappear" wants these next to her
// own acts. A nil recorder is a no-op.
func (r *Runner) auditInstance(inst *Instance, action string, params map[string]any) {
	if inst == nil {
		return
	}
	r.opts.Audit.Record(audit.NewEvent(audit.Actor{User: inst.User, Kind: audit.KindSystem}, action).
		WithTarget("instance", inst.ID, "").
		WithDigest(inst.ToolDigest).
		WithParams(params).
		WithRefs(map[string]string{"tool": inst.Tool}).
		Allowed())
}

// TaskProber is implemented by backends that can report how a *finished* task
// ended after the fact — when the process that started it is no longer around
// to observe the exit.
//
// It is what turns "no verdict" into a real one after a SRCOS restart: the
// local backend reads the file systemd's ExecStopPost wrote (ADR-022), which
// survives both the restart and garbage collection of the unit.
type TaskProber interface {
	// TaskExit returns the run's exit status, or ok=false when no verdict was
	// recorded (never a guess).
	TaskExit(ctx context.Context, inst *Instance) (ExitStatus, bool)
}

// UnitProber is implemented by backends that can answer "is this unit still
// running?" from a persisted record — which is all that survives a SRCOS
// restart. A backend with a name to probe (a systemd unit, an SGE job) uses
// it; the degraded mode has only the pid SRCOS recorded.
type UnitProber interface {
	UnitAlive(ctx context.Context, inst *Instance) bool
}

// UnitGoner is implemented by backends that can answer the stricter question
// "is this unit definitively gone" — as opposed to "it is not serving right
// now, but systemd is still managing it (restarting, reloading)".
//
// It exists because UnitAlive cannot distinguish a dead unit from a restart in
// progress, and periodic reconciliation must not orphan a service that is
// coming back (see ReconcileServices).
type UnitGoner interface {
	UnitGone(ctx context.Context, inst *Instance) bool
}

// ─────────────────────────────────────────────────────────────────────────
// helpers
// ─────────────────────────────────────────────────────────────────────────

// UnitName derives a backend unit name from an instance id.
//
// Instance ids are built from a validated username, a validated tool id and a
// slugified job name, so the result is already [A-Za-z0-9._-]; the prefix keeps
// SRCOs units recognisable in `systemctl --user list-units` and `qstat`.
func UnitName(instanceID string) string { return "srcos-" + sanitizeUnitName(instanceID) }

func sanitizeUnitName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := b.String()
	// systemd unit names are limited; keep the tail (the job slug) readable.
	if len(out) > 120 {
		out = out[len(out)-120:]
	}
	if out == "" {
		out = "unit"
	}
	return out
}

// releaseInstancePort returns a port only when the pool says this instance
// owns it. An external/forwarded backend never acquired one, and blindly
// releasing its endpoint could hand a live service's port to someone else.
func (r *Runner) releaseInstancePort(inst *Instance) {
	if r.ports == nil || inst == nil {
		return
	}
	_, port, err := splitEndpoint(inst.Endpoint)
	if err != nil {
		return
	}
	if po, ok := r.ports.(interface{ Owner(int) (string, bool) }); ok {
		owner, held := po.Owner(port)
		if !held {
			return
		}
		// A tunnel-owned port is released by the backend when it stops the
		// tunnel, not here: releasing it while ssh still listens would let the
		// pool hand the same port to a second service.
		if owner != inst.ID {
			return
		}
	}
	r.ports.Release(port)
}

func splitEndpoint(endpoint string) (string, int, error) {
	if endpoint == "" {
		return "", 0, errors.New("empty endpoint")
	}
	host, portStr, err := splitHostPort(endpoint)
	if err != nil {
		return "", 0, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return "", 0, err
	}
	return host, port, nil
}

func splitHostPort(s string) (string, string, error) {
	i := strings.LastIndex(s, ":")
	if i < 0 {
		return "", "", fmt.Errorf("endpoint %q has no port", s)
	}
	return s[:i], s[i+1:], nil
}

func isReapable(inst *Instance) bool {
	if inst.Kind != string(tool.KindService) {
		return false
	}
	// A forwarded backend is not SRCOS's process: idleTTL / maxLifetime describe
	// a lifetime the platform owns, and it owns nothing here.
	if inst.Backend == string(tool.BackendExternal) {
		return false
	}
	switch inst.State {
	case StateRunning, StateStarting:
		return true
	}
	return false
}

func parseDurationOr(s string, fallback time.Duration) time.Duration {
	return durationOr(s, fallback)
}

func findTool(toolsDir, id string) (*tool.Tool, error) {
	return tool.Find(toolsDir, id)
}

// requestedResources is what the unit actually asked for, after job overrides.
func requestedResources(t *tool.Tool, j *job.Job) (int, string) {
	res := t.Res()
	if j != nil {
		res = job.EffectiveResources(j, t)
	}
	return res.CPU, res.Memory
}

// walltimeSeconds is the effective walltime (0 when unset or unparsable).
func walltimeSeconds(t *tool.Tool, j *job.Job) int64 {
	res := t.Res()
	if j != nil {
		res = job.EffectiveResources(j, t)
	}
	secs, err := tool.ParseWalltimeOrZero(res.Walltime)
	if err != nil {
		return 0
	}
	return secs
}

func renderMounts(spec *sandbox.Spec) []string {
	var out []string
	for _, m := range spec.Mounts() {
		out = append(out, fmt.Sprintf("%s:%s:%s:%s", m.HostPath, m.SandboxPath, m.Mode, m.Origin))
	}
	return out
}

// ResolveOutput resolves a declared output path in the form the unit uses.
//
// A sandboxed unit declares sandbox paths (/workspace/out). A degraded unit
// (sandbox: none, including a flow planned for it) declares host paths, because
// that is what the tool actually sees. Both are legitimate; resolving only the
// sandbox form made every degraded flow artifact show up as "unresolvable".
func ResolveOutput(spec *sandbox.Spec, declared string, degraded bool) (string, sandbox.Mount, bool) {
	if spec == nil {
		return "", sandbox.Mount{}, false
	}
	if host, mount, err := spec.Resolve(declared); err == nil {
		return host, mount, true
	}
	if degraded {
		for _, m := range spec.Mounts() {
			if hostPathUnder(declared, m.HostPath) {
				return filepath.Clean(declared), m, true
			}
		}
	}
	return "", sandbox.Mount{}, false
}

// outputEnv renders SRCOS_OUTPUT_<NAME> for the effective outputs, paired
// positionally with interface.outputs (ADR-032). In a sandbox the value is the
// contract path; degraded there is no namespace, so it resolves to the host
// path — the same rule SRCOS_WORKSPACE follows.
func outputEnv(t *tool.Tool, outputs []string, spec *sandbox.Spec, degraded bool) []string {
	if t == nil || len(t.Interface.Outputs) == 0 || len(outputs) == 0 {
		return nil
	}
	env := make([]string, 0, len(outputs))
	for i, o := range t.Interface.Outputs {
		if i >= len(outputs) {
			break
		}
		val := outputs[i]
		if degraded {
			if host, _, ok := ResolveOutput(spec, val, true); ok {
				val = host
			}
		}
		env = append(env, job.OutputEnvName(o.Name)+"="+val)
	}
	return env
}

// reportOutputs resolves declared output paths and annotates which exist,
// keeping "declared" and "produced" distinct in the user surface.
func (r *Runner) reportOutputs(spec *sandbox.Spec, declared []string, degraded bool) []string {
	out := make([]string, 0, len(declared))
	for _, d := range declared {
		host, _, ok := ResolveOutput(spec, d, degraded)
		if !ok {
			out = append(out, d+" (unresolvable)")
			continue
		}
		if _, err := os.Stat(host); err != nil {
			out = append(out, d+" (missing)")
			continue
		}
		out = append(out, d)
	}
	return out
}

// PortPoolDefault is the range service instances are placed in.
func PortPoolDefault() (int, int) { return portpool.DefaultLow, portpool.DefaultHigh }
