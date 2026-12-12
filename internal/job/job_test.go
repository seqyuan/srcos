package job

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/seqyuan/srcos/internal/config"
	"github.com/seqyuan/srcos/internal/tool"
)

func writeJob(t *testing.T, id, body string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "job.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// demo is a tool with one required input that also carries a default, one
// optional enum, and a resource ceiling the job may only lower.
func demoTool() *tool.Tool {
	return &tool.Tool{
		SchemaVersion: 1,
		ID:            "demo",
		Version:       "0.1.0",
		Kind:          tool.KindTask,
		Backend:       tool.BackendLocal,
		Resources:     &tool.Resources{CPU: 8, Memory: "8Gi", Walltime: "4:00:00"},
		Interface: tool.Interface{
			Inputs: []tool.Input{
				{Name: "samples", Type: tool.TypeString, Required: true, Default: "S1,S2"},
				{
					Name: "parallel", Type: tool.TypeInt, Default: json.Number("2"),
					Min: ptr(1.0), Max: ptr(20.0),
				},
				{Name: "mode", Type: tool.TypeEnum, Values: []string{"fast", "slow"}},
				{Name: "ref", Type: tool.TypePath, From: "cluster-share"},
			},
			Outputs: []tool.Output{{Name: "outs", Type: tool.OutDirectory}},
		},
		RequiresStorages: []string{"cluster-share"},
	}
}

func ptr[T any](v T) *T { return &v }

func TestLoadRequiresSchemaAndName(t *testing.T) {
	dir := writeJob(t, "j", `{"schemaVersion":1}`)
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "name is required") {
		t.Fatalf("expected name error, got %v", err)
	}
	dir = writeJob(t, "j2", `{"schemaVersion":2,"name":"x"}`)
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "schemaVersion") {
		t.Fatalf("expected schemaVersion error, got %v", err)
	}
}

func TestLoadAcceptsIntegersExactly(t *testing.T) {
	// UseNumber keeps large integers exact; float64 would round them.
	dir := writeJob(t, "j", `{"schemaVersion":1,"name":"x","params":{"big":9007199254740993}}`)
	j, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if s := asString(j.Params["big"]); s != "9007199254740993" {
		t.Fatalf("integer lost precision: %s", s)
	}
}

func TestValidateRejectsUndeclaredParam(t *testing.T) {
	dir := writeJob(t, "j", `{"schemaVersion":1,"name":"x","params":{"nope":"1"}}`)
	j, _ := Load(dir)
	err := Validate(j, demoTool())
	if err == nil || !strings.Contains(err.Error(), "not declared") {
		t.Fatalf("expected undeclared-param error, got %v", err)
	}
}

func TestValidateRequiredIsSatisfiedByToolDefault(t *testing.T) {
	// demoTool declares `samples` as required *with* a default. Omitting it is
	// therefore legal — but the default must actually reach the tool, which
	// EffectiveParams is responsible for.
	dir := writeJob(t, "j", `{"schemaVersion":1,"name":"x"}`)
	j, _ := Load(dir)
	if err := Validate(j, demoTool()); err != nil {
		t.Fatalf("a required input with a default should be satisfiable: %v", err)
	}

	eff := EffectiveParams(j, demoTool())
	if eff["samples"] != "S1,S2" {
		t.Fatalf("tool default was not applied: %v", eff)
	}
	env := strings.Join(ParamEnv(eff), " ")
	if !strings.Contains(env, "SRCOS_PARAM_SAMPLES=S1,S2") {
		t.Fatalf("default did not reach the environment: %s", env)
	}
	if !strings.Contains(env, "SRCOS_PARAM_PARALLEL=2") {
		t.Fatalf("numeric default did not reach the environment: %s", env)
	}
}

func TestValidateRequiredWithNoDefault(t *testing.T) {
	tl := demoTool()
	tl.Interface.Inputs[0].Default = nil // `samples` no longer has a fallback
	dir := writeJob(t, "j", `{"schemaVersion":1,"name":"x"}`)
	j, _ := Load(dir)
	err := Validate(j, tl)
	if err == nil || !strings.Contains(err.Error(), "required param") {
		t.Fatalf("expected required-param error, got %v", err)
	}
}

func TestValidateRejectsBlankStringOverridingDefault(t *testing.T) {
	// A blank string means "left empty in the form", so it falls back to the
	// default rather than blanking it out.
	dir := writeJob(t, "j", `{"schemaVersion":1,"name":"x","params":{"samples":"   "}}`)
	j, _ := Load(dir)
	tl := demoTool()
	tl.Interface.Inputs[0].Default = nil
	if err := Validate(j, tl); err == nil {
		t.Fatal("a blank value must not satisfy a required input without a default")
	}
}

func TestValidateRejectsResourceEscalation(t *testing.T) {
	cases := map[string]string{
		"cpu":      `{"schemaVersion":1,"name":"x","resources":{"cpu":16}}`,
		"memory":   `{"schemaVersion":1,"name":"x","resources":{"memory":"64Gi"}}`,
		"walltime": `{"schemaVersion":1,"name":"x","resources":{"walltime":"99:00:00"}}`,
	}
	for what, body := range cases {
		dir := writeJob(t, "j", body)
		j, err := Load(dir)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		err = Validate(j, demoTool())
		if err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Errorf("%s: expected an escalation error, got %v", what, err)
		}
	}
}

func TestValidateRejectsGPUEscalation(t *testing.T) {
	tl := demoTool()
	tl.Resources.GPU = 2
	dir := writeJob(t, "j", `{"schemaVersion":1,"name":"x","resources":{"gpu":4}}`)
	j, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(j, tl); err == nil || !strings.Contains(err.Error(), "gpu") {
		t.Fatalf("GPU escalation = %v, want a ceiling error", err)
	}
	dir = writeJob(t, "j2", `{"schemaVersion":1,"name":"x","resources":{"gpu":1}}`)
	j, _ = Load(dir)
	if err := Validate(j, tl); err != nil {
		t.Fatalf("lowering GPU must be allowed: %v", err)
	}
}

func TestValidateRejectsAnInvalidDoneWhen(t *testing.T) {
	for _, body := range []string{
		`{"schemaVersion":1,"name":"x","doneWhen":{"type":"file_exist","path":"/workspace/out"}}`,
		`{"schemaVersion":1,"name":"x","doneWhen":{"type":"file_exists"}}`,
	} {
		dir := writeJob(t, "j", body)
		j, err := Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := Validate(j, demoTool()); err == nil || !strings.Contains(err.Error(), "doneWhen") {
			t.Fatalf("invalid doneWhen %s = %v", body, err)
		}
	}
}

func TestValidateAllowsLowering(t *testing.T) {
	dir := writeJob(t, "j", `{"schemaVersion":1,"name":"x","resources":{"cpu":2,"memory":"1Gi","walltime":"0:05:00"}}`)
	j, _ := Load(dir)
	if err := Validate(j, demoTool()); err != nil {
		t.Fatalf("lowering resources must be allowed: %v", err)
	}
	eff := EffectiveResources(j, demoTool())
	if eff.CPU != 2 || eff.Memory != "1Gi" || eff.Walltime != "0:05:00" {
		t.Fatalf("EffectiveResources = %+v", eff)
	}
}

func TestEffectiveResourcesFallsBackToTool(t *testing.T) {
	dir := writeJob(t, "j", `{"schemaVersion":1,"name":"x"}`)
	j, _ := Load(dir)
	eff := EffectiveResources(j, demoTool())
	if eff != demoTool().Res() {
		t.Fatalf("no overrides should yield the tool declaration, got %+v", eff)
	}
}

func TestValidateParamTypes(t *testing.T) {
	bad := map[string]string{
		"int gets a float":   `{"schemaVersion":1,"name":"x","params":{"parallel":1.5}}`,
		"int above max":      `{"schemaVersion":1,"name":"x","params":{"parallel":99}}`,
		"int below min":      `{"schemaVersion":1,"name":"x","params":{"parallel":0}}`,
		"enum not a member":  `{"schemaVersion":1,"name":"x","params":{"mode":"turbo"}}`,
		"string gets a bool": `{"schemaVersion":1,"name":"x","params":{"samples":true}}`,
	}
	for what, body := range bad {
		dir := writeJob(t, "j", body)
		j, err := Load(dir)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if err := Validate(j, demoTool()); err == nil {
			t.Errorf("%s: should have been rejected", what)
		}
	}

	good := `{"schemaVersion":1,"name":"x","params":{"parallel":12,"mode":"fast","samples":"A,B","ref":"/data/share/ref"}}`
	dir := writeJob(t, "j", good)
	j, _ := Load(dir)
	if err := Validate(j, demoTool()); err != nil {
		t.Fatalf("valid params rejected: %v", err)
	}
}

func TestValidateRejectsRelativeOutput(t *testing.T) {
	dir := writeJob(t, "j", `{"schemaVersion":1,"name":"x","outputs":["out"]}`)
	j, _ := Load(dir)
	err := Validate(j, demoTool())
	if err == nil || !strings.Contains(err.Error(), "absolute sandbox path") {
		t.Fatalf("expected absolute-path error, got %v", err)
	}
}

func TestScanListsAndReportsBroken(t *testing.T) {
	root := t.TempDir()
	writeJobAt(t, root, "good", `{"schemaVersion":1,"name":"ok"}`)
	writeJobAt(t, root, "bad", `{"schemaVersion":1}`) // missing name
	if err := os.MkdirAll(filepath.Join(root, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "loose.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := Scan(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Jobs) != 1 || res.Jobs[0].ID != "good" {
		t.Fatalf("jobs = %+v", res.Jobs)
	}
	// A malformed submission is reported, never silently dropped.
	if len(res.Broken) != 1 || !strings.Contains(res.Broken[0], "bad") {
		t.Fatalf("broken = %v", res.Broken)
	}
}

func TestScanMissingDirIsEmpty(t *testing.T) {
	res, err := Scan(filepath.Join(t.TempDir(), "nope"))
	if err != nil {
		t.Fatalf("a missing drop-box is not an error: %v", err)
	}
	if len(res.Jobs) != 0 || len(res.Broken) != 0 {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestParamEnvName(t *testing.T) {
	cases := map[string]string{
		"sample_id": "SRCOS_PARAM_SAMPLE_ID",
		"sample-id": "SRCOS_PARAM_SAMPLE_ID",
		"X":         "SRCOS_PARAM_X",
	}
	for in, want := range cases {
		if got := ParamEnvName(in); got != want {
			t.Errorf("ParamEnvName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParamEnvIsDeterministic(t *testing.T) {
	params := map[string]any{"b": "2", "a": "1", "c": "3"}
	first := strings.Join(ParamEnv(params), ",")
	for i := 0; i < 20; i++ {
		if got := strings.Join(ParamEnv(params), ","); got != first {
			t.Fatalf("ParamEnv ordering is unstable: %q vs %q", first, got)
		}
	}
	if first != "SRCOS_PARAM_A=1,SRCOS_PARAM_B=2,SRCOS_PARAM_C=3" {
		t.Fatalf("unexpected order: %s", first)
	}
}

func writeJobAt(t *testing.T, root, id, body string) {
	t.Helper()
	dir := filepath.Join(root, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "job.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A submission with a caller-provided script must produce exactly one job
// directory, and job.json (the queue's publication marker) must appear after
// work.sh, not before it.
func TestSubmitScriptWritesOneSelfConsistentJob(t *testing.T) {
	configDir := t.TempDir()
	id, dir, err := SubmitScript(configDir, "alice", "demo", &Job{Name: "scripted"}, []byte("#!/bin/sh\necho hi\n"))
	if err != nil {
		t.Fatal(err)
	}
	if id == "" || dir == "" {
		t.Fatal("empty id/dir")
	}
	entries, err := os.ReadDir(filepath.Dir(dir))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("submissions = %d, want exactly 1", len(entries))
	}
	j, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(j.Command) != 2 || j.Command[0] != "bash" || j.Command[1] != "work.sh" {
		t.Fatalf("command = %v, want [bash work.sh]", j.Command)
	}
	script, err := os.ReadFile(filepath.Join(dir, "work.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if string(script) != "#!/bin/sh\necho hi\n" {
		t.Fatalf("work.sh = %q", script)
	}
	// The publication step must not leave a temp file behind.
	temps, err := filepath.Glob(filepath.Join(dir, ".job-*.tmp"))
	if err != nil {
		t.Fatal(err)
	}
	if len(temps) != 0 {
		t.Fatalf("leftover temp files: %v", temps)
	}
}

func TestSubmitAsRefusesAnExistingKeyedJob(t *testing.T) {
	configDir := t.TempDir()
	id, _, err := SubmitAs(configDir, "alice", "demo", &Job{Name: "keyed"}, "k-fixed")
	if err != nil {
		t.Fatal(err)
	}
	if id != "k-fixed" {
		t.Fatalf("id = %q", id)
	}
	if _, _, err := SubmitAs(configDir, "alice", "demo", &Job{Name: "keyed"}, "k-fixed"); !errors.Is(err, ErrJobExists) {
		t.Fatalf("second submit = %v, want ErrJobExists", err)
	}
}

func claimFixture(t *testing.T) (claimPath, legacyPath, jobDir string) {
	t.Helper()
	jobDir = filepath.Join(t.TempDir(), "job")
	if err := os.MkdirAll(jobDir, 0o755); err != nil {
		t.Fatal(err)
	}
	claimPath = filepath.Join(t.TempDir(), "claims", "id.lock")
	return claimPath, LegacyClaimPath(jobDir), jobDir
}

func TestClaimIsExclusiveUntilReleased(t *testing.T) {
	claimPath, legacyPath, _ := claimFixture(t)
	lease, err := Claim(claimPath, legacyPath, time.Hour)
	if err != nil || lease == nil {
		t.Fatalf("first claim = %v %v", lease, err)
	}
	if !Claimed(claimPath, legacyPath, time.Hour) {
		t.Fatal("a held lease must read as claimed")
	}
	if second, err := Claim(claimPath, legacyPath, time.Hour); err != nil || second != nil {
		t.Fatalf("second claim = %v %v, want nil (held)", second, err)
	}
	lease.Release()
	if Claimed(claimPath, legacyPath, time.Hour) {
		t.Fatal("a released lease must not read as claimed")
	}
	again, err := Claim(claimPath, legacyPath, time.Hour)
	if err != nil || again == nil {
		t.Fatalf("claim after release = %v %v", again, err)
	}
	again.Release()
}

func TestClaimIsReleasedWhenTheProcessDies(t *testing.T) {
	claimPath, legacyPath, _ := claimFixture(t)
	lease, err := Claim(claimPath, legacyPath, time.Hour)
	if err != nil || lease == nil {
		t.Fatalf("claim = %v %v", lease, err)
	}
	// Closing the descriptor is what process death does; the kernel drops the
	// flock, so the next claim succeeds without any TTL.
	if err := lease.file.Close(); err != nil {
		t.Fatal(err)
	}
	lease.file = nil
	if Claimed(claimPath, legacyPath, time.Hour) {
		t.Fatal("a closed lease must not read as claimed")
	}
	next, err := Claim(claimPath, legacyPath, time.Hour)
	if err != nil || next == nil {
		t.Fatalf("claim after crash = %v %v", next, err)
	}
	next.Release()
}

func TestClaimHasOneWinner(t *testing.T) {
	claimPath, legacyPath, _ := claimFixture(t)
	const n = 8
	var wg sync.WaitGroup
	leases := make(chan *Lease, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			lease, err := Claim(claimPath, legacyPath, time.Hour)
			if err != nil {
				t.Errorf("claim: %v", err)
				return
			}
			if lease != nil {
				// Hold until every contender has tried; releasing here would let
				// the next goroutine acquire it and make the count meaningless.
				leases <- lease
			}
		}()
	}
	close(start)
	wg.Wait()
	close(leases)
	var held []*Lease
	for l := range leases {
		held = append(held, l)
	}
	for _, l := range held {
		l.Release()
	}
	if len(held) != 1 {
		t.Fatalf("claim winners = %d, want exactly 1", len(held))
	}
}

func TestClaimedNeverCreatesAMarker(t *testing.T) {
	claimPath, legacyPath, jobDir := claimFixture(t)
	if Claimed(claimPath, legacyPath, time.Hour) {
		t.Fatal("an absent lease cannot be held")
	}
	if _, err := os.Stat(legacyPath); !os.IsNotExist(err) {
		t.Fatalf("Claimed created the legacy marker: %v", err)
	}
	if _, err := os.Stat(claimPath); !os.IsNotExist(err) {
		t.Fatalf("Claimed created the control marker: %v", err)
	}
	entries, err := os.ReadDir(jobDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("Claimed changed the job directory: %v", entries)
	}
}

func TestLegacyMarkerBlocksWhileFresh(t *testing.T) {
	claimPath, legacyPath, _ := claimFixture(t)
	if err := os.WriteFile(legacyPath, []byte("claimed by pid 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !Claimed(claimPath, legacyPath, time.Hour) {
		t.Fatal("a fresh legacy marker must read as claimed")
	}
	if lease, err := Claim(claimPath, legacyPath, time.Hour); err != nil || lease != nil {
		t.Fatalf("fresh legacy claim = %v %v, want nil", lease, err)
	}
}

func TestLegacyMarkerStaleIsIgnoredAndRemoved(t *testing.T) {
	claimPath, legacyPath, _ := claimFixture(t)
	if err := os.WriteFile(legacyPath, []byte("claimed by pid 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(legacyPath, old, old); err != nil {
		t.Fatal(err)
	}
	lease, err := Claim(claimPath, legacyPath, time.Hour)
	if err != nil || lease == nil {
		t.Fatalf("stale legacy claim = %v %v, want a lease", lease, err)
	}
	lease.Release()
	if _, err := os.Stat(legacyPath); !os.IsNotExist(err) {
		t.Fatalf("the stale legacy marker was not removed: %v", err)
	}
}

func TestClaimPairUsesTheControlDirectory(t *testing.T) {
	configDir := t.TempDir()
	jobDir := filepath.Join(config.DataDir(configDir), "ws", "alice", "demo", "jobs", "job-1")
	claimPath, legacyPath := ClaimPair(configDir, "alice", "demo", "job-1", jobDir)
	if !strings.HasPrefix(claimPath, filepath.Join(config.DataDir(configDir), "claims", "alice", "demo")) {
		t.Fatalf("claim path = %s", claimPath)
	}
	if legacyPath != filepath.Join(jobDir, claimFile) {
		t.Fatalf("legacy path = %s", legacyPath)
	}
}

// Every id SRCOS generates itself must pass the strict check, or the scan would
// start ignoring normal submissions.
func TestValidIDAcceptsGeneratedIDs(t *testing.T) {
	for _, id := range []string{
		NewID(t.TempDir(), "My Great Tool / run 1"),
		NewID(t.TempDir(), ""),
		IdempotentID("alice", "demo", "a key with spaces and 'quotes'"),
		"k-0123456789abcdef01234567",
		"job-1",
		"a.b_c-d",
	} {
		if !ValidID(id) {
			t.Fatalf("generated id %q must be valid", id)
		}
	}
	for _, id := range []string{
		"", "..", ".hidden", "Upper", "a/b", `a'b`, "a;b", "a b", "a\nb", "-lead", "a" + strings.Repeat("x", 200),
	} {
		if ValidID(id) {
			t.Fatalf("id %q must be rejected", id)
		}
	}
}

// A tool can create any directory in its own workspace; the scan must not hand
// an unsafe directory name to the runner (the name becomes a log path and a
// systemd command line).
func TestScanSkipsUnsafeJobDirectoryNames(t *testing.T) {
	root := t.TempDir()
	writeJobAt(t, root, "good", `{"schemaVersion":1,"name":"ok"}`)
	unsafe := []string{
		"a'b",
		"a;b",
		"a b",
		"a\nb",
		"..evil",
		"Upper",
	}
	for _, name := range unsafe {
		writeJobAt(t, root, name, `{"schemaVersion":1,"name":"bad"}`)
	}

	res, err := Scan(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Jobs) != 1 || res.Jobs[0].ID != "good" {
		t.Fatalf("jobs = %+v, want only the safe directory", res.Jobs)
	}
	if len(res.Broken) != len(unsafe) {
		t.Fatalf("broken = %v, want %d entries", res.Broken, len(unsafe))
	}
	for _, entry := range res.Broken {
		if !strings.Contains(entry, "invalid job directory name") {
			t.Fatalf("unexpected broken entry: %q", entry)
		}
	}

	// A generated id still scans normally: this is the regression guard for
	// "the fix accidentally filters real submissions".
	jobsDir := t.TempDir()
	id := NewID(jobsDir, "normal")
	writeJobAt(t, jobsDir, id, `{"schemaVersion":1,"name":"normal"}`)
	res, err = Scan(jobsDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Jobs) != 1 || res.Jobs[0].ID != id {
		t.Fatalf("generated id did not scan: %+v", res)
	}
}

// A caller-chosen id (idempotency key) is untrusted input: it must be refused
// before it becomes a directory name or a shell argument.
func TestSubmitAsRejectsUnsafeID(t *testing.T) {
	configDir := t.TempDir()
	for _, id := range []string{"a'b", "a;b", "a b", "../escape", ".hidden", "Upper"} {
		if _, _, err := SubmitAs(configDir, "alice", "demo", &Job{Name: "x"}, id); err == nil {
			t.Fatalf("SubmitAs accepted unsafe id %q", id)
		}
		if _, err := os.Stat(filepath.Join(configDir, "..", "escape", "job.json")); err == nil {
			t.Fatalf("unsafe id %q escaped the jobs directory", id)
		}
	}
}

// tool-spec §7.1 promises the display name is at most 200 characters. The name
// is externally controlled (job.json lives in the tool-writable workspace and
// ends up on every instance record), so the bound has to be real.
func TestNameLengthIsBounded(t *testing.T) {
	long := strings.Repeat("a", MaxNameLength)
	tooLong := strings.Repeat("a", MaxNameLength+1)

	dir := writeJob(t, "ok", `{"schemaVersion":1,"name":"`+long+`"}`)
	if _, err := Load(dir); err != nil {
		t.Fatalf("a %d-character name must be accepted: %v", MaxNameLength, err)
	}
	j, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(j, demoTool()); err != nil {
		t.Fatalf("Validate rejected a %d-character name: %v", MaxNameLength, err)
	}

	dir = writeJob(t, "bad", `{"schemaVersion":1,"name":"`+tooLong+`"}`)
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "limit is 200") {
		t.Fatalf("Load must reject a 201-character name, got %v", err)
	}

	// The in-memory path (Validate without Load) must enforce it too.
	if err := Validate(&Job{SchemaVersion: 1, Name: tooLong}, demoTool()); err == nil ||
		!strings.Contains(err.Error(), "limit is 200") {
		t.Fatalf("Validate must reject a 201-character name, got %v", err)
	}
}

func TestNameLengthCountsCharactersNotBytes(t *testing.T) {
	// 200 Chinese characters are 600 bytes: a byte-based limit would reject a
	// name the contract explicitly allows.
	name := strings.Repeat("研", MaxNameLength)
	dir := writeJob(t, "zh", `{"schemaVersion":1,"name":"`+name+`"}`)
	j, err := Load(dir)
	if err != nil {
		t.Fatalf("200 CJK characters must be accepted: %v", err)
	}
	if err := Validate(j, demoTool()); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	dir = writeJob(t, "zh-bad", `{"schemaVersion":1,"name":"`+name+"研"+`"}`)
	if _, err := Load(dir); err == nil {
		t.Fatal("201 CJK characters must be rejected")
	}
}

// TestEffectiveOutputs pins ADR-032: no declared outputs → one platform
// default per interface output; an explicit list wins; a tool without
// interface outputs keeps the old "any declared path" semantics.
func TestEffectiveOutputs(t *testing.T) {
	tl := demoTool() // declares one output: outs
	if got := EffectiveOutputs(&Job{}, tl); len(got) != 1 || got[0] != "/workspace/out/outs" {
		t.Fatalf("defaults = %v, want [/workspace/out/outs]", got)
	}
	if got := EffectiveOutputs(nil, tl); len(got) != 1 || got[0] != "/workspace/out/outs" {
		t.Fatalf("nil job defaults = %v", got)
	}
	explicit := []string{"/workspace/custom"}
	if got := EffectiveOutputs(&Job{Outputs: explicit}, tl); len(got) != 1 || got[0] != "/workspace/custom" {
		t.Fatalf("explicit = %v, want the submission's own path", got)
	}
	noIface := demoTool()
	noIface.Interface.Outputs = nil
	if got := EffectiveOutputs(&Job{}, noIface); got != nil {
		t.Fatalf("no interface outputs, no defaults: %v", got)
	}
	if got := EffectiveOutputs(&Job{Outputs: explicit}, noIface); len(got) != 1 || got[0] != "/workspace/custom" {
		t.Fatalf("legacy semantics must keep arbitrary paths: %v", got)
	}
}

func TestOutputEnvName(t *testing.T) {
	if got := OutputEnvName("outs"); got != "SRCOS_OUTPUT_OUTS" {
		t.Fatalf("OutputEnvName(outs) = %q", got)
	}
	if got := OutputEnvName("foo-bar"); got != "SRCOS_OUTPUT_FOO_BAR" {
		t.Fatalf("OutputEnvName(foo-bar) = %q, want the SRCOS_PARAM_* rule", got)
	}
}

// TestValidateOutputCountMismatch pins the positional contract: an explicit
// list must have exactly one path per declared interface output.
func TestValidateOutputCountMismatch(t *testing.T) {
	tl := demoTool()
	j := &Job{SchemaVersion: 1, Name: "x", Outputs: []string{"/workspace/a", "/workspace/b"}}
	err := Validate(j, tl)
	if err == nil || !strings.Contains(err.Error(), "by position") {
		t.Fatalf("err = %v, want the positional-count rejection", err)
	}
	j.Outputs = []string{"/workspace/a"}
	if err := Validate(j, tl); err != nil {
		t.Fatalf("one path for one declared output must pass: %v", err)
	}
	j.Outputs = nil
	if err := Validate(j, tl); err != nil {
		t.Fatalf("no outputs means the platform fills defaults, not a rejection: %v", err)
	}
}
