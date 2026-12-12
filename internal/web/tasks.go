package web

import (
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/seqyuan/srcos/internal/inspect"
	"github.com/seqyuan/srcos/internal/tool"
)

// This file renders the task list and one instance's detail page.
//
// Two properties shape it:
//
//   - **It is the user's own view.** The list is scoped server-side to the
//     caller (inspect.Instances), exactly like /api/jobs, so the page cannot
//     disagree with the API about what someone may see.
//   - **It works without JavaScript.** The list and the metadata are rendered
//     here; the log tail is rendered here too. The live stream is progressive
//     enhancement — an EventSource that appends lines — not a requirement to
//     read the page (ADR-012 keeps this a Go template for that reason).
//
// The log panel is also where the viewer pays off: every artifact is a link
// into /view, so "the job finished" leads to "look at what it produced" without
// a detour through a shell.

// taskStateMeta is the display half of a lifecycle state. The mappings live in
// one place and are shipped to the page as JSON, so the JavaScript that updates
// the badge on a state event does not restate them (ADR-018's spirit: one
// definition, several consumers).
type taskStateMeta struct {
	Label string `json:"label"`
	Class string `json:"cls"`
}

var taskStates = map[string]taskStateMeta{
	"pending":   {"排队中", "warn"},
	"starting":  {"启动中", "warn"},
	"running":   {"运行中", "live"},
	"idle":      {"空闲", "live"},
	"submitted": {"已提交（等待完成）", "warn"},
	"stopping":  {"停止中", "warn"},
	"succeeded": {"成功", "ok"},
	"failed":    {"失败", "bad"},
	"stopped":   {"已停止", "warn"},
}

func stateMeta(state string) taskStateMeta {
	if m, ok := taskStates[state]; ok {
		return m
	}
	return taskStateMeta{Label: state, Class: ""}
}

// TasksPage lists the user's instances, newest first.
func TasksPage(siteTitle string, views []inspect.InstanceView, tools []string, toolFilter, kindFilter, statusFilter, nameQuery string) string {
	var b strings.Builder
	b.WriteString(tasksCSS)
	b.WriteString(`<main class="wrap tk">`)
	b.WriteString(`<p class="crumb"><a href="/">仪表盘</a> / 任务</p>`)
	b.WriteString(`<h1>任务</h1>`)

	live := 0
	for _, v := range views {
		if !stateFinished(v.State) {
			live++
		}
	}
	fmt.Fprintf(&b, `<p class="muted">共 %d 个实例，其中 %d 个未结束。点任务名看详情与实时日志。</p>`, len(views), live)

	// The tab title carries the unfinished count (notification plan §2.1): with
	// the 30s meta refresh below, a user who tabs back sees progress without any
	// new polling. Zero stays plain — "0 未结束" is noise.
	//
	// The count describes *this view*, not the account: a filtered list
	// (?status=succeeded) shows a plain title even if other tasks are running,
	// because the table it labels also shows none. That is deliberate, not a
	// bug to "fix" by re-counting unfiltered records — a title that disagrees
	// with its own table is worse than a title that is narrower than the user's
	// mental model.
	title := "任务"
	if live > 0 {
		title = fmt.Sprintf("任务（%d 进行中）", live)
	}

	// Filters as a plain GET form: no JavaScript, and the URL is shareable.
	b.WriteString(`<form class="tk-filter" method="GET" action="/tasks">`)
	fmt.Fprintf(&b, `<label>工具 <select name="tool">%s</select></label>`,
		selectOptions(append([]string{""}, tools...), append([]string{"所有工具"}, tools...), toolFilter))
	fmt.Fprintf(&b, `<label>类型 <select name="kind">%s</select></label>`,
		selectOptions([]string{"", "task", "service"}, []string{"全部", "任务", "常驻服务"}, kindFilter))
	fmt.Fprintf(&b, `<label>状态 <select name="status">%s</select></label>`,
		selectOptions([]string{"", "pending", "running", "succeeded", "failed", "stopped"},
			[]string{"全部", "排队中", "运行中", "成功", "失败", "已停止"}, statusFilter))
	fmt.Fprintf(&b, `<label>名称 <input type="text" name="name" value="%s" placeholder="任务名或实例 id"></label>`, esc(nameQuery))
	b.WriteString(`<button type="submit">筛选</button><a href="/tasks">清除</a></form>`)

	if len(views) == 0 {
		b.WriteString(`<p class="muted tk-empty">没有匹配的实例。用 <a href="/tools">工具</a> 页提交一个，或调整筛选。</p></main>`)
		return PageShell(siteTitle, title, b.String())
	}

	b.WriteString(`<div class="tk-card"><table class="tk-table"><thead><tr>
  <th>状态</th><th>工具</th><th>任务</th><th>时长</th><th>退出码</th><th>开始</th><th>产物</th><th></th>
</tr></thead><tbody>`)
	for _, v := range views {
		m := stateMeta(v.State)
		detail := "/tasks/" + url.PathEscape(v.ID)
		name := v.Name
		if name == "" {
			name = v.ID
		}
		exit := "—"
		if v.ExitCode != 0 {
			exit = fmt.Sprintf("%d", v.ExitCode)
		}
		duration := v.Duration
		if duration == "" {
			duration = "—"
		}
		// The count links to the detail page's artifacts section (notification
		// plan §2.3): "it finished" should lead to "here is what it produced".
		outputs := "—"
		if len(v.Outputs) > 0 {
			outputs = fmt.Sprintf(`<a href="%s#artifacts">%d</a>`, esc(detail), len(v.Outputs))
		}
		fmt.Fprintf(&b, `<tr>
  <td><span class="tk-tag %s">%s</span></td>
  <td><a href="/tools/%s">%s</a></td>
  <td><a href="%s">%s</a></td>
  <td class="mono">%s</td>
  <td class="mono">%s</td>
  <td class="mono" title="%s">%s</td>
  <td class="mono">%s</td>
  <td><a href="%s#log">日志</a></td>
</tr>`,
			esc(m.Class), esc(m.Label),
			esc(v.Tool), esc(v.Tool),
			esc(detail), esc(name),
			esc(duration), esc(exit), esc(humanTime(v.StartedAt)), esc(relTime(v.StartedAt)), outputs,
			esc(detail))
	}
	b.WriteString(`</tbody></table></div></main>`)
	// Auto-refresh only while something in the current view is unfinished, and
	// never faster than 30s (UI review P1-4): a finished list is a document,
	// not a dashboard, and a reload storm is self-inflicted load.
	if live > 0 {
		return PageShell(siteTitle, title, `<meta http-equiv="refresh" content="30">`+b.String())
	}
	return PageShell(siteTitle, title, b.String())
}

// relTime renders a start instant as a coarse relative phrase for the list
// (the detail page keeps the absolute time). Empty/invalid input stays "—".
func relTime(rfc3339 string) string {
	if rfc3339 == "" {
		return "—"
	}
	t, err := time.Parse(time.RFC3339, rfc3339)
	if err != nil {
		return rfc3339
	}
	d := time.Since(t)
	switch {
	case d < 0:
		return t.Local().Format("01-02 15:04")
	case d < time.Minute:
		return "刚刚"
	case d < time.Hour:
		return fmt.Sprintf("%d 分钟前", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d 小时前", int(d.Hours()))
	case d < 7*24*time.Hour:
		return fmt.Sprintf("%d 天前", int(d.Hours()/24))
	default:
		return t.Local().Format("01-02 15:04")
	}
}

// TaskPage renders one instance: what it is, what it produced, and its log.
//
// filter/search carry the log search state (UI review P2): the page re-renders
// server-side with a filtered tail, so the feature works with JavaScript
// disabled; the live stream is still follow-all (a filtered live stream would
// have to re-state the filter rules in the client, which is how two answers to
// one question start disagreeing).
func TaskPage(siteTitle string, view inspect.InstanceView, artifacts []inspect.Artifact, logTail string, filter inspect.LogFilter, search *inspect.LogSearchResult) string {
	var b strings.Builder
	b.WriteString(tasksCSS)
	b.WriteString(`<main class="wrap tk">`)
	b.WriteString(`<p class="crumb"><a href="/">仪表盘</a> / <a href="/tasks">任务</a> / ` + esc(view.ID) + `</p>`)

	m := stateMeta(view.State)
	name := view.Name
	if name == "" {
		name = view.ID
	}
	fmt.Fprintf(&b, `<h1>%s <span class="tk-tag %s" id="state-tag">%s</span></h1>`, esc(name), esc(m.Class), esc(m.Label))

	// The actions a live instance affords: open it (a service) or stop it (a
	// task or a service). Both go through the same endpoints the tool page and
	// the MCP server use, so the control surface has one implementation.
	acts := ""
	if !stateFinished(view.State) && view.RoutePath != "" {
		acts += fmt.Sprintf(`<a class="tk-open" href="%s/">打开服务</a>`, esc(view.RoutePath))
	}
	if !stateFinished(view.State) {
		acts += fmt.Sprintf(`<button type="button" class="tk-stop" onclick="tkStop(%s)">停止</button>`, jsString(view.ID))
	}
	// Rerun (ADR-030): a finished task whose submission facts are recorded,
	// not a flow node (the flow scheduler owns those) and not a script job
	// (its work.sh is tool-writable). The button resubmits server-side from
	// the record; the redacted params below are display only.
	if view.Kind == "task" && stateFinished(view.State) && view.Tags["run"] == "" &&
		!view.ScriptSubmission && view.Params != nil {
		acts += fmt.Sprintf(`<button type="button" class="tk-rerun" onclick="tkRerun(%s)">同参数重跑</button>`, jsString(view.ID))
	}
	if acts != "" {
		fmt.Fprintf(&b, `<p class="tk-actions">%s</p>`, acts)
	}

	// Metadata: only what this instance actually has (a task has no endpoint,
	// a service has no exit code).
	rows := [][2]string{
		{"实例", view.ID},
		{"工具", view.Tool},
		{"类型", view.Kind},
		{"后端", view.Backend},
		{"沙箱", view.Sandbox},
		{"资源限制", view.Limiter},
		{"开始", humanTime(view.StartedAt)},
		{"时长", view.Duration},
	}
	if view.Kind == "task" {
		rows = append(rows, [2]string{"退出码", fmt.Sprintf("%d", view.ExitCode)})
	}
	if view.Endpoint != "" {
		rows = append(rows, [2]string{"端点", view.Endpoint})
	}
	if view.RoutePath != "" {
		rows = append(rows, [2]string{"路由", view.RoutePath})
	}
	if view.Error != "" {
		rows = append(rows, [2]string{"错误", view.Error})
	}
	if view.BlockedReason != "" && !stateFinished(view.State) {
		rows = append(rows, [2]string{"等待原因", view.BlockedReason})
	}
	// Tool identity as it was at submit time (ADR-030): the version label is a
	// snapshot, not version control; the digest is the audit clue (ADR-028).
	if view.ToolVersion != "" {
		rows = append(rows, [2]string{"工具版本", view.ToolVersion})
	}
	if view.ToolDigest != "" {
		rows = append(rows, [2]string{"内容摘要", tool.ShortDigest(view.ToolDigest)})
	}
	b.WriteString(`<div class="tk-card tk-meta"><dl>`)
	for _, r := range rows {
		b.WriteString(`<dt>` + esc(r[0]) + `</dt><dd>` + esc(r[1]) + `</dd>`)
	}
	if len(view.Tags) > 0 {
		keys := make([]string, 0, len(view.Tags))
		for k := range view.Tags {
			keys = append(keys, k)
		}
		sortStrings(keys)
		for _, k := range keys {
			b.WriteString(`<dt>` + esc(k) + `</dt><dd>` + esc(view.Tags[k]) + `</dd>`)
		}
	}
	b.WriteString(`</dl></div>`)

	// Submission params (ADR-030): what this run was asked to do, from the
	// platform record, redacted for display. "What ran with what params" is
	// the reproducibility promise; it belongs on the page, not only in audit.
	b.WriteString(`<h2>提交参数</h2>`)
	if view.Params == nil {
		b.WriteString(`<p class="muted">未记录（此实例提交于参数入记录之前）。重跑请回工具表单重新填写。</p>`)
	} else if len(view.Params) == 0 {
		b.WriteString(`<p class="muted">该提交没有参数。</p>`)
	} else {
		keys := make([]string, 0, len(view.Params))
		for k := range view.Params {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteString(`<div class="tk-card"><table class="tk-table"><thead><tr><th>参数</th><th>值</th></tr></thead><tbody>`)
		for _, k := range keys {
			fmt.Fprintf(&b, `<tr><td class="mono">%s</td><td class="mono">%s</td></tr>`, esc(k), esc(view.Params[k]))
		}
		b.WriteString(`</tbody></table></div>`)
		b.WriteString(`<p class="muted tk-note">敏感值已脱敏（***）；重跑由服务端读原始记录，不使用本页显示值。</p>`)
	}

	// Artifacts: the point of running anything. A sandbox path the viewer can
	// open gets a link; the rest still gets its path, because an agent or a
	// human may need to copy it.
	if len(artifacts) > 0 {
		b.WriteString(`<h2 id="artifacts">产物</h2><div class="tk-card"><table class="tk-table"><thead><tr>
  <th>路径</th><th>状态</th><th>大小</th><th></th></tr></thead><tbody>`)
		for _, a := range artifacts {
			status := `<span class="tk-tag ok">存在</span>`
			switch {
			case !a.Exists:
				note := a.Note
				if note == "" {
					note = "未找到"
				}
				status = `<span class="tk-tag bad">` + esc(note) + `</span>`
			case a.IsDir:
				status = fmt.Sprintf(`<span class="tk-tag ok">目录（%d 项）</span>`, a.Entries)
			}
			size := "—"
			if a.Exists && !a.IsDir {
				size = humanBytes(a.Size)
			}
			link := ""
			if a.Exists && a.Addr != "" {
				link = fmt.Sprintf(`<a href="/view?src=%s">预览</a>`, url.QueryEscape(a.Addr))
				if !a.IsDir {
					link += fmt.Sprintf(` · <a href="/api/resources/raw?src=%s&amp;download=1">下载</a>`, url.QueryEscape(a.Addr))
				}
			}
			fmt.Fprintf(&b, `<tr><td class="mono">%s</td><td>%s</td><td class="mono">%s</td><td>%s</td></tr>`,
				esc(a.Path), status, esc(size), link)
		}
		b.WriteString(`</tbody></table></div>`)
	} else {
		b.WriteString(`<h2 id="artifacts">产物</h2><p class="muted">这个提交没有声明产物。</p>`)
	}

	// The log panel. The tail is rendered here so the page is useful without
	// JavaScript; the script replaces it with the live stream when it can.
	b.WriteString(`<h2>日志</h2>`)
	b.WriteString(logSearchForm(view.ID, filter, search))
	b.WriteString(`<div class="tk-card tk-log">`)
	rawHref := "/api/jobs/" + url.PathEscape(view.ID) + "/logs" + logQuerySuffix(filter)
	fmt.Fprintf(&b, `<div class="tk-log-head">
  <span class="tk-live" id="live-ind">● 实时</span>
  <a href="%s" id="full-tail" data-raw="%s" target="_blank" rel="noopener noreferrer">完整尾部</a>
  <a href="/api/jobs/%s/logs?download=1">下载日志</a>
  <label class="tk-auto"><input type="checkbox" id="autoscroll" checked> 自动滚动</label>
</div>`, esc(rawHref), esc(rawHref), esc(url.PathEscape(view.ID)))
	if strings.TrimSpace(logTail) == "" {
		empty := "（暂无输出）"
		if !filter.IsZero() {
			empty = "（没有匹配的行）"
		}
		b.WriteString(`<pre class="tk-log-pre" id="log">` + empty + `</pre>`)
	} else {
		b.WriteString(`<pre class="tk-log-pre" id="log">` + esc(logTail) + `</pre>`)
	}
	b.WriteString(`</div>`)
	note := "上面的日志是打开本页时的最后 200 行；实时跟随需要 JavaScript。"
	if !filter.IsZero() {
		note = "上面的日志是最后 200 行中匹配的行；实时跟随总是显示全部新输出（不重复应用筛选）。"
	}
	b.WriteString(`<noscript><p class="muted tk-empty">` + note + `</p></noscript>`)
	b.WriteString(`</main>`)

	// A filtered view does not follow: appending unfiltered lines would make
	// the panel contradict its own heading, and re-implementing the filter in
	// the client would give the platform two rules for one question.
	boot := marshalScriptJSON(map[string]any{
		"id":       view.ID,
		"states":   taskStates,
		"filtered": !filter.IsZero(),
		"name":     name,
		"site":     siteTitle,
	})
	script := `<script>window.__SRCOS_TASK__ = ` + boot + `;</script><script>` + taskLogScript + `</script>`
	return PageShell(siteTitle, name, b.String()+script)
}

// selectOptions renders a <select>'s options. values and labels run in
// parallel; an empty or missing label falls back to the value.
func selectOptions(values, labels []string, selected string) string {
	var b strings.Builder
	for i, v := range values {
		label := v
		if i < len(labels) && labels[i] != "" {
			label = labels[i]
		}
		sel := ""
		if v == selected {
			sel = " selected"
		}
		fmt.Fprintf(&b, `<option value="%s"%s>%s</option>`, esc(v), sel, esc(label))
	}
	return b.String()
}

// stateFinished reports whether a state is terminal. It mirrors
// runtime.State.Terminal, kept here because the page counts "unfinished" for a
// sentence and importing the runtime for that would be a wider dependency than
// the fact is worth.
func stateFinished(state string) bool {
	switch state {
	case "succeeded", "failed", "stopped":
		return true
	}
	return false
}

func humanTime(rfc3339 string) string {
	if rfc3339 == "" {
		return "—"
	}
	t, err := time.Parse(time.RFC3339, rfc3339)
	if err != nil {
		return rfc3339
	}
	return t.Local().Format("2006-01-02 15:04:05")
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// taskLogScript is the live-log client. It is deliberately small: connect, append
// `line` events, follow `state`/`end`, and stop. Everything it needs to know
// about the vocabulary arrives in __SRCOS_TASK__.
const taskLogScript = `
(function () {
  var boot = window.__SRCOS_TASK__ || {};
  var pre = document.getElementById('log');
  var ind = document.getElementById('live-ind');
  var auto = document.getElementById('autoscroll');
  var tag = document.getElementById('state-tag');

  // The stop button must work whether or not the log panel streamed, so it is
  // installed before the early return below.
  window.tkStop = function (id) {
    if (!confirm('停止这个实例？')) return;
    fetch('/api/jobs/' + encodeURIComponent(id) + '/cancel', {
      method: 'POST', credentials: 'same-origin',
      headers: { 'Content-Type': 'application/json' }, body: '{}'
    }).then(function (r) {
      return r.json().then(function (b) { return { ok: r.ok, body: b }; });
    }).then(function (r) {
      if (!r.ok) throw new Error(r.body && r.body.error ? r.body.error : '停止失败');
      location.reload();
    }).catch(function (err) { alert('错误：' + (err.message || err)); });
  };

  // Rerun (ADR-030): the server reads the recorded params and resubmits through
  // the normal write path; on success go straight to the new instance.
  window.tkRerun = function (id) {
    if (!confirm('以相同参数重新提交一个任务？')) return;
    fetch('/api/jobs/' + encodeURIComponent(id) + '/rerun', {
      method: 'POST', credentials: 'same-origin',
      headers: { 'Content-Type': 'application/json' }, body: '{}'
    }).then(function (r) {
      return r.json().then(function (b) { return { ok: r.ok, body: b }; });
    }).then(function (r) {
      if (!r.ok) throw new Error(r.body && r.body.error ? r.body.error : '重跑失败');
      location.href = '/tasks/' + encodeURIComponent(r.body.instanceId);
    }).catch(function (err) { alert('错误：' + (err.message || err)); });
  };

  if (!pre) return;
  // A filtered page is a snapshot by design (see TaskPage).
  if (boot.filtered) {
    if (ind) ind.textContent = '● 筛选结果';
    return;
  }
  // Without EventSource (or without an id) the server-rendered tail stands.
  if (!boot.id || !window.EventSource) {
    if (ind) ind.textContent = '● 静态';
    return;
  }

  // A reconnect must not duplicate lines: the server replays the tail on every
  // connection, so the first line after an open replaces what is on screen.
  var reset = true;
  var es = new EventSource('/api/jobs/' + encodeURIComponent(boot.id) + '/logs?follow=1&tail=200');

  es.addEventListener('open', function () { reset = true; });
  es.addEventListener('line', function (ev) {
    if (reset) { pre.textContent = ''; reset = false; }
    pre.appendChild(document.createTextNode(ev.data + '\n'));
    if (!auto || auto.checked) pre.scrollTop = pre.scrollHeight;
  });
  // A terminal state also marks the tab title (notification plan §2.2): the
  // user watching this page knows "it finished" without reading the badge.
  // Without JS the server-rendered title stands.
  var lastState = '';
  // 'stopped' is ■ because it is usually the user's own cancel. An orphaned
  // service (stopped with an error) also gets ■: the detail page carries the
  // error, and teaching the tab title to distinguish "I stopped it" from "it
  // died" would mean shipping the error text to the client for a mark nobody
  // reads twice.
  function markDone(st) {
    var mark = { succeeded: '✓', failed: '✗', stopped: '■' }[st];
    if (mark) document.title = mark + ' ' + (boot.name || '') + ' — ' + (boot.site || 'SRCOS');
  }
  es.addEventListener('state', function (ev) {
    lastState = ev.data;
    var meta = (boot.states || {})[ev.data] || { label: ev.data, cls: '' };
    if (tag) { tag.textContent = meta.label; tag.className = 'tk-tag ' + (meta.cls || ''); }
    markDone(ev.data);
  });
  es.addEventListener('note', function (ev) {
    if (ind) ind.textContent = '● ' + ev.data;
  });
  es.addEventListener('end', function () {
    if (ind) ind.textContent = '● 日志结束';
    markDone(lastState);
    es.close();
  });
  es.addEventListener('error', function () {
    // EventSource retries on its own; say what the state is so the reader is
    // not left watching a silent panel.
    if (ind) ind.textContent = '● 连接中断（重试中）';
  });
})();`

// tasksCSS styles the task pages. Injected with the markup that uses it, the
// same way the resource viewer does.
const tasksCSS = `<style>
.tk h1 { font-size: 20px; margin: 0 0 6px; }
.tk h2 { font-size: 15px; margin: 26px 0 8px; }
.tk .crumb { font-size: 13px; }
.tk .crumb a { color: var(--accent); text-decoration: none; }
.tk .crumb a:hover { text-decoration: underline; }
.tk-filter { display: flex; gap: 12px; align-items: flex-end; flex-wrap: wrap; margin: 14px 0 18px; }
.tk-filter label { font-size: 12px; color: var(--text-muted); display: grid; gap: 4px; }
.tk-filter select { height: 34px; padding: 0 10px; border-radius: var(--r-chip); border: 1px solid var(--border); background: var(--bg); color: var(--text); font-size: 13px; }
.tk-filter button { height: 34px; padding: 0 16px; border-radius: var(--r-pill); border: 1px solid var(--border); background: var(--bg-panel); color: var(--text); font-size: 13px; cursor: pointer; }
.tk-filter button:hover { background: var(--hover); }
.tk-filter a { font-size: 13px; color: var(--accent); text-decoration: none; padding-bottom: 8px; }
.tk-card { background: var(--bg-panel); border: 1px solid var(--border); border-radius: var(--r-card); overflow: hidden; box-shadow: var(--sh-card); }
.tk-table { width: 100%; border-collapse: collapse; font-size: 13px; }
.tk-table th { text-align: left; font-weight: 600; color: var(--text-muted); font-size: 11.5px; text-transform: uppercase; letter-spacing: .04em; padding: 10px 14px; border-bottom: 1px solid var(--border); white-space: nowrap; }
.tk-table td { padding: 9px 14px; border-bottom: 1px solid var(--border); vertical-align: middle; }
.tk-table tr:last-child td { border-bottom: none; }
.tk-table tbody tr:hover td { background: var(--hover); }
.tk-table a { color: var(--accent); text-decoration: none; }
.tk-table a:hover { text-decoration: underline; }
.mono { font-family: var(--mono); font-size: 12px; }
.tk-tag { display: inline-block; padding: 2px 9px; border-radius: var(--r-pill); font-size: 11.5px; font-weight: 600; border: 1px solid var(--border); color: var(--text-muted); white-space: nowrap; }
.tk-tag.ok { color: #1a7f37; border-color: color-mix(in srgb, #1a7f37 35%, transparent); background: color-mix(in srgb, #1a7f37 10%, transparent); }
.tk-tag.bad { color: var(--danger); border-color: color-mix(in srgb, var(--danger) 35%, transparent); background: color-mix(in srgb, var(--danger) 10%, transparent); }
.tk-tag.warn { color: #9a6700; border-color: color-mix(in srgb, #9a6700 35%, transparent); background: color-mix(in srgb, #9a6700 10%, transparent); }
.tk-tag.live { color: var(--accent); border-color: color-mix(in srgb, var(--accent) 35%, transparent); background: var(--accent-bg); }
.dark .tk-tag.ok { color: #4cc46a; }
.dark .tk-tag.warn { color: #e3b341; }
.tk-actions { display: flex; gap: 12px; align-items: center; margin: 10px 0 4px; }
.tk-actions a { font-size: 13px; color: var(--accent); text-decoration: none; }
.tk-actions a:hover { text-decoration: underline; }
.tk-stop { padding: 5px 16px; border-radius: var(--r-pill); border: 1px solid color-mix(in srgb, var(--danger) 40%, transparent); background: transparent; color: var(--danger); font-size: 12.5px; cursor: pointer; }
.tk-stop:hover { background: color-mix(in srgb, var(--danger) 10%, transparent); }
.tk-rerun { padding: 5px 16px; border-radius: var(--r-pill); border: 1px solid color-mix(in srgb, var(--accent) 40%, transparent); background: transparent; color: var(--accent); font-size: 12.5px; cursor: pointer; }
.tk-rerun:hover { background: var(--accent-bg); }
.tk-note { font-size: 12px; margin-top: 8px; }
.tk-logsearch { display: flex; gap: 8px; align-items: center; flex-wrap: wrap; margin: 0 0 10px; }
.tk-logsearch input[type=text] { flex: 1; min-width: 220px; max-width: 420px; padding: 8px 12px; border-radius: var(--r-pill); border: 1px solid var(--border); background: var(--bg-panel); color: var(--text); font-size: 13.5px; }
.tk-logsearch button { padding: 8px 16px; border-radius: var(--r-pill); border: 1px solid var(--border); background: var(--bg-panel); color: var(--text); font-size: 13px; cursor: pointer; }
.tk-logsearch button:hover { background: var(--hover); }
.tk-logsearch a { font-size: 13px; color: var(--accent); text-decoration: none; }
.tk-check { font-size: 12.5px; color: var(--text-muted); display: inline-flex; align-items: center; gap: 5px; }
.tk-logcount { font-size: 12.5px; margin: 0 0 10px; }
.tk-meta dl { display: grid; grid-template-columns: max-content 1fr; gap: 6px 18px; margin: 0; padding: 14px 18px; font-size: 13px; }
.tk-meta dt { color: var(--text-muted); }
.tk-meta dd { margin: 0; font-family: var(--mono); font-size: 12.5px; word-break: break-all; }
.tk-empty { margin-top: 14px; }
.tk-log-head { display: flex; gap: 16px; align-items: center; padding: 10px 14px; border-bottom: 1px solid var(--border); font-size: 12.5px; }
.tk-log-head a { color: var(--accent); text-decoration: none; }
.tk-log-head a:hover { text-decoration: underline; }
.tk-auto { margin-left: auto; display: flex; align-items: center; gap: 6px; color: var(--text-muted); }
.tk-live { color: var(--accent); }
.tk-log-pre { margin: 0; padding: 12px 16px; max-height: 62vh; overflow: auto; background: transparent; font-family: var(--mono); font-size: 12.5px; line-height: 1.55; white-space: pre-wrap; word-break: break-all; }
</style>`

// logQuerySuffix rebuilds the query string a filtered tail was produced with, so
// "完整尾部" opens the same view the page shows.
func logQuerySuffix(f inspect.LogFilter) string {
	q := url.Values{}
	if s := strings.TrimSpace(f.Query); s != "" {
		q.Set("q", s)
	}
	if f.ErrorsOnly {
		q.Set("errors", "1")
	}
	if len(q) == 0 {
		return ""
	}
	return "?" + q.Encode()
}

// logSearchForm is the server-rendered log filter: a GET form, so the result is
// a shareable URL and works without JavaScript.
func logSearchForm(id string, f inspect.LogFilter, res *inspect.LogSearchResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, `<form class="tk-logsearch" method="GET" action="/tasks/%s#log">`, esc(url.PathEscape(id)))
	fmt.Fprintf(&b, `<input type="text" name="q" value="%s" placeholder="搜索日志（子串，不区分大小写）">`, esc(f.Query))
	fmt.Fprintf(&b, `<label class="tk-check"><input type="checkbox" name="errors" value="1"%s> 只看出错行</label>`,
		ternaryBool(f.ErrorsOnly, ` checked`, ""))
	b.WriteString(`<button type="submit">筛选</button>`)
	if !f.IsZero() {
		fmt.Fprintf(&b, `<a href="/tasks/%s#log">清除</a>`, esc(url.PathEscape(id)))
	}
	b.WriteString(`</form>`)
	if !f.IsZero() && res != nil {
		scope := "最后 200 行"
		if res.Truncated {
			scope = "已截断的尾部"
		}
		fmt.Fprintf(&b, `<p class="muted tk-logcount">匹配 <strong>%d</strong> / %d 行（%s）。`, res.Matches, res.Total, scope)
		if f.ErrorsOnly {
			b.WriteString(`「出错行」= 含 error / failed / failure / traceback / exception / fatal / panic / cannot / denied 的行。`)
		}
		b.WriteString(`</p>`)
	}
	return b.String()
}

func ternaryBool(cond bool, a, b string) string {
	if cond {
		return a
	}
	return b
}
