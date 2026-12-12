package runtime

import (
	"testing"

	"github.com/seqyuan/srcos/internal/job"
	"github.com/seqyuan/srcos/internal/tool"
)

func decisionTool() *tool.Tool {
	return &tool.Tool{
		ID: "web", Kind: tool.KindService,
		Resources: &tool.Resources{CPU: 2, Memory: "2Gi", Walltime: "1:00:00"},
		Interface: tool.Interface{Inputs: []tool.Input{
			{Name: "greeting", Type: tool.TypeString, Default: "hi"},
		}},
	}
}

func liveRecord(params map[string]any) *Instance {
	return &Instance{
		ID: "alice-web-svc", User: "alice", Tool: "web", Kind: "service",
		State:             StateRunning,
		Params:            params,
		RequestedCPU:      2,
		RequestedMemory:   "2Gi",
		RequestedWalltime: "1:00:00",
	}
}

// TestDecideStart pins the ADR-033 decision table: the live predecessor is
// protected unless the caller explicitly replaces it, and an identical
// submission never kills a running process.
func TestDecideStart(t *testing.T) {
	tl := decisionTool()
	cases := []struct {
		name    string
		prev    *Instance
		j       *job.Job
		replace bool
		want    StartDecision
	}{
		{"no predecessor", nil, &job.Job{}, false, StartFresh},
		{"terminal predecessor", &Instance{State: StateStopped}, &job.Job{}, false, StartFresh},
		{"failed predecessor", &Instance{State: StateFailed}, &job.Job{}, false, StartFresh},
		{
			name: "identical params are a no-op",
			prev: liveRecord(map[string]any{"greeting": "hi"}),
			j:    &job.Job{Params: map[string]any{"greeting": "hi"}},
			want: StartNoOp,
		},
		{
			name: "defaults count as identical",
			prev: liveRecord(map[string]any{"greeting": "hi"}),
			j:    &job.Job{}, // greeting falls back to the tool default "hi"
			want: StartNoOp,
		},
		{
			name: "nil job (admin) compares as defaults",
			prev: liveRecord(nil),
			j:    nil,
			want: StartNoOp,
		},
		{
			name: "display name does not participate",
			prev: liveRecord(map[string]any{"greeting": "hi"}),
			j:    &job.Job{Name: "另一个名字", Params: map[string]any{"greeting": "hi"}},
			want: StartNoOp,
		},
		{
			name: "different params conflict",
			prev: liveRecord(map[string]any{"greeting": "hi"}),
			j:    &job.Job{Params: map[string]any{"greeting": "yo"}},
			want: StartConflict,
		},
		{
			name: "lower resources conflict",
			prev: liveRecord(nil),
			j:    &job.Job{Resources: &tool.Resources{CPU: 1}},
			want: StartConflict,
		},
		{
			name:    "explicit replace wins over identical",
			prev:    liveRecord(nil),
			j:       &job.Job{},
			replace: true,
			want:    StartReplace,
		},
		{
			name:    "explicit replace wins over different",
			prev:    liveRecord(map[string]any{"greeting": "hi"}),
			j:       &job.Job{Params: map[string]any{"greeting": "yo"}},
			replace: true,
			want:    StartReplace,
		},
		{
			name: "starting predecessor is protected too",
			prev: &Instance{State: StateStarting, RequestedCPU: 2, RequestedMemory: "2Gi", RequestedWalltime: "1:00:00"},
			j:    &job.Job{},
			want: StartNoOp,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DecideStart(tc.prev, tc.j, tl, tc.replace); got != tc.want {
				t.Fatalf("DecideStart = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestJobFromRecord pins that restart rebuilds from the platform record, not
// from anything in the tool-writable workspace.
func TestJobFromRecord(t *testing.T) {
	inst := liveRecord(map[string]any{"greeting": "hi"})
	inst.JobName = "alice 的服务"
	inst.Tags = map[string]string{"run": "x"}
	j := JobFromRecord(inst)
	if j.Name != inst.JobName || j.Params["greeting"] != "hi" || j.Tags["run"] != "x" {
		t.Fatalf("job = %+v", j)
	}
	if j.Resources == nil || j.Resources.CPU != 2 || j.Resources.Memory != "2Gi" || j.Resources.Walltime != "1:00:00" {
		t.Fatalf("resources = %+v", j.Resources)
	}
	// An old record without requested resources rebuilds without overrides.
	old := &Instance{JobName: "x", Params: map[string]any{"greeting": "hi"}}
	if j := JobFromRecord(old); j.Resources != nil {
		t.Fatalf("old record must not invent resource overrides: %+v", j.Resources)
	}
}
