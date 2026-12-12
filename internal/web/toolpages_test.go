package web

import (
	"strings"
	"testing"

	"github.com/seqyuan/srcos/internal/inspect"
	"github.com/seqyuan/srcos/internal/tool"
)

// A service tool page must be its lifecycle surface: the form starts it, and a
// live instance offers "open" and "stop" — without which a normal user could
// see the tool but never instantiate it.
func TestServiceToolPageOffersLifecycle(t *testing.T) {
	svc := &tool.Tool{ID: "web", Name: "Web", Kind: tool.KindService, Version: "1.0.0"}
	inst := &inspect.InstanceView{
		ID: "alice-web-svc", Tool: "web", Kind: "service",
		State: "running", RoutePath: "/proxy/alice/web",
	}
	html := ToolFormPage("srcos", "alice", svc, nil, inst, QuotaView{})

	for _, want := range []string{
		"启动服务",                  // the form's action label
		"/api/tools/", "/start", // the script routes services to the start endpoint
		"svcStop(&#34;alice-web-svc&#34;)", // the stop button
		"svcRestart(&#34;web&#34;)",        // the restart button (ADR-033)
		"重启",                               // its label
		"sendStart(false)",                 // start is safe by default (no-op first)
		"r.status === 409",                 // only a conflict escalates to replace
		"打开服务",                             // the route link
		`href="/proxy/alice/web/"`,         // and where it points
		"运行中",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("service page is missing %q", want)
		}
	}
}

// With no live instance the page says so and offers no stop button.
func TestServiceToolPageWithoutInstance(t *testing.T) {
	svc := &tool.Tool{ID: "web", Name: "Web", Kind: tool.KindService, Version: "1.0.0"}
	html := ToolFormPage("srcos", "alice", svc, nil, nil, QuotaView{})
	if !strings.Contains(html, "未运行") {
		t.Error("a service with no instance must say so")
	}
	if strings.Contains(html, "svcStop(") {
		t.Error("there is nothing to stop")
	}
}

// A stopped instance still offers "restart with the last parameters": the
// record is there, so the user can bring it back without refilling the form.
func TestServiceToolPageStoppedOffersRestart(t *testing.T) {
	svc := &tool.Tool{ID: "web", Name: "Web", Kind: tool.KindService, Version: "1.0.0"}
	inst := &inspect.InstanceView{ID: "alice-web-svc", Tool: "web", Kind: "service", State: "stopped"}
	html := ToolFormPage("srcos", "alice", svc, nil, inst, QuotaView{})
	if !strings.Contains(html, "用上次参数重启") || !strings.Contains(html, "svcRestart(&#34;web&#34;)") {
		t.Error("a stopped instance must offer restart from its record")
	}
	if strings.Contains(html, "svcStop(") {
		t.Error("there is nothing to stop")
	}
}

// A task has no lifecycle: its page stays a submission form.
func TestTaskToolPageHasNoLifecycle(t *testing.T) {
	task := &tool.Tool{ID: "demo", Name: "Demo", Kind: tool.KindTask, Version: "1.0.0"}
	html := ToolFormPage("srcos", "alice", task, nil, nil, QuotaView{})
	if strings.Contains(html, "svcStop(") || strings.Contains(html, "启动服务") {
		t.Error("a task page must not offer service lifecycle controls")
	}
	if !strings.Contains(html, "运行") {
		t.Error("a task page must offer its submit action")
	}
}

// The instance detail page lets a user stop their own running task or service.
func TestTaskPageOffersStopForALiveInstance(t *testing.T) {
	running := inspect.InstanceView{
		ID: "alice-web-svc", Tool: "web", Kind: "service",
		State: "running", RoutePath: "/proxy/alice/web",
	}
	html := TaskPage("srcos", running, nil, "", inspect.LogFilter{}, nil)
	if !strings.Contains(html, "tkStop(&#34;alice-web-svc&#34;)") {
		t.Error("a running instance must offer a stop button")
	}
	if !strings.Contains(html, `href="/proxy/alice/web/"`) {
		t.Error("a running service must offer an open link")
	}

	done := running
	done.State = "succeeded"
	done.RoutePath = ""
	html = TaskPage("srcos", done, nil, "", inspect.LogFilter{}, nil)
	if strings.Contains(html, "tkStop(") {
		t.Error("a finished instance has nothing to stop")
	}
}

func TestRawFileInputFallsBackToText(t *testing.T) {
	tl := &tool.Tool{
		ID: "raw", Name: "Raw", Kind: tool.KindTask, Version: "1", Entry: "work.sh",
		Resources: &tool.Resources{CPU: 1, Memory: "1Gi", Walltime: "0:10:00"},
		Interface: tool.Interface{Inputs: []tool.Input{{Name: "f", Type: tool.TypeFile}}},
	}
	page := ToolFormPage("srcos", "alice", tl, nil, nil, QuotaView{})
	if !strings.Contains(page, `<input type="text" name="f"`) {
		t.Fatalf("a raw file input should be a text field:\n%s", page)
	}
	if strings.Contains(page, `input="f"`) {
		t.Fatalf("a raw file input should not render the storage picker:\n%s", page)
	}
}
