package web

import (
	"strings"
	"testing"

	"github.com/seqyuan/srcos/internal/inspect"
)

// The tab title carries the unfinished count while something is live, and
// stays plain when everything is finished (notification plan §2.1): "0 未结束"
// is noise, and the 30s meta refresh is what makes the count observable.
func TestTasksPageTitleCarriesLiveCount(t *testing.T) {
	running := inspect.InstanceView{ID: "alice-demo-j1", Tool: "demo", Kind: "task", State: "running"}
	done := inspect.InstanceView{ID: "alice-demo-j0", Tool: "demo", Kind: "task", State: "succeeded"}

	page := TasksPage("SRCOS", []inspect.InstanceView{running, done}, []string{"demo"}, "", "", "", "")
	if !strings.Contains(page, "<title>任务（1 进行中） — SRCOS</title>") {
		t.Error("a live instance must put the count in the tab title")
	}
	if !strings.Contains(page, `http-equiv="refresh"`) {
		t.Error("a live list must keep the 30s meta refresh")
	}

	page = TasksPage("SRCOS", []inspect.InstanceView{done}, []string{"demo"}, "", "", "", "")
	if !strings.Contains(page, "<title>任务 — SRCOS</title>") {
		t.Error("a finished list must keep the plain title (no zero-count noise)")
	}

	page = TasksPage("SRCOS", nil, nil, "", "", "", "")
	if !strings.Contains(page, "<title>任务 — SRCOS</title>") {
		t.Error("an empty list must keep the plain title")
	}
}

// The artifacts column links to the detail page's anchored section
// (notification plan §2.3): a dead number does not answer "where is my output".
func TestTasksPageArtifactsColumnLinks(t *testing.T) {
	withOut := inspect.InstanceView{
		ID: "alice-demo-j1", Tool: "demo", Kind: "task", State: "succeeded",
		Outputs: []string{"/workspace/out"},
	}
	noOut := inspect.InstanceView{ID: "alice-demo-j2", Tool: "demo", Kind: "task", State: "succeeded"}

	page := TasksPage("SRCOS", []inspect.InstanceView{withOut, noOut}, []string{"demo"}, "", "", "", "")
	if !strings.Contains(page, `<a href="/tasks/alice-demo-j1#artifacts">1</a>`) {
		t.Error("the artifacts count must link to the detail page's #artifacts")
	}
	if strings.Contains(page, `/tasks/alice-demo-j2#artifacts`) {
		t.Error("an instance without outputs must not get an artifacts link")
	}

	// The anchor must exist on the detail page, with or without artifacts.
	view := withOut
	detail := TaskPage("SRCOS", view, nil, "", inspect.LogFilter{}, nil)
	if !strings.Contains(detail, `<h2 id="artifacts">产物</h2>`) {
		t.Error("the detail page must anchor its artifacts section")
	}
	view.Outputs = nil
	detail = TaskPage("SRCOS", view, nil, "", inspect.LogFilter{}, nil)
	if !strings.Contains(detail, `<h2 id="artifacts">产物</h2>`) {
		t.Error("the empty artifacts section must keep the anchor (links stay honest)")
	}
}

// The live-log script marks the tab title on a terminal state
// (notification plan §2.2). The behavior itself is verified with Playwright
// locally; this pins the wiring: boot carries name/site, and the state/end
// callbacks reach document.title.
func TestTaskLogScriptMarksTitleOnTerminalState(t *testing.T) {
	view := inspect.InstanceView{ID: "alice-demo-j1", Tool: "demo", Kind: "task", Name: "a run", State: "running"}
	page := TaskPage("SRCOS", view, nil, "", inspect.LogFilter{}, nil)
	for _, want := range []string{`document.title`, `markDone`, `"name":"a run"`, `"site":"SRCOS"`} {
		if !strings.Contains(page, want) {
			t.Errorf("detail page missing %q", want)
		}
	}
}
