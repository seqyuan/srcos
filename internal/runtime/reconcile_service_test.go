package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/seqyuan/srcos/internal/portpool"
	"github.com/seqyuan/srcos/internal/route"
	"github.com/seqyuan/srcos/internal/tool"
)

// newDeadServiceFixture writes a running service record and publishes its route,
// so a reconcile can be observed to withdraw both.
func newDeadServiceFixture(t *testing.T, configDir string, backend string) (*route.Table, *portpool.Pool) {
	t.Helper()
	inst := saveTestInstance(t, configDir, "alice-web-svc", "service", StateRunning)
	inst.Endpoint = "127.0.0.1:20123"
	inst.RoutePath = "/proxy/alice/web"
	inst.Backend = backend
	if err := SaveInstance(InstancePath(configDir, inst.ID), inst); err != nil {
		t.Fatal(err)
	}
	routes := route.NewTable()
	if err := routes.Put(route.Entry{
		User: inst.User, Tool: inst.Tool, InstanceID: inst.ID,
		Path: inst.RoutePath, Target: route.Target{Host: "127.0.0.1", Port: 20123},
	}); err != nil {
		t.Fatal(err)
	}
	return routes, portpool.New(0, 0)
}

// A service that dies after startup must be settled on the next tick, not only
// at the next gateway restart — otherwise the record keeps saying "running"
// while every request gets a 502 (and the port is never released).
func TestReconcileServicesSettlesDeadService(t *testing.T) {
	configDir := t.TempDir()
	routes, ports := newDeadServiceFixture(t, configDir, "local")
	runner := NewRunner(Options{
		ConfigDir: configDir,
		Routes:    routes,
		Backends:  map[string]Backend{"local": &stubBackend{gone: true}},
	})
	runner.SetPorts(ports)

	orphaned, err := runner.ReconcileServices(context.Background(), snapshotFor(t, runner))
	if err != nil {
		t.Fatal(err)
	}
	if len(orphaned) != 1 || orphaned[0] != "alice-web-svc" {
		t.Fatalf("orphaned = %v, want the dead service", orphaned)
	}
	rec := loadTestInstance(t, configDir, "alice-web-svc")
	if rec.State != StateStopped {
		t.Fatalf("state = %s, want stopped", rec.State)
	}
	if rec.Error == "" {
		t.Fatal("the record must explain why it was settled")
	}
	if _, _, ok := routes.GetByPath("/proxy/alice/web"); ok {
		t.Fatal("the route of a dead service must be withdrawn")
	}
}

// A unit systemd is bringing back (`activating`, `auto-restart`) is not alive
// but is also not gone: orphaning it would delete the route of a service that
// is coming back. UnitGone exists precisely to tell the two apart.
func TestReconcileServicesLeavesARestartingServiceAlone(t *testing.T) {
	configDir := t.TempDir()
	routes, ports := newDeadServiceFixture(t, configDir, "local")
	runner := NewRunner(Options{
		ConfigDir: configDir,
		Routes:    routes,
		Backends:  map[string]Backend{"local": &stubBackend{alive: false, gone: false}},
	})
	runner.SetPorts(ports)

	orphaned, err := runner.ReconcileServices(context.Background(), snapshotFor(t, runner))
	if err != nil {
		t.Fatal(err)
	}
	if len(orphaned) != 0 {
		t.Fatalf("a restarting service must not be orphaned: %v", orphaned)
	}
	if rec := loadTestInstance(t, configDir, "alice-web-svc"); rec.State != StateRunning {
		t.Fatalf("a restarting service must keep running: %+v", rec)
	}
	if _, _, ok := routes.GetByPath("/proxy/alice/web"); !ok {
		t.Fatal("the route of a restarting service must stay published")
	}
}

// `external` is skipped outright: SRCOS does not own that process, so a
// momentarily unreachable upstream must not be recorded as a dead instance.
func TestReconcileServicesSkipsExternal(t *testing.T) {
	configDir := t.TempDir()
	routes, ports := newDeadServiceFixture(t, configDir, "external")
	runner := NewRunner(Options{
		ConfigDir: configDir,
		Routes:    routes,
		Backends:  map[string]Backend{"external": &stubBackend{gone: true}},
	})
	runner.SetPorts(ports)

	orphaned, err := runner.ReconcileServices(context.Background(), snapshotFor(t, runner))
	if err != nil {
		t.Fatal(err)
	}
	if len(orphaned) != 0 {
		t.Fatalf("external instances are not SRCOS's to orphan: %v", orphaned)
	}
	if rec := loadTestInstance(t, configDir, "alice-web-svc"); rec.State != StateRunning {
		t.Fatalf("an external instance must keep running: %+v", rec)
	}
}

// Terminal states are already decided, and a task is ReconcileTasks' business.
func TestReconcileServicesIgnoresDecidedAndTasks(t *testing.T) {
	configDir := t.TempDir()
	saveTestInstance(t, configDir, "alice-web-done", "service", StateStopped)
	saveTestInstance(t, configDir, "alice-demo-task", "task", StateRunning)
	runner := NewRunner(Options{
		ConfigDir: configDir,
		Backends:  map[string]Backend{"local": &stubBackend{gone: true}},
	})

	orphaned, err := runner.ReconcileServices(context.Background(), snapshotFor(t, runner))
	if err != nil {
		t.Fatal(err)
	}
	if len(orphaned) != 0 {
		t.Fatalf("nothing should have been touched: %v", orphaned)
	}
	if rec := loadTestInstance(t, configDir, "alice-demo-task"); rec.State != StateRunning {
		t.Fatalf("a task must not be settled here: %+v", rec)
	}
}

// The startup Reconcile adopts survivors but the periodic pass must not: a
// still-live service is left alone every tick.
func TestReconcileServicesLeavesLiveServiceAlone(t *testing.T) {
	configDir := t.TempDir()
	routes, ports := newDeadServiceFixture(t, configDir, "local")
	runner := NewRunner(Options{
		ConfigDir: configDir,
		Routes:    routes,
		Backends:  map[string]Backend{"local": &stubBackend{alive: true, gone: false}},
	})
	runner.SetPorts(ports)

	orphaned, err := runner.ReconcileServices(context.Background(), snapshotFor(t, runner))
	if err != nil {
		t.Fatal(err)
	}
	if len(orphaned) != 0 {
		t.Fatalf("a live service must be left alone: %v", orphaned)
	}
	rec := loadTestInstance(t, configDir, "alice-web-svc")
	if rec.State != StateRunning || !rec.EndedAt.IsZero() {
		// EndedAt must stay zero for a service that never ended.
		t.Fatalf("a live service must not be marked ended: %+v", rec)
	}
}

// reattachBackend embeds the plain stub and adds the reattach hook, so only the
// tests that opt in exercise it (a method on stubBackend itself would change
// every other reconcile test).
type reattachBackend struct {
	*stubBackend
	err        error
	reattached bool
}

func (b *reattachBackend) ReattachUnit(context.Context, *Instance) error {
	b.reattached = true
	return b.err
}

func writeDemoServiceTool(t *testing.T, toolsDir string) {
	t.Helper()
	dir := filepath.Join(toolsDir, "demo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := "schemaVersion: 1\nid: demo\nversion: 0.1.0\nname: Demo\nkind: service\n" +
		"backend: local\nsandbox: none\nentry: work.sh\n" +
		"resources: {cpu: 1, memory: \"512Mi\"}\ningress: {port: 8080}\n" +
		"lifecycle: {restart: never, max_lifetime: \"1h\", idle_ttl: \"30m\"}\n"
	if err := os.WriteFile(filepath.Join(dir, "tool.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "work.sh"), []byte("#!/bin/sh\nsleep 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// A backend that cannot re-establish what the platform owns (an SGE service's
// ssh tunnel) must not be adopted: routing to a dead loopback port is worse than
// a record that says the service is gone.
func TestReconcileSettlesAnInstanceThatCannotBeReattached(t *testing.T) {
	configDir := t.TempDir()
	toolsDir := filepath.Join(t.TempDir(), "tools")
	writeDemoServiceTool(t, toolsDir)

	inst := saveTestInstance(t, configDir, "alice-demo-svc", "service", StateRunning)
	inst.Endpoint = "127.0.0.1:20123"
	inst.RoutePath = "/proxy/alice/demo"
	if err := SaveInstance(InstancePath(configDir, inst.ID), inst); err != nil {
		t.Fatal(err)
	}
	routes := route.NewTable()
	if err := routes.Put(route.Entry{
		User: inst.User, Tool: inst.Tool, InstanceID: inst.ID,
		Path: inst.RoutePath, Target: route.Target{Host: "127.0.0.1", Port: 20123},
	}); err != nil {
		t.Fatal(err)
	}
	ports := portpool.New(0, 0)
	rb := &reattachBackend{stubBackend: &stubBackend{alive: true}, err: errors.New("tunnel gone")}
	runner := NewRunner(Options{
		ConfigDir: configDir,
		ToolsDir:  toolsDir,
		Routes:    routes,
		Backends:  map[string]Backend{"local": rb},
	})
	runner.SetPorts(ports)

	adopted, orphaned, err := runner.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !rb.reattached {
		t.Fatal("Reconcile did not ask the backend to reattach")
	}
	if containsString(adopted, inst.ID) || !containsString(orphaned, inst.ID) {
		t.Fatalf("adopted=%v orphaned=%v", adopted, orphaned)
	}
	if _, _, ok := routes.GetByPath(inst.RoutePath); ok {
		t.Fatal("the route of an unreachable service must be withdrawn")
	}
	if rec := loadTestInstance(t, configDir, inst.ID); rec.State != StateStopped || rec.Error == "" {
		t.Fatalf("record = %+v", rec)
	}
}

func TestReconcileAdoptsAfterASuccessfulReattach(t *testing.T) {
	configDir := t.TempDir()
	toolsDir := filepath.Join(t.TempDir(), "tools")
	writeDemoServiceTool(t, toolsDir)

	inst := saveTestInstance(t, configDir, "alice-demo-svc", "service", StateRunning)
	inst.Endpoint = "127.0.0.1:20123"
	inst.RoutePath = "/proxy/alice/demo"
	if err := SaveInstance(InstancePath(configDir, inst.ID), inst); err != nil {
		t.Fatal(err)
	}
	routes := route.NewTable()
	ports := portpool.New(0, 0)
	rb := &reattachBackend{stubBackend: &stubBackend{alive: true}}
	runner := NewRunner(Options{
		ConfigDir: configDir,
		ToolsDir:  toolsDir,
		Routes:    routes,
		Backends:  map[string]Backend{"local": rb},
	})
	runner.SetPorts(ports)

	adopted, orphaned, err := runner.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !containsString(adopted, inst.ID) || len(orphaned) != 0 {
		t.Fatalf("adopted=%v orphaned=%v", adopted, orphaned)
	}
	if _, _, ok := routes.GetByPath(inst.RoutePath); !ok {
		t.Fatal("a reattached service must have its route published")
	}
}

// leaseWarnBackend embeds the plain stub and answers the lease-warning question.
type leaseWarnBackend struct {
	*stubBackend
	reason string
	due    bool
}

func (b *leaseWarnBackend) LeaseWarning(*Instance) (string, bool) { return b.reason, b.due }

func TestWarnExpiringLeasesDedupesPerDeadline(t *testing.T) {
	configDir := t.TempDir()
	inst := saveTestInstance(t, configDir, "alice-demo-svc", "service", StateRunning)
	inst.LeaseExpiresAt = time.Now().Add(time.Minute)
	if err := SaveInstance(InstancePath(configDir, inst.ID), inst); err != nil {
		t.Fatal(err)
	}
	lb := &leaseWarnBackend{stubBackend: &stubBackend{alive: true}, reason: "soon", due: true}
	runner := NewRunner(Options{ConfigDir: configDir, Backends: map[string]Backend{"local": lb}})

	warnings, err := runner.WarnExpiringLeases(context.Background(), snapshotFor(t, runner))
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 1 || warnings[0].InstanceID != inst.ID || warnings[0].Reason != "soon" {
		t.Fatalf("warnings = %+v", warnings)
	}
	// The same deadline must not warn again on the next tick.
	if again, _ := runner.WarnExpiringLeases(context.Background(), snapshotFor(t, runner)); len(again) != 0 {
		t.Fatalf("repeated warning for the same deadline: %+v", again)
	}
	// A renewal moves the deadline, which re-arms the warning.
	rec := loadTestInstance(t, configDir, inst.ID)
	rec.LeaseExpiresAt = time.Now().Add(2 * time.Minute)
	if err := SaveInstance(InstancePath(configDir, inst.ID), rec); err != nil {
		t.Fatal(err)
	}
	if moved, _ := runner.WarnExpiringLeases(context.Background(), snapshotFor(t, runner)); len(moved) != 1 {
		t.Fatalf("a moved deadline must re-arm the warning: %+v", moved)
	}
}

// tunnelBackend owns runtime state (an ssh tunnel) but, unlike stubBackend, has
// no UnitGone: it answers "is it reachable" by trying to re-establish the
// tunnel. That is the SGE shape.
type tunnelBackend struct{ err error }

func (b *tunnelBackend) Name() string { return "sge" }
func (b *tunnelBackend) Start(context.Context, StartRequest) (Handle, error) {
	return nil, errors.New("tunnelBackend does not start units")
}
func (b *tunnelBackend) ReattachUnit(context.Context, *Instance) error { return b.err }

// A tunnel that dies mid-run must be detected on the scan tick: without this,
// the record keeps saying "running" and every request 502s until a restart.
func TestReconcileServicesSettlesAServiceWhoseTunnelDied(t *testing.T) {
	configDir := t.TempDir()
	routes, ports := newDeadServiceFixture(t, configDir, "sge")
	runner := NewRunner(Options{
		ConfigDir: configDir,
		Routes:    routes,
		Backends:  map[string]Backend{"sge": &tunnelBackend{err: errors.New("tunnel gone")}},
	})
	runner.SetPorts(ports)

	orphaned, err := runner.ReconcileServices(context.Background(), snapshotFor(t, runner))
	if err != nil {
		t.Fatal(err)
	}
	if len(orphaned) != 1 || orphaned[0] != "alice-web-svc" {
		t.Fatalf("orphaned = %v, want the unreachable service", orphaned)
	}
	rec := loadTestInstance(t, configDir, "alice-web-svc")
	if rec.State != StateStopped || !strings.Contains(rec.Error, "tunnel gone") {
		t.Fatalf("record = %+v", rec)
	}
	if _, _, ok := routes.GetByPath("/proxy/alice/web"); ok {
		t.Fatal("the route of an unreachable service must be withdrawn")
	}
}

func TestReconcileServicesLeavesAServiceWithALiveTunnelAlone(t *testing.T) {
	configDir := t.TempDir()
	routes, ports := newDeadServiceFixture(t, configDir, "sge")
	runner := NewRunner(Options{
		ConfigDir: configDir,
		Routes:    routes,
		Backends:  map[string]Backend{"sge": &tunnelBackend{}},
	})
	runner.SetPorts(ports)

	orphaned, err := runner.ReconcileServices(context.Background(), snapshotFor(t, runner))
	if err != nil {
		t.Fatal(err)
	}
	if len(orphaned) != 0 {
		t.Fatalf("a reattachable service must be left alone: %v", orphaned)
	}
	if rec := loadTestInstance(t, configDir, "alice-web-svc"); rec.State != StateRunning {
		t.Fatalf("a reattached service must keep running: %+v", rec)
	}
}

// The tick's decision is about one *generation* of a record. If another process
// stopped or restarted the service while the tick was asking the backend, the
// tick's stale copy must not be written back: a resurrection would point the
// route at the old port and lose the new pid/endpoint, and releasing the old
// port would let the next tick hand it to a second instance.
func TestReconcileServicesDoesNotOverwriteANewerGeneration(t *testing.T) {
	configDir := t.TempDir()
	routes, ports := newDeadServiceFixture(t, configDir, "local")
	inst := loadTestInstance(t, configDir, "alice-web-svc")
	if err := ports.Reserve(20123, inst.ID); err != nil {
		t.Fatalf("reserve the live port: %v", err)
	}

	backend := &stubBackend{gone: true}
	backend.onGone = func() {
		// A concurrent restart: new generation (StartedAt), new port, new pid.
		cur := loadTestInstance(t, configDir, inst.ID)
		cur.StartedAt = inst.StartedAt.Add(time.Minute)
		cur.Endpoint = "127.0.0.1:20222"
		cur.PID = 4321
		cur.State = StateRunning
		if err := SaveInstance(InstancePath(configDir, cur.ID), cur); err != nil {
			t.Errorf("concurrent write: %v", err)
		}
	}
	runner := NewRunner(Options{
		ConfigDir: configDir,
		Routes:    routes,
		Backends:  map[string]Backend{"local": backend},
	})
	runner.SetPorts(ports)

	orphaned, err := runner.ReconcileServices(context.Background(), snapshotFor(t, runner))
	if err != nil {
		t.Fatal(err)
	}
	if len(orphaned) != 0 {
		t.Fatalf("a record replaced under the tick must not be orphaned: %v", orphaned)
	}
	rec := loadTestInstance(t, configDir, inst.ID)
	if rec.State != StateRunning || rec.PID != 4321 || rec.Endpoint != "127.0.0.1:20222" {
		t.Fatalf("the newer generation was overwritten: %+v", rec)
	}
	if !rec.StartedAt.Equal(inst.StartedAt.Add(time.Minute)) {
		t.Fatalf("started_at rolled back: %v", rec.StartedAt)
	}
	if _, held := ports.Owner(20123); !held {
		t.Fatal("a port released for a record that is still running would be handed out twice")
	}
	if _, _, ok := routes.GetByPath("/proxy/alice/web"); !ok {
		t.Fatal("the route of the newer generation must stay published")
	}
}

// A stopped record is already decided. The tick must not rewrite it (which
// would replace the real explanation with its own).
func TestReconcileServicesDoesNotResurrectAStoppedRecord(t *testing.T) {
	configDir := t.TempDir()
	routes, ports := newDeadServiceFixture(t, configDir, "local")
	inst := loadTestInstance(t, configDir, "alice-web-svc")

	backend := &stubBackend{gone: true}
	backend.onGone = func() {
		cur := loadTestInstance(t, configDir, inst.ID)
		cur.State = StateStopped
		cur.EndedAt = time.Now().UTC()
		cur.Error = "stopped by the operator"
		if err := SaveInstance(InstancePath(configDir, cur.ID), cur); err != nil {
			t.Errorf("concurrent write: %v", err)
		}
	}
	runner := NewRunner(Options{
		ConfigDir: configDir,
		Routes:    routes,
		Backends:  map[string]Backend{"local": backend},
	})
	runner.SetPorts(ports)

	orphaned, err := runner.ReconcileServices(context.Background(), snapshotFor(t, runner))
	if err != nil {
		t.Fatal(err)
	}
	if len(orphaned) != 0 {
		t.Fatalf("an already-settled service must not be orphaned again: %v", orphaned)
	}
	rec := loadTestInstance(t, configDir, inst.ID)
	if rec.State != StateStopped || rec.Error != "stopped by the operator" {
		t.Fatalf("the operator's decision was overwritten: %+v", rec)
	}
}

// renewBackend embeds the plain stub and answers the lease-renewal question.
type renewBackend struct {
	*stubBackend
	until   time.Time
	onRenew func()
}

func (b *renewBackend) UnitRenew(ctx context.Context, inst *Instance, t *tool.Tool) (bool, error) {
	if b.onRenew != nil {
		b.onRenew()
	}
	inst.LeaseExpiresAt = b.until
	return true, nil
}

// A renewal learns one thing (the scheduler's new ceiling). Writing the whole
// record back would undo a lifecycle decision made during the qalter round-trip.
func TestRenewServicesOnlyTouchesTheLease(t *testing.T) {
	configDir := t.TempDir()
	toolsDir := filepath.Join(t.TempDir(), "tools")
	writeDemoServiceTool(t, toolsDir)

	inst := saveTestInstance(t, configDir, "alice-demo-svc", "service", StateRunning)
	inst.LeaseExpiresAt = time.Now().Add(2 * time.Minute)
	if err := SaveInstance(InstancePath(configDir, inst.ID), inst); err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	rb := &renewBackend{stubBackend: &stubBackend{alive: true}, until: until}
	rb.onRenew = func() {
		cur := loadTestInstance(t, configDir, inst.ID)
		cur.State = StateStopping
		if err := SaveInstance(InstancePath(configDir, cur.ID), cur); err != nil {
			t.Errorf("concurrent write: %v", err)
		}
	}
	runner := NewRunner(Options{
		ConfigDir: configDir,
		ToolsDir:  toolsDir,
		Backends:  map[string]Backend{"local": rb},
	})

	renewed, err := runner.RenewServices(context.Background(), snapshotFor(t, runner))
	if err != nil {
		t.Fatal(err)
	}
	if len(renewed) != 1 || renewed[0] != inst.ID {
		t.Fatalf("renewed = %v", renewed)
	}
	rec := loadTestInstance(t, configDir, inst.ID)
	if !rec.LeaseExpiresAt.Equal(until) {
		t.Fatalf("lease = %v, want %v", rec.LeaseExpiresAt, until)
	}
	if rec.State != StateStopping {
		t.Fatalf("state = %s; a renewal must not roll back a lifecycle decision", rec.State)
	}
}
