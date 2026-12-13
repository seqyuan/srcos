package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/seqyuan/srcos/internal/route"
	"github.com/seqyuan/srcos/internal/sandbox"
	"github.com/seqyuan/srcos/internal/tool"
)

// ─────────────────────────────────────────────────────────────────────────
// 两个 backend 共享的内层 argv
// ─────────────────────────────────────────────────────────────────────────

// BuildOptions refines how BuildInner materializes a sandbox.
type BuildOptions struct {
	// ContainerBin is the apptainer/singularity binary. Empty means "probe the
	// host" when Probe is true, or "resolve on the execution host" when not.
	ContainerBin string
	// Probe says whether the caller runs on the same host as the unit. The
	// local backend does; the SGE backend does not — on a cluster the container
	// runtime is installed on the compute nodes, not on the login node that
	// builds the job script, so probing here would reject a perfectly good
	// tool.
	Probe bool
}

// BuildInner materializes the sandbox for a unit that runs on this host.
func BuildInner(t *tool.Tool, view PathView, spec *sandbox.Spec, cwd string, argv, env []string) ([]string, error) {
	return BuildInnerWith(t, view, spec, cwd, argv, env, BuildOptions{Probe: true})
}

// BuildInnerWith materializes the sandbox, optionally deferring the container
// runtime probe to the execution host.
//
// Local wraps it in a systemd scope/unit; SGE embeds it in a job script that
// runs on a compute node. Keeping this shared is what makes "the same tool
// definition runs on either backend" true rather than aspirational.
func BuildInnerWith(t *tool.Tool, view PathView, spec *sandbox.Spec, cwd string, argv, env []string, o BuildOptions) ([]string, error) {
	// Tool.Validate fills this in for every loaded manifest. The fallback keeps
	// tests and manually constructed tools honest: a bwrap task has no network
	// unless it asked for it.
	network := string(t.Network)
	if network == "" {
		if t.Kind == tool.KindTask && t.Sandbox == tool.SandboxBwrap {
			network = string(tool.NetworkNone)
		} else {
			network = string(tool.NetworkHost)
		}
	}
	switch t.Sandbox {
	case tool.SandboxBwrap, "":
		bwrapPath, ok, why := sandbox.BwrapProbe()
		if !ok {
			if strings.TrimSpace(why) == "" {
				// A probe that says "no" without saying why is a bug of its own;
				// failing with an empty message would hide it from whoever is
				// staring at the instance list.
				why = "bubblewrap is not usable on this host (the probe returned no reason)"
			}
			return nil, errors.New(why)
		}
		args := sandbox.BwrapArgv(spec, sandbox.BwrapOptions{Cwd: cwd, Env: env, Argv: argv, Network: network})
		return append([]string{bwrapPath}, args...), nil

	case tool.SandboxNone:
		// Degraded mode. The environment is cleared by an inner `env -i`
		// rather than by replacing the outer command's Env: the resource
		// limiter needs the caller's DBUS_SESSION_BUS_ADDRESS and
		// XDG_RUNTIME_DIR to reach the user manager, so the wrapper must
		// inherit the host environment while the tool must not.
		return append(append([]string{"env", "-i"}, env...), argv...), nil

	case tool.SandboxApptainer:
		if strings.TrimSpace(t.Image) == "" {
			return nil, errors.New("sandbox: apptainer requires image (a .sif path)")
		}
		bin := o.ContainerBin
		switch {
		case bin != "":
		case o.Probe:
			p, ok, why := sandbox.ApptainerProbe()
			if !ok {
				if strings.TrimSpace(why) == "" {
					why = "apptainer is not usable on this host (the probe returned no reason)"
				}
				return nil, errors.New(why)
			}
			bin = p
		default:
			// Resolved by the execution host's job script.
			bin = sandbox.ContainerPlaceholder
		}
		args := sandbox.ApptainerArgv(spec, sandbox.ApptainerOptions{
			Image:   t.Image,
			Cwd:     cwd,
			Env:     env,
			Argv:    argv,
			Network: network,
		})
		return append([]string{bin}, args...), nil

	default:
		return nil, fmt.Errorf("unsupported sandbox %q", t.Sandbox)
	}
}

// ResolveArgv decides what to execute for a unit.
//
// For a task, a work.sh inside the job directory means the submitter generated
// this run's script; otherwise the tool package's entry is used. A service has
// no job directory, so it always uses the tool entry.
// ResolveArgv decides what to run for one unit.
//
// Precedence: a submission-provided script (a work.sh the submitter dropped in
// the job directory) beats the tool's own declaration — the caller knows more
// about this run than the manifest does. Otherwise the tool decides: a
// declarative `command:` (expanded from the unit's own environment) or an
// `entry:` script.
func ResolveArgv(t *tool.Tool, view PathView, jobDir string, env []string) ([]string, error) {
	if jobDir != "" {
		if _, err := os.Stat(filepath.Join(jobDir, "work.sh")); err == nil {
			return []string{"bash", "work.sh"}, nil
		}
	}
	if len(t.Command) > 0 {
		argv, err := tool.ExpandCommand(t.Command, env)
		if err != nil {
			return nil, fmt.Errorf("tool %s: %w", t.ID, err)
		}
		return argv, nil
	}
	if t.Entry == "" {
		return nil, errors.New("no work.sh in the job directory and the tool declares neither command nor entry")
	}
	return []string{"bash", view.ToolDir(t) + "/" + t.EntryPath()}, nil
}

// ─────────────────────────────────────────────────────────────────────────
// local backend
// ─────────────────────────────────────────────────────────────────────────

// Local runs units on this host.
//
// Tasks and services both run as transient systemd *units*
// (`systemd-run --user --unit=<name>`). A unit gives the cgroup limits, a
// stable handle for `systemctl --user stop`/`is-active`, and — because
// systemd keeps the unit's own account of how it ended — a verdict that
// outlives the process that started it. Tasks pass `--wait`, so the caller
// still gets the exit code immediately; services return as soon as the unit is
// registered (the caller healthchecks).
//
// The unit's output is captured with `StandardOutput=append:<log>`, i.e.
// systemd writes it, not SRCOS: for a *unit* the process does not inherit our
// file descriptors, so wiring `cmd.Stdout` captures nothing (measured: the log
// held only systemd-run's own banner while the tool's output went to the
// journal).
//
// Both fall back to a plain child process when the user manager is absent,
// which is common on HPC login nodes (ADR-014).
type Local struct {
	// SystemdUser forces or forbids the user manager. Zero value auto-detects.
	SystemdUser *bool
}

func (l *Local) Name() string { return "local" }

// systemdAvailable probes `systemd-run --user --scope`. Cached: the probe
// costs a process spawn and the answer cannot change mid-run.
var systemdProbe struct {
	once sync.Once
	ok   bool
}

func (l *Local) useSystemd() bool {
	if l.SystemdUser != nil {
		return *l.SystemdUser
	}
	systemdProbe.once.Do(func() {
		if _, err := exec.LookPath("systemd-run"); err != nil {
			return
		}
		systemdProbe.ok = exec.Command("systemd-run", "--user", "--scope", "--quiet", "--", "/bin/true").Run() == nil
	})
	return systemdProbe.ok
}

// CanProbeByName reports whether a persisted unit name is enough to ask "is
// this still running?" without a live Handle. A user-manager unit has a stable
// name; the degraded (plain-child) path has only a pid, which is not known
// before Start returns.
func (l *Local) CanProbeByName() bool { return l.useSystemd() }

// systemdUnitResult reads systemd's own account of how a unit ended
// (Result=timeout for a RuntimeMaxSec kill). ok=false means the property could
// not be read at all; a garbage-collected unit reports "success", which is
// equally authoritative: it says the unit did not time out.
func systemdUnitResult(unit string) (string, bool) {
	out, err := exec.Command("systemctl", "--user", "show", unit, "-p", "Result", "--value").Output()
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(out)), true
}

// ServiceLogCap is the size beyond which a service's log is rotated to .1 at
// the next start (P1-3). It is a start-time bound, not a runtime one.
const ServiceLogCap = 64 << 20 // 64 MiB

// rotateServiceLogIfOverCap renames an over-cap service log to <path>.1 before
// a fresh start, keeping one previous generation. Best effort: a failed rename
// must not block the start (the log keeps appending, and doctor warns).
func rotateServiceLogIfOverCap(path string, limit int64) {
	info, err := os.Stat(path)
	if err != nil || info.Size() <= limit {
		return
	}
	_ = os.Rename(path, path+".1")
}

// Start launches the unit.
func (l *Local) Start(ctx context.Context, req StartRequest) (Handle, error) {
	inner, err := BuildInner(req.Tool, req.View, req.Spec, req.Cwd, req.Argv, req.Env)
	if err != nil {
		return nil, err
	}

	// The log file exists before the unit starts: systemd appends to it, or a
	// plain child writes to it. A task's log is truncated each start (one run, one
	// log); a service's log survives restarts (append), so an over-cap log is
	// rotated to .1 first — a long-lived service cannot grow its log without
	// bound. Runtime rotation is deliberately not done: a rename would leave
	// systemd's open fd writing the old file (P1-3).
	var logFile *os.File
	if req.Tool.Kind == tool.KindService {
		rotateServiceLogIfOverCap(req.LogPath, ServiceLogCap)
		logFile, err = os.OpenFile(req.LogPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	} else {
		logFile, err = os.Create(req.LogPath)
	}
	if err != nil {
		return nil, err
	}

	if req.Tool.Kind == tool.KindService {
		return l.startService(ctx, req, inner, logFile)
	}
	return l.startTask(ctx, req, inner, logFile)
}

// startTask launches a run-to-completion unit and returns a handle whose Wait
// reports how it ended.
//
// Under systemd this uses a *unit* with `--wait` (not a `--scope`): the unit
// can be inspected and stopped by name, and its exit status is recorded by
// systemd itself, so a verdict survives the death of this process (ADR-022).
func (l *Local) startTask(ctx context.Context, req StartRequest, inner []string, logFile *os.File) (Handle, error) {
	path, args, limiterName, err := l.taskCommand(ctx, req, inner)
	if err != nil {
		logFile.Close()
		return nil, err
	}

	if limiterName == "systemd-run" {
		// A unit name is derived from the instance id, so a *re-run* of the same
		// instance meets its predecessor's leftovers: a failed unit stays loaded
		// (which would make this start fail on the name), and the old verdict
		// file would otherwise be read as this run's outcome.
		_ = exec.Command("systemctl", "--user", "reset-failed", req.UnitName).Run()
		_ = os.Remove(verdictPath(req.LogPath))
	}

	cmd := exec.Command(path, args...)
	// systemd-run's *client* diagnostics (a rejected option, a unit-name
	// collision, a DBus failure) happen before the unit exists, so they never
	// reach StandardOutput=append:. Capture them separately so a launch that
	// failed before the unit started can still explain itself.
	var clientErr bytes.Buffer
	if limiterName != "systemd-run" {
		// A plain child (degraded mode) inherits our file descriptors, so the
		// log is ours to wire. A systemd unit does not: systemd writes the log
		// (StandardOutput=append:) and this process's own stdio goes to the
		// gateway's, where a registration failure is more useful anyway.
		cmd.Stdout = logFile
		cmd.Stderr = logFile
		if req.View.Degraded {
			cmd.Dir = req.Cwd
		}
	} else {
		cmd.Stdout = &clientErr
		cmd.Stderr = &clientErr
	}
	cmd.Stdin = nil

	if err := cmd.Start(); err != nil {
		logFile.Close()
		return nil, err
	}
	h := &processHandle{
		ref:     req.UnitName,
		cmd:     cmd,
		done:    make(chan ExitStatus, 1),
		limiter: limiterName,
		command: append([]string{path}, args...),
	}
	if limiterName == "systemd-run" {
		// The unit has its own descriptor for the log (StandardOutput=append:),
		// so ours is not needed — and holding it would leak one per run.
		logFile.Close()
		go func() {
			err := cmd.Wait()
			st := ExitStatus{Code: exitCode(err), Err: err}
			if err != nil {
				// A unit that actually ran leaves a verdict; its absence means
				// systemd never got that far, and the only explanation is what
				// systemd-run printed on its way out. Put it where the user looks
				// (the instance log) instead of discarding it.
				if _, verr := os.Stat(verdictPath(req.LogPath)); verr != nil {
					if msg := strings.TrimSpace(clientErr.String()); msg != "" {
						appendLauncherFailure(req.LogPath, msg)
						st.Err = errors.New(FirstLine(msg))
					}
				}
			}
			h.done <- st
		}()
		return h, nil
	}
	go func() {
		err := cmd.Wait()
		// A plain child writes through this descriptor: it lives until the
		// child is gone.
		logFile.Close()
		h.done <- ExitStatus{Code: exitCode(err), Err: err}
	}()
	return h, nil
}

// taskCommand renders the task invocation, wrapping in the strongest resource
// limiter this host offers.
//
// The error is a refusal to build a command line that cannot be represented
// safely (see verdictCommand); it is not a runtime failure.
func (l *Local) taskCommand(ctx context.Context, req StartRequest, inner []string) (string, []string, string, error) {
	if l.useSystemd() {
		verdict, err := verdictCommand(req.LogPath)
		if err != nil {
			return "", nil, "", err
		}
		args := []string{"--user", "--unit", req.UnitName, "--quiet", "--wait"}
		for _, p := range req.Limiter.SystemdProps {
			args = append(args, "-p", p)
		}
		// walltime is a real ceiling for a task: systemd kills the unit at
		// RuntimeMaxSec and ExecStopPost still writes the verdict, so the kill
		// is reported as "exceeded walltime" rather than a bare exit code.
		// Services are excluded: their ceiling is lifecycle.max_lifetime (the
		// reaper owns it); walltime on a service is only an SGE lease seed.
		// RuntimeMaxSec exists since systemd 229, below the floor this code
		// already supports (the WorkingDirectory property note above).
		if req.Tool != nil && req.Tool.Kind == tool.KindTask {
			if secs := walltimeSeconds(req.Tool, req.Job); secs > 0 {
				args = append(args, "-p", fmt.Sprintf("RuntimeMaxSec=%ds", secs))
			}
		}
		// The log belongs to the unit: systemd opens it and appends the tool's
		// stdout+stderr, interleaved as the tool produced them.
		args = append(args,
			"-p", "StandardOutput=append:"+req.LogPath,
			"-p", "StandardError=append:"+req.LogPath,
			"-p", verdict)
		if req.View.Degraded {
			// In a sandbox the working directory is set by bwrap (--chdir); a unit
			// would otherwise start in / and the tool could not find its job dir.
			//
			// Use the property form (`-p WorkingDirectory=`) rather than the
			// `--working-directory` convenience option: the latter only exists in
			// newer systemd, and on an older one (v239, common on RHEL 8-family
			// login nodes) every single run fails with an "unrecognized option"
			// error before the unit ever starts. The property form works on both.
			args = append(args, "-p", "WorkingDirectory="+req.Cwd)
		}
		args = append(args, "--")
		return "systemd-run", append(args, inner...), "systemd-run", nil
	}
	if len(req.Limiter.PrlimitArgs) > 0 {
		if path, err := exec.LookPath("prlimit"); err == nil {
			args := append([]string{}, req.Limiter.PrlimitArgs...)
			return path, append(append(args, "--"), inner...), "prlimit", nil
		}
	}
	return inner[0], inner[1:], "none", nil
}

// startService launches a transient unit and returns as soon as it is
// registered, so the caller can healthcheck and publish a route.
func (l *Local) startService(ctx context.Context, req StartRequest, inner []string, logFile *os.File) (Handle, error) {
	h := &systemdUnitHandle{
		ref:     req.UnitName,
		unit:    req.UnitName,
		command: append([]string{"systemd-run"}, inner...),
		useUnit: l.useSystemd(),
	}
	if !h.useUnit {
		return l.startServiceFallback(req, inner, logFile, h)
	}

	// A previous run of the same (user, tool) may have left a failed unit
	// behind, which would make this start fail on a name collision.
	_ = exec.Command("systemctl", "--user", "reset-failed", req.UnitName).Run()

	argv := l.serviceCommand(req, inner)
	h.command = append([]string{"systemd-run"}, argv...)
	cmd := exec.Command("systemd-run", argv...)

	if err := cmd.Run(); err != nil {
		logFile.Close()
		return nil, fmt.Errorf("systemd-run --unit %s: %w", req.UnitName, err)
	}
	// The unit writes the log itself (StandardOutput=append:); our descriptor is
	// not the unit's, so close it rather than leak one per service start.
	logFile.Close()
	return h, nil
}

// serviceCommand renders the systemd-run argv for a service unit.
//
// It is a pure function so the argv can be asserted in a test without starting
// a real unit.
func (l *Local) serviceCommand(req StartRequest, inner []string) []string {
	args := []string{"--user", "--unit", req.UnitName, "--quiet"}
	for _, p := range req.Limiter.SystemdProps {
		args = append(args, "-p", p)
	}
	// The unit's output goes to SRCOS's log file, not the journal: a service's
	// log is how a user sees why it did not come up, and the journal belongs to
	// the host, not to this instance.
	args = append(args,
		"-p", "StandardOutput=append:"+req.LogPath,
		"-p", "StandardError=append:"+req.LogPath)
	// A service is expected to be up for a long time; restart on failure gives
	// crash recovery without SRCOS polling for liveness.
	if req.Tool.Lifecycle != nil && req.Tool.Lifecycle.Restart != "" && req.Tool.Lifecycle.Restart != "never" {
		args = append(args, "-p", "Restart="+req.Tool.Lifecycle.Restart)
	}
	if req.View.Degraded {
		// Under a sandbox the working directory is set by the sandbox runtime
		// (bwrap's --chdir); a systemd unit has none, so it must be set
		// explicitly — and only in degraded mode, because req.Cwd is a *host*
		// path that does not exist inside a mount namespace. Without this a
		// degraded service starts in the OS user's real home: $HOME is the
		// virtual home, but the process's cwd is not, so relative paths escape
		// the workspace (and it differs from the plain-child fallback, which
		// sets cmd.Dir). The property form works on old and new systemd alike.
		args = append(args, "-p", "WorkingDirectory="+req.Cwd)
	}
	args = append(args, "--")
	return append(args, inner...)
}

// startServiceFallback runs a service as a plain child process. No cgroup
// limits and no restart policy apply; the caller is told which limiter was
// used so it can surface the degradation.
func (l *Local) startServiceFallback(req StartRequest, inner []string, logFile *os.File, h *systemdUnitHandle) (Handle, error) {
	cmd := exec.Command(inner[0], inner[1:]...)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if req.View.Degraded {
		cmd.Dir = req.Cwd
	}
	if err := cmd.Start(); err != nil {
		logFile.Close()
		return nil, err
	}
	h.process = cmd
	h.command = inner
	go func() { _ = cmd.Wait(); logFile.Close() }()
	return h, nil
}

// ─────────────────────────────────────────────────────────────────────────
// 退出判定（verdict）
// ─────────────────────────────────────────────────────────────────────────

// verdictPath is where systemd records how a run ended.
//
// It sits beside the log, outside the workspace, for the same reason the log
// does: the tool must not be able to rewrite its own outcome.
func verdictPath(logPath string) string { return logPath + ".verdict" }

// verdictCommand is the systemd property that records a run's outcome.
//
// The waiter that starts a unit normally reports the exit code itself — but a
// waiter can die with the SRCOS process (a restart), and systemd's own
// `ExecStopPost` runs regardless. systemd hands it $EXIT_STATUS and
// $SERVICE_RESULT, so the verdict lands in a file where a *later* SRCOS finds
// it. Without this the record would have to admit "no verdict" (ADR-022).
//
// The leading '-' ignores a failure of the command itself: failing to write
// the verdict must never turn a successful run into a failed one.
//
// The path is not interpolated into the shell program text. It is passed as a
// positional argument to `sh -c` and expanded as "$1", so even a path that
// somehow slipped past the allowlist could not become shell syntax. The
// allowlist is still enforced first: the id in the path comes from a job
// directory name, which a tool can create inside its own workspace (see
// job.ValidID) — defense in depth, because a quoting bug must not be the only
// thing between a tool and the OS user's shell.
//
// shell semantics ($EXIT_STATUS / $SERVICE_RESULT, the '-' prefix) are
// preserved.
func verdictCommand(logPath string) (string, error) {
	path := verdictPath(logPath)
	if err := checkVerdictPath(path); err != nil {
		return "", err
	}
	return fmt.Sprintf(`ExecStopPost=-/bin/sh -c 'echo $EXIT_STATUS $SERVICE_RESULT > "$1"' srcos-verdict '%s'`, path), nil
}

// checkVerdictPath refuses a verdict path whose characters could not be
// represented safely in a command line. It is intentionally stricter than the
// host filesystem: real paths only use letters, digits and a handful of
// separators, so refusing the rest costs nothing and removes the class.
func checkVerdictPath(path string) error {
	if path == "" {
		return errors.New("empty verdict path")
	}
	if !strings.HasPrefix(path, "/") {
		return fmt.Errorf("verdict path %q must be absolute", path)
	}
	for _, r := range path {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '/', r == '_', r == '-', r == '.', r == '+', r == ':', r == '@', r == ',', r == '=', r == ' ':
		default:
			return fmt.Errorf("verdict path %q contains an unsafe character %q", path, r)
		}
	}
	// `..` cannot change the path inside single quotes, but a component that
	// walks upward is never what SRCOS constructs; treat it as an error rather
	// than silently accepting a path outside the log directory.
	for _, part := range strings.Split(path, "/") {
		if part == ".." {
			return fmt.Errorf("verdict path %q must not contain '..'", path)
		}
	}
	return nil
}

// appendLauncherFailure writes a launcher's own error into the instance log.
//
// The log normally belongs to the tool, but when the launcher fails before the
// unit starts there is no tool output at all: without this the record would say
// only "tool exited with code 1" over an empty log, which is the least useful
// failure a user can be handed.
func appendLauncherFailure(logPath, msg string) {
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	if !strings.HasSuffix(msg, "\n") {
		msg += "\n"
	}
	_, _ = f.WriteString("[srcos] launcher failed before the unit started:\n" + msg)
}

// parseVerdict reads the "<EXIT_STATUS> <SERVICE_RESULT>" systemd wrote.
func parseVerdict(raw string) (ExitStatus, bool) {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) == 0 {
		return ExitStatus{}, false
	}
	status, result := fields[0], ""
	if len(fields) > 1 {
		result = fields[1]
	}
	if code, err := strconv.Atoi(status); err == nil {
		switch {
		case code == 0:
			return ExitStatus{Code: 0}, true
		case result != "" && result != "exit-code" && result != "success":
			// systemd knows more than the number: an OOM kill or a timeout is the
			// reason, and that is the useful half of the message.
			return ExitStatus{Code: code, Err: errors.New(result)}, true
		default:
			return ExitStatus{Code: code, Err: fmt.Errorf("exited with code %d", code)}, true
		}
	}
	// Not a number: $EXIT_STATUS carries a signal name when the unit was killed.
	return ExitStatus{Code: -1, Err: fmt.Errorf("terminated by %s", status)}, true
}

// TaskExit reports how a task ended, for a caller whose waiter is gone.
//
// It reads the file systemd's ExecStopPost wrote (see verdictCommand), so the
// answer survives both a SRCOS restart and garbage collection of the unit.
// ok=false means "no verdict available" — never a guess.
func (l *Local) TaskExit(ctx context.Context, inst *Instance) (ExitStatus, bool) {
	if !l.useSystemd() {
		return ExitStatus{}, false
	}
	data, err := os.ReadFile(verdictPath(inst.LogPath))
	if err != nil {
		return ExitStatus{}, false
	}
	return parseVerdict(string(data))
}

// ─────────────────────────────────────────────────────────────────────────
// Handles
// ─────────────────────────────────────────────────────────────────────────

// processHandle is a task running as a direct child (a systemd unit with
// --wait, or a plain process).
type processHandle struct {
	ref     string
	cmd     *exec.Cmd
	done    chan ExitStatus
	limiter string
	command []string

	stopOnce sync.Once
}

func (h *processHandle) Ref() string { return h.ref }

// ChildPID reports the task process SRCOS started directly.
//
// A task needs this for the same reason a service does: without a user systemd
// the recorded pid is the only way to stop it later, and *with* one the scope
// systemd created for us has a generated name we cannot stop by reference — so
// the pid is the handle that actually works. `flow cancel` and the admin
// console's force-stop both depend on it.
func (h *processHandle) ChildPID() (int, uint64) {
	if h.cmd == nil || h.cmd.Process == nil {
		return 0, 0
	}
	pid := h.cmd.Process.Pid
	start, _ := pidStartTime(pid)
	return pid, start
}
func (h *processHandle) Command() []string              { return h.command }
func (h *processHandle) Limiter() string                { return h.limiter }
func (h *processHandle) Endpoint() (route.Target, bool) { return route.Target{}, false }
func (h *processHandle) WantEndpoint() bool             { return false }

func (h *processHandle) Wait(ctx context.Context) ExitStatus {
	select {
	case st := <-h.done:
		return st
	case <-ctx.Done():
		_ = h.Stop(context.Background())
		return ExitStatus{Code: -1, Err: ctx.Err()}
	}
}

func (h *processHandle) Stop(ctx context.Context) error {
	h.stopOnce.Do(func() {
		if h.cmd.Process != nil {
			// bwrap runs with --die-with-parent, so killing the direct child
			// takes the whole sandbox down with it.
			_ = h.cmd.Process.Signal(syscall.SIGTERM)
		}
	})
	select {
	case <-h.done:
		return nil
	case <-time.After(5 * time.Second):
	}
	if h.cmd.Process != nil {
		_ = h.cmd.Process.Kill()
	}
	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		return fmt.Errorf("unit %s did not exit after SIGKILL", h.ref)
	}
	return nil
}

func (h *processHandle) Alive() bool {
	if h.cmd.Process == nil {
		return false
	}
	select {
	case <-h.done:
		return false
	default:
		return true
	}
}

// systemdUnitHandle is a service running as a transient systemd unit (or, in
// the fallback, as a plain child process).
type systemdUnitHandle struct {
	ref     string
	unit    string
	useUnit bool
	process *exec.Cmd
	command []string

	stopOnce sync.Once
}

func (h *systemdUnitHandle) Ref() string { return h.ref }

// ChildPID reports the process SRCOS started directly. A systemd unit reports
// (0, 0): systemd owns that child, and `systemctl stop` is its handle.
func (h *systemdUnitHandle) ChildPID() (int, uint64) {
	if h.useUnit || h.process == nil || h.process.Process == nil {
		return 0, 0
	}
	pid := h.process.Process.Pid
	start, _ := pidStartTime(pid)
	return pid, start
}

// Limiter names the mechanism holding the service's resources. "none" means the
// fallback ran it as a plain child process, i.e. no cgroup limits apply and the
// caller must surface that.
func (h *systemdUnitHandle) Limiter() string {
	if h.useUnit {
		return "systemd-run"
	}
	return "none"
}
func (h *systemdUnitHandle) Command() []string              { return h.command }
func (h *systemdUnitHandle) Endpoint() (route.Target, bool) { return route.Target{}, false }
func (h *systemdUnitHandle) WantEndpoint() bool             { return false }

func (h *systemdUnitHandle) Alive() bool {
	if !h.useUnit {
		if h.process == nil || h.process.Process == nil {
			return false
		}
		return processAlive(h.process.Process.Pid)
	}
	out, err := exec.Command("systemctl", "--user", "is-active", h.unit).Output()
	return err == nil && strings.TrimSpace(string(out)) == "active"
}

func (h *systemdUnitHandle) Wait(ctx context.Context) ExitStatus {
	t := time.NewTicker(300 * time.Millisecond)
	defer t.Stop()
	for {
		if !h.Alive() {
			return ExitStatus{Code: h.exitCode()}
		}
		select {
		case <-ctx.Done():
			return ExitStatus{Code: -1, Err: ctx.Err()}
		case <-t.C:
		}
	}
}

func (h *systemdUnitHandle) Stop(ctx context.Context) error {
	// Stopping is idempotent: the reaper and an explicit stop can race.
	h.stopOnce.Do(func() {
		if h.useUnit {
			_ = exec.Command("systemctl", "--user", "stop", h.unit).Run()
			return
		}
		if h.process != nil && h.process.Process != nil {
			_ = h.process.Process.Signal(syscall.SIGTERM)
		}
	})
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if !h.Alive() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
	if h.useUnit {
		_ = exec.Command("systemctl", "--user", "kill", "--signal=SIGKILL", h.unit).Run()
	} else if h.process != nil && h.process.Process != nil {
		_ = h.process.Process.Kill()
	}
	return nil
}

// exitCode reads the unit's exit status before the unit is reset.
func (h *systemdUnitHandle) exitCode() int {
	if !h.useUnit {
		return -1
	}
	out, err := exec.Command("systemctl", "--user", "show", "-p", "ExecMainStatus", "--value", h.unit).Output()
	if err != nil {
		return -1
	}
	var code int
	if _, err := fmt.Sscanf(strings.TrimSpace(string(out)), "%d", &code); err != nil {
		return -1
	}
	return code
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

// ─────────────────────────────────────────────────────────────────────────
// 按引用停止 / 探测
//
// These are the paths the reaper, `srcos svc stop` and startup reconciliation
// take after a SRCOS restart, when the only thing that survives is the
// persisted BackendRef. Without them a "stopped" service would keep serving
// traffic with no record saying so.
// ─────────────────────────────────────────────────────────────────────────

// StopUnit implements runtime.UnitStopper.
//
// It calls `stop` unconditionally rather than probing first:
// `systemctl list-units <pattern>` does not match a unit by bare name (it needs
// a glob), so a "does it exist?" pre-check silently reports false and the stop
// is then skipped — which is exactly how a service survives its own stop.
// Interpreting the stop's own error is both simpler and correct.
//
// Without a user systemd there is no unit to stop by name, so the recorded pid
// is used — that is the only handle a degraded instance has (ADR-014).
func (l *Local) StopUnit(ctx context.Context, inst *Instance) error {
	ref := inst.BackendRef
	if ref == "" && inst.PID == 0 {
		return nil
	}

	if l.useSystemd() && ref != "" {
		out, err := exec.CommandContext(ctx, "systemctl", "--user", "stop", ref).CombinedOutput()
		if err == nil {
			// Reset so the unit name is free for the next start of the same
			// (user, tool).
			_ = exec.Command("systemctl", "--user", "reset-failed", ref).Run()
			return nil
		}
		msg := strings.ToLower(string(out))
		if !unitIsGone(msg) {
			return fmt.Errorf("systemctl --user stop %s: %w: %s", ref, err, strings.TrimSpace(string(out)))
		}
		// "Not loaded": either the unit exited on its own (a successful stop) or
		// it was started while the user manager was unavailable, in which case
		// the process is still there and the recorded pid is the way to end it.
	}

	if inst.PID == 0 {
		return fmt.Errorf("unit %s has no user systemd and no recorded pid, so SRCOS cannot stop it "+
			"(kill it manually if it is still running)", ref)
	}
	return stopRecordedProcess(ctx, inst.PID, inst.PIDStart)
}

// unitIsGone reports whether systemctl's complaint means the unit does not
// exist. Stopping races with a unit that exited on its own, and that is success.
func unitIsGone(message string) bool {
	for _, gone := range []string{"not loaded", "not found", "no such unit", "could not be found"} {
		if strings.Contains(message, gone) {
			return true
		}
	}
	return false
}

// UnitGone implements runtime.UnitGoner: it answers the *stricter* question
// "is this unit definitively gone", which periodic reconciliation needs in
// order to avoid mistaking a restart in progress for a death.
//
// UnitAlive deliberately treats every non-active state as "not alive", which is
// right at startup (choose adopt vs orphan once) but wrong on a timer: a unit
// systemd is bringing back (`activating`, including `auto-restart`) or is
// reloading reports neither active nor gone, and orphaning it would delete the
// route of a service that is coming back. Only a state systemd has *finished*
// with (failed, inactive, dead, unknown) counts as gone. In the degraded mode
// there is no unit, so the recorded pid — pinned by its start time — is the
// only signal.
func (l *Local) UnitGone(ctx context.Context, inst *Instance) bool {
	if l.useSystemd() && inst.BackendRef != "" {
		out, _ := exec.CommandContext(ctx, "systemctl", "--user", "is-active", inst.BackendRef).Output()
		switch strings.TrimSpace(string(out)) {
		case "active", "activating", "reloading", "deactivating":
			return false
		case "failed", "inactive", "dead", "unknown":
			return true
		}
		// An empty or unrecognized answer (a transient systemctl error) is not
		// evidence of death: a later tick can ask again, whereas orphaning a
		// live service tears down its route. Deny-by-default is the right
		// instinct for authorization and the wrong one for liveness.
		return false
	}
	if inst.PID <= 0 || inst.PIDStart == 0 {
		return true
	}
	start, ok := pidStartTime(inst.PID)
	return !ok || start != inst.PIDStart
}

// UnitAlive implements runtime.UnitProber.
//
// A systemd unit is alive when it is "active" — activating, deactivating and
// failed all mean the service is not serving, which is what reconcile needs in
// order to choose between adopting and orphaning it. When there is no unit by
// that name, the recorded pid is the only signal, and it counts only if it
// still refers to the same process (otherwise the number was reused).
func (l *Local) UnitAlive(ctx context.Context, inst *Instance) bool {
	if l.useSystemd() && inst.BackendRef != "" {
		out, err := exec.CommandContext(ctx, "systemctl", "--user", "is-active", inst.BackendRef).Output()
		if err == nil && strings.TrimSpace(string(out)) == "active" {
			return true
		}
	}
	// No user manager, or no unit by that name: this is a service SRCOS started
	// as a plain child process.
	if inst.PID <= 0 || inst.PIDStart == 0 {
		return false
	}
	start, ok := pidStartTime(inst.PID)
	return ok && start == inst.PIDStart
}
