package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/seqyuan/srcos/internal/audit"
	"github.com/seqyuan/srcos/internal/config"
	"github.com/seqyuan/srcos/internal/job"
	"github.com/seqyuan/srcos/internal/sandbox"
	"github.com/seqyuan/srcos/internal/tool"
)

// harness wires a throwaway config dir, a tool package and one submission, so
// a test can exercise the whole local path: validate -> materialize -> run ->
// record.
type harness struct {
	configDir string
	toolsDir  string
	toolDir   string
	user      string
	runner    *Runner
}

func newHarness(t *testing.T, sandboxMode string, workSh string, extraToolYAML string) *harness {
	t.Helper()
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	toolsDir := filepath.Join(root, "tools")
	toolDir := filepath.Join(toolsDir, "demo")
	if err := os.MkdirAll(toolDir, 0o755); err != nil {
		t.Fatal(err)
	}

	manifest := `
schemaVersion: 1
id: demo
version: 0.1.0
name: Demo
kind: task
backend: local
sandbox: ` + sandboxMode + `
entry: work.sh
interface:
  inputs:
    - {name: msg, type: string, default: "hello"}
  outputs:
    - {name: outs, type: directory}
resources: {cpu: 1, memory: "256Mi", walltime: "0:01:00"}
` + extraToolYAML
	if err := os.WriteFile(filepath.Join(toolDir, "tool.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(toolDir, "work.sh"), []byte(workSh), 0o755); err != nil {
		t.Fatal(err)
	}

	// A workspace template proves init_from runs exactly once.
	tmpl := filepath.Join(toolDir, "workspace-template")
	if err := os.MkdirAll(tmpl, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmpl, "seeded.txt"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// And the manifest asks for it.
	if err := os.WriteFile(filepath.Join(toolDir, "tool.yaml"),
		[]byte(manifest+"workspace:\n  init_from: workspace-template/\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	return &harness{
		configDir: configDir,
		toolsDir:  toolsDir,
		toolDir:   toolDir,
		user:      "alice",
		runner: NewRunner(Options{
			ConfigDir: configDir,
			ToolsDir:  toolsDir,
			User:      "alice",
			// No StorageProvider: every fixture here declares no storages, and
			// a tool that did would fail loudly rather than silently.
			Backends: map[string]Backend{"local": &Local{SystemdUser: boolPtr(false)}},
		}),
	}
}

func (h *harness) submit(t *testing.T, id string, body string) *job.Loaded {
	t.Helper()
	tl, err := tool.Load(h.toolDir)
	if err != nil {
		t.Fatalf("tool.Load: %v", err)
	}
	dir := filepath.Join(config.JobsDir(h.configDir, h.user, tl.ID), id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "job.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	loaded, err := job.Load(dir)
	if err != nil {
		t.Fatalf("job.Load: %v", err)
	}
	return &job.Loaded{ID: id, Dir: dir, Path: filepath.Join(dir, "job.json"), Job: loaded}
}

func (h *harness) tool(t *testing.T) *tool.Tool {
	t.Helper()
	tl, err := tool.Load(h.toolDir)
	if err != nil {
		t.Fatal(err)
	}
	return tl
}

const okScript = `#!/usr/bin/env bash
set -euo pipefail
OUT="${SRCOS_WORKSPACE}/out/${SRCOS_TASK_ID}"
mkdir -p "${OUT}"
printf '%s\n' "${SRCOS_PARAM_MSG}" > "${OUT}/msg.txt"
printf 'home=%s workspace=%s cwd=%s\n' "$HOME" "$SRCOS_WORKSPACE" "$PWD" > "${OUT}/env.txt"
touch "${OUT}/.sign"
echo "[done]"
`

const failScript = `#!/usr/bin/env bash
echo "about to fail" >&2
exit 7
`

const idempotentScript = `#!/usr/bin/env bash
set -euo pipefail
OUT="${SRCOS_WORKSPACE}/out/${SRCOS_TASK_ID}"
SIGN="${OUT}/.sign"
if [[ -f "${SIGN}" ]]; then echo "[skip]"; exit 0; fi
mkdir -p "${OUT}"; touch "${SIGN}"; echo "[first run]"
`

// requireBwrap skips the test when bubblewrap cannot start a sandbox here.
// This is the difference between "the code is wrong" and "this host cannot".
func requireBwrap(t *testing.T) {
	t.Helper()
	if _, ok, why := sandbox.BwrapProbe(); !ok {
		t.Skipf("bubblewrap unavailable: %s", why)
	}
}

func TestRunSandboxNoneSucceeds(t *testing.T) {
	// sandbox: none always runs, so this test is the baseline that other
	// failures can be compared against.
	h := newHarness(t, "none", okScript, "")
	loaded := h.submit(t, "j1", `{"schemaVersion":1,"name":"demo","params":{"msg":"hi"},"outputs":["/workspace/out"]}`)

	inst, err := h.runner.RunTask(context.Background(), h.tool(t), loaded)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if inst.State != StateSucceeded {
		t.Fatalf("state = %s (%s)", inst.State, inst.Error)
	}
	if inst.ExitCode != 0 {
		t.Fatalf("exit = %d", inst.ExitCode)
	}

	// The tool-level default must have reached the script.
	msg := readFile(t, filepath.Join(config.WorkspaceDir(h.configDir, h.user, "demo"), "out", "j1", "msg.txt"))
	if strings.TrimSpace(msg) != "hi" {
		t.Fatalf("msg = %q", msg)
	}

	// init_from ran, so the seeded file is present.
	if _, err := os.Stat(filepath.Join(config.WorkspaceDir(h.configDir, h.user, "demo"), "seeded.txt")); err != nil {
		t.Fatalf("workspace template was not applied: %v", err)
	}

	// The record is on disk and reloads.
	saved, err := LoadInstance(InstancePath(h.configDir, InstanceID("alice", "demo", "j1")))
	if err != nil {
		t.Fatalf("instance record: %v", err)
	}
	if saved.ID != inst.ID || saved.State != StateSucceeded {
		t.Fatalf("saved record mismatch: %+v", saved)
	}

	// The log lives outside the workspace so the tool cannot rewrite it.
	if !strings.HasPrefix(inst.LogPath, filepath.Join(config.DataDir(h.configDir), "logs")) {
		t.Fatalf("log path %q should be under data/logs", inst.LogPath)
	}
	if !strings.Contains(readFile(t, inst.LogPath), "[done]") {
		t.Fatal("log does not contain the tool's output")
	}
}

func TestRunWithBwrapIsolatesWorkspace(t *testing.T) {
	requireBwrap(t)
	h := newHarness(t, "bwrap", okScript, "")
	loaded := h.submit(t, "j2", `{"schemaVersion":1,"name":"demo","params":{"msg":"sandboxed"},"outputs":["/workspace/out"]}`)

	inst, err := h.runner.RunTask(context.Background(), h.tool(t), loaded)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if inst.State != StateSucceeded {
		t.Fatalf("state = %s (%s)\nlog:\n%s", inst.State, inst.Error, readFile(t, inst.LogPath))
	}

	env := readFile(t, filepath.Join(config.WorkspaceDir(h.configDir, h.user, "demo"), "out", "j2", "env.txt"))
	for _, want := range []string{
		"home=/home/alice", // the *virtual* home, not the OS user's
		"workspace=/workspace",
		"cwd=/workspace/jobs/j2", // the job root is the cwd
	} {
		if !strings.Contains(env, want) {
			t.Errorf("sandbox environment missing %q; got:\n%s", want, env)
		}
	}

	// The mounts must be exact paths, never a parent directory.
	for _, m := range inst.Mounts {
		parts := strings.Split(m, ":")
		if len(parts) >= 2 && parts[1] == "/" {
			t.Fatalf("the host root must never be mounted: %s", m)
		}
	}
}

func TestRunNonZeroExitIsDataNotError(t *testing.T) {
	h := newHarness(t, "none", failScript, "")
	loaded := h.submit(t, "j3", `{"schemaVersion":1,"name":"demo"}`)

	inst, err := h.runner.RunTask(context.Background(), h.tool(t), loaded)
	if err != nil {
		t.Fatalf("a tool failure must not be a SRCOS error: %v", err)
	}
	if inst.State != StateFailed {
		t.Fatalf("state = %s", inst.State)
	}
	if inst.ExitCode != 7 {
		t.Fatalf("exit code = %d, want 7", inst.ExitCode)
	}
	if !strings.Contains(readFile(t, inst.LogPath), "about to fail") {
		t.Fatal("stderr must be captured into the log")
	}
}

// TestRunIsIdempotentPerTask pins the lesson from the first end-to-end run: the
// .sign marker must be per task, so a second task with different parameters is
// not mistaken for one that already ran.
func TestRunIsIdempotentPerTask(t *testing.T) {
	h := newHarness(t, "none", idempotentScript, "")
	tl := h.tool(t)

	for i, id := range []string{"taskA", "taskB"} {
		loaded := h.submit(t, id, `{"schemaVersion":1,"name":"demo"}`)
		inst, err := h.runner.RunTask(context.Background(), tl, loaded)
		if err != nil {
			t.Fatal(err)
		}
		if inst.State != StateSucceeded {
			t.Fatalf("%s: %s (%s)", id, inst.State, inst.Error)
		}
		log := readFile(t, inst.LogPath)
		if i == 0 && !strings.Contains(log, "[first run]") {
			t.Fatalf("first task should have run, log: %s", log)
		}
		if i == 1 && strings.Contains(log, "[skip]") {
			t.Fatalf("a second, distinct task must not hit the first task's marker; log: %s", log)
		}
	}

	// Re-running the *same* task skips: that is the marker doing its job.
	loaded := &job.Loaded{ID: "taskA", Dir: filepath.Join(config.JobsDir(h.configDir, h.user, "demo"), "taskA")}
	j, err := job.Load(loaded.Dir)
	if err != nil {
		t.Fatal(err)
	}
	loaded.Job = j
	inst, err := h.runner.RunTask(context.Background(), tl, loaded)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readFile(t, inst.LogPath), "[skip]") {
		t.Fatalf("re-running the same task should skip; log: %s", readFile(t, inst.LogPath))
	}
}

func TestRunRejectsUnimplementedFeaturesClearly(t *testing.T) {
	h := newHarness(t, "bwrap", okScript, "requires_storages: [cluster-share]\n")
	loaded := h.submit(t, "j4", `{"schemaVersion":1,"name":"demo"}`)

	_, err := h.runner.RunTask(context.Background(), h.tool(t), loaded)
	if err == nil {
		t.Fatal("a tool requiring storages must fail loudly until the provider exists")
	}
	if !strings.Contains(err.Error(), "StorageProvider") {
		t.Fatalf("the error should name the missing seam: %v", err)
	}
}

func TestUnusableSandboxProducesFailedInstance(t *testing.T) {
	// Pin the container probe: its real answer is a property of the host, and a
	// host with Ubuntu's pygame "Singularity" on PATH would otherwise decide
	// whether this test passes (it used to make it fail). This models exactly
	// that machine — a binary that is on PATH but is not a runtime.
	restore := sandbox.SetApptainerProbeForTest(func() (path string, ok bool, why string) {
		return "/usr/games/singularity", false,
			"/usr/games/singularity is on PATH but does not look like apptainer/singularity (--version said: Singularity 1.00)"
	})
	defer restore()

	h := newHarness(t, "apptainer", okScript, `image: /nonexistent/x.sif
`)
	loaded := h.submit(t, "j5", `{"schemaVersion":1,"name":"demo"}`)

	inst, err := h.runner.RunTask(context.Background(), h.tool(t), loaded)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if inst.State != StateFailed {
		t.Fatalf("state = %s", inst.State)
	}
	if !strings.Contains(inst.Error, "apptainer") && !strings.Contains(inst.Error, "singularity") {
		t.Fatalf("unexpected error: %s", inst.Error)
	}
	// The failure must be recorded, not just printed.
	if _, err := LoadInstance(InstancePath(h.configDir, InstanceID("alice", "demo", "j5"))); err != nil {
		t.Fatalf("failed instances must still be recorded: %v", err)
	}
}

func TestListInstancesNewestFirst(t *testing.T) {
	h := newHarness(t, "none", okScript, "")
	tl := h.tool(t)
	for _, id := range []string{"a", "b", "c"} {
		loaded := h.submit(t, id, `{"schemaVersion":1,"name":"demo"}`)
		if _, err := h.runner.RunTask(context.Background(), tl, loaded); err != nil {
			t.Fatal(err)
		}
	}
	list, err := ListInstances(h.configDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 {
		t.Fatalf("expected 3 instances, got %d", len(list))
	}
	for i := 1; i < len(list); i++ {
		if list[i-1].StartedAt.Before(list[i].StartedAt) {
			t.Fatalf("instances are not newest-first: %v", []string{list[0].ID, list[1].ID, list[2].ID})
		}
	}
}

func TestInitFromTemplateOnlyOnce(t *testing.T) {
	target := t.TempDir()
	tmpl := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpl, "a.txt"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := InitFromTemplate(tmpl, target); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(target, ".srcos-initialized")); err != nil {
		t.Fatal("the marker must be written")
	}
	// A user deleting a seeded file must not have it restored.
	if err := os.Remove(filepath.Join(target, "a.txt")); err != nil {
		t.Fatal(err)
	}
	if err := InitFromTemplate(tmpl, target); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(target, "a.txt")); err == nil {
		t.Fatal("init_from must not re-seed over a user's deliberate deletion")
	}
}

func TestInitFromTemplateMissingDir(t *testing.T) {
	err := InitFromTemplate(filepath.Join(t.TempDir(), "nope"), t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("expected a clear error, got %v", err)
	}
}

// TestDetectLimiterNeverPanics checks that limiter selection is total: on any
// host one of the three names comes back.
func TestBuildLimiterNeverPanics(t *testing.T) {
	for _, res := range []tool.Resources{
		{},
		{CPU: 4, Memory: "1Gi"},
		{CPU: 1, Memory: "not-a-size"},
	} {
		if lim := BuildLimiter(res); lim.Name != "" {
			t.Fatalf("Limiter.Name should stay empty (the backend picks the mechanism), got %q", lim.Name)
		}
	}
}

func boolPtr(b bool) *bool { return &b }

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

// The platform's own lifecycle decisions are audited too: a task that finishes
// records how it ended, so "what happened to this run" is answerable even when
// the submit event is not the interesting one (ADR-024).
func TestTaskCompletionIsAudited(t *testing.T) {
	h := newHarness(t, "none", okScript, "")
	dir := t.TempDir()
	rec := audit.New(dir)
	h.runner.opts.Audit = rec
	defer rec.Close()

	loaded := h.submit(t, "audit1", `{"schemaVersion":1,"name":"demo"}`)
	inst, err := h.runner.RunTask(context.Background(), h.tool(t), loaded)
	if err != nil {
		t.Fatal(err)
	}
	if inst.State != StateSucceeded {
		t.Fatalf("state = %s", inst.State)
	}

	events, err := audit.Query(dir, audit.Filter{Action: "instance.done"})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("instance.done events = %d, want 1", len(events))
	}
	e := events[0]
	if e.Actor.User != "alice" || e.Actor.Kind != audit.KindSystem {
		t.Fatalf("actor = %+v, want alice/system", e.Actor)
	}
	if e.Target.ID != inst.ID {
		t.Fatalf("target = %q, want %q", e.Target.ID, inst.ID)
	}
	if e.Params["state"] != "succeeded" {
		t.Fatalf("params = %+v, want state=succeeded", e.Params)
	}
}

// A declarative command runs with no entry script at all, and ${...} is expanded
// from the unit's own environment (the workspace here).
func TestDeclarativeCommandRunsForATask(t *testing.T) {
	h := newHarness(t, "none", okScript, "")
	tl := h.tool(t)
	tl.Entry = ""
	tl.Command = []string{"bash", "-c", "echo cmd-ok ws=${SRCOS_WORKSPACE}"}

	loaded := h.submit(t, "cmd1", `{"schemaVersion":1,"name":"demo"}`)
	inst, err := h.runner.RunTask(context.Background(), tl, loaded)
	if err != nil {
		t.Fatal(err)
	}
	if inst.State != StateSucceeded {
		t.Fatalf("state = %s (%s)", inst.State, inst.Error)
	}
	if inst.ToolDigest == "" {
		t.Fatal("the instance record must carry the tool package's digest (which code ran)")
	}
	if log := readFile(t, inst.LogPath); !strings.Contains(log, "cmd-ok ws=") {
		t.Fatalf("the command did not run: %s", log)
	}
}

// On a cluster the container runtime is on the compute node, so the argv built
// on the login node must defer the probe instead of failing here.
func TestBuildInnerWithDefersTheContainerProbe(t *testing.T) {
	tl := &tool.Tool{Sandbox: tool.SandboxApptainer, Image: "/shared/img/x.sif"}
	argv, err := BuildInnerWith(tl, PathView{}, &sandbox.Spec{}, "/workspace",
		[]string{"true"}, nil, BuildOptions{Probe: false})
	if err != nil {
		t.Fatal(err)
	}
	if len(argv) == 0 || argv[0] != sandbox.ContainerPlaceholder {
		t.Fatalf("argv[0] = %v, want the placeholder %q", argv, sandbox.ContainerPlaceholder)
	}
}

// The systemd argv must use options older systemd (v239, common on RHEL
// 8-family login nodes) understands. `--working-directory` is a newer
// convenience flag; the `-p WorkingDirectory=` property form works on both, and
// a host where the option is rejected fails every run before the unit starts.
func TestTaskCommandUsesPortableWorkingDirectory(t *testing.T) {
	loc := &Local{SystemdUser: boolPtr(true)}
	req := StartRequest{
		// Degraded mode is the case that needs an explicit working directory:
		// under bwrap, --chdir already sets it.
		View: PathView{Degraded: true, Paths: Paths{
			User:      "alice",
			Workspace: "/host/ws/alice/demo",
			JobDir:    "/host/ws/alice/demo/jobs/j1",
			JobID:     "j1",
		}},
		Cwd:      "/host/ws/alice/demo/jobs/j1",
		UnitName: "srcos-alice-demo-j1",
		LogPath:  "/host/logs/j1.log",
		Limiter:  Limiter{SystemdProps: []string{"CPUQuota=100%"}},
	}
	path, args, limiter, err := loc.taskCommand(context.Background(), req, []string{"bash", "work.sh"})
	if err != nil {
		t.Fatal(err)
	}
	if path != "systemd-run" || limiter != "systemd-run" {
		t.Fatalf("path=%q limiter=%q, want systemd-run", path, limiter)
	}
	joined := strings.Join(args, "\x00")
	if strings.Contains(joined, "--working-directory") {
		t.Fatalf("argv uses --working-directory, which older systemd rejects: %v", args)
	}
	if !strings.Contains(joined, "-p\x00WorkingDirectory=/host/ws/alice/demo/jobs/j1") {
		t.Fatalf("argv must set WorkingDirectory as a property: %v", args)
	}
	if !strings.HasSuffix(joined, "--\x00bash\x00work.sh") {
		t.Fatalf("the inner argv must follow the -- separator: %v", args)
	}
}

// A launcher failure (systemd-run rejecting a flag, a name collision) has no
// unit and therefore no log; the captured client message must land in the
// instance log so the failure is not an empty file.
func TestAppendLauncherFailureRecordsReason(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "run.log")
	appendLauncherFailure(logPath, "systemd-run: unrecognized option '--nope'")
	got := readFile(t, logPath)
	if !strings.Contains(got, "launcher failed before the unit started") ||
		!strings.Contains(got, "unrecognized option") {
		t.Fatalf("launcher error not recorded: %q", got)
	}
}

// A degraded service runs as a systemd unit with no sandbox, so nothing else
// sets its working directory; it must be set explicitly (and as a property, for
// old systemd). A sandboxed service gets its cwd from bwrap's --chdir, so a
// host path must NOT be passed — it does not exist inside the namespace.
func TestServiceCommandSetsWorkingDirectoryOnlyWhenDegraded(t *testing.T) {
	loc := &Local{}
	req := StartRequest{
		Tool:     &tool.Tool{ID: "demo"},
		View:     PathView{Degraded: true, Paths: Paths{User: "alice", Workspace: "/host/ws/alice/demo"}},
		Cwd:      "/host/ws/alice/demo",
		UnitName: "srcos-alice-demo-svc",
		LogPath:  "/host/logs/svc.log",
		Limiter:  Limiter{SystemdProps: []string{"CPUQuota=100%"}},
	}
	argv := loc.serviceCommand(req, []string{"python3", "-m", "http.server"})
	joined := strings.Join(argv, "\x00")
	if !strings.Contains(joined, "-p\x00WorkingDirectory=/host/ws/alice/demo") {
		t.Fatalf("degraded service argv must set WorkingDirectory: %v", argv)
	}
	if strings.Contains(joined, "--working-directory") {
		t.Fatalf("must not use --working-directory (old systemd rejects it): %v", argv)
	}
	if !strings.HasSuffix(joined, "--\x00python3\x00-m\x00http.server") {
		t.Fatalf("the inner argv must follow the -- separator: %v", argv)
	}

	// Sandboxed: bwrap owns the cwd, so no WorkingDirectory property.
	req.View.Degraded = false
	req.Cwd = sandbox.PathWorkspace
	argv = loc.serviceCommand(req, []string{"python3", "-m", "http.server"})
	if strings.Contains(strings.Join(argv, "\x00"), "WorkingDirectory=") {
		t.Fatalf("sandboxed service must not set a host WorkingDirectory: %v", argv)
	}
}

// The verdict property is a shell command line built from a path that contains
// a job id. A tool can create that directory name, so the construction must
// refuse anything that is not in a strict allowlist — and even then the path
// travels as an argv element ("$1"), never as part of the shell program text.
func TestVerdictCommandRefusesUnsafePaths(t *testing.T) {
	bad := []string{
		"/data/logs/alice/demo/x'; touch /tmp/pwn; echo '.log",
		"/data/logs/alice/demo/a;b.log",
		"/data/logs/alice/demo/a\nb.log",
		"/data/logs/alice/demo/a`id`.log",
		"/data/logs/alice/demo/$(id).log",
		"/data/logs/alice/demo/../../etc/x.log",
		"/data/logs/alice/demo/a\\b.log",
		"relative/x.log",
		"",
	}
	for _, path := range bad {
		if got, err := verdictCommand(path); err == nil {
			t.Fatalf("verdictCommand(%q) = %q, want an error", path, got)
		}
	}

	got, err := verdictCommand("/data/logs/alice/demo/run-1.log")
	if err != nil {
		t.Fatal(err)
	}
	// The '-' prefix and the shell variables are part of the contract (ADR-022).
	if !strings.HasPrefix(got, "ExecStopPost=-/bin/sh -c ") {
		t.Fatalf("verdict property = %q", got)
	}
	if !strings.Contains(got, "$EXIT_STATUS") || !strings.Contains(got, "$SERVICE_RESULT") {
		t.Fatalf("verdict property lost its systemd variables: %q", got)
	}
	// The path is a quoted positional argument, not interpolated into the
	// program text that sh executes.
	if !strings.Contains(got, `> "$1"`) {
		t.Fatalf("the log path must be expanded as a positional argument: %q", got)
	}
	if !strings.HasSuffix(got, "'/data/logs/alice/demo/run-1.log.verdict'") {
		t.Fatalf("the verdict path must be a quoted argv element: %q", got)
	}
}

// A log path that is legal but contains a space still round-trips: the space is
// harmless inside single quotes, and the path must not be split into two argv
// elements.
func TestVerdictCommandKeepsASpaceInsideTheArgument(t *testing.T) {
	got, err := verdictCommand("/data/my logs/alice/demo/run-1.log")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "'/data/my logs/alice/demo/run-1.log.verdict'") {
		t.Fatalf("a space in the path must stay inside the argument: %q", got)
	}
}

// TestTaskCommandEnforcesWalltime pins the local task ceiling: systemd must
// receive RuntimeMaxSec for a task with walltime (the job may lower it), and
// must NOT receive it for a service — a service's ceiling is
// lifecycle.max_lifetime, enforced by the reaper, not by the unit.
func TestTaskCommandEnforcesWalltime(t *testing.T) {
	loc := &Local{SystemdUser: boolPtr(true)}
	base := StartRequest{
		View:     PathView{Paths: Paths{User: "alice", Workspace: "/host/ws/alice/demo", JobDir: "/host/ws/alice/demo/jobs/j1", JobID: "j1"}},
		Cwd:      "/host/ws/alice/demo/jobs/j1",
		UnitName: "srcos-alice-demo-j1",
		LogPath:  "/host/logs/j1.log",
		Limiter:  Limiter{SystemdProps: []string{"CPUQuota=100%"}},
	}
	taskTool := &tool.Tool{ID: "demo", Kind: tool.KindTask, Resources: &tool.Resources{CPU: 1, Memory: "256Mi", Walltime: "0:01:00"}}

	req := base
	req.Tool = taskTool
	_, args, _, err := loc.taskCommand(context.Background(), req, []string{"bash", "work.sh"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(args, "\x00"), "-p\x00RuntimeMaxSec=60s") {
		t.Fatalf("task argv must enforce walltime via RuntimeMaxSec: %v", args)
	}

	// A job override lowers the ceiling; the effective value is what enforces.
	req.Job = &job.Job{Resources: &tool.Resources{Walltime: "0:00:30"}}
	_, args, _, err = loc.taskCommand(context.Background(), req, []string{"bash", "work.sh"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(args, "\x00"), "-p\x00RuntimeMaxSec=30s") {
		t.Fatalf("the job's lower walltime must win: %v", args)
	}

	// A service never gets RuntimeMaxSec.
	req.Job = nil
	req.Tool = &tool.Tool{ID: "demo", Kind: tool.KindService, Resources: &tool.Resources{CPU: 1, Memory: "256Mi", Walltime: "0:01:00"}}
	_, args, _, err = loc.taskCommand(context.Background(), req, []string{"bash", "work.sh"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(args, "\x00"), "RuntimeMaxSec") {
		t.Fatalf("a service must not get RuntimeMaxSec (its ceiling is lifecycle.max_lifetime): %v", args)
	}

	// No walltime declared: no property (Validate requires walltime for tasks,
	// but the argv builder must not invent a ceiling of its own).
	req.Tool = &tool.Tool{ID: "demo", Kind: tool.KindTask, Resources: &tool.Resources{CPU: 1, Memory: "256Mi"}}
	_, args, _, err = loc.taskCommand(context.Background(), req, []string{"bash", "work.sh"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(args, "\x00"), "RuntimeMaxSec") {
		t.Fatalf("no walltime declared, no RuntimeMaxSec: %v", args)
	}
}

// TestTaskWritesToDefaultOutputEnv is the degraded-mode integration of
// ADR-032: a submission without outputs gets SRCOS_OUTPUT_<NAME> pointing at
// the host path of the default location, the tool writes there, and the
// record reports the contract path as produced.
func TestTaskWritesToDefaultOutputEnv(t *testing.T) {
	script := "#!/bin/sh\nset -eu\n" +
		": \"${SRCOS_OUTPUT_OUTS:?SRCOS_OUTPUT_OUTS not injected}\"\n" +
		"mkdir -p \"$SRCOS_OUTPUT_OUTS\"\n" +
		"echo done > \"$SRCOS_OUTPUT_OUTS/result.txt\"\n"
	h := newHarness(t, "none", script, "")
	loaded := h.submit(t, "jdef", `{"schemaVersion":1,"name":"default outputs"}`)
	inst, err := h.runner.RunTask(context.Background(), h.tool(t), loaded)
	if err != nil {
		t.Fatalf("RunTask: %v", err)
	}
	if inst.State != StateSucceeded {
		t.Fatalf("state = %s (%s)\nlog:\n%s", inst.State, inst.Error, readFile(t, inst.LogPath))
	}
	if len(inst.Outputs) != 1 || inst.Outputs[0] != "/workspace/out/outs" {
		t.Fatalf("record outputs = %v, want the default contract path", inst.Outputs)
	}
	paths := PathsFor(h.configDir, h.user, "demo", "jdef")
	if _, err := os.Stat(filepath.Join(paths.Workspace, "out", "outs", "result.txt")); err != nil {
		t.Fatalf("the tool's write via $SRCOS_OUTPUT_OUTS did not land in the host workspace: %v", err)
	}
}
