package web

import (
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/seqyuan/srcos/internal/inspect"
)

// This file renders the user-level flow pages (ADR-031): the runs this user
// started, and one run's DAG coloured by what happened.
//
// Two rules shape it:
//
//   - **The graph is drawn from the archived definition**, so a run is never
//     shown as a structure it did not execute. When the archive is missing the
//     page says so and lists nodes without edges.
//   - **It works without JavaScript.** The DAG is server-side SVG; the only
//     script is the confirm-then-POST for resume/cancel, the same shape the
//     task page uses for stop.

// flowsCSS styles both flow pages.
const flowsCSS = `<style>
.fl h1 { font-size: 20px; margin: 0 0 6px; }
.fl h2 { font-size: 15px; margin: 26px 0 8px; }
.fl .crumb { font-size: 13px; }
.fl .crumb a { color: var(--accent); text-decoration: none; }
.fl .crumb a:hover { text-decoration: underline; }
.fl-card { background: var(--bg-panel); border: 1px solid var(--border); border-radius: var(--r-card); overflow: hidden; box-shadow: var(--sh-card); }
.fl-table { width: 100%; border-collapse: collapse; font-size: 13px; }
.fl-table th { text-align: left; font-weight: 600; color: var(--text-muted); font-size: 11.5px; text-transform: uppercase; letter-spacing: .04em; padding: 10px 14px; border-bottom: 1px solid var(--border); white-space: nowrap; }
.fl-table td { padding: 9px 14px; border-bottom: 1px solid var(--border); vertical-align: middle; }
.fl-table tr:last-child td { border-bottom: none; }
.fl-table tbody tr:hover td { background: var(--hover); }
.fl-table a { color: var(--accent); text-decoration: none; }
.fl-table a:hover { text-decoration: underline; }
.fl-meta dl { display: grid; grid-template-columns: max-content 1fr; gap: 6px 18px; margin: 0; padding: 14px 18px; font-size: 13px; }
.fl-meta dt { color: var(--text-muted); }
.fl-meta dd { margin: 0; font-family: var(--mono); font-size: 12.5px; word-break: break-all; }
.fl-actions { display: flex; gap: 10px; align-items: center; margin: 12px 0 4px; flex-wrap: wrap; }
.fl-btn { padding: 5px 16px; border-radius: var(--r-pill); font-size: 12.5px; cursor: pointer; background: transparent; }
.fl-btn.resume { border: 1px solid color-mix(in srgb, var(--accent) 40%, transparent); color: var(--accent); }
.fl-btn.resume:hover { background: var(--accent-bg); }
.fl-btn.cancel { border: 1px solid color-mix(in srgb, var(--danger) 40%, transparent); color: var(--danger); }
.fl-btn.cancel:hover { background: color-mix(in srgb, var(--danger) 10%, transparent); }
.fl-note { font-size: 12.5px; color: var(--text-muted); }
.fl-dag { background: var(--bg-panel); border: 1px solid var(--border); border-radius: var(--r-card); padding: 16px; overflow-x: auto; }
.fl-dag svg { display: block; min-width: 100%; }
.fl-node rect { rx: 8; stroke-width: 1; }
.fl-node text { font-size: 12px; font-family: var(--font); }
.fl-node .sub { font-size: 10.5px; }
.fl-node a { text-decoration: none; }
</style>`

// nodeColors maps a node state to (fill, stroke, text) for the SVG. Kept here
// rather than in CSS because SVG presentation attributes render in every
// browser including ones that ignore CSS inside <svg> from a <style> block.
func nodeColors(state string) (fill, stroke, text string) {
	switch state {
	case "succeeded":
		return "#ecfdf5", "#059669", "#065f46"
	case "failed":
		return "#fff1f2", "#e11d48", "#9f1239"
	case "running":
		return "#eef2ff", "#4f46e5", "#3730a3"
	case "skipped":
		return "#f8fafc", "#94a3b8", "#475569"
	case "pending":
		return "#ffffff", "#cbd5e1", "#334155"
	}
	return "#ffffff", "#cbd5e1", "#334155"
}

// nodeStateLabel is the short label drawn under a node name.
func nodeStateLabel(state string) string {
	switch state {
	case "succeeded":
		return "成功"
	case "failed":
		return "失败"
	case "running":
		return "运行中"
	case "skipped":
		return "跳过"
	case "pending":
		return "等待"
	}
	return state
}

// FlowsPage lists the caller's flow runs.
func FlowsPage(siteTitle, username string, runs []inspect.FlowRunView) string {
	var b strings.Builder
	b.WriteString(flowsCSS)
	b.WriteString(`<main class="wrap fl">`)
	b.WriteString(`<p class="crumb"><a href="/">仪表盘</a> / 流程运行</p>`)
	b.WriteString(`<h1>流程运行</h1>`)
	b.WriteString(`<p class="muted">你自己启动过的流程运行。流程的定义由管理员维护；这里只显示「我起过的 run」及其实况。</p>`)

	if len(runs) == 0 {
		b.WriteString(`<p class="muted">还没有流程运行。管理员用 <code>srcos flow run</code> 以你的身份启动后会出现在这里。</p></main>`)
		return PageShell(siteTitle, "流程运行", b.String())
	}

	b.WriteString(`<div class="fl-card"><table class="fl-table"><thead><tr>
  <th>状态</th><th>流程</th><th>运行</th><th>节点</th><th>开始</th><th>耗时</th><th></th>
</tr></thead><tbody>`)
	for _, r := range runs {
		done, total := 0, len(r.Nodes)
		for _, n := range r.Nodes {
			if n.State == "succeeded" {
				done++
			}
		}
		link := "/flows/" + esc(url.PathEscape(r.ID))
		dur := "—"
		if r.StartedAt != "" && r.EndedAt != "" {
			dur = durationBetween(r.StartedAt, r.EndedAt)
		} else if r.State == "running" {
			dur = "进行中"
		}
		flowLabel := r.FlowID
		if r.FlowVersion != "" {
			flowLabel += " v" + r.FlowVersion
		}
		fmt.Fprintf(&b, `<tr>
  <td><span class="tk-tag %s">%s</span></td>
  <td>%s</td>
  <td><a href="%s" class="mono">%s</a></td>
  <td class="mono">%d/%d</td>
  <td class="mono" title="%s">%s</td>
  <td class="mono">%s</td>
  <td><a href="%s">详情</a></td>
</tr>`,
			esc(flowStateClass(r.State)), esc(r.StateLabel), esc(flowLabel),
			link, esc(r.ID), done, total,
			esc(r.StartedAt), esc(humanTime(r.StartedAt)), esc(dur), link)
	}
	b.WriteString(`</tbody></table></div></main>`)
	return PageShell(siteTitle, "流程运行", b.String())
}

// FlowRunPage renders one run: the DAG coloured by node state, the node table
// with links to their tasks, and the resume/cancel actions the run allows.
func FlowRunPage(siteTitle, username string, r inspect.FlowRunView) string {
	var b strings.Builder
	b.WriteString(flowsCSS)
	b.WriteString(`<main class="wrap fl">`)
	fmt.Fprintf(&b, `<p class="crumb"><a href="/">仪表盘</a> / <a href="/flows">流程运行</a> / %s</p>`, esc(r.ID))
	fmt.Fprintf(&b, `<h1>%s <span class="tk-tag %s">%s</span></h1>`, esc(r.FlowID+" v"+r.FlowVersion), esc(flowStateClass(r.State)), esc(r.StateLabel))

	if r.Error != "" {
		fmt.Fprintf(&b, `<p class="fl-note">错误：%s</p>`, esc(r.Error))
	}
	if r.ResumeBlocked != "" && r.State != "succeeded" {
		fmt.Fprintf(&b, `<p class="fl-note">续跑被拒绝的理由：%s</p>`, esc(r.ResumeBlocked))
	}

	// Actions (progressive enhancement: without JS the buttons do nothing, and
	// the page still reads correctly).
	var acts []string
	if r.CanResume {
		acts = append(acts, fmt.Sprintf(`<button type="button" class="fl-btn resume" onclick="flAct('resume',%s)">续跑（跳过已完成节点）</button>`, jsString(r.ID)))
	}
	if r.CanCancel {
		acts = append(acts, fmt.Sprintf(`<button type="button" class="fl-btn cancel" onclick="flAct('cancel',%s)">取消运行</button>`, jsString(r.ID)))
	}
	if len(acts) > 0 {
		fmt.Fprintf(&b, `<p class="fl-actions">%s<span class="fl-note">与 <code>srcos flow resume|cancel</code> 同一实现。</span></p>`, strings.Join(acts, ""))
	}

	// Metadata.
	rows := [][2]string{
		{"运行", r.ID},
		{"流程", r.FlowID},
		{"版本", r.FlowVersion},
		{"样本行数", fmt.Sprintf("%d", r.Samples)},
		{"开始", humanTime(r.StartedAt)},
	}
	if r.EndedAt != "" {
		rows = append(rows, [2]string{"结束", humanTime(r.EndedAt)}, [2]string{"耗时", durationBetween(r.StartedAt, r.EndedAt)})
	}
	if len(r.Params) > 0 {
		keys := make([]string, 0, len(r.Params))
		for k := range r.Params {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var parts []string
		for _, k := range keys {
			parts = append(parts, k+"="+r.Params[k])
		}
		rows = append(rows, [2]string{"运行参数", strings.Join(parts, " · ")})
	}
	b.WriteString(`<div class="fl-card fl-meta"><dl>`)
	for _, kv := range rows {
		b.WriteString(`<dt>` + esc(kv[0]) + `</dt><dd>` + esc(kv[1]) + `</dd>`)
	}
	b.WriteString(`</dl></div>`)

	// The graph.
	b.WriteString(`<h2>执行图</h2>`)
	if !r.Archived {
		b.WriteString(`<p class="fl-note">定义未归档（本次运行早于 ADR-031），因此只列出节点状态，不画连线——不拿今天的 flow.yaml 冒充历史。</p>`)
	} else {
		b.WriteString(renderDAG(r))
	}

	// Nodes.
	b.WriteString(`<h2>节点</h2><div class="fl-card"><table class="fl-table"><thead><tr>
  <th>节点</th><th>状态</th><th>尝试</th><th>任务</th><th>.sign</th><th>开始</th><th>错误</th>
</tr></thead><tbody>`)
	for _, n := range r.Nodes {
		jobs := "—"
		if len(n.JobIDs) > 0 {
			var links []string
			for _, id := range n.JobIDs {
				links = append(links, fmt.Sprintf(`<a href="/tasks/%s">%s</a>`, esc(url.PathEscape(id)), esc(shortID(id))))
			}
			jobs = strings.Join(links, " ")
		}
		sign := "—"
		if n.Signed {
			sign = "已签"
		}
		attempts := "—"
		if n.Attempts > 0 {
			attempts = fmt.Sprintf("%d", n.Attempts)
		}
		errText := n.Error
		if errText == "" {
			errText = "—"
		}
		fmt.Fprintf(&b, `<tr>
  <td><span class="mono">%s</span></td>
  <td><span class="tk-tag %s">%s</span></td>
  <td class="mono">%s</td>
  <td class="mono">%s</td>
  <td class="mono">%s</td>
  <td class="mono">%s</td>
  <td class="mono">%s</td>
</tr>`,
			esc(n.ID), esc(flowStateClass(n.State)), esc(nodeStateLabel(n.State)),
			esc(attempts), jobs, esc(sign), esc(humanTime(n.StartedAt)), esc(errText))
	}
	b.WriteString(`</tbody></table></div></main>`)

	b.WriteString(flowsActionScript)
	return PageShell(siteTitle, "运行 "+r.ID, b.String())
}

// renderDAG draws the archived graph as one column per layer.
func renderDAG(r inspect.FlowRunView) string {
	const (
		nodeW  = 168
		nodeH  = 62
		colGap = 64
		rowGap = 18
		padX   = 16
		padY   = 16
	)
	// Place nodes: column = layer, row = order within the layer.
	byLayer := map[int][]inspect.FlowNodeView{}
	minLayer, maxLayer := 0, 0
	var maxRows int
	for _, n := range r.Nodes {
		byLayer[n.Layer] = append(byLayer[n.Layer], n)
		if n.Layer < minLayer {
			minLayer = n.Layer
		}
		if n.Layer > maxLayer {
			maxLayer = n.Layer
		}
	}
	for _, ns := range byLayer {
		if len(ns) > maxRows {
			maxRows = len(ns)
		}
	}
	width := padX*2 + (maxLayer-minLayer+1)*nodeW + (maxLayer-minLayer)*colGap
	height := padY*2 + maxRows*nodeH + (maxRows-1)*rowGap
	if width < 320 {
		width = 320
	}
	if height < 120 {
		height = 120
	}

	pos := map[string][2]int{} // id → (x, y) of the node's top-left
	for layer, ns := range byLayer {
		for row, n := range ns {
			x := padX + (layer-minLayer)*(nodeW+colGap)
			y := padY + row*(nodeH+rowGap)
			pos[n.ID] = [2]int{x, y}
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, `<div class="fl-dag"><svg viewBox="0 0 %d %d" width="100%%" height="%d" role="img" aria-label="流程执行图">`, width, height, height)
	// Edges first so nodes paint over them.
	b.WriteString(`<defs><marker id="flow-arrow" viewBox="0 0 10 10" refX="8" refY="5" markerWidth="6" markerHeight="6" orient="auto-start-reverse"><path d="M2 1L8 5L2 9" fill="none" stroke="#94a3b8" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/></marker></defs>`)
	for _, e := range r.Edges {
		from, ok1 := pos[e[0]]
		to, ok2 := pos[e[1]]
		if !ok1 || !ok2 {
			continue
		}
		x1 := from[0] + nodeW
		y1 := from[1] + nodeH/2
		x2 := to[0]
		y2 := to[1] + nodeH/2
		midX := (x1 + x2) / 2
		fmt.Fprintf(&b, `<path d="M%d %d C%d %d %d %d %d %d" fill="none" stroke="#94a3b8" stroke-width="1.5" marker-end="url(#flow-arrow)"/>`,
			x1, y1, midX, y1, midX, y2, x2-2, y2)
	}
	for _, n := range r.Nodes {
		p, ok := pos[n.ID]
		if !ok {
			continue
		}
		fill, stroke, text := nodeColors(n.State)
		fmt.Fprintf(&b, `<g class="fl-node"><rect x="%d" y="%d" width="%d" height="%d" fill="%s" stroke="%s" rx="8"/>`,
			p[0], p[1], nodeW, nodeH, fill, stroke)
		// Node id (truncated to fit), then state + attempts.
		id := n.ID
		if len([]rune(id)) > 20 {
			id = string([]rune(id)[:19]) + "…"
		}
		fmt.Fprintf(&b, `<text x="%d" y="%d" fill="%s" font-weight="600">%s</text>`,
			p[0]+12, p[1]+24, text, esc(id))
		sub := nodeStateLabel(n.State)
		if n.Attempts > 1 {
			sub += fmt.Sprintf(" · 尝试 %d", n.Attempts)
		}
		if len(n.JobIDs) > 0 {
			sub += fmt.Sprintf(" · %d 任务", len(n.JobIDs))
		}
		fmt.Fprintf(&b, `<text class="sub" x="%d" y="%d" fill="%s">%s</text>`,
			p[0]+12, p[1]+44, text, esc(sub))
		b.WriteString(`</g>`)
	}
	b.WriteString(`</svg></div>`)
	return b.String()
}

// flowStateClass maps a flow/node state to the tk-tag class vocabulary the task
// pages already use, so the two surfaces read the same.
func flowStateClass(state string) string {
	switch state {
	case "succeeded":
		return "ok"
	case "failed":
		return "bad"
	case "running":
		return "live"
	case "interrupted", "cancelled", "skipped":
		return "warn"
	case "pending":
		return ""
	}
	return ""
}

const flowsActionScript = `<script>
function flAct(action, id) {
  var msg = action === 'cancel' ? '取消这个运行？已提交的任务会被停止。' : '续跑这个运行（跳过已完成/已签名的节点）？';
  if (!confirm(msg)) return;
  fetch('/api/flows/runs/' + encodeURIComponent(id) + '/' + action, {
    method: 'POST', credentials: 'same-origin',
    headers: {'Content-Type': 'application/json'}, body: '{}'
  }).then(function (r) {
    return r.json().catch(function () { return {}; }).then(function (d) {
      if (!r.ok) { alert(d.error || ('HTTP ' + r.status)); return; }
      location.reload();
    });
  });
}
</script>`

// durationBetween formats a finished run's wall time.
func durationBetween(start, end string) string {
	if start == "" || end == "" {
		return "—"
	}
	s, err1 := time.Parse(time.RFC3339, start)
	e, err2 := time.Parse(time.RFC3339, end)
	if err1 != nil || err2 != nil || !e.After(s) {
		return "—"
	}
	return e.Sub(s).Round(time.Millisecond).String()
}

// shortID trims an instance id to its discriminator for a table cell.
func shortID(id string) string {
	if i := strings.LastIndex(id, "-"); i >= 0 && i+1 < len(id) {
		return id[i+1:]
	}
	return id
}
