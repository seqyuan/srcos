package web

import (
	"strings"
	"testing"

	"github.com/seqyuan/srcos/internal/inspect"
)

func sampleRun() inspect.FlowRunView {
	return inspect.FlowRunView{
		ID: "run-2026-01-01-aaaa", FlowID: "pipe", FlowVersion: "1.0.0",
		State: "failed", StateLabel: "失败", Samples: 2,
		StartedAt: "2026-01-01T10:00:00Z", EndedAt: "2026-01-01T10:05:00Z",
		Params:    map[string]string{"transcriptome": "ref"},
		Layers:    2,
		Edges:     [][2]string{{"count", "qc"}},
		Archived:  true,
		CanResume: true,
		Nodes: []inspect.FlowNodeView{
			{ID: "count", State: "succeeded", Layer: 0, JobIDs: []string{"k-1"}, Attempts: 1, Signed: true},
			{ID: "qc", State: "failed", Layer: 1, JobIDs: []string{"k-2"}, Attempts: 2, Error: "exit 3"},
		},
	}
}

// The run page draws the DAG server-side (no JS needed to read it) and links
// each node's tasks back to /tasks/<id>.
func TestFlowRunPageDrawsTheGraph(t *testing.T) {
	page := FlowRunPage("SRCOS", "alice", sampleRun())
	for _, want := range []string{
		"<svg", "flow-arrow", // the graph and its arrow marker
		"count", "qc", // node labels
		"成功", "失败", // state labels
		"/tasks/k-1", "/tasks/k-2", // job links
		"续跑", "flAct('resume'", // the action
		"transcriptome=ref", // run params
	} {
		if !strings.Contains(page, want) {
			t.Errorf("run page missing %q", want)
		}
	}
	if strings.Contains(page, "flAct('cancel'") {
		t.Error("a non-running run must not offer cancel")
	}
}

// Without the archived definition the page refuses to draw a graph and says so
// — never 'here is today's flow.yaml' (ADR-031).
func TestFlowRunPageWithoutArchive(t *testing.T) {
	r := sampleRun()
	r.Archived = false
	r.Layers = 0
	r.Edges = nil
	page := FlowRunPage("SRCOS", "alice", r)
	if strings.Contains(page, "<svg") {
		t.Error("an unarchived run must not draw a graph")
	}
	if !strings.Contains(page, "定义未归档") {
		t.Error("the page must say the definition was not archived")
	}
	if !strings.Contains(page, "count") || !strings.Contains(page, "qc") {
		t.Error("nodes must still be listed")
	}
}

func TestFlowsPageListsRuns(t *testing.T) {
	page := FlowsPage("SRCOS", "alice", []inspect.FlowRunView{sampleRun()})
	for _, want := range []string{"流程运行", "pipe v1.0.0", "1/2", "/flows/run-2026-01-01-aaaa"} {
		if !strings.Contains(page, want) {
			t.Errorf("flows list missing %q", want)
		}
	}
	empty := FlowsPage("SRCOS", "alice", nil)
	if !strings.Contains(empty, "还没有流程运行") {
		t.Error("empty state must explain what would appear here")
	}
}

// A running run offers cancel, not resume.
func TestFlowRunPageCancelForLiveRun(t *testing.T) {
	r := sampleRun()
	r.State, r.StateLabel = "running", "运行中"
	r.CanResume, r.CanCancel = false, true
	page := FlowRunPage("SRCOS", "alice", r)
	if !strings.Contains(page, "flAct('cancel'") {
		t.Error("a running run must offer cancel")
	}
	if strings.Contains(page, "flAct('resume'") {
		t.Error("a running run must not offer resume")
	}
}
