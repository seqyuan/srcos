package web

import (
	"strings"
	"testing"

	"github.com/seqyuan/srcos/internal/grant"
	"github.com/seqyuan/srcos/internal/inspect"
	"github.com/seqyuan/srcos/internal/runtime"
	"github.com/seqyuan/srcos/internal/tool"
)

// The detail page must show what the run was asked to do (ADR-030): the
// recorded params, the tool identity as it was then, and a rerun button only
// where a rerun is honest (finished, not a flow node, not a script job).
func TestTaskPageShowsSubmissionFacts(t *testing.T) {
	view := inspect.InstanceView{
		ID: "alice-demo-j1", Tool: "demo", Kind: "task", Name: "a run",
		State: "succeeded", Params: map[string]string{"word": "hello"},
		ToolVersion: "0.1.0", ToolDigest: "abcdef1234567890",
	}
	page := TaskPage("SRCOS", view, nil, "", inspect.LogFilter{}, nil)
	for _, want := range []string{"提交参数", "hello", "工具版本", "0.1.0", "内容摘要", "abcdef123456", "同参数重跑"} {
		if !strings.Contains(page, want) {
			t.Errorf("page missing %q", want)
		}
	}

	// No rerun where it would lie.
	cases := []struct {
		name   string
		mutate func(*inspect.InstanceView)
	}{
		{"running", func(v *inspect.InstanceView) { v.State = "running" }},
		{"flow node", func(v *inspect.InstanceView) { v.Tags = map[string]string{"run": "r1"} }},
		{"script job", func(v *inspect.InstanceView) { v.ScriptSubmission = true }},
		{"unrecorded", func(v *inspect.InstanceView) { v.Params = nil }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := view
			c.mutate(&v)
			p := TaskPage("SRCOS", v, nil, "", inspect.LogFilter{}, nil)
			if strings.Contains(p, "同参数重跑") {
				t.Errorf("%s: rerun button must not appear", c.name)
			}
		})
	}

	// An old record says so instead of showing an empty table.
	v := view
	v.Params = nil
	if p := TaskPage("SRCOS", v, nil, "", inspect.LogFilter{}, nil); !strings.Contains(p, "未记录") {
		t.Error("a record without params must say 未记录")
	}
}

// The view redacts sensitive params; the page displays the view, so a secret
// never reaches the HTML (and never round-trips into a rerun: the server reads
// the raw record, not this view).
func TestInstanceViewRedactsParams(t *testing.T) {
	rec := &runtime.Instance{
		ID: "alice-demo-j1", User: "alice", Tool: "demo", Kind: "task",
		Params: map[string]any{"word": "x", "api_token": "supersecret"},
	}
	v := inspect.View(rec)
	if v.Params["api_token"] != "***" || v.Params["word"] != "x" {
		t.Fatalf("view params = %v", v.Params)
	}
	page := TaskPage("SRCOS", v, nil, "", inspect.LogFilter{}, nil)
	if strings.Contains(page, "supersecret") {
		t.Fatal("a redacted secret reached the page")
	}
}

func TestQuotaLine(t *testing.T) {
	if p := quotaLine(QuotaView{}); !strings.Contains(p, "无限制") {
		t.Fatalf("zero quota must read 无限制, got %q", p)
	}
	q := QuotaView{
		Limit:      grant.Quota{MaxCPU: 4, MaxMemory: "8Gi", MaxInstances: 3},
		Usage:      grant.Usage{CPU: 2, Memory: 1 << 30, Instances: 1},
		UsageKnown: true,
	}
	p := quotaLine(q)
	for _, want := range []string{"当前占用", "2/4 核", "1/3"} {
		if !strings.Contains(p, want) {
			t.Errorf("quota line missing %q: %s", want, p)
		}
	}
	// A failed usage read shows the limit, never a fabricated zero.
	q.UsageKnown = false
	if p := quotaLine(q); !strings.Contains(p, "上限") || strings.Contains(p, "0/4") {
		t.Errorf("unknown usage must show limits only: %s", p)
	}
}

func TestToolFormQuotaAndAdvancedResources(t *testing.T) {
	tl := &tool.Tool{ID: "demo", Name: "Demo", Kind: tool.KindTask, Version: "1.0.0"}
	q := QuotaView{Limit: grant.Quota{MaxCPU: 4}, Usage: grant.Usage{CPU: 1}, UsageKnown: true}
	page := ToolFormPage("srcos", "alice", tl, nil, nil, q)
	if !strings.Contains(page, "当前占用") || !strings.Contains(page, "1/4 核") {
		t.Error("form must show the quota line")
	}
	if !strings.Contains(page, `<details class="adv"`) || !strings.Contains(page, "高级选项") {
		t.Error("resources must live under a collapsible advanced section")
	}
}

func TestDashboardPlatformBlocks(t *testing.T) {
	p := DashboardPlatform{
		Services: []inspect.InstanceView{{ID: "alice-web-svc", Tool: "web", Kind: "service", Name: "My Web", State: "running", RoutePath: "/proxy/alice/web"}},
		Recent:   []inspect.InstanceView{{ID: "alice-demo-j1", Tool: "demo", Kind: "task", Name: "a run", State: "succeeded"}},
		Tools:    []DashboardTool{{ID: "demo", Name: "Demo", Kind: "task"}},
	}
	page := DashboardPage("SRCOS", "alice", nil, true, false, false, p, nil)
	for _, want := range []string{"平台实例", "最近任务", "My Web", "/proxy/alice/web/", "a run", "/tasks/alice-demo-j1", "工具目录", "pfStop"} {
		if !strings.Contains(page, want) {
			t.Errorf("dashboard missing %q", want)
		}
	}
	// The platform blocks stay outside the drag grid: the card container is
	// still the only thing the layout script owns.
	if strings.Contains(page, `<div id="dashboard"><section class="pf"`) {
		t.Error("platform blocks must not live inside the drag grid")
	}
	// Empty platform renders no blocks; the empty-state CTA points at tools.
	empty := DashboardPage("SRCOS", "alice", nil, true, false, false, DashboardPlatform{}, nil)
	if strings.Contains(empty, "平台实例") {
		t.Error("empty platform must not render blocks")
	}
	if !strings.Contains(empty, `href="/tools"`) {
		t.Error("empty state must point at the tool catalogue (D4)")
	}
}
