package runtime

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// blockingBackend models a local backend whose Start has not returned yet. It
// deliberately implements neither CanProbeByName nor UnitProber: that is the
// degraded shape (no user systemd), which is the one the pre-write exists for.
type blockingBackend struct {
	started  chan struct{}
	release  chan struct{}
	startErr error
}

func newBlockingBackend() *blockingBackend {
	return &blockingBackend{started: make(chan struct{}), release: make(chan struct{})}
}

func (b *blockingBackend) Name() string { return "local" }

func (b *blockingBackend) Start(ctx context.Context, req StartRequest) (Handle, error) {
	close(b.started)
	<-b.release
	return nil, b.startErr
}

// The degraded path used to write nothing before Start, so a gateway that died
// in the launch window left a `pending` record: the submission looked like work
// nobody had attempted, and the queue ran it again — a second execution writing
// the same log and outputs while the first child was still alive. The record is
// written before the launch now.
func TestRunTaskPreRecordsStarting(t *testing.T) {
	h := newHarness(t, "none", okScript, "")
	backend := newBlockingBackend()
	h.runner = NewRunner(Options{
		ConfigDir: h.configDir,
		ToolsDir:  h.toolsDir,
		User:      h.user,
		Backends:  map[string]Backend{"local": backend},
	})
	loaded := h.submit(t, "j-pre", `{"schemaVersion":1,"name":"demo"}`)
	instID := InstanceID("alice", "demo", "j-pre")

	type result struct {
		inst *Instance
		err  error
	}
	done := make(chan result, 1)
	go func() {
		inst, err := h.runner.RunTask(context.Background(), h.tool(t), loaded)
		done <- result{inst: inst, err: err}
	}()

	select {
	case <-backend.started:
	case <-time.After(10 * time.Second):
		t.Fatal("RunTask never reached the backend")
	}

	// While Start is blocked the record must already say "a launch is under
	// way", and it must not name a unit or a pid: there is neither yet.
	rec := loadTestInstance(t, h.configDir, instID)
	if rec.State != StateStarting {
		t.Fatalf("state = %s, want starting (the launch window must be recorded)", rec.State)
	}
	if rec.UnitName != "" || rec.BackendRef != "" {
		t.Fatalf("degraded launch must not name a unit: unit_name=%q backend_ref=%q", rec.UnitName, rec.BackendRef)
	}
	if rec.PID != 0 {
		t.Fatalf("degraded launch has no pid before Start returns, got %d", rec.PID)
	}

	// A failed launch still settles as `failed`: the pre-write must not turn a
	// SRCOS start error into the "unknown" state (that would hide the cause).
	backend.startErr = errors.New("systemd-run: unit name already loaded")
	close(backend.release)
	res := <-done
	if res.err != nil {
		t.Fatalf("a backend start failure is recorded, not returned: %v", res.err)
	}
	if res.inst.State != StateFailed {
		t.Fatalf("state = %s, want failed (%s)", res.inst.State, res.inst.Error)
	}
	if !strings.Contains(res.inst.Error, "unit name already loaded") {
		t.Fatalf("the failure must keep the backend's reason: %q", res.inst.Error)
	}
}

// A scan tick can land between the pre-write and the `running` write. Settling
// that record would kill a task that has just been started, so a fresh
// `starting` record is reported as adopted and left untouched.
func TestReconcileTasksLeavesAFreshStartingRecordAlone(t *testing.T) {
	configDir := t.TempDir()
	inst := saveTestInstance(t, configDir, "alice-demo-fresh", "task", StateStarting)
	inst.StartedAt = time.Now().UTC()
	if err := SaveInstance(InstancePath(configDir, inst.ID), inst); err != nil {
		t.Fatal(err)
	}

	runner := NewRunner(Options{ConfigDir: configDir, Backends: map[string]Backend{"local": &stubBackend{alive: false}}})
	adopted, settled, err := runner.ReconcileTasks(context.Background(), snapshotFor(t, runner))
	if err != nil {
		t.Fatal(err)
	}
	if len(settled) != 0 {
		t.Fatalf("a fresh starting record must not be settled: %v", settled)
	}
	if len(adopted) != 1 || adopted[0] != inst.ID {
		t.Fatalf("adopted = %v, want the in-flight launch", adopted)
	}
	if rec := loadTestInstance(t, configDir, inst.ID); rec.State != StateStarting || rec.Error != "" {
		t.Fatalf("record = %+v, want it untouched", rec)
	}
}

// The launch window the platform cannot see into (degraded: no unit name, no
// pid) leaves an unknown outcome once the grace period is over. The record must
// become terminal and say so — and, above all, must not be re-run.
func TestReconcileTasksSettlesAnUnknownDegradedLaunch(t *testing.T) {
	configDir := t.TempDir()
	inst := saveTestInstance(t, configDir, "alice-demo-unknown", "task", StateStarting)
	inst.StartedAt = time.Now().UTC().Add(-10 * time.Minute)
	inst.LogPath = "/tmp/unknown.log"
	if err := SaveInstance(InstancePath(configDir, inst.ID), inst); err != nil {
		t.Fatal(err)
	}

	runner := NewRunner(Options{ConfigDir: configDir, Backends: map[string]Backend{"local": &stubBackend{alive: false}}})
	adopted, settled, err := runner.ReconcileTasks(context.Background(), snapshotFor(t, runner))
	if err != nil {
		t.Fatal(err)
	}
	if len(adopted) != 0 || len(settled) != 1 || settled[0] != inst.ID {
		t.Fatalf("adopted=%v settled=%v", adopted, settled)
	}
	rec := loadTestInstance(t, configDir, inst.ID)
	if rec.State != StateStopped {
		t.Fatalf("state = %s, want stopped", rec.State)
	}
	if !strings.Contains(rec.Error, "launch outcome unknown") {
		t.Fatalf("error must state that the outcome is unknown: %q", rec.Error)
	}
	if !strings.Contains(rec.Error, "job run --force") {
		t.Fatalf("error must say how to get a fresh run: %q", rec.Error)
	}
	if rec.State.ConsumesResources() {
		t.Error("an unknown-outcome task must stop holding its quota")
	}
}

// The systemd path is unchanged: a `starting` record that names its unit is
// settled from systemd's own verdict, however old it is.
func TestReconcileTasksStillUsesTheVerdictForAnOldStartingRecord(t *testing.T) {
	configDir := t.TempDir()
	inst := saveTestInstance(t, configDir, "alice-demo-unit", "task", StateStarting)
	inst.StartedAt = time.Now().UTC().Add(-10 * time.Minute)
	inst.UnitName = "srcos-alice-demo-unit"
	inst.BackendRef = "srcos-alice-demo-unit"
	if err := SaveInstance(InstancePath(configDir, inst.ID), inst); err != nil {
		t.Fatal(err)
	}

	backend := &stubBackend{alive: false, verdict: ExitStatus{Code: 5, Err: errors.New("exited with code 5")}, hasVerdict: true}
	runner := NewRunner(Options{ConfigDir: configDir, Backends: map[string]Backend{"local": backend}})
	adopted, settled, err := runner.ReconcileTasks(context.Background(), snapshotFor(t, runner))
	if err != nil {
		t.Fatal(err)
	}
	if len(adopted) != 0 || len(settled) != 1 {
		t.Fatalf("adopted=%v settled=%v", adopted, settled)
	}
	rec := loadTestInstance(t, configDir, inst.ID)
	if rec.State != StateFailed || rec.ExitCode != 5 {
		t.Fatalf("record = state=%s code=%d error=%q", rec.State, rec.ExitCode, rec.Error)
	}
	if strings.Contains(rec.Error, "launch outcome unknown") {
		t.Fatalf("a record with a unit must be settled from its verdict, not guessed: %q", rec.Error)
	}
}

// TestWalltimeKillIsReportedAsExceeded is the integration half of the walltime
// contract: a task that outlives its walltime is killed by systemd
// (RuntimeMaxSec) and the record says "exceeded walltime", not a bare exit
// code. Requires a real user systemd; skipped elsewhere (the degraded mode
// gets its own watchdog, P1-5).
func TestWalltimeKillIsReportedAsExceeded(t *testing.T) {
	if !(&Local{}).useSystemd() {
		t.Skip("user systemd is required to enforce RuntimeMaxSec")
	}
	h := newHarness(t, "none", "#!/bin/sh\nsleep 30\n", "")
	h.runner.opts.Backends["local"] = &Local{SystemdUser: boolPtr(true)}
	tl := h.tool(t)
	tl.Resources.Walltime = "0:00:01"
	t.Cleanup(func() {
		_ = exec.Command("systemctl", "--user", "reset-failed", UnitName(InstanceID(h.user, tl.ID, "jw"))).Run()
	})
	loaded := h.submit(t, "jw", `{"schemaVersion":1,"name":"walltime probe","command":["bash","work.sh"]}`)
	// An explicit command runs from the submission dir, so the script lives there.
	if err := os.WriteFile(filepath.Join(loaded.Dir, "work.sh"), []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	inst, err := h.runner.RunTask(context.Background(), tl, loaded)
	if err != nil {
		t.Fatalf("RunTask: %v", err)
	}
	if inst.State != StateFailed {
		t.Fatalf("state = %s, want failed (the task outlived its walltime)", inst.State)
	}
	if !strings.Contains(inst.Error, "exceeded walltime") {
		t.Fatalf("error = %q, want it to say exceeded walltime", inst.Error)
	}
}

// TestDegradedWalltimeWatchdog pins P1-5: without user systemd there is no
// RuntimeMaxSec, so the runner enforces walltime with a watchdog. A task that
// outlives its walltime is killed promptly and reported as "exceeded walltime".
func TestDegradedWalltimeWatchdog(t *testing.T) {
	h := newHarness(t, "none", "#!/bin/sh\nsleep 30\n", "")
	// The default harness backend is degraded Local (SystemdUser: false).
	tl := h.tool(t)
	tl.Resources.Walltime = "0:00:01"
	loaded := h.submit(t, "jwd", `{"schemaVersion":1,"name":"degraded walltime","command":["bash","work.sh"]}`)
	if err := os.WriteFile(filepath.Join(loaded.Dir, "work.sh"), []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	inst, err := h.runner.RunTask(context.Background(), tl, loaded)
	if err != nil {
		t.Fatalf("RunTask: %v", err)
	}
	if inst.State != StateFailed {
		t.Fatalf("state = %s, want failed (the task outlived its walltime)", inst.State)
	}
	if !strings.Contains(inst.Error, "exceeded walltime") {
		t.Fatalf("error = %q, want exceeded walltime", inst.Error)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("the watchdog did not kill promptly: %s", elapsed)
	}
}
