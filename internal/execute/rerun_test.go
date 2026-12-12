package execute

import (
	"strings"
	"testing"

	"github.com/seqyuan/srcos/internal/agenttoken"
	"github.com/seqyuan/srcos/internal/runtime"
)

// finishedDemo submits one demo job and runs it to success, returning its
// instance id — the precondition every rerun test starts from.
func finishedDemo(t *testing.T, f *fixture, ident agenttoken.Identity) string {
	t.Helper()
	res, err := f.Submit(ident, SubmitRequest{Tool: "demo", Params: map[string]any{"word": "x"}})
	if err != nil {
		t.Fatal(err)
	}
	if n := f.drain(t); n != 1 {
		t.Fatalf("queue started %d, want 1", n)
	}
	waitInstance(t, f.configDir, res.InstanceID, runtime.StateRunning)
	f.backend.finishAll()
	waitInstance(t, f.configDir, res.InstanceID, runtime.StateSucceeded)
	return res.InstanceID
}

// ADR-030: the submission facts live in the platform record, not only in the
// tool-writable job.json — at submit time (pending) and after the run.
func TestSubmissionFactsAreRecorded(t *testing.T) {
	f := newFixture(t, allowAll(t))
	ident := tokenIdentity(t, "alice", []agenttoken.Scope{agenttoken.ScopeSubmit}, nil)
	res, err := f.Submit(ident, SubmitRequest{Tool: "demo", Params: map[string]any{"word": "hello"}})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := runtime.LoadInstance(runtime.InstancePath(f.configDir, res.InstanceID))
	if err != nil {
		t.Fatal(err)
	}
	if rec.Params["word"] != "hello" || rec.ToolVersion != "0.1.0" || rec.RequestedWalltime != "0:10:00" || rec.ScriptSubmission {
		t.Fatalf("pending record lacks submission facts: %+v", rec)
	}
	// The runner's fresh record must keep them too.
	if n := f.drain(t); n != 1 {
		t.Fatalf("queue started %d, want 1", n)
	}
	waitInstance(t, f.configDir, res.InstanceID, runtime.StateRunning)
	f.backend.finishAll()
	rec = waitInstance(t, f.configDir, res.InstanceID, runtime.StateSucceeded)
	if rec.Params["word"] != "hello" || rec.ToolVersion != "0.1.0" {
		t.Fatalf("finished record dropped submission facts: %+v", rec)
	}
}

// Rerun is a normal submission rebuilt from the record: new instance, same
// params, and it actually runs.
func TestRerunResubmitsRecordedFacts(t *testing.T) {
	f := newFixture(t, allowAll(t))
	ident := tokenIdentity(t, "alice", []agenttoken.Scope{agenttoken.ScopeSubmit}, nil)
	old := finishedDemo(t, f, ident)

	res, err := f.Rerun(ident, old)
	if err != nil {
		t.Fatal(err)
	}
	if res.InstanceID == old {
		t.Fatal("rerun returned the same instance")
	}
	rec, err := runtime.LoadInstance(runtime.InstancePath(f.configDir, res.InstanceID))
	if err != nil {
		t.Fatal(err)
	}
	if rec.Params["word"] != "x" {
		t.Fatalf("rerun lost the recorded params: %+v", rec)
	}
	if n := f.drain(t); n != 1 {
		t.Fatalf("queue started %d reruns, want 1", n)
	}
	waitInstance(t, f.configDir, res.InstanceID, runtime.StateRunning)
	f.backend.finishAll()
	waitInstance(t, f.configDir, res.InstanceID, runtime.StateSucceeded)
}

func TestRerunRefusesNonTerminal(t *testing.T) {
	f := newFixture(t, allowAll(t))
	ident := tokenIdentity(t, "alice", []agenttoken.Scope{agenttoken.ScopeSubmit}, nil)
	res, err := f.Submit(ident, SubmitRequest{Tool: "demo", Params: map[string]any{"word": "x"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Rerun(ident, res.InstanceID); err == nil || !strings.Contains(err.Error(), "only finished") {
		t.Fatalf("a pending instance must not be rerunnable, got %v", err)
	}
}

// saveTerminal writes a finished demo record with the given mutator applied —
// the shape of history the rerun guards must refuse.
func saveTerminal(t *testing.T, f *fixture, id string, mutate func(*runtime.Instance)) string {
	t.Helper()
	instID := runtime.InstanceID("alice", "demo", id)
	inst := &runtime.Instance{
		ID: instID, User: "alice", Tool: "demo", Kind: "task",
		State: runtime.StateSucceeded, Params: map[string]any{"word": "x"},
	}
	if mutate != nil {
		mutate(inst)
	}
	if err := runtime.SaveInstance(runtime.InstancePath(f.configDir, instID), inst); err != nil {
		t.Fatal(err)
	}
	return instID
}

func TestRerunRefusesFlowNodes(t *testing.T) {
	f := newFixture(t, allowAll(t))
	ident := tokenIdentity(t, "alice", []agenttoken.Scope{agenttoken.ScopeSubmit}, nil)
	id := saveTerminal(t, f, "flownode", func(i *runtime.Instance) { i.Tags = map[string]string{"run": "r1"} })
	if _, err := f.Rerun(ident, id); err == nil || !strings.Contains(err.Error(), "flow node") {
		t.Fatalf("a flow node must be retried via flow resume, got %v", err)
	}
}

func TestRerunRefusesScriptSubmissions(t *testing.T) {
	f := newFixture(t, allowAll(t))
	ident := tokenIdentity(t, "alice", []agenttoken.Scope{agenttoken.ScopeSubmit}, nil)
	id := saveTerminal(t, f, "scriptjob", func(i *runtime.Instance) { i.ScriptSubmission = true })
	if _, err := f.Rerun(ident, id); err == nil || !strings.Contains(err.Error(), "script") {
		t.Fatalf("a script submission's work.sh is tool-writable; rerun must refuse, got %v", err)
	}
}

func TestRerunRefusesUnrecordedParams(t *testing.T) {
	f := newFixture(t, allowAll(t))
	ident := tokenIdentity(t, "alice", []agenttoken.Scope{agenttoken.ScopeSubmit}, nil)
	id := saveTerminal(t, f, "oldjob", func(i *runtime.Instance) { i.Params = nil })
	if _, err := f.Rerun(ident, id); err == nil || !strings.Contains(err.Error(), "no recorded params") {
		t.Fatalf("a pre-ADR-030 record must point back to the form, got %v", err)
	}
}

func TestRerunIsUserScoped(t *testing.T) {
	f := newFixture(t, allowAll(t))
	alice := tokenIdentity(t, "alice", []agenttoken.Scope{agenttoken.ScopeSubmit}, nil)
	bob := tokenIdentity(t, "bob", []agenttoken.Scope{agenttoken.ScopeSubmit}, nil)
	id := finishedDemo(t, f, alice)
	if _, err := f.Rerun(bob, id); err == nil {
		t.Fatal("bob reran alice's instance")
	}
}
