package flowrun

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/seqyuan/srcos/internal/config"
	"github.com/seqyuan/srcos/internal/flow"
	"github.com/seqyuan/srcos/internal/runtime"
	"github.com/seqyuan/srcos/internal/storage"
)

// A flow is not a way around the storage binding of a path input.
//
// A direct submission goes through runtime.ValidatePathParams (POST /api/jobs,
// the CLI, MCP), but the flow runner used to only call job.Validate — so an
// exposed `from: data` input accepted any string the operator passed with
// --param, or any cell of a sample table. The plan now records where each value
// came from (flow.Unit.ParamSources) and the runner re-checks the ones the user
// or the table chose, with the same helper and therefore the same rules.
//
// The platform's own paths — an upstream node's /flow/... output binding, or the
// node's own output mapping — are *not* storage paths and must keep passing.

const pcManifest = `
schemaVersion: 1
id: pc
version: 1.0.0
name: Path Count
kind: task
backend: local
sandbox: bwrap
entry: work.sh
requires_storages: [data]
interface:
  inputs:
    - {name: ref, type: path, from: data, select: directory, required: true}
    - {name: outdir, type: directory, required: true}
  outputs:
    - {name: outs, type: directory}
resources: {cpu: 1, memory: "256Mi", walltime: "0:01:00"}
`

const checkManifest = `
schemaVersion: 1
id: check
version: 1.0.0
name: Path Check
kind: task
backend: local
sandbox: bwrap
entry: work.sh
requires_storages: [data]
interface:
  inputs:
    - {name: input_dir, type: path, from: data, select: directory, required: true}
    - {name: outdir, type: directory, required: true}
  outputs:
    - {name: clean, type: directory}
resources: {cpu: 1, memory: "256Mi", walltime: "0:01:00"}
`

type pathFixture struct {
	runner  *Runner
	flow    *flow.Flow
	samples *flow.Samples
	dataDir string
}

// newPathFixture builds a two-node flow whose tools take a storage-bound path
// input, so the *plan* can be exercised without starting anything (the tools are
// sandbox: bwrap and would need a working bwrap to execute, which is not what
// these tests are about).
func newPathFixture(t *testing.T, countRefExpose flow.Expose, samples string) *pathFixture {
	t.Helper()
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	toolsDir := filepath.Join(root, "tools")
	for id, manifest := range map[string]string{"pc": pcManifest, "check": checkManifest} {
		dir := filepath.Join(toolsDir, id)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "tool.yaml"), []byte(manifest), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "work.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// The declared storage root, with the one directory a valid selection may
	// point at. /etc exists on the host but is not under it.
	hostRoot := filepath.Join(root, "shared")
	if err := os.MkdirAll(filepath.Join(hostRoot, "ref"), 0o755); err != nil {
		t.Fatal(err)
	}
	prov, err := storage.New([]storage.Storage{{
		ID: "data", Kind: storage.KindPosix, HostRoot: hostRoot,
		SandboxPath: "/data", Mode: storage.ReadOnly,
	}})
	if err != nil {
		t.Fatal(err)
	}

	engine := runtime.NewRunner(runtime.Options{
		ConfigDir: configDir,
		ToolsDir:  toolsDir,
		User:      "alice",
		Storages:  prov,
		Backends:  map[string]runtime.Backend{"local": &runtime.Local{SystemdUser: boolPtr(false)}},
	})

	f := &flow.Flow{
		SchemaVersion: 1, ID: "paths", Version: "0.1.0", Name: "paths",
		Nodes: []flow.Node{
			{ID: "pc", Tool: "pc@1.0.0"},
			{ID: "check", Tool: "check@1.0.0", DependsOn: []string{"pc"}},
		},
		Bindings: []flow.Binding{{From: "pc.outputs.outs", To: "check.inputs.input_dir"}},
		Expose: []flow.Expose{
			countRefExpose,
			{Node: "pc", Input: "outdir", From: "output.outs"},
			{Node: "check", Input: "outdir", From: "output.clean"},
		},
	}
	parsed, err := flow.ParseSamples(samples)
	if err != nil {
		t.Fatal(err)
	}
	return &pathFixture{
		runner: New(Options{
			ConfigDir: configDir,
			DataDir:   config.DataDir(configDir),
			ToolsDir:  toolsDir,
			User:      "alice",
			Runner:    engine,
			Log:       func(string, ...any) {},
		}),
		flow: f, samples: parsed, dataDir: config.DataDir(configDir),
	}
}

// countJobs counts the job.json files a fixture has actually written: "failed
// validation" has to mean "submitted nothing", not just "returned an error".
func (f *pathFixture) countJobs(t *testing.T) int {
	t.Helper()
	n := 0
	err := filepath.WalkDir(f.dataDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if !d.IsDir() && d.Name() == "job.json" {
			n++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPlanRejectsAUserPathOutsideTheStorage(t *testing.T) {
	f := newPathFixture(t,
		flow.Expose{Node: "pc", Input: "ref", From: flow.FromUser},
		"sample_id\nS001\n")

	_, _, err := f.runner.Plan(f.flow, f.samples, map[string]string{"ref": "/etc"}, "run-1")
	if err == nil {
		t.Fatal("a user-supplied path outside the declared storage was accepted")
	}
	for _, want := range []string{`node "pc"`, "input ref", "/etc", "not inside the declared storage"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error must name %q: %v", want, err)
		}
	}
	if n := f.countJobs(t); n != 0 {
		t.Fatalf("%d job(s) were submitted by a plan that failed validation", n)
	}
}

func TestPlanRejectsASampleColumnOutsideTheStorage(t *testing.T) {
	f := newPathFixture(t,
		flow.Expose{Node: "pc", Input: "ref", From: "sample.ref"},
		"sample_id,ref\nS001,/etc\n")

	_, _, err := f.runner.Plan(f.flow, f.samples, nil, "run-1")
	if err == nil {
		t.Fatal("a sample-table path outside the declared storage was accepted")
	}
	for _, want := range []string{`node "pc"`, "input ref", "/etc"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error must name %q: %v", want, err)
		}
	}
	if n := f.countJobs(t); n != 0 {
		t.Fatalf("%d job(s) were submitted by a plan that failed validation", n)
	}
}

// The two sources the platform generates are not storage paths: an upstream
// node's output binding is a /flow/... path, and the node's own output mapping
// is where the tool writes. Both must pass untouched.
func TestPlanAcceptsAStorageBoundInputFromAnUpstreamBinding(t *testing.T) {
	f := newPathFixture(t,
		flow.Expose{Node: "pc", Input: "ref", From: flow.FromUser},
		"sample_id\nS001\n")

	units, _, err := f.runner.Plan(f.flow, f.samples, map[string]string{"ref": "/data/ref"}, "run-1")
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	var bound *flow.Unit
	for i := range units {
		if units[i].Node == "check" {
			bound = &units[i]
		}
	}
	if bound == nil {
		t.Fatal("the plan has no unit for the downstream node")
	}
	if got := bound.ParamSources["input_dir"]; got != flow.ParamFromBinding {
		t.Fatalf("input_dir source = %q, want %q", got, flow.ParamFromBinding)
	}
	value, _ := bound.Params["input_dir"].(string)
	if !strings.HasPrefix(value, flow.PathFlow) {
		t.Fatalf("the binding should be a platform /flow path, got %q", value)
	}
	// A `from: data` input fed by an upstream output must not be run through the
	// storage check — this is exactly the regression a blunt implementation
	// would introduce.
	if err := f.runner.validateUnitPathParams(*bound); err != nil {
		t.Fatalf("a platform-generated binding was rejected: %v", err)
	}
}

func TestPlanAcceptsAPathInsideTheStorage(t *testing.T) {
	f := newPathFixture(t,
		flow.Expose{Node: "pc", Input: "ref", From: flow.FromUser},
		"sample_id\nS001\n")

	units, _, err := f.runner.Plan(f.flow, f.samples, map[string]string{"ref": "/data/ref"}, "run-1")
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if got, _ := units[0].Params["ref"].(string); got != "/data/ref" {
		t.Fatalf("ref = %q", got)
	}
	if got := units[0].ParamSources["ref"]; got != flow.ParamFromUser {
		t.Fatalf("ref source = %q, want %q", got, flow.ParamFromUser)
	}

	// And the write path itself accepts it: submitting one unit produces exactly
	// one job.
	jobID, err := f.runner.submit(context.Background(), units[0])
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if jobID == "" {
		t.Fatal("submit returned no job id")
	}
	if n := f.countJobs(t); n != 1 {
		t.Fatalf("jobs on disk = %d, want 1", n)
	}
}

// In degraded mode (sandbox: none) the plan hands each node a *host* path under
// data/flow. Those come from bindings and output mappings, so the new check must
// leave them alone — and a degraded tool cannot even declare `from:` (a declared
// storage needs a mount namespace).
func TestDegradedFlowHostPathsStillPass(t *testing.T) {
	f := newFixture(t)
	units, _, err := f.runner.Plan(f.flow, f.samples, nil, "run-1")
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	// The existing fixture is a degraded flow: its binding is the host form.
	hostFlowDir := flow.FlowDir(config.DataDir(f.configDir), f.user)
	var bound *flow.Unit
	for i := range units {
		if units[i].Node == "qc" {
			bound = &units[i]
		}
	}
	if bound == nil {
		t.Fatal("the plan has no unit for the downstream node")
	}
	value, _ := bound.Params["input_dir"].(string)
	if !strings.HasPrefix(value, hostFlowDir) {
		t.Fatalf("a degraded flow must hand the tool a host path under %s, got %q", hostFlowDir, value)
	}
	if err := f.runner.validateUnitPaths(units); err != nil {
		t.Fatalf("degraded host flow paths were rejected: %v", err)
	}
}

// A unit built outside Plan has no provenance. Treating that as "platform
// wiring" would let a caller skip the storage check by omitting ParamSources;
// unknown is caller-supplied, so it must be validated.
func TestValidateUnitPathParamsTreatsUnknownSourceAsCallerSupplied(t *testing.T) {
	f := newPathFixture(t,
		flow.Expose{Node: "pc", Input: "ref", From: flow.FromUser},
		"sample_id\nS001\n")
	units, _, err := f.runner.Plan(f.flow, f.samples, map[string]string{"ref": "/data/ref"}, "run-1")
	if err != nil {
		t.Fatal(err)
	}
	u := units[0]
	u.ParamSources = nil
	u.Params["ref"] = "/etc"
	if err := f.runner.validateUnitPathParams(u); err == nil {
		t.Fatal("a path with no provenance was accepted outside its storage")
	}
}
