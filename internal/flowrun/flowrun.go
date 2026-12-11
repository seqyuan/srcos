// Package flowrun executes a flow: it submits one ordinary SRCOS job per (node,
// sample row) in dependency order and records what happened.
//
// Two design points carry the weight:
//
//   - **A flow node is a normal task.** Same job.json, same sandbox, same quota
//     and audit trail as `srcos job run`. The flow is a *producer* of tasks, not
//     a second execution path — which is why a flow's jobs show up in the job
//     list, can be re-run by hand, and cannot bypass anything.
//   - **The run is resumable from its own directory.** The run record indexes
//     the jobs; a node's `.sign` file is the authority on "this step is done";
//     every path is derived from the run id, so a resumed run reuses the same
//     directories and the same inputs.
//
// Execution is sequential (one job at a time). That is deliberate for the first
// version: a login node shared with other work is not the place to discover
// that SRCOS's own parallelism interacts badly with a tool's. Sample-level
// parallelism inside one tool (ata / annotask) is unaffected — see ADR-005.
package flowrun

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/seqyuan/srcos/internal/config"
	"github.com/seqyuan/srcos/internal/flow"
	"github.com/seqyuan/srcos/internal/grant"
	"github.com/seqyuan/srcos/internal/job"
	"github.com/seqyuan/srcos/internal/runtime"
	"github.com/seqyuan/srcos/internal/safefs"
	"github.com/seqyuan/srcos/internal/storage"
	"github.com/seqyuan/srcos/internal/tool"
)

// Options is the deployment the runner acts in.
// Admission is one unit's quota reservation. Release is idempotent; Bind
// attaches the instance id once the submitted job id exists, so the record and
// the reservation do not charge the same unit twice.
type Admission struct {
	Release func()
	Bind    func(instanceID string)
}

type Options struct {
	ConfigDir string
	DataDir   string
	ToolsDir  string
	FlowsDir  string
	User      string
	// Runner executes one job. It is the same runner the CLI and the gateway
	// use: a flow adds ordering, not execution.
	Runner *runtime.Runner
	// Policy, when set, is checked per node: a flow must not run a tool its user
	// is not authorized to use.
	Policy *grant.Policy
	// Now is injectable so tests can pin run ids and timestamps.
	Now func() time.Time
	// Concurrency bounds how many jobs run at once, across the whole run
	// (0 → DefaultConcurrency). It is the flow's resource control: a login node
	// is shared, and "one flow" must not mean "all of it".
	Concurrency int
	// Admit reserves quota for one unit before it is submitted and returns a
	// release function. When set (the gateway's path), it replaces the local
	// checkQuota and makes the check+reservation atomic with the queue and
	// service start paths. Nil falls back to checkQuota (CLI/tests).
	Admit func(ctx context.Context, u flow.Unit) (*Admission, error)
	// RetryBackoff is how long to wait before the nth retry of a unit
	// (0 → retryBackoff). Injected so tests do not sleep.
	RetryBackoff func(attempt int) time.Duration
	// Sleep waits; injected so tests can assert backoff without waiting for it.
	Sleep func(ctx context.Context, d time.Duration) error
	// Log receives progress lines (the CLI prints them; tests collect them).
	Log func(format string, a ...any)
}

// MaxConcurrency is the server-side ceiling on a flow's parallelism. It is a
// host-protection limit, not the per-user quota: a caller can otherwise ask for
// thousands of simultaneous units and bypass the task queue's four-worker cap.
const MaxConcurrency = 32

// MaxGlobalUnits bounds units in flight across *all* flows in this process.
// Per-run concurrency alone is not enough: a user can start many flows, and
// each one would otherwise be entitled to its own window. The task queue has a
// similar host-wide cap; flows bypass it because they schedule their own DAG.
const MaxGlobalUnits = 16

// globalUnitSlots is the process-wide flow window. A slot is taken before the
// job is submitted and released when its runJob returns, so a scheduler that
// exits early cannot leak capacity.
var globalUnitSlots = make(chan struct{}, MaxGlobalUnits)

func acquireUnitSlot(ctx context.Context) bool {
	select {
	case globalUnitSlots <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	case <-time.After(200 * time.Millisecond):
		return false
	}
}

func releaseUnitSlot() {
	select {
	case <-globalUnitSlots:
	default:
	}
}

// DefaultConcurrency is the flow-level parallelism cap.
//
// Four is a guess that errs low on purpose: the parallelism that matters in a
// bioinformatics flow is inside a tool (samples fanned out over `ata`), and
// SRCOS's own concurrency is there to keep a many-node flow from saturating a
// shared login node. Raise it with --concurrency when the host is big.
const DefaultConcurrency = 4

// retryBackoff is the wait before retry n (1-based): 30s, 2m, 5m, 10m, 20m…
//
// Growing, because a tool that failed is usually waiting for something external
// (a filesystem, a lock, a queue) and hammering it changes nothing.
func retryBackoff(attempt int) time.Duration {
	switch {
	case attempt <= 1:
		return 30 * time.Second
	case attempt == 2:
		return 2 * time.Minute
	case attempt == 3:
		return 5 * time.Minute
	case attempt == 4:
		return 10 * time.Minute
	default:
		return 20 * time.Minute
	}
}

// Runner executes flows.
type Runner struct{ Opts Options }

// New builds a runner.
func New(opts Options) *Runner {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Log == nil {
		opts.Log = func(string, ...any) {}
	}
	if opts.Concurrency <= 0 {
		opts.Concurrency = DefaultConcurrency
	}
	if opts.Concurrency > MaxConcurrency {
		opts.Concurrency = MaxConcurrency
	}
	if opts.DataDir == "" && opts.ConfigDir != "" {
		opts.DataDir = config.DataDir(opts.ConfigDir)
	}
	if opts.RetryBackoff == nil {
		opts.RetryBackoff = retryBackoff
	}
	if opts.Sleep == nil {
		opts.Sleep = func(ctx context.Context, d time.Duration) error {
			if d <= 0 {
				return nil
			}
			timer := time.NewTimer(d)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
				return nil
			}
		}
	}
	return &Runner{Opts: opts}
}

// Plan is a dry run: it resolves everything and submits nothing.
//
// It is the same code path as Run up to the point of execution, so what
// `--dry-run` prints is what a real run would do.
func (r *Runner) Plan(f *flow.Flow, samples *flow.Samples, params map[string]string, runID string) ([]flow.Unit, map[string]*tool.Tool, error) {
	manifests, err := r.resolveTools(f)
	if err != nil {
		return nil, nil, err
	}
	if runID == "" {
		runID = flow.NewRunID(f.ID, r.Opts.Now())
	}
	units, err := flow.Plan(flow.PlanInput{
		Flow: f, Samples: samples, Params: params, RunID: runID,
		Manifests: manifests, DataDir: r.Opts.DataDir, User: r.Opts.User,
		Form: r.pathForm(manifests),
	})
	if err != nil {
		return nil, nil, err
	}
	// Planning is where a bad value can still stop the whole run: a flow that
	// fails validation here submits nothing, and `--dry-run` reports the same
	// error a real run would. Run re-checks each unit in submit as well, because
	// a caller may hand it a plan it did not produce.
	if err := r.validateUnitPaths(units); err != nil {
		return nil, nil, err
	}
	return units, manifests, nil
}

// validateUnitPaths re-checks the storage binding of path parameters the user or
// the sample table supplied.
//
// A direct submission is checked by runtime.ValidatePathParams; a flow used to
// skip that check entirely — its nodes only went through job.Validate, so an
// exposed `from: data` path input accepted `/etc` from the operator or from a
// sample-table cell. The rule must be the same one (ADR-020: what the picker
// cannot offer, the write path must not accept), so this calls the same helper
// with the same rules rather than growing a second copy.
func (r *Runner) validateUnitPaths(units []flow.Unit) error {
	for _, u := range units {
		if err := r.validateUnitPathParams(u); err != nil {
			return err
		}
	}
	return nil
}

// validateUnitPathParams checks one unit, restricted to the inputs whose value
// came from the user or the sample table. The platform-generated paths (an
// upstream output binding, the node's own output mapping) are not storage
// paths — they live under /flow — and are deliberately left alone.
func (r *Runner) validateUnitPathParams(u flow.Unit) error {
	if u.Tool == nil {
		return nil
	}
	var names []string
	for _, in := range u.Tool.Interface.Inputs {
		source, known := u.ParamSources[in.Name]
		if known && !source.NeedsPathValidation() {
			continue
		}
		// An unknown source is treated as caller-supplied, not as platform
		// wiring: a unit built outside Plan must not be able to skip the check
		// by omitting provenance. A param the plan did not fill is absent here
		// (the tool's own default applies), so it is not checked.
		if _, present := u.Params[in.Name]; !present {
			continue
		}
		names = append(names, in.Name)
	}
	if len(names) == 0 {
		return nil
	}
	if err := runtime.ValidatePathInputs(u.Tool, u.Params, names, r.storages()); err != nil {
		return fmt.Errorf("node %q sample %s: %v", u.Node, u.Segment, err)
	}
	return nil
}

// storages is the provider the flow's write path validates against: the runner's
// own, so the CLI and the gateway (whose runner comes from the supervisor) check
// the same declarations.
func (r *Runner) storages() storage.Provider {
	if r.Opts.Runner == nil {
		return nil
	}
	return r.Opts.Runner.Options().Storages
}

// pathForm renders a platform path the way one node's tool will see it.
//
// With a sandbox the flow's paths are literally `/flow/...` (the mount is part
// of the sandbox). Without one the tool sees the host filesystem, so the value
// must be the host path — the same substitution PathView makes for /workspace,
// and without it a degraded tool could not open anything the platform hands it.
func (r *Runner) pathForm(manifests map[string]*tool.Tool) func(nodeID, sandboxPath string) string {
	return func(nodeID, sandboxPath string) string {
		t := manifests[nodeID]
		if t == nil || t.Sandbox != tool.SandboxNone {
			return sandboxPath
		}
		root := flow.FlowDir(r.Opts.DataDir, r.Opts.User)
		return root + strings.TrimPrefix(sandboxPath, flow.PathFlow)
	}
}

// resolveTools loads every node's tool and checks the user may use it.
func (r *Runner) resolveTools(f *flow.Flow) (map[string]*tool.Tool, error) {
	out := map[string]*tool.Tool{}
	for _, n := range f.Nodes {
		id := n.Tool
		if i := strings.IndexByte(id, '@'); i >= 0 {
			id = id[:i]
		}
		t, err := tool.Find(r.Opts.ToolsDir, id)
		if err != nil {
			return nil, fmt.Errorf("node %q: tool %s: %w", n.ID, id, err)
		}
		if r.Opts.Policy != nil && !r.Opts.Policy.Allowed(r.Opts.User, t.ID) {
			return nil, fmt.Errorf("node %q: user %s is not authorized for tool %s", n.ID, r.Opts.User, t.ID)
		}
		out[n.ID] = t
	}
	return out, nil
}

// unit is one job in flight (or waiting): a node, one sample row, and how many
// times it has been tried.
//
// Only the scheduling loop mutates a unit; the worker goroutines hand results
// back through a channel. That is what keeps a concurrent run free of locks and
// races: there is exactly one owner of the state.
type unit struct {
	plan     flow.Unit
	attempts int
	done     bool
	failed   bool
	err      string
	// jobID is the id of the job currently running for this unit (or the last
	// one it ran), which is what `flow cancel` needs.
	jobID string
	// running is true while the unit's job is in flight.
	running bool
	// retrying is true between a failure and the retry's launch: the node is
	// still making progress, so it must not be declared failed yet.
	retrying bool
	// notBefore delays a retry without holding a concurrency slot (the slot is
	// released when the job returns, not when the retry is decided).
	notBefore time.Time
}

func (u *unit) key() string { return u.plan.Node + "/" + u.plan.Segment }

// result is what a worker reports back.
type result struct {
	key        string
	jobID      string
	instanceID string
	err        error
}

// Run executes a plan, recording as it goes.
//
// `record` may be an existing (resumed) run: nodes already signed or marked
// succeeded are skipped, and units whose attempts are recorded keep their retry
// budget.
//
// Concurrency: up to Options.Concurrency jobs run at once, across the whole run.
// A node's sample units may run in parallel, and independent nodes may too —
// but a node never starts before its dependencies succeeded, and a node that
// failed stops launching new units (the ones already in flight are left to
// finish: killing a colleague's half-written output to save a few seconds is
// not a trade SRCOS makes on its own).
//
// Cancellation: Options/flow.CancelPath — a file, because `flow cancel` runs in
// another process. The loop notices it between jobs, stops launching, and marks
// the run cancelled; the in-flight jobs are stopped by whoever wrote the flag.
func (r *Runner) Run(ctx context.Context, f *flow.Flow, plan []flow.Unit, record *flow.Run, samples *flow.Samples, runDir string) error {
	if err := safefs.MkdirAllBeneath(r.Opts.DataDir, runDir, 0o755); err != nil {
		return err
	}
	// Archive the sample table first: a run must be reproducible from its own
	// directory, and the operator's file will change tomorrow.
	if samples != nil && len(samples.Rows) > 0 {
		if err := archiveSamples(r.Opts.DataDir, samples, runDir); err != nil {
			r.Opts.Log("warning: could not archive the sample table: %v", err)
		}
	}
	if samples != nil {
		record.Samples = len(samples.Rows)
	}
	if record.State == "" || record.State == flow.RunRunning || record.State == flow.RunInterrupted {
		record.State = flow.RunRunning
		record.Error = ""
		record.EndedAt = time.Time{}
	}
	record.OwnerPID = os.Getpid()
	if start, ok := runtime.ProcessStartTime(record.OwnerPID); ok {
		record.OwnerStart = start
	}
	cancelPath := flow.CancelPath(r.Opts.DataDir, r.Opts.User, record.ID)
	if err := r.save(record); err != nil {
		return err
	}

	// Node status, seeded from the record so a resume is a continuation. A
	// resume of a failed run retries the failed node and the nodes that were
	// skipped only because it failed; a first run has no failed nodes and this
	// is a no-op.
	r.resetFailedForResume(f, record)
	status := map[string]string{}
	for i := range record.Nodes {
		status[record.Nodes[i].ID] = record.Nodes[i].State
	}

	units := make([]*unit, 0, len(plan))
	for _, u := range plan {
		// The retry budget is per sample unit and persisted in the record.
		// Starting the counter at zero on a resume would hand every resubmitted
		// unit a fresh budget (flow-spec §5.3), and re-running a unit that had
		// already exhausted it would never converge.
		units = append(units, &unit{plan: u, attempts: record.Node(u.Node).UnitAttempts(u.Segment)})
	}

	// Node-level progress, derived from the units after every result.
	nodeOrder := flow.NodeIDs(plan)
	unitsOf := map[string][]*unit{}
	for _, u := range units {
		unitsOf[u.plan.Node] = append(unitsOf[u.plan.Node], u)
	}

	inFlight := 0
	results := make(chan result, len(units)+1)
	cancelled := false
	// A node with a permanently failed unit stops launching the rest of its
	// samples: the failure is known, and the remaining units would only add
	// noise (and load) to a run that is already over for that node.
	permanentFailure := map[string]bool{}

	prepareNode := func(nodeID string) *flow.NodeState {
		ns := record.Node(nodeID)
		if ns.State == "" {
			ns.State = flow.NodePending
		}
		return ns
	}

	for {
		blockedOnGlobal := false
		if !cancelled && flow.IsCancelled(cancelPath) {
			cancelled = true
			r.Opts.Log("cancel requested: no new jobs will be submitted")
		}

		now := r.Opts.Now()
		launched := 0
		if !cancelled {
		nodeLoop:
			for _, nodeID := range nodeOrder {
				if inFlight >= r.Opts.Concurrency {
					break // the window is the bound for the whole run, not per node
				}
				node := nodeOf(f, nodeID)
				ns := prepareNode(nodeID)

				// A node that is already done (signed, or recorded as succeeded)
				// is skipped whole: its units are not even considered.
				if ns.State == flow.NodeSucceeded {
					continue
				}
				if signed := flow.IsSigned(flow.SignPath(r.Opts.DataDir, r.Opts.User, record.ID, nodeID)); signed {
					ns.State = flow.NodeSucceeded
					status[nodeID] = flow.NodeSucceeded
					r.Opts.Log("skip  %-14s (already done, signed)", nodeID)
					if err := r.save(record); err != nil {
						return err
					}
					continue
				}
				// Dependencies.
				if !depsSatisfied(node, status) && !depsTerminal(node, status) {
					continue // still waiting for an upstream to finish
				}
				if !depsSatisfied(node, status) {
					if node != nil && node.WhenOr() == flow.WhenAlways {
						if ns.State == flow.NodePending {
							r.Opts.Log("run   %-14s (when=always, upstream did not all succeed)", nodeID)
						}
					} else {
						if ns.State != flow.NodeSkipped {
							ns.State = flow.NodeSkipped
							ns.Error = "an upstream node did not succeed"
							ns.EndedAt = now.UTC()
							status[nodeID] = flow.NodeSkipped
							r.Opts.Log("skip  %-14s (upstream failed)", nodeID)
							if err := r.save(record); err != nil {
								return err
							}
						}
						continue
					}
				}
				// A node that failed stops launching new units.
				if ns.State == flow.NodeFailed || permanentFailure[nodeID] {
					continue
				}
				// The node is admitted; fill the concurrency window with its
				// pending units.
				for _, u := range unitsOf[nodeID] {
					if inFlight >= r.Opts.Concurrency {
						break
					}
					// A unit in flight must never be launched twice: the window
					// is filled across loop iterations, and the results arrive
					// asynchronously. A unit waiting out its retry backoff is
					// skipped by its `notBefore`, not by a flag — otherwise it
					// would wait forever.
					if u.done || u.failed || u.running || u.notBefore.After(now) {
						continue
					}
					if ns.State != flow.NodeRunning {
						ns.State = flow.NodeRunning
						ns.Attempts++
						if ns.StartedAt.IsZero() {
							ns.StartedAt = now.UTC()
						}
						status[nodeID] = flow.NodeRunning
						if err := r.save(record); err != nil {
							return err
						}
					}
					// Quota: the flow must not be a way around the aggregate
					// ceiling a grant sets for this user and tool. When the
					// controller supplies Admit, reservation and check are one
					// atomic operation across queue/service/flow.
					var admission *Admission
					var admitErr error
					if r.Opts.Admit != nil {
						admission, admitErr = r.Opts.Admit(ctx, u.plan)
					} else {
						admitErr = r.checkQuota(u.plan, units)
					}
					if admitErr != nil {
						u.failed = true
						u.err = admitErr.Error()
						r.Opts.Log("fail  %-14s sample %s: %v", u.plan.Node, u.plan.Segment, admitErr)
						continue
					}
					releaseAdmission := func() {
						if admission != nil && admission.Release != nil {
							admission.Release()
						}
					}
					// The host-wide window is acquired before the submission:
					// once job.json is claimed, leaving it unlaunched would
					// orphan a job nobody owns.
					if !acquireUnitSlot(ctx) {
						releaseAdmission()
						blockedOnGlobal = true
						break nodeLoop
					}
					// The job is written here, in the loop, before the
					// goroutine starts it: a `flow cancel` in another process
					// must be able to find a running job by its id, and the id
					// only exists once the job has been submitted.
					jobID, err := r.submit(ctx, u.plan)
					if err != nil {
						releaseAdmission()
						releaseUnitSlot()
						if jobID != "" {
							ns.JobIDs = append(ns.JobIDs, jobID)
						}
						u.failed = true
						u.err = err.Error()
						permanentFailure[u.plan.Node] = true
						r.Opts.Log("fail  %-14s sample %s: %v", u.plan.Node, u.plan.Segment, err)
						continue
					}
					ns.JobIDs = append(ns.JobIDs, jobID)
					instanceID := runtime.InstanceID(r.Opts.User, u.plan.ToolID, jobID)
					if admission != nil && admission.Bind != nil {
						admission.Bind(instanceID)
					}
					// Persist the id now: a `flow cancel` in another process
					// finds running jobs by reading this file, so a job that is
					// not yet recorded is a job that cannot be stopped.
					if err := r.save(record); err != nil {
						releaseAdmission()
						releaseUnitSlot()
						return err
					}
					u.attempts++
					u.running = true
					u.retrying = false
					u.jobID = jobID
					ns.AddUnitAttempt(u.plan.Segment)
					inFlight++
					launched++
					go func(u *unit, jobID string, release func()) {
						defer releaseUnitSlot()
						if release != nil {
							defer release()
						}
						err := r.runJob(ctx, u.plan, jobID, release)
						results <- result{key: u.key(), jobID: jobID, err: err,
							instanceID: runtime.InstanceID(r.Opts.User, u.plan.ToolID, jobID)}
					}(u, jobID, releaseAdmission)
				}
			}
		}

		if inFlight == 0 {
			if launched > 0 {
				continue
			}
			if blockedOnGlobal {
				// Other flows hold every host-wide slot. Retry rather than
				// concluding that this run has nothing left to do.
				if err := r.Opts.Sleep(ctx, 200*time.Millisecond); err != nil {
					return err
				}
				continue
			}
			// Nothing is running, nothing could be launched: either the run is
			// over, or units are waiting out their retry backoff. Waiting for
			// the earliest of those is the difference between "retry" and
			// "silently gave up".
			wait := time.Duration(0)
			found := false
			for _, u := range units {
				if u.done || u.failed || !u.retrying {
					continue
				}
				d := u.notBefore.Sub(now)
				if !found || d < wait {
					wait, found = d, true
				}
			}
			if !found {
				break // nothing running, nothing to launch, nothing to retry
			}
			if err := r.Opts.Sleep(ctx, wait); err != nil {
				return err
			}
			continue
		}

		res := <-results
		inFlight--
		u := findUnit(units, res.key)
		if u == nil {
			continue
		}
		u.running = false
		ns := prepareNode(u.plan.Node)
		// The job id was already recorded when the unit was launched: recording
		// it again here would double-count every job in the run's history.
		if res.err == nil {
			u.done = true
			r.Opts.Log("ok    %-14s sample %s → %s", u.plan.Node, u.plan.Segment, res.jobID)
		} else {
			// Retry budget: per unit, not per node. Re-running the whole node
			// would redo the samples that already succeeded — safe (the tools
			// are idempotent) but wasteful, and the retry is usually about one
			// sample's input.
			node := nodeOf(f, u.plan.Node)
			maxRetry := 0
			if node != nil {
				maxRetry = node.RetryMax()
			}
			if !cancelled && u.attempts <= maxRetry {
				delay := r.Opts.RetryBackoff(u.attempts)
				u.notBefore = r.Opts.Now().Add(delay)
				u.retrying = true
				r.Opts.Log("retry %-14s sample %s in %s (attempt %d/%d): %v",
					u.plan.Node, u.plan.Segment, delay, u.attempts, maxRetry, res.err)
			} else {
				u.failed = true
				u.err = res.err.Error()
				permanentFailure[u.plan.Node] = true
				r.Opts.Log("fail  %-14s sample %s: %v", u.plan.Node, u.plan.Segment, res.err)
				// The node is over: units waiting out a retry will never be
				// launched, so they must stop being "waiting" — otherwise the
				// scheduler would keep sleeping for a retry that cannot happen.
				for _, other := range unitsOf[u.plan.Node] {
					if other.retrying {
						other.retrying = false
						other.failed = true
						if other.err == "" {
							other.err = "not retried: the node already failed"
						}
					}
				}
			}
		}

		// Recompute the node's state from its units, then persist.
		if err := r.settleNode(f, record, ns, unitsOf[u.plan.Node], status, cancelled); err != nil {
			return err
		}
		if err := r.save(record); err != nil {
			return err
		}
	}

	// Drain whatever is still in flight (a cancel cannot stop a running job from
	// this loop's point of view; it was stopped by whoever asked).
	for inFlight > 0 {
		<-results
		inFlight--
	}

	// Settle every node one last time (a node whose units all finished earlier
	// may not have been re-evaluated).
	for _, nodeID := range nodeOrder {
		_ = r.settleNode(f, record, prepareNode(nodeID), unitsOf[nodeID], status, cancelled)
	}

	record.EndedAt = r.Opts.Now().UTC()
	switch {
	case cancelled:
		record.State = flow.RunCancelled
	default:
		record.State = flow.RunSucceeded
		for _, ns := range record.Nodes {
			if ns.State == flow.NodeFailed {
				record.State = flow.RunFailed
				break
			}
		}
	}
	return r.save(record)
}

// resetFailedForResume clears a previous run's failure so `flow resume` really
// retries it.
//
// A failed node keeps its `failed` state in the record; without this, Run's
// "a failed node stops launching new units" guard would skip it forever, and
// `flow resume` would only ever retry nodes left `pending` by a crash. The
// nodes that were skipped *because* an upstream failed are reset too: they were
// never attempted, so leaving them skipped would make a resumed run end
// `succeeded` without running half the DAG.
//
// Nodes that succeeded (signed or recorded) and `when: always` nodes that ran
// are left alone. This only mutates the in-memory record for this resume; the
// caller persists it with the run's owner update.
func (r *Runner) resetFailedForResume(f *flow.Flow, record *flow.Run) {
	failed := map[string]bool{}
	for i := range record.Nodes {
		if record.Nodes[i].State == flow.NodeFailed {
			failed[record.Nodes[i].ID] = true
		}
	}
	if len(failed) == 0 {
		return
	}

	// Downstream closure over the flow graph, so a chain of skipped nodes is
	// reset as a whole (the record does not store why a node was skipped).
	downstream := make(map[string]bool, len(failed))
	for id := range failed {
		downstream[id] = true
	}
	for changed := true; changed; {
		changed = false
		for _, node := range f.Nodes {
			if downstream[node.ID] {
				continue
			}
			for _, dep := range node.DependsOn {
				if downstream[dep] {
					downstream[node.ID] = true
					changed = true
					break
				}
			}
		}
	}

	for i := range record.Nodes {
		ns := &record.Nodes[i]
		switch {
		case ns.State == flow.NodeFailed,
			ns.State == flow.NodeSkipped && downstream[ns.ID]:
			ns.State = flow.NodePending
			ns.Error = ""
			ns.EndedAt = time.Time{}
		}
	}
}

// settleNode derives a node's state from its units and writes the sign file when
// the node is done.
func (r *Runner) settleNode(f *flow.Flow, record *flow.Run, ns *flow.NodeState, units []*unit, status map[string]string, cancelled bool) error {
	if ns.State == flow.NodeSucceeded || ns.State == flow.NodeSkipped {
		return nil
	}
	depsOK := depsSatisfied(nodeOf(f, ns.ID), status)

	allDone, anyFailed, busy, completed := true, false, false, 0
	for _, u := range units {
		if !u.done {
			allDone = false
		} else {
			completed++
		}
		if u.failed {
			anyFailed = true
		}
		// A unit that is running, or waiting for its backoff, is still making
		// progress: the node cannot be declared failed underneath it.
		if u.running || u.retrying {
			busy = true
		}
	}

	switch {
	case cancelled && !allDone:
		// A cancelled run did not fail: its remaining work simply never ran, and
		// calling that "failed" would make every cancellation look like an error.
		ns.State = flow.NodeSkipped
		if ns.Error == "" {
			ns.Error = "run cancelled"
		}
		ns.EndedAt = r.Opts.Now().UTC()
		status[ns.ID] = flow.NodeSkipped
	case allDone && !anyFailed:
		ns.State = flow.NodeSucceeded
		ns.EndedAt = r.Opts.Now().UTC()
		status[ns.ID] = flow.NodeSucceeded
		// The sign file is the durable "this step is done", and writing it on
		// success is what makes the file the authority rather than a second
		// opinion.
		if err := flow.Sign(r.Opts.DataDir, flow.SignPath(r.Opts.DataDir, r.Opts.User, record.ID, ns.ID)); err != nil {
			r.Opts.Log("warning: could not write the sign file for %s: %v", ns.ID, err)
		}
	case anyFailed && !busy:
		ns.State = flow.NodeFailed
		ns.EndedAt = r.Opts.Now().UTC()
		for _, u := range units {
			if u.failed && u.err != "" {
				ns.Error = fmt.Sprintf("%s: %s", u.plan.Segment, u.err)
				break
			}
		}
		// A node that failed stops launching its remaining samples; saying how
		// many did not complete keeps the record honest about what is missing —
		// whether they were never attempted or had their retries dropped.
		if completed < len(units) {
			ns.Error = fmt.Sprintf("%s (%d of %d sample(s) did not complete)",
				ns.Error, len(units)-completed, len(units))
		}
		status[ns.ID] = flow.NodeFailed
	case !depsOK && !cancelled && !busy:
		ns.State = flow.NodeSkipped
		if ns.Error == "" {
			ns.Error = "an upstream node did not succeed"
		}
		ns.EndedAt = r.Opts.Now().UTC()
		status[ns.ID] = flow.NodeSkipped
	}
	return nil
}

// checkQuota enforces the user's aggregate ceiling for the tool this unit runs.
//
// The count includes this run's in-flight jobs, not only the recorded instances:
// the instances appear as the jobs start, but three of them starting at once
// would each see only the others *after* the fact — and a quota that can be
// exceeded by starting work in parallel is not a quota.
func (r *Runner) checkQuota(u flow.Unit, all []*unit) error {
	if r.Opts.Policy == nil || u.Tool == nil {
		return nil
	}
	q := r.Opts.Policy.QuotaFor(r.Opts.User, u.Tool.ID)
	if q.IsZero() {
		return nil
	}

	live, err := runtime.ListInstances(r.Opts.ConfigDir)
	if err != nil {
		return nil // a quota check that cannot count must not block the work
	}
	used := grant.Usage{}
	for _, inst := range live {
		if inst.User != r.Opts.User || inst.Tool != u.Tool.ID || inst.State.Terminal() {
			continue
		}
		used.Instances++
		used.CPU += inst.CPURequest()
		used.Memory += inst.MemoryRequestBytes()
	}
	// This run's own in-flight units count: their instance records may not have
	// been written yet, and a quota that can be exceeded by starting work in
	// parallel is not a quota.
	for _, other := range all {
		if other == nil || other.plan.Tool == nil || other.plan.Tool.ID != u.Tool.ID || !other.running {
			continue
		}
		used.Instances++
		used.CPU += other.plan.Tool.Resources.CPU
		if other.plan.Tool.Resources.Memory != "" {
			if b, err := tool.ParseMemory(other.plan.Tool.Resources.Memory); err == nil {
				used.Memory += b
			}
		}
	}

	want := grant.Usage{Instances: 1, CPU: u.Tool.Resources.CPU}
	if u.Tool.Resources.Memory != "" {
		if b, err := tool.ParseMemory(u.Tool.Resources.Memory); err == nil {
			want.Memory = b
		}
	}
	return grant.CheckQuota(q, used, want)
}

func findUnit(units []*unit, key string) *unit {
	for _, u := range units {
		if u.key() == key {
			return u
		}
	}
	return nil
}

// runJob executes an already-submitted job to completion.
//
// It is called from a worker goroutine and must not touch runner state.
func (r *Runner) runJob(ctx context.Context, u flow.Unit, jobID string, onStarted func()) error {
	dir := filepath.Join(config.JobsDir(r.Opts.ConfigDir, r.Opts.User, u.ToolID), jobID)
	j, err := job.Load(dir)
	if err != nil {
		return err
	}
	claimPath, legacyPath := job.ClaimPair(r.Opts.ConfigDir, r.Opts.User, u.ToolID, jobID, dir)
	lease, err := job.Claim(claimPath, legacyPath, job.LegacyClaimMaxAge(u.Tool, j))
	if err != nil {
		return err
	}
	if lease == nil {
		return fmt.Errorf("flow job %s is claimed by another runner", jobID)
	}
	defer lease.Release()
	inst, err := r.Opts.Runner.RunTaskWithStarted(ctx, u.Tool, &job.Loaded{
		ID: jobID, Dir: dir, Path: filepath.Join(dir, "job.json"), Job: j,
	}, onStarted)
	if err != nil {
		return err
	}
	if inst.State != runtime.StateSucceeded {
		if inst.Error != "" {
			return fmt.Errorf("%s", inst.Error)
		}
		return fmt.Errorf("state %s", inst.State)
	}
	return r.checkProvides(u)
}

// checkProvides verifies the files a directory output promised via
// interface.outputs[].provides. The flow plan appends output paths in manifest
// order, so index i is the host/sandbox output for Interface.Outputs[i].
func (r *Runner) checkProvides(u flow.Unit) error {
	if u.Tool == nil || len(u.Tool.Interface.Outputs) == 0 {
		return nil
	}
	sampleDir := flow.SampleDir(r.Opts.DataDir, r.Opts.User, u.Tags["run"], u.Node, u.Segment)
	for i, out := range u.Tool.Interface.Outputs {
		if len(out.Provides) == 0 {
			continue
		}
		if i >= len(u.Outputs) {
			return fmt.Errorf("output %s has no path in the plan", out.Name)
		}
		dir := filepath.Join(sampleDir, filepath.Base(u.Outputs[i]))
		var missing []string
		for _, name := range out.Provides {
			if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
				missing = append(missing, name)
			}
		}
		if len(missing) > 0 {
			return fmt.Errorf("output %s is missing provided file(s): %s", out.Name, strings.Join(missing, ", "))
		}
	}
	return nil
}

// depsSatisfied reports whether every dependency of a node succeeded.
func depsSatisfied(node *flow.Node, status map[string]string) bool {
	if node == nil {
		return true
	}
	for _, dep := range node.DependsOn {
		if status[dep] != flow.NodeSucceeded {
			return false
		}
	}
	return true
}

// depsTerminal reports whether every dependency has reached a final state (so a
// `when: always` node may proceed).
func depsTerminal(node *flow.Node, status map[string]string) bool {
	if node == nil {
		return true
	}
	for _, dep := range node.DependsOn {
		switch status[dep] {
		case flow.NodeSucceeded, flow.NodeFailed, flow.NodeSkipped:
		default:
			return false
		}
	}
	return true
}

// submit writes one job into the user's drop-box.
//
// Submitting and running are separate so the scheduler knows each job's id while
// it is still running — which is what makes `flow cancel` able to stop it.
func (r *Runner) submit(ctx context.Context, unit flow.Unit) (string, error) {
	// The unit's working directory exists before the tool runs: a tool may copy
	// or write into it without creating it first, and "mkdir -p" is not part of
	// the tool contract.
	if err := safefs.MkdirAllBeneath(r.Opts.DataDir, flow.SampleDir(r.Opts.DataDir, r.Opts.User, unit.Tags["run"], unit.Node, unit.Segment), 0o755); err != nil {
		return "", err
	}
	j := &job.Job{
		SchemaVersion: 1,
		Name:          fmt.Sprintf("%s · %s", unit.Node, unit.Sample.ID),
		Params:        unit.Params,
		Outputs:       unit.Outputs,
		Tags:          unit.Tags,
	}
	if err := job.Validate(j, unit.Tool); err != nil {
		return "", err
	}
	// The same storage/type check a direct submission gets. Plan already ran it,
	// but submit is where a job would actually be written: a caller that built a
	// unit by hand must not be able to skip the check, and nothing may be written
	// when it fails.
	if err := r.validateUnitPathParams(unit); err != nil {
		return "", err
	}
	// The drop-box directory is the queue, and the flow runner is a consumer of
	// it exactly like a human running `srcos job run`: one code path, one set of
	// guarantees (sandbox, limits, instance record, audit).
	jobID, _, err := job.Submit(r.Opts.ConfigDir, r.Opts.User, unit.ToolID, j)
	if err != nil {
		return "", err
	}
	// No claim here: a flow node is a step in a DAG, not an independent queue
	// item, and the `run` tag already keeps the gateway's queue away. runJob
	// takes the lease immediately before starting, so it can hold it for the
	// whole execution (and release it automatically if this process dies).
	return jobID, nil
}

// StopRun stops the jobs a run still has in flight.
//
// It reads the run record *from disk*, because stopping is a cross-process
// operation: `flow cancel` runs in another process than the scheduler, and the
// scheduler's in-memory copy is not shared state to reach into. Reading the file
// also means whatever the scheduler has already persisted is what gets stopped,
// which is the honest boundary.
//
// It reuses the stop path the reaper uses (backend by reference, or the recorded
// pid when there is no user systemd), so a cancelled task ends exactly the way a
// reaped one does — and its record ends up just as truthful.
//
// Jobs that already reached a terminal state are left alone: "stopping" a
// finished job would rewrite its history.
func (r *Runner) StopRun(ctx context.Context, f *flow.Flow, runID string) (int, error) {
	if r.Opts.Runner == nil {
		return 0, fmt.Errorf("this runner has no executor, so it cannot stop anything")
	}
	record, err := LoadRunRecord(r.Opts.DataDir, r.Opts.User, runID)
	if err != nil {
		return 0, err
	}
	stopped := 0
	var problems []string
	for i := range record.Nodes {
		node := nodeOf(f, record.Nodes[i].ID)
		if node == nil {
			continue
		}
		toolID := node.Tool
		if at := strings.IndexByte(toolID, '@'); at >= 0 {
			toolID = toolID[:at]
		}
		// Stopping needs only the instance record: a tool that has since been
		// removed must not block cancelling its runs.
		for _, jobID := range record.Nodes[i].JobIDs {
			// The run record is under /flow, which every sandbox mounts rw; a
			// tool can edit it. InstanceID embeds this value in a path, so a
			// separator or ".." here would resolve an instance record outside
			// data/instances (for example another user's). Ids SRCOS writes are
			// generated by job.NewID and always pass this check.
			if !job.ValidID(jobID) {
				problems = append(problems, fmt.Sprintf("run record has an invalid job id %q", jobID))
				continue
			}
			inst, err := runtime.LoadInstance(runtime.InstancePath(
				r.Opts.ConfigDir, runtime.InstanceID(r.Opts.User, toolID, jobID)))
			if err != nil {
				continue // already gone
			}
			if inst.State.Terminal() {
				continue
			}
			if err := r.Opts.Runner.StopService(ctx, inst); err != nil {
				problems = append(problems, fmt.Sprintf("%s: %v", inst.ID, err))
				continue
			}
			stopped++
		}
	}
	if len(problems) > 0 {
		return stopped, fmt.Errorf("%s", strings.Join(problems, "; "))
	}
	return stopped, nil
}

// archiveSamples copies the submitted table into the run directory.
func archiveSamples(root string, samples *flow.Samples, runDir string) error {
	var b strings.Builder
	b.WriteString(strings.Join(samples.Columns, ","))
	b.WriteString("\n")
	for _, row := range samples.Rows {
		fields := make([]string, 0, len(samples.Columns))
		for _, c := range samples.Columns {
			value := row.Values[c]
			if strings.ContainsAny(value, ",\"\n") {
				value = `"` + strings.ReplaceAll(value, `"`, `""`) + `"`
			}
			fields = append(fields, value)
		}
		b.WriteString(strings.Join(fields, ","))
		b.WriteString("\n")
	}
	return safefs.WriteFileBeneath(root, runDir+"/"+flow.SamplesCopyName, []byte(b.String()), 0o644)
}

// save writes the run record.
func (r *Runner) save(record *flow.Run) error {
	return flow.SaveRun(r.Opts.DataDir, flow.RecordPath(r.Opts.DataDir, r.Opts.User, record.ID), record)
}

func nodeOf(f *flow.Flow, id string) *flow.Node {
	for i := range f.Nodes {
		if f.Nodes[i].ID == id {
			return &f.Nodes[i]
		}
	}
	return nil
}

// ReconcileInterrupted marks running runs whose owner process is gone.
//
// The scheduler goroutine dies with the process that started it, while the
// record on disk keeps saying `running` forever. A gateway restart therefore
// scans each user's runs: a live owner is left alone (a CLI flow run in another
// process), a dead one becomes `interrupted` with an explanation, and the
// running nodes go back to pending so `flow resume` can continue them. No job is
// killed or re-run here; resuming is the explicit human/CLI action.
func ReconcileInterrupted(dataDir, user string) ([]string, error) {
	runs, err := ListRunRecords(dataDir, user)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	var interrupted []string
	for _, rec := range runs {
		if rec.State != flow.RunRunning {
			continue
		}
		if runtime.ProcessAlive(rec.OwnerPID, rec.OwnerStart) {
			continue
		}
		why := "the process that owned this run is gone"
		if rec.OwnerPID > 0 {
			why += fmt.Sprintf(" (pid %d)", rec.OwnerPID)
		}
		why += "; use `srcos flow resume " + rec.ID + "` to continue"
		rec.State = flow.RunInterrupted
		rec.Error = why
		rec.EndedAt = now
		for i := range rec.Nodes {
			if rec.Nodes[i].State == flow.NodeRunning {
				rec.Nodes[i].State = flow.NodePending
				rec.Nodes[i].Error = "interrupted by a restart"
			}
		}
		if err := flow.SaveRun(dataDir, flow.RecordPath(dataDir, user, rec.ID), rec); err != nil {
			return interrupted, err
		}
		interrupted = append(interrupted, rec.ID)
	}
	return interrupted, nil
}

// ResumeBlocked explains why `flow resume` must not start another scheduler.
// It returns "" when resuming is safe.
//
// A live `running` run may belong to a CLI process in another terminal; starting
// a second scheduler would fight it job-by-job (the claim makes the jobs fail,
// not duplicate, but the run record is still corrupted). A cancelled run keeps
// its cancel flag forever, so Run would stop scheduling immediately; resuming
// it without removing the flag would look like a hang.
func ResumeBlocked(dataDir string, rec *flow.Run) string {
	if rec.State == flow.RunRunning && runtime.ProcessAlive(rec.OwnerPID, rec.OwnerStart) {
		return fmt.Sprintf("run %s is still owned by pid %d; wait for it or cancel it first",
			rec.ID, rec.OwnerPID)
	}
	cancel := flow.CancelPath(dataDir, rec.User, rec.ID)
	if flow.IsCancelled(cancel) {
		return fmt.Sprintf("run %s was cancelled; remove %s to resume it", rec.ID, cancel)
	}
	return ""
}

// LoadRunRecord reads a run by id (for `flow resume` and `flow status`).
func LoadRunRecord(dataDir, user, runID string) (*flow.Run, error) {
	if !flow.ValidRunID(runID) {
		return nil, fmt.Errorf("invalid run id %q", runID)
	}
	return flow.LoadRun(flow.RecordPath(dataDir, user, runID))
}

// ListRunRecords lists a user's runs, newest first (the run id sorts by time).
func ListRunRecords(dataDir, user string) ([]*flow.Run, error) {
	root := flow.RunsDir(dataDir, user)
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []*flow.Run
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		rec, err := flow.LoadRun(flow.RecordPath(dataDir, user, e.Name()))
		if err != nil {
			continue
		}
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	return out, nil
}

// DataDirFor derives the data directory from a config directory, so callers do
// not have to know the layout.
func DataDirFor(configDir string) string { return config.DataDir(configDir) }
