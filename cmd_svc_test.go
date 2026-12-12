package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/seqyuan/srcos/internal/job"
	"github.com/seqyuan/srcos/internal/runtime"
	"github.com/seqyuan/srcos/internal/tool"
)

// svcFixture creates a throwaway deployment: a config directory (so data/ lands
// beside it), a tools root, and nothing else.
func svcFixture(t *testing.T) (configDir, toolsDir string) {
	t.Helper()
	base := t.TempDir()
	configDir = filepath.Join(base, "config")
	toolsDir = filepath.Join(base, "tools")
	for _, d := range []string{configDir, toolsDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return configDir, toolsDir
}

func writeServiceRecord(t *testing.T, configDir, user, toolID string, state runtime.State) *runtime.Instance {
	t.Helper()
	inst := &runtime.Instance{
		ID:        runtime.InstanceID(user, toolID, ""),
		User:      user,
		Tool:      toolID,
		Kind:      "service",
		JobName:   toolID,
		State:     state,
		Backend:   "local",
		Sandbox:   "none",
		Endpoint:  "127.0.0.1:20999",
		RoutePath: "/proxy/" + user + "/" + toolID,
		LogPath:   filepath.Join(configDir, "ghost.log"),
		StartedAt: time.Now().UTC().Add(-time.Minute),
	}
	path := runtime.InstancePath(configDir, inst.ID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := runtime.SaveInstance(path, inst); err != nil {
		t.Fatal(err)
	}
	return inst
}

// `svc reconcile` is what an ops script runs after a deploy. A record whose tool
// package is gone cannot be adopted or settled, and that must be an error exit —
// printing a warning and exiting 0 hides the configuration drift.
func TestSvcReconcileReportsPartialFailure(t *testing.T) {
	configDir, toolsDir := svcFixture(t)
	writeServiceRecord(t, configDir, "alice", "ghost", runtime.StateRunning)

	err := svcReconcile([]string{"-d", configDir, "--tools-dir", toolsDir, "--user", "alice"})
	if err == nil {
		t.Fatal("a service whose tool package is missing must be reported as a failure")
	}
	if !strings.Contains(err.Error(), "ghost") {
		t.Fatalf("the error must name the instance/tool at fault: %v", err)
	}
}

func TestSvcReconcileSucceedsWithNothingToDo(t *testing.T) {
	configDir, toolsDir := svcFixture(t)
	if err := svcReconcile([]string{"-d", configDir, "--tools-dir", toolsDir, "--user", "alice"}); err != nil {
		t.Fatalf("an empty deployment reconciles cleanly: %v", err)
	}
}

// Same rule for the reaper: a sweep that could not look at a candidate service
// is a partial failure, and a script must not read it as "nothing to do".
func TestSvcReapReportsPartialFailure(t *testing.T) {
	configDir, toolsDir := svcFixture(t)
	writeServiceRecord(t, configDir, "alice", "ghost", runtime.StateRunning)

	err := svcReap([]string{"-d", configDir, "--tools-dir", toolsDir, "--user", "alice"})
	if err == nil {
		t.Fatal("a reap that could not evaluate a service must not exit cleanly")
	}
	if !strings.Contains(err.Error(), "ghost") {
		t.Fatalf("the error must name the instance/tool at fault: %v", err)
	}
}

func TestSvcReapSucceedsWithNothingToDo(t *testing.T) {
	configDir, toolsDir := svcFixture(t)
	if err := svcReap([]string{"-d", configDir, "--tools-dir", toolsDir, "--user", "alice"}); err != nil {
		t.Fatalf("an empty deployment reaps cleanly: %v", err)
	}
}

// TestSvcReconcileLeavesAnAdoptableRecordAlone guards the happy path the tests
// above could otherwise hide: a record whose tool exists and whose process is
// gone is orphaned and reported, but exits 0 (nothing failed).
func TestSvcReconcileOrphansADeadServiceAndSucceeds(t *testing.T) {
	configDir, toolsDir := svcFixture(t)
	dir := filepath.Join(toolsDir, "ghost")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := "schemaVersion: 1\nid: ghost\nversion: 0.1.0\nname: Ghost\nkind: service\n" +
		"backend: local\nsandbox: none\nentry: work.sh\n" +
		"resources: {cpu: 1, memory: \"256Mi\"}\ningress: {port: 8080}\n" +
		"lifecycle: {restart: never, max_lifetime: \"1h\", idle_ttl: \"30m\"}\n"
	if err := os.WriteFile(filepath.Join(dir, "tool.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "work.sh"), []byte("#!/bin/sh\nsleep 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	inst := writeServiceRecord(t, configDir, "alice", "ghost", runtime.StateRunning)

	if err := svcReconcile([]string{"-d", configDir, "--tools-dir", toolsDir, "--user", "alice"}); err != nil {
		t.Fatalf("a service that is merely dead is not a failure: %v", err)
	}
	rec, err := runtime.LoadInstance(runtime.InstancePath(configDir, inst.ID))
	if err != nil {
		t.Fatal(err)
	}
	if rec.State != runtime.StateStopped {
		t.Fatalf("state = %s, want stopped", rec.State)
	}
}

// TestServiceJobFromFlags pins the svc start flag contract: --cpu/--mem must
// reach the job (the service holds resources while it runs), while --time,
// --output and --force cannot take effect on a service and must be rejected
// with a readable reason instead of being parsed and silently dropped.
func TestServiceJobFromFlags(t *testing.T) {
	tl := &tool.Tool{ID: "web", Name: "Web Demo", Kind: tool.KindService}
	cases := []struct {
		name    string
		args    []string
		wantErr string // substring; "" means the flags must be accepted
		check   func(*testing.T, *job.Job)
	}{
		{
			name: "name and params survive",
			args: []string{"-n", "我的服务", "--param", "greeting=hi"},
			check: func(t *testing.T, j *job.Job) {
				if j.Name != "我的服务" {
					t.Fatalf("Name = %q", j.Name)
				}
				if j.Params["greeting"] != "hi" {
					t.Fatalf("Params = %v", j.Params)
				}
			},
		},
		{
			name: "cpu and mem reach the job",
			args: []string{"--cpu", "2", "--mem", "1Gi"},
			check: func(t *testing.T, j *job.Job) {
				if j.Resources == nil || j.Resources.CPU != 2 || j.Resources.Memory != "1Gi" {
					t.Fatalf("Resources = %+v, want cpu=2 mem=1Gi", j.Resources)
				}
			},
		},
		{
			name:    "time is rejected, not dropped",
			args:    []string{"--time", "1:00:00"},
			wantErr: "lifecycle.max_lifetime",
		},
		{
			name:    "output is rejected, not dropped",
			args:    []string{"--output", "/workspace/out"},
			wantErr: "artifact",
		},
		{
			name:    "force is rejected, not dropped",
			args:    []string{"--force"},
			wantErr: "force",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := newFlagSet("svc start")
			jf := newJobFlags(fs)
			jf.register(fs)
			if err := fs.Parse(tc.args); err != nil {
				t.Fatalf("parse: %v", err)
			}
			j, err := serviceJobFromFlags(tl, jf)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want it to mention %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("serviceJobFromFlags: %v", err)
			}
			if tc.check != nil {
				tc.check(t, j)
			}
		})
	}
}
