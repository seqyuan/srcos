package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/seqyuan/srcos/internal/activity"
	"github.com/seqyuan/srcos/internal/agenttoken"
	"github.com/seqyuan/srcos/internal/audit"
	"github.com/seqyuan/srcos/internal/config"
	"github.com/seqyuan/srcos/internal/environment"
	"github.com/seqyuan/srcos/internal/grant"
	"github.com/seqyuan/srcos/internal/inspect"
	"github.com/seqyuan/srcos/internal/job"
	"github.com/seqyuan/srcos/internal/portpool"
	"github.com/seqyuan/srcos/internal/route"
	"github.com/seqyuan/srcos/internal/runtime"
	"github.com/seqyuan/srcos/internal/runtime/sge"
	"github.com/seqyuan/srcos/internal/sandbox"
	"github.com/seqyuan/srcos/internal/storage"
	"github.com/seqyuan/srcos/internal/tool"
)

// ─────────────────────────────────────────────────────────────────────────
// srcos tool ...
// ─────────────────────────────────────────────────────────────────────────

func runToolCmd(args []string) {
	if wantsHelp(args) {
		fmt.Fprintln(os.Stderr, "usage: srcos tool <list|validate> [options] [dir]")
		fmt.Fprintln(os.Stderr, "  list              list registered tools (id, version, kind, backend, sandbox)")
		fmt.Fprintln(os.Stderr, "  validate [dir]    check the contract of every tool, or of one package directory")
		return
	}
	sub := "list"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = args[0]
		args = args[1:]
	}

	fs := newFlagSet("tool")
	configDir := configDirFlag(fs)
	toolsDir := fs.String("tools-dir", "", "tool package root (default <program dir>/tools)")
	var positional []string
	fs.Usage = func() { fmt.Fprintln(os.Stderr, "usage: srcos tool <list|validate> [options] [dir]") }
	parseFlagsLoose(fs, args, &positional)

	root := resolveToolsDir(*toolsDir, *configDir)
	// The environment provider answers "is this tool's `environment:` declared
	// here" — a declaration check, so it works on a host that cannot run that
	// environment (CI has no R). Whether *this* machine can run it is a warning.
	envPath := config.EnvironmentsPath(*configDir)
	envs, err := environment.Load(envPath)
	if err != nil {
		fatalf("%v", err)
	}

	switch sub {
	case "list":
		tools, err := tool.Discover(root)
		if err != nil {
			fatalf("%v", err)
		}
		if len(tools) == 0 {
			fmt.Printf("no tools found under %s\n", root)
			return
		}
		fmt.Printf("%-20s %-8s %-12s %-8s %-7s %-9s %s\n", "ID", "VERSION", "DIGEST", "KIND", "SANDBOX", "BACKEND", "NAME")
		var defaulted []string
		for _, t := range tools {
			fmt.Printf("%-20s %-8s %-12s %-8s %-7s %-9s %s\n",
				t.ID, versionLabel(t.Version), tool.ShortDigest(t.Digest), t.Kind, t.Sandbox, t.Backend, t.Name)
			if len(t.LifecycleDefaultsApplied()) > 0 {
				defaulted = append(defaulted, t.ID)
			}
		}
		if len(defaulted) > 0 {
			fmt.Printf("\nlifecycle 默认值（restart=on-failure, max_lifetime=12h）应用于：%s\n", strings.Join(defaulted, ", "))
		}

	case "validate":
		// requires_storages is a declaration-level check (host-independent, so CI
		// catches it): every id a tool requires must be declared in storages.yaml.
		// Reachability is a separate, non-blocking warning at start.
		storagesPath := config.StoragesPath(*configDir)
		storages, serr := storage.Load(storagesPath)
		if serr != nil {
			fatalf("%v", serr)
		}
		if len(positional) > 0 {
			validateOneTool(positional[0], envs, envPath, storages, storagesPath)
			return
		}
		tools, err := tool.Discover(root)
		if err != nil {
			fatalf("%v", err)
		}
		if len(tools) == 0 {
			fmt.Printf("no tools found under %s\n", root)
			return
		}
		for _, t := range tools {
			validateOneTool(t.Dir, envs, envPath, storages, storagesPath)
		}
		fmt.Printf("\n%d tool(s) valid under %s\n", len(tools), root)

	default:
		fmt.Fprintf(os.Stderr, "unknown tool subcommand: %s\n", sub)
		os.Exit(1)
	}
}

// versionLabel keeps a table aligned when version is omitted (it is an
// optional human label; SRCOS does not manage versions).
func versionLabel(v string) string {
	if strings.TrimSpace(v) == "" {
		return "-"
	}
	return v
}

// validateOneTool loads a tool and reports its contract plus whether the
// declared sandbox can actually run on this host.
func validateOneTool(dir string, envs environment.Provider, envPath string, storages storage.Provider, storagesPath string) {
	t, err := tool.Load(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Printf("ok   %-20s v%-8s %-8s backend=%-6s sandbox=%-10s\n",
		t.ID, versionLabel(t.Version), t.Kind, t.Backend, t.Sandbox)
	if t.Root != "" {
		fmt.Printf("     root     %s\n", t.PackageRootDir())
	}
	if t.Entry != "" {
		fmt.Printf("     entry    %s\n", t.EntryPath())
	} else {
		fmt.Printf("     command  %s\n", strings.Join(t.Command, " "))
	}
	// The digest is an audit clue (what the referenced directory contained),
	// not a version-control mechanism. `version` is an optional human label.
	fmt.Printf("     digest   %s\n", t.ShortDigestOrDash())
	fmt.Printf("     inputs   %d, outputs %d, storages %v\n",
		len(t.Interface.Inputs), len(t.Interface.Outputs), t.RequiresStorages)
	if defs := t.LifecycleDefaultsApplied(); len(defs) > 0 {
		fmt.Printf("     lifecycle 默认值（未声明，平台补齐）：%s\n", strings.Join(defs, ", "))
	}

	// requires_storages: every id must be declared in storages.yaml. This is the
	// declaration-level half of ADR-020 (the instance-start ForTool check is the
	// other half); it is host-independent, so CI catches a missing declaration.
	if len(t.RequiresStorages) > 0 {
		var missing []string
		for _, id := range t.RequiresStorages {
			if _, ok := storages.Get(id); !ok {
				missing = append(missing, id)
			}
		}
		if len(missing) > 0 {
			var declared []string
			for _, s := range storages.List() {
				declared = append(declared, s.ID)
			}
			fmt.Fprintf(os.Stderr, "     requires_storages %v: NOT declared in %s\n", missing, storagesPath)
			fmt.Fprintf(os.Stderr, "\u2192 declared storages: %v (add the missing ids to storages.yaml)\n", declared)
			os.Exit(1)
		}
	}

	path, ok, why := sandboxStatus(t)
	if ok {
		if path != "" {
			fmt.Printf("     sandbox  ready (%s)\n", path)
		} else {
			fmt.Printf("     sandbox  ready (%s)\n", why)
		}
	} else {
		fmt.Printf("     sandbox  NOT usable: %s\n", why)
		// For a scheduler backend the probe ran on *this* host, but the unit
		// runs elsewhere: a missing runtime here is not the tool's problem.
		if t.Backend == tool.BackendSGE {
			fmt.Printf("     sandbox  (backend=sge: the probe ran on this host; the runtime must be on the compute nodes)\n")
		}
	}

	// The named environment: referencing one that is not declared is a
	// declaration-level error (host-independent, so CI catches it); not being
	// reachable on this host is a warning.
	if t.Environment == "" {
		return
	}
	e, ok := envs.Get(t.Environment)
	if !ok {
		fmt.Fprintf(os.Stderr, "     environment  %s: NOT declared in %s\n", t.Environment, envPath)
		fmt.Fprintf(os.Stderr, "\u2192 copy config/environments.example.yaml to %s and declare it there\n", envPath)
		os.Exit(1)
	}
	fmt.Printf("     environment  %s (%s)\n", e.ID, e.Root)
	for _, problem := range environment.CheckOne(e) {
		fmt.Printf("     \u26a0  %s\n", problem)
	}
}

// sandboxStatus reports whether the declared sandbox can run here, returning
// the resolved binary path, whether it works, and why not otherwise.
//
// Every sandbox the runtime can materialize gets a real probe: this function's
// job is to answer "would a run with this tool.yaml start on *this* host", and a
// hard-coded answer drifts the moment the runtime grows a backend (apptainer was
// reported as "not implemented yet (Phase 6)" long after it shipped and was
// verified on a real cluster).
func sandboxStatus(t *tool.Tool) (path string, ok bool, why string) {
	switch t.Sandbox {
	case tool.SandboxNone:
		return "", true, "degraded: no namespace isolation"
	case tool.SandboxBwrap:
		return sandbox.BwrapProbe()
	case tool.SandboxApptainer:
		if strings.TrimSpace(t.Image) == "" {
			return "", false, "apptainer needs image: (a .sif path; see `srcos image pull`)"
		}
		return sandbox.ApptainerProbe()
	}
	return "", false, "unknown sandbox " + string(t.Sandbox)
}

// ─────────────────────────────────────────────────────────────────────────
// srcos job ...
// ─────────────────────────────────────────────────────────────────────────

func runJobCmd(args []string) {
	if wantsHelp(args) {
		printJobUsage()
		return
	}
	sub := "list"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = args[0]
		args = args[1:]
	}
	switch sub {
	case "submit":
		runJobSubmit(args)
	case "run":
		runJobRun(args)
	case "list":
		runJobList(args)
	case "status":
		runJobStatus(args)
	case "logs":
		runJobLogs(args)
	case "prune":
		runJobPrune(args)
	default:
		fmt.Fprintf(os.Stderr, "unknown job subcommand: %s\n", sub)
		printJobUsage()
		os.Exit(1)
	}
}

func printJobUsage() {
	fmt.Fprintln(os.Stderr, "usage: srcos job <submit|run|list|status|logs|prune> [options]")
	fmt.Fprintln(os.Stderr, "")
	fmt.Fprintln(os.Stderr, "  submit --tool ID -n NAME [--param k=v] [--output PATH] [work.sh]")
	fmt.Fprintln(os.Stderr, "                        queue a task (a running gateway executes it automatically)")
	fmt.Fprintln(os.Stderr, "  run --tool ID         consume the queue manually (no gateway / --no-task-drainer)")
	fmt.Fprintln(os.Stderr, "  list [--user U] [--tool T]   instances, newest first")
	fmt.Fprintln(os.Stderr, "  status <instance-id|job-id>  one instance's state, waiting reason and paths")
	fmt.Fprintln(os.Stderr, "  logs [-tail N] <instance-id|job-id>  the log tail")
	fmt.Fprintln(os.Stderr, "  prune [--keep 30d] [--dry-run]       remove old terminal records and logs")
	fmt.Fprintln(os.Stderr, "")
	fmt.Fprintln(os.Stderr, "Each subcommand answers --help with its full options.")
}

// jobSubmitFlags holds the shared option surface for submit/run/list.
type jobFlags struct {
	configDir *string
	toolsDir  *string
	user      *string
	toolID    *string
	name      *string
	cpu       *int
	mem       *string
	walltime  *string
	params    *kvList
	tags      *kvList
	outputs   *strList
	sandbox   *string
	force     *bool
	jobID     *string
}

func newJobFlags(fs *flag.FlagSet) *jobFlags {
	return &jobFlags{
		configDir: configDirFlag(fs),
		toolsDir:  fs.String("tools-dir", "", "tool package root (default <program dir>/tools)"),
		user:      fs.String("user", "", "SRCOS registered user (default: $SRCOS_USER, then $USER; must exist in config/users/)"),
		toolID:    fs.String("tool", "", "tool id (required)"),
		name:      fs.String("n", "", "job display name (default: tool id + timestamp)"),
		cpu:       fs.Int("cpu", 0, "CPU cores (may only lower the tool ceiling)"),
		mem:       fs.String("mem", "", "memory, e.g. 5Gi (may only lower the tool ceiling)"),
		walltime:  fs.String("time", "", "walltime H:MM:SS (may only lower the tool ceiling)"),
		params:    &kvList{},
		tags:      &kvList{},
		outputs:   &strList{},
		sandbox:   fs.String("sandbox", "", "override the tool's sandbox (debug aid: none|bwrap)"),
		force:     fs.Bool("force", false, "run even if a successful instance already exists"),
		jobID:     fs.String("job", "", "run only this job id"),
	}
}

func (jf *jobFlags) register(fs *flag.FlagSet) {
	fs.Var(jf.params, "param", "interface input as key=value (repeatable)")
	fs.Var(jf.tags, "tag", "task tag as key=value (repeatable)")
	fs.Var(jf.outputs, "output", "declared output sandbox path (repeatable)")
}

func runJobSubmit(args []string) {
	fs := newFlagSet("job submit")
	jf := newJobFlags(fs)
	jf.register(fs)
	var positional []string
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: srcos job submit -n NAME --tool ID [options] [work.sh]")
		fs.PrintDefaults()
	}
	parseFlagsLoose(fs, args, &positional)

	t, root := mustLoadTool(*jf.toolsDir, *jf.configDir, *jf.toolID)
	user := resolveUser(*jf.user)
	if err := checkUserExists(*jf.configDir, user); err != nil {
		fatalf("%v", err)
	}
	if err := checkGrant(*jf.configDir, user, t.ID); err != nil {
		fatalf("%v", err)
	}

	j := &job.Job{
		SchemaVersion: 1,
		Name:          *jf.name,
		Params:        map[string]any{},
		Tags:          map[string]string{},
		Outputs:       []string{},
	}
	if j.Name == "" {
		j.Name = fmt.Sprintf("%s @ %s", t.ID, time.Now().Format("2006-01-02 15:04:05"))
	}
	for _, kv := range *jf.params {
		j.Params[kv.key] = kv.value
	}
	for _, kv := range *jf.tags {
		j.Tags[kv.key] = kv.value
	}
	j.Outputs = append(j.Outputs, *jf.outputs...)
	// Default outputs make the submission self-describing (ADR-032); an
	// explicit --output list still wins and is checked for positional count.
	j.Outputs = job.EffectiveOutputs(j, t)
	if *jf.cpu > 0 || *jf.mem != "" || *jf.walltime != "" {
		j.Resources = &tool.Resources{CPU: *jf.cpu, Memory: *jf.mem, Walltime: *jf.walltime}
	}

	if err := job.Validate(j, t); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	// An explicit script argument means the caller generated this run's work.sh;
	// otherwise the tool package's entry is used at run time.
	var script []byte
	if len(positional) > 0 {
		data, rerr := os.ReadFile(positional[0])
		if rerr != nil {
			fatalf("read %s: %v", positional[0], rerr)
		}
		script = data
	}

	// Materialize the submission. The directory is the queue (ADR-004), and
	// the same helper backs POST /api/jobs so the two entry points cannot
	// drift on validation or layout. A submission with a script writes work.sh
	// before job.json (the publication step), so the queue cannot claim a job
	// whose script is not there yet.
	var jobID, dir string
	var err error
	if script != nil {
		jobID, dir, err = job.SubmitScript(*jf.configDir, user, t.ID, j, script)
	} else {
		jobID, dir, err = job.Submit(*jf.configDir, user, t.ID, j)
	}
	if err != nil {
		fatalf("%v", err)
	}

	fmt.Printf("submitted %s\n", jobID)
	// The CLI submission is the other door into the drop-box, so it is recorded
	// too: the actor is the account the submission belongs to (the CLI may act
	// as --user), and the operator's OS name is the cli kind.
	cliAudit(*jf.configDir, audit.Actor{User: user, Kind: audit.KindCLI}, "submit", "tool", t.ID, map[string]any{
		"version": t.Version,
		"job":     jobID,
	})
	fmt.Printf("  tool    %s v%s (%s)\n", t.ID, t.Version, t.Kind)
	fmt.Printf("  user    %s\n", user)
	fmt.Printf("  dir     %s\n", dir)
	fmt.Printf("  params  %v\n", j.Params)
	if len(positional) > 0 {
		fmt.Printf("  script  %s (copied to work.sh)\n", positional[0])
	} else {
		fmt.Printf("  script  tool entry: %s\n", t.Entry)
	}
	fmt.Printf("\nqueued: a running gateway executes this automatically (no further command needed).\n")
	fmt.Printf("  follow:  srcos job logs %s\n", jobID)
	fmt.Printf("  manual:  srcos job run --tool %s --tools-dir %s   (only without a gateway, or with --no-task-drainer)\n", t.ID, root)
}

func runJobRun(args []string) {
	fs := newFlagSet("job run")
	jf := newJobFlags(fs)
	var positional []string
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: srcos job run --tool ID [--job JOBID] [--force] [--sandbox none|bwrap]")
		fs.PrintDefaults()
	}
	parseFlagsLoose(fs, args, &positional)

	t, root := mustLoadTool(*jf.toolsDir, *jf.configDir, *jf.toolID)
	user := resolveUser(*jf.user)
	if err := checkUserExists(*jf.configDir, user); err != nil {
		fatalf("%v", err)
	}
	if *jf.sandbox != "" {
		// Debug aid: exercise the degraded path without editing tool.yaml.
		// Deliberately CLI-only so a job.json can never change its own sandbox.
		t.Sandbox = tool.Sandbox(*jf.sandbox)
	}
	if t.Kind != tool.KindTask {
		fatalf("tool %s is kind %s; use `srcos svc start` for services", t.ID, t.Kind)
	}

	runner, _, err := buildRunner(*jf.configDir, root, user, nil)
	if err != nil {
		fatalf("%v", err)
	}

	jobsDir := config.JobsDir(*jf.configDir, user, t.ID)
	scan, err := job.Scan(jobsDir)
	if err != nil {
		fatalf("%v", err)
	}
	for _, b := range scan.Broken {
		fmt.Fprintf(os.Stderr, "warning: broken submission ignored: %s\n", b)
	}
	if len(scan.Jobs) == 0 {
		fmt.Printf("no submissions under %s\n", jobsDir)
		return
	}

	ran := 0
	for _, loaded := range scan.Jobs {
		if *jf.jobID != "" && !jobIDMatches(loaded.ID, *jf.jobID) {
			continue
		}
		if err := job.Validate(loaded.Job, t); err != nil {
			fmt.Fprintf(os.Stderr, "skip %s: %v\n", loaded.ID, err)
			continue
		}

		instID := runtime.InstanceID(user, t.ID, loaded.ID)
		recordPath := runtime.InstancePath(*jf.configDir, instID)
		prev, prevErr := runtime.LoadInstance(recordPath)
		if !*jf.force {
			if prevErr == nil && (prev.State == runtime.StateSucceeded || prev.State == runtime.StateRunning ||
				prev.State == runtime.StateStarting || prev.State == runtime.StateStopping ||
				prev.State == runtime.StateSubmitted) {
				fmt.Printf("skip %s (already %s; use --force to re-run)\n", loaded.ID, prev.State)
				continue
			}
			// A claim means a runner took it — the gateway's task loop, or another
			// `job run`. Skipping is only right while that run is still coming: a
			// *terminal* record means it is over, so this invocation may retry it
			// (which is what running `job run` on a failed job has always meant).
			claimPath, legacyPath := job.ClaimPair(*jf.configDir, user, t.ID, loaded.ID, loaded.Dir)
			if job.Claimed(claimPath, legacyPath, job.LegacyClaimMaxAge(t, loaded.Job)) && (prevErr != nil || prev.State == runtime.StatePending) {
				fmt.Printf("skip %s (a runner already has it in flight; use --force to run it anyway)\n", loaded.ID)
				continue
			}
		}
		// A re-run of a terminal instance (failed/stopped, or succeeded with
		// --force) is a new generation: remove the old record so the start guard
		// in RunTask does not mistake its stopped state for a live cancel.
		if prevErr == nil && prev.State.Terminal() {
			if derr := runtime.DeleteInstance(recordPath); derr != nil {
				fmt.Fprintf(os.Stderr, "warning: could not reset %s: %v\n", loaded.ID, derr)
			}
		}

		// Take the lease, so the gateway's task loop does not start it too. A
		// crash releases it automatically (flock is freed when the process
		// exits), which is what keeps a submission from parking forever.
		claimPath, legacyPath := job.ClaimPair(*jf.configDir, user, t.ID, loaded.ID, loaded.Dir)
		lease, cerr := job.Claim(claimPath, legacyPath, job.LegacyClaimMaxAge(t, loaded.Job))
		if cerr != nil {
			fmt.Fprintf(os.Stderr, "warning: could not claim %s: %v\n", loaded.ID, cerr)
		}
		if lease == nil && !*jf.force {
			fmt.Printf("skip %s (another runner has it; use --force to run it anyway)\n", loaded.ID)
			continue
		}

		fmt.Printf("\n=== running %s (%s) ===\n", loaded.ID, loaded.Job.Name)
		inst, err := func() (*runtime.Instance, error) {
			if lease != nil {
				defer lease.Release()
			}
			return runner.RunTask(context.Background(), t, loaded)
		}()
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		ran++
		fmt.Printf("--- %s: %s", inst.State, inst.Duration)
		if inst.Error != "" {
			fmt.Printf("  (%s)", inst.Error)
		}
		fmt.Println()
		if inst.Sandbox == string(tool.SandboxBwrap) && inst.Limiter == "none" {
			fmt.Println("    note: no resource limiter available — CPU/memory limits were NOT applied")
		}
	}

	if ran == 0 {
		fmt.Println("\nnothing to run")
	}
}

// buildRunner assembles the runtime for this host: the local backend, the
// shared port pool, the dynamic routing table and the storage provider.
//
// Everything a unit needs to be reachable or to see shared data is wired here,
// in one place, so no code path can build a runner that silently lacks one of
// them.
// checkGrant enforces the policy on the CLI paths that create instances on
// behalf of a user.
//
// The CLI is the operator's interface, and admins bypass the policy — but
// `srcos svc start --user alice` is still "alice uses this tool", so it is
// checked rather than assumed. Consistency between the HTTP surface and the CLI
// is what makes the audit trail trustworthy.
func checkGrant(configDir, user, toolID string) error {
	policy, err := grant.Load(config.GrantsPath(configDir))
	if err != nil {
		return err
	}
	if policy == nil {
		return nil
	}
	if !policy.Allowed(user, toolID) {
		return fmt.Errorf("user %s is not authorized for tool %s%s", user, toolID,
			grantHint(policy, user))
	}
	return nil
}

func grantHint(policy *grant.Policy, user string) string {
	if groups := policy.GroupsOf(user); len(groups) > 0 {
		return fmt.Sprintf(" (their groups: %v)", groups)
	}
	return ""
}

// buildRunner assembles a Runner (and the routing table it publishes into).
//
// auditRec may be nil: a CLI invocation gets its own recorder for the config
// directory, so the lifecycle decisions it makes (`job run`, `svc stop`,
// `svc reap`) land in the same stream as the gateway's.
func buildRunner(configDir, toolsDir, user string, auditRec *audit.Recorder) (*runtime.Runner, *route.Table, error) {
	storages, err := storage.Load(config.StoragesPath(configDir))
	if err != nil {
		return nil, nil, err
	}
	if checker, ok := storages.(storage.ReachabilityChecker); ok {
		for _, problem := range checker.CheckReachable() {
			fmt.Fprintf(os.Stderr, "warning: %s\n", problem)
		}
	}

	// Named environments (interpreter / dependency trees). A tool that
	// references one which is not declared here fails at start; whether this
	// host can actually run it is a warning, like storages.
	environments, err := environment.Load(config.EnvironmentsPath(configDir))
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: %v\n", err)
	}
	if checker, ok := environments.(environment.ReachabilityChecker); ok {
		for _, problem := range checker.CheckReachable() {
			fmt.Fprintf(os.Stderr, "warning: %s\n", problem)
		}
	}

	if auditRec == nil {
		auditRec = audit.New(config.DataDir(configDir))
	}
	// Instance credentials (A1) live in a runtime file: the gateway mints and
	// revokes them as instances start and stop.
	runtimeTokens := agenttoken.New(config.InstanceTokensPath(configDir))
	if err := runtimeTokens.Reload(); err != nil {
		log.Printf("[srcos] %v — rejecting instance credentials until it is fixed", err)
	}
	ports := portpool.New(0, 0)
	routes := route.NewTable()
	backends := map[string]runtime.Backend{
		"local":    &runtime.Local{},
		"external": &runtime.External{},
	}
	// The scheduler, when the site declares one. It shares the port pool so a
	// service's ssh tunnel cannot collide with a local service's port.
	if sgeBackend, ok, serr := sge.FromStateFile(configDir); serr != nil {
		fmt.Fprintf(os.Stderr, "warning: sge backend disabled: %v\n", serr)
	} else if ok {
		sgeBackend.Config.Ports = ports
		backends["sge"] = sgeBackend
	}
	runner := runtime.NewRunner(runtime.Options{
		ConfigDir:    configDir,
		ToolsDir:     toolsDir,
		User:         user,
		Storages:     storages,
		Environments: environments,
		Routes:       routes,
		Audit:        auditRec,
		AgentTokens:  runtimeTokens,
		Backends:     backends,
	})
	runner.SetPorts(ports)
	return runner, routes, nil
}

// ─────────────────────────────────────────────────────────────────────────
// srcos svc ...
// ─────────────────────────────────────────────────────────────────────────

func runSvcCmd(args []string) {
	if wantsHelp(args) {
		printSvcUsage()
		return
	}
	sub := "list"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = args[0]
		args = args[1:]
	}
	switch sub {
	case "start":
		runSvcStart(args)
	case "restart":
		runSvcRestart(args)
	case "stop":
		runSvcStop(args)
	case "list":
		runSvcList(args)
	case "reconcile":
		runSvcReconcile(args)
	case "reap":
		runSvcReap(args)
	default:
		fmt.Fprintf(os.Stderr, "unknown svc subcommand: %s\n", sub)
		printSvcUsage()
		os.Exit(1)
	}
}

func printSvcUsage() {
	fmt.Fprintln(os.Stderr, "usage: srcos svc <start|restart|stop|list|reconcile|reap> [options]")
	fmt.Fprintln(os.Stderr, "")
	fmt.Fprintln(os.Stderr, "  start --tool ID [--user U] [--param k=v]   start a service instance (same params: no-op)")
	fmt.Fprintln(os.Stderr, "  restart --tool ID [--user U]               restart it from its recorded parameters")
	fmt.Fprintln(os.Stderr, "  stop --tool ID [--user U]                  stop it")
	fmt.Fprintln(os.Stderr, "  list                                       service instances and routes")
	fmt.Fprintln(os.Stderr, "  reconcile                                  adopt live instances / settle dead ones")
	fmt.Fprintln(os.Stderr, "  reap                                       reclaim idle / expired instances")
	fmt.Fprintln(os.Stderr, "")
	fmt.Fprintln(os.Stderr, "Each subcommand answers --help with its full options.")
}

func runSvcStart(args []string) {
	fs := newFlagSet("svc start")
	jf := newJobFlags(fs)
	jf.register(fs)
	replace := fs.Bool("replace", false, "replace a live instance even when the parameters differ")
	var positional []string
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: srcos svc start --tool ID [--param k=v ...] [--sandbox none|bwrap]")
		fs.PrintDefaults()
	}
	parseFlagsLoose(fs, args, &positional)

	t, root := mustLoadTool(*jf.toolsDir, *jf.configDir, *jf.toolID)
	user := resolveUser(*jf.user)
	if err := checkUserExists(*jf.configDir, user); err != nil {
		fatalf("%v", err)
	}
	if *jf.sandbox != "" {
		t.Sandbox = tool.Sandbox(*jf.sandbox)
	}
	if t.Kind != tool.KindService {
		fatalf("tool %s is kind %s; use `srcos job run` for tasks", t.ID, t.Kind)
	}
	if err := checkGrant(*jf.configDir, user, t.ID); err != nil {
		fatalf("%v", err)
	}

	j, err := serviceJobFromFlags(t, jf)
	if err != nil {
		fatalf("%v", err)
	}
	if err := job.Validate(j, t); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	runner, routes, err := buildRunner(*jf.configDir, root, user, nil)
	if err != nil {
		fatalf("%v", err)
	}

	// One decision for all three start paths (ADR-033): identical params are a
	// no-op, a different submission needs --replace, and only then is the live
	// predecessor stopped (converge on one instance per (user, tool)).
	prev, _ := runtime.LoadInstance(runtime.InstancePath(*jf.configDir, runtime.InstanceID(user, t.ID, "")))
	switch runtime.DecideStart(prev, j, t, *replace) {
	case runtime.StartNoOp:
		fmt.Printf("already running with identical parameters: %s (no restart)\n", prev.ID)
		printInstance(prev)
		return
	case runtime.StartConflict:
		fatalf("a live instance of %s is running with different parameters; pass --replace to replace it, or use `srcos svc restart` to restart it unchanged", t.ID)
	case runtime.StartReplace:
		if prev != nil && !prev.State.Terminal() {
			fmt.Printf("stopping the previous instance (%s)\n", prev.State)
			_ = runner.StopService(context.Background(), prev)
		}
	}

	inst, err := runner.StartService(context.Background(), t, j)
	if err != nil {
		fatalf("%v", err)
	}
	if inst.State != runtime.StateRunning {
		printInstance(inst)
		os.Exit(1)
	}

	printInstance(inst)
	fmt.Printf("\nroute    http://<gateway>/%s\n", strings.TrimPrefix(inst.RoutePath, "/"))
	if n := routes.Len(); n > 0 {
		fmt.Printf("routes   %d live\n", n)
	}
}

// runSvcRestart restarts a service from its recorded submission (ADR-033):
// the record is the platform-owned authority, not anything in the workspace.
// It is an explicit request for a new process, so it replaces even when the
// parameters are identical. Like svc start, this operator path does not go
// through execute.admit (the CLI quota override registered in the plan §7).
func runSvcRestart(args []string) {
	fs := newFlagSet("svc restart")
	configDir := configDirFlag(fs)
	toolsDir := fs.String("tools-dir", "", "tool package root")
	userFlag := fs.String("user", "", "SRCOS registered user")
	toolID := fs.String("tool", "", "tool id (required)")
	var positional []string
	fs.Usage = func() { fmt.Fprintln(os.Stderr, "usage: srcos svc restart --tool ID [--user U]") }
	parseFlagsLoose(fs, args, &positional)

	if strings.TrimSpace(*toolID) == "" {
		fatalf("--tool is required")
	}
	t, root := mustLoadTool(*toolsDir, *configDir, *toolID)
	user := resolveUser(*userFlag)
	if err := checkUserExists(*configDir, user); err != nil {
		fatalf("%v", err)
	}
	if t.Kind != tool.KindService {
		fatalf("tool %s is kind %s; only services restart (tasks rerun with `job run --force`)", t.ID, t.Kind)
	}
	if err := checkGrant(*configDir, user, t.ID); err != nil {
		fatalf("%v", err)
	}
	inst, err := runtime.LoadInstance(runtime.InstancePath(*configDir, runtime.InstanceID(user, t.ID, "")))
	if err != nil {
		fatalf("no service instance for %s/%s; start it first: %v", user, t.ID, err)
	}
	j := runtime.JobFromRecord(inst)
	if err := job.Validate(j, t); err != nil {
		fatalf("the recorded submission no longer validates against the tool: %v", err)
	}
	runner, _, err := buildRunner(*configDir, root, user, nil)
	if err != nil {
		fatalf("%v", err)
	}
	if !inst.State.Terminal() {
		fmt.Printf("stopping the previous instance (%s)\n", inst.State)
		_ = runner.StopService(context.Background(), inst)
	}
	newInst, err := runner.StartService(context.Background(), t, j)
	if err != nil {
		fatalf("%v", err)
	}
	cliAudit(*configDir, operatorActor(), "instance.restarted", "instance", newInst.ID, map[string]any{
		"tool":       t.ID,
		"owner":      user,
		"restart_of": inst.ID,
	})
	printInstance(newInst)
	if newInst.State != runtime.StateRunning {
		os.Exit(1)
	}
	fmt.Printf("\nroute    http://<gateway>/%s\n", strings.TrimPrefix(newInst.RoutePath, "/"))
}

func runSvcStop(args []string) {
	fs := newFlagSet("svc stop")
	configDir := configDirFlag(fs)
	toolsDir := fs.String("tools-dir", "", "tool package root (not needed: stop works from the record)")
	userFlag := fs.String("user", "", "SRCOS registered user")
	toolID := fs.String("tool", "", "tool id (required)")
	var positional []string
	fs.Usage = func() { fmt.Fprintln(os.Stderr, "usage: srcos svc stop --tool ID") }
	parseFlagsLoose(fs, args, &positional)

	if strings.TrimSpace(*toolID) == "" {
		fatalf("--tool is required")
	}
	user := resolveUser(*userFlag)
	// Stopping needs only the instance record, so the tool package is not
	// loaded: an instance must be stoppable even if its tool was removed,
	// renamed, or un-granted. (Starting still loads it: the tool defines what
	// runs.)
	runner, _, err := buildRunner(*configDir, resolveToolsDir(*toolsDir, *configDir), user, nil)
	if err != nil {
		fatalf("%v", err)
	}
	inst, err := runtime.LoadInstance(runtime.InstancePath(*configDir, runtime.InstanceID(user, *toolID, "")))
	if err != nil {
		fatalf("no service instance for %s/%s: %v", user, *toolID, err)
	}
	if inst.State.Terminal() {
		fmt.Printf("already %s\n", inst.State)
		return
	}
	if err := runner.StopService(context.Background(), inst); err != nil {
		fatalf("%v", err)
	}
	cliAudit(*configDir, operatorActor(), "instance.stopped", "instance", inst.ID, map[string]any{
		"tool":  inst.Tool,
		"owner": inst.User,
	})
	fmt.Printf("stopped %s\n", inst.ID)
}

func runSvcList(args []string) {
	fs := newFlagSet("svc list")
	configDir := configDirFlag(fs)
	var positional []string
	parseFlagsLoose(fs, args, &positional)

	insts, err := runtime.ListInstances(*configDir)
	if err != nil {
		fatalf("%v", err)
	}
	printed := 0
	fmt.Printf("%-34s %-11s %-22s %-9s %s\n", "INSTANCE", "STATE", "ENDPOINT", "SANDBOX", "ROUTE")
	for _, i := range insts {
		if i.Kind != string(tool.KindService) {
			continue
		}
		printed++
		fmt.Printf("%-34s %-11s %-22s %-9s %s\n", i.ID, i.State, i.Endpoint, i.Sandbox, i.RoutePath)
	}
	if printed == 0 {
		fmt.Println("no service instances recorded")
	}
}

func runSvcReconcile(args []string) {
	if err := svcReconcile(args); err != nil {
		fatalf("%v", err)
	}
}

// svcReconcile does the work and reports partial failure through its error.
//
// The adopted/orphaned lists are printed *before* the error is returned: an
// operator has to see what did happen, and an ops script has to see a non-zero
// exit when something did not (a service that could not be adopted, a tool
// package that is gone).
func svcReconcile(args []string) error {
	fs := newFlagSet("svc reconcile")
	configDir := configDirFlag(fs)
	toolsDir := fs.String("tools-dir", "", "tool package root")
	userFlag := fs.String("user", "", "SRCOS registered user")
	var positional []string
	parseFlagsLoose(fs, args, &positional)

	user := resolveUser(*userFlag)
	runner, routes, err := buildRunner(*configDir, resolveToolsDir(*toolsDir, *configDir), user, nil)
	if err != nil {
		return err
	}
	adopted, orphaned, rerr := runner.Reconcile(context.Background())
	fmt.Printf("adopted  %d %v\n", len(adopted), adopted)
	fmt.Printf("orphaned %d %v\n", len(orphaned), orphaned)
	fmt.Printf("routes   %d live\n", routes.Len())
	return rerr
}

func runSvcReap(args []string) {
	if err := svcReap(args); err != nil {
		fatalf("%v", err)
	}
}

// svcReap is runSvcReap's implementation: it prints what it stopped, then
// reports the failures. A sweep that could not stop some services must not look
// like a clean run to a script.
func svcReap(args []string) error {
	fs := newFlagSet("svc reap")
	configDir := configDirFlag(fs)
	toolsDir := fs.String("tools-dir", "", "tool package root")
	userFlag := fs.String("user", "", "SRCOS registered user")
	var positional []string
	parseFlagsLoose(fs, args, &positional)

	user := resolveUser(*userFlag)
	runner, _, err := buildRunner(*configDir, resolveToolsDir(*toolsDir, *configDir), user, nil)
	if err != nil {
		return err
	}
	// The proxy's heartbeat is what makes idleTTL mean "no traffic" rather than
	// "started a while ago": read the same journal the gateway writes.
	activityJournal := activity.Load(config.ServiceActivityPath(*configDir), "")
	reaper := &runtime.Reaper{
		Runner:     runner,
		LastActive: activityJournal.Last,
	}
	insts, err := runtime.ListInstances(*configDir)
	if err != nil {
		return err
	}
	stopped, serr := reaper.Sweep(context.Background(), time.Now(), insts)
	if len(stopped) > 0 {
		for _, s := range stopped {
			fmt.Printf("stopped %s\n", s)
		}
	} else if serr == nil {
		fmt.Println("nothing to reap")
	}
	return serr
}

// serviceJobFromFlags builds a Job from the svc start flags. Flags that cannot
// take effect on a service are rejected with the reason and the alternative —
// parsing them and dropping them silently is worse than an error, because the
// user believes they applied. --cpu/--mem do apply: a service holds resources
// for as long as it runs, and job.Validate clamps them to the tool's ceiling.
func serviceJobFromFlags(t *tool.Tool, jf *jobFlags) (*job.Job, error) {
	if strings.TrimSpace(*jf.walltime) != "" {
		return nil, fmt.Errorf("--time does not apply to a service: its lifetime is the tool's lifecycle.max_lifetime (an SGE lease is declared by the tool)")
	}
	if len(*jf.outputs) > 0 {
		return nil, fmt.Errorf("--output does not apply to a service: a service has no artifact list (write results under /workspace and browse them)")
	}
	if *jf.force {
		return nil, fmt.Errorf("--force does not apply to a service: it is a task rerun flag; starting a service converges on one instance")
	}
	j := serviceJob(t, *jf.name, *jf.params, *jf.tags)
	if *jf.cpu > 0 || *jf.mem != "" {
		j.Resources = &tool.Resources{CPU: *jf.cpu, Memory: *jf.mem}
	}
	return j, nil
}

// serviceJob builds a Job from CLI flags for a service, which has no
// submission directory.
func serviceJob(t *tool.Tool, name string, params, tags kvList) *job.Job {
	j := &job.Job{
		SchemaVersion: 1,
		Name:          name,
		Params:        map[string]any{},
		Tags:          map[string]string{},
	}
	if j.Name == "" {
		j.Name = t.Name
	}
	for _, kv := range params {
		j.Params[kv.key] = kv.value
	}
	for _, kv := range tags {
		j.Tags[kv.key] = kv.value
	}
	return j
}

func runJobList(args []string) {
	fs := newFlagSet("job list")
	configDir := configDirFlag(fs)
	userFilter := fs.String("user", "", "only instances of this SRCOS user")
	toolFilter := fs.String("tool", "", "only instances of this tool id")
	var positional []string
	parseFlagsLoose(fs, args, &positional)

	insts, err := runtime.ListInstances(*configDir)
	if err != nil {
		fatalf("%v", err)
	}
	insts = filterInstances(insts, *userFilter, *toolFilter)
	if len(insts) == 0 {
		if *userFilter != "" || *toolFilter != "" {
			fmt.Printf("no instances match --user=%q --tool=%q\n", *userFilter, *toolFilter)
			return
		}
		fmt.Println("no instances recorded")
		return
	}
	// id 形如 <user>-<tool>-<slug>-<hex>，宽度按实际内容算，避免表格错位。
	// 宽度只算过遮后的集合：多用户部署里，别人的长 id 不该把本用户的表拉宽。
	wID, wTool, wState, wDur := len("INSTANCE"), len("TOOL"), len("STATE"), len("DURATION")
	for _, i := range insts {
		wID = max(wID, len(i.ID))
		wTool = max(wTool, len(i.Tool))
		wState = max(wState, len(i.State))
		wDur = max(wDur, len(i.Duration))
	}
	fmt.Printf("%-*s %-*s %-*s %-6s %-*s %s\n", wID, "INSTANCE", wTool, "TOOL", wState, "STATE", "EXIT", wDur, "DURATION", "NAME")
	for _, i := range insts {
		fmt.Printf("%-*s %-*s %-*s %-6d %-*s %s\n",
			wID, i.ID, wTool, i.Tool, wState, i.State, i.ExitCode, wDur, i.Duration, i.JobName)
	}
}

// filterInstances narrows a list by user and/or tool; an empty argument means
// "no filter on this field".
//
// The match is on the record's own fields, not on the instance id: an id already
// encodes user and tool, but guessing from the id string would break on ids a
// legacy record wrote differently (and on ids a user cannot type).
func filterInstances(insts []*runtime.Instance, user, toolID string) []*runtime.Instance {
	if user == "" && toolID == "" {
		return insts
	}
	out := make([]*runtime.Instance, 0, len(insts))
	for _, i := range insts {
		if user != "" && i.User != user {
			continue
		}
		if toolID != "" && i.Tool != toolID {
			continue
		}
		out = append(out, i)
	}
	return out
}

func runJobStatus(args []string) {
	fs := newFlagSet("job status")
	configDir := configDirFlag(fs)
	var positional []string
	fs.Usage = func() { fmt.Fprintln(os.Stderr, "usage: srcos job status <instance-id|job-id>") }
	parseFlagsLoose(fs, args, &positional)
	if len(positional) == 0 {
		fs.Usage()
		os.Exit(1)
	}
	inst := mustFindInstance(*configDir, positional[0])
	printInstance(inst)
}

func runJobLogs(args []string) {
	fs := newFlagSet("job logs")
	configDir := configDirFlag(fs)
	tail := fs.Int("tail", inspect.DefaultLogTail, "number of trailing lines to show (max "+strconv.Itoa(inspect.MaxLogTail)+")")
	var positional []string
	fs.Usage = func() { fmt.Fprintln(os.Stderr, "usage: srcos job logs [-tail N] <instance-id|job-id>") }
	parseFlagsLoose(fs, args, &positional)
	if len(positional) == 0 {
		fs.Usage()
		os.Exit(1)
	}
	inst := mustFindInstance(*configDir, positional[0])
	if inst.LogPath == "" {
		fatalf("instance %s has no log path", inst.ID)
	}
	// Read a bounded tail: logs have no size limit, and `job logs` must not pull
	// a multi-gigabyte log into memory just to show the end of it.
	out, err := inspect.TailLog(inst.LogPath, *tail)
	if err != nil {
		fatalf("%v", err)
	}
	if out == "" {
		fmt.Printf("(log empty) %s\n", inst.LogPath)
		return
	}
	fmt.Printf("# %s\n", inst.LogPath)
	fmt.Print(out)
	if !strings.HasSuffix(out, "\n") {
		fmt.Println()
	}
}

// runJobPrune is the retention half of the instance-record lifecycle.
//
// Nothing deletes records on its own, so data/instances grows forever; this is
// the explicit operator action (mirroring `srcos audit prune`). Only terminal
// records older than the window go, and only the platform's own bookkeeping
// (record + log + verdict, plus retiring the job.json submission marker) —
// outputs and workspaces are the user's data. The marker is retired *before*
// the record, so the queue cannot mistake a pruned task for one that never ran.
func runJobPrune(args []string) {
	fs := newFlagSet("job prune")
	configDir := configDirFlag(fs)
	keep := fs.String("keep", "30d", "retention window (e.g. 30d, 720h); 0 removes nothing")
	dryRun := fs.Bool("dry-run", false, "show what would be removed")
	var positional []string
	fs.Usage = func() { fmt.Fprintln(os.Stderr, "usage: srcos job prune [--keep 30d] [--dry-run]") }
	parseFlagsLoose(fs, args, &positional)

	keepDur, err := audit.ParseKeep(*keep)
	if err != nil {
		fatalf("--keep: %v", err)
	}
	if keepDur <= 0 {
		fmt.Println("nothing to prune (keep=" + *keep + ")")
		return
	}
	now := time.Now().UTC()

	if *dryRun {
		stale, err := runtime.StaleInstances(*configDir, keepDur, now)
		if err != nil {
			fatalf("%v", err)
		}
		if len(stale) == 0 {
			fmt.Println("nothing older than " + *keep)
			return
		}
		for _, inst := range stale {
			fmt.Printf("%s  %-9s %s/%s  %s\n", inst.ID, inst.State, inst.User, inst.Tool,
				endedAt(inst).Format(time.RFC3339))
		}
		fmt.Printf("\n%d record(s) would be removed (with their logs)\n", len(stale))
		return
	}

	removed, err := runtime.PruneInstances(*configDir, keepDur, now)
	if err != nil {
		fatalf("%v", err)
	}
	if len(removed) == 0 {
		fmt.Println("nothing to prune (keep=" + *keep + ")")
		return
	}
	for _, inst := range removed {
		fmt.Println("removed", inst.ID)
	}
	// Removing run history is itself an audited act, so the stream says who
	// pruned it and how much went.
	cliAudit(*configDir, operatorActor(), "instance.prune", "instance", "",
		map[string]any{"keep": *keep, "records": len(removed)})
	fmt.Printf("pruned %d record(s); their logs went too, outputs untouched; recorded as instance.prune\n", len(removed))
}

// endedAt is when a record left the live set (EndedAt, falling back to
// StartedAt for an older record that never got one).
func endedAt(inst *runtime.Instance) time.Time {
	if !inst.EndedAt.IsZero() {
		return inst.EndedAt
	}
	return inst.StartedAt
}

func printInstance(i *runtime.Instance) {
	fmt.Printf("instance  %s\n", i.ID)
	fmt.Printf("  job       %s\n", i.JobName)
	fmt.Printf("  user/tool %s/%s  kind=%s\n", i.User, i.Tool, i.Kind)
	fmt.Printf("  state     %s (exit %d)\n", i.State, i.ExitCode)
	if i.Error != "" {
		fmt.Printf("  error     %s\n", i.Error)
	}
	if i.BlockedReason != "" {
		fmt.Printf("  waiting   %s\n", i.BlockedReason)
	}
	fmt.Printf("  backend   %s  sandbox=%s  limiter=%s\n", i.Backend, i.Sandbox, i.Limiter)
	if i.Endpoint != "" {
		fmt.Printf("  endpoint  %s  route=%s\n", i.Endpoint, i.RoutePath)
	}
	if i.BackendRef != "" {
		fmt.Printf("  unit      %s\n", i.BackendRef)
	}
	fmt.Printf("  started   %s\n", i.StartedAt.Format(time.RFC3339))
	if !i.EndedAt.IsZero() {
		fmt.Printf("  ended     %s  (%s)\n", i.EndedAt.Format(time.RFC3339), i.Duration)
	}
	fmt.Printf("  workdir   %s\n", i.WorkDir)
	fmt.Printf("  log       %s\n", i.LogPath)
	if len(i.Mounts) > 0 {
		fmt.Printf("  mounts\n")
		for _, m := range i.Mounts {
			fmt.Printf("    %s\n", m)
		}
	}
	if len(i.Outputs) > 0 {
		fmt.Printf("  outputs\n")
		for _, o := range i.Outputs {
			fmt.Printf("    %s\n", o)
		}
	}
	if len(i.Tags) > 0 {
		keys := make([]string, 0, len(i.Tags))
		for k := range i.Tags {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		fmt.Printf("  tags      ")
		for _, k := range keys {
			fmt.Printf("%s=%s ", k, i.Tags[k])
		}
		fmt.Println()
	}
	fmt.Printf("  command   %s\n", strings.Join(i.Command, " "))
}

// ─────────────────────────────────────────────────────────────────────────
// helpers
// ─────────────────────────────────────────────────────────────────────────

func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	return fs
}

func configDirFlag(fs *flag.FlagSet) *string {
	def := config.DefaultConfigDir()
	dir := fs.String("config-dir", def, "config directory (default <program dir>/config)")
	fs.StringVar(dir, "d", def, "shorthand for --config-dir")
	return dir
}

// parseFlagsLoose allows flags and positionals to interleave.
//
// Go's flag package stops at the first non-flag argument, so a command like
// `srcos grant group bio --user alice` would silently ignore --user and then
// complain that the group is empty. Re-parsing after each positional consumes
// them in any order, which is what a person typing a command expects.
func parseFlagsLoose(fs *flag.FlagSet, args []string, positional *[]string) {
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				os.Exit(0) // --help is a question, not a mistake
			}
			os.Exit(1)
		}
		rest := fs.Args()
		if len(rest) == 0 {
			return
		}
		*positional = append(*positional, rest[0])
		args = rest[1:]
	}
}

// wantsHelp reports whether the first argument asks for usage. Dispatchers
// answer it with their own subcommand list instead of letting a bare --help
// fall through to the default subcommand's flag parser.
func wantsHelp(args []string) bool {
	return len(args) > 0 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help")
}

// kvList collects repeated key=value flags.
type kvList []kv

type kv struct{ key, value string }

func (l *kvList) String() string {
	parts := make([]string, 0, len(*l))
	for _, item := range *l {
		parts = append(parts, item.key+"="+item.value)
	}
	return strings.Join(parts, ",")
}

func (l *kvList) Set(s string) error {
	k, v, ok := strings.Cut(s, "=")
	if !ok || strings.TrimSpace(k) == "" {
		return fmt.Errorf("want key=value, got %q", s)
	}
	*l = append(*l, kv{key: strings.TrimSpace(k), value: v})
	return nil
}

// strList collects repeated plain-string flags (e.g. --output /path).
type strList []string

func (l *strList) String() string { return strings.Join(*l, ",") }

func (l *strList) Set(s string) error {
	if strings.TrimSpace(s) == "" {
		return fmt.Errorf("empty value")
	}
	*l = append(*l, s)
	return nil
}

// resolveToolsDir mirrors config.ResolveToolsDir, with the CLI override on top.
func resolveToolsDir(override, configDir string) string {
	if override != "" {
		return override
	}
	return config.ResolveToolsDir(configDir)
}

func mustLoadTool(toolsDir, configDir, id string) (*tool.Tool, string) {
	if strings.TrimSpace(id) == "" {
		fatalf("--tool is required")
	}
	root := resolveToolsDir(toolsDir, configDir)
	t, err := tool.Find(root, id)
	if err != nil {
		fatalf("%v\n  (hint: --tools-dir points at the root containing <tool-id>/tool.yaml; currently %s)", err, root)
	}
	return t, root
}

func resolveUser(flagValue string) string {
	u := flagValue
	if u == "" {
		u = os.Getenv("SRCOS_USER")
	}
	if u == "" {
		u = os.Getenv("USER")
	}
	if u == "" {
		u = os.Getenv("LOGNAME")
	}
	if u == "" {
		fatalf("cannot determine user: pass --user or set $USER")
	}
	return u
}

// checkUserExists rejects work created for an account that is not registered.
// SRCOS users are virtual (config/users/<name>.yaml), not OS accounts: the
// queue only drains registered users, so a submission for a phantom user — a
// typo, or $USER leaking the OS account into the virtual namespace — would
// otherwise be accepted and then never run, silently. The creation paths
// (job submit / job run / svc start / flow run) call this; read and stop paths
// do not, because inspecting or stopping a deleted user's history is legal.
func checkUserExists(configDir, user string) error {
	path := config.UserConfigPath(configDir, user)
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("user %q is not a registered SRCOS user (no %s).\n"+
			"  SRCOS users are virtual accounts in config/users/, not OS accounts.\n"+
			"  create it: srcos user %s    (or pass --user <registered-name>)", user, path, user)
	}
	if _, err := config.LoadUserConfig(path); err != nil {
		return fmt.Errorf("user %q exists but their config is unreadable (%s): %v\n"+
			"  the gateway skips unparseable user configs, so work for this user would never run; fix the file first", user, path, err)
	}
	return nil
}

func jobIDMatches(id, needle string) bool {
	return id == needle ||
		strings.HasPrefix(id, needle+"-") ||
		strings.HasSuffix(id, "-"+needle)
}

func mustFindInstance(configDir, needle string) *runtime.Instance {
	insts, err := runtime.ListInstances(configDir)
	if err != nil {
		fatalf("%v", err)
	}
	// Accept either the full instance id or just the job id.
	for _, i := range insts {
		if i.ID == needle {
			return i
		}
	}
	for _, i := range insts {
		if strings.HasSuffix(i.ID, "-"+needle) {
			return i
		}
	}
	fatalf("no instance matching %q under %s", needle, config.InstancesDir(configDir))
	return nil
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func fatalf(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "error: "+format+"\n", a...)
	os.Exit(1)
}
