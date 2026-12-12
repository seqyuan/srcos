package web

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"html"
	"net"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/seqyuan/srcos/internal/config"
	"github.com/seqyuan/srcos/internal/inspect"
)

//go:embed templates/base.css
var baseCSS string

//go:embed templates/login.html
var loginTpl string

//go:embed templates/dashboard.html
var dashboardTpl string

//go:embed templates/notfound.html
var notFoundTpl string

//go:embed templates/twofa.html
var twofaTpl string

//go:embed templates/twofa_setup.html
var twofaSetupTpl string

//go:embed templates/service_status.html
var serviceStatusTpl string

//go:embed templates/admin.html
var adminTpl string

//go:embed templates/script.js
var dashboardScript string

// PathPickerJS is the srcos-path-picker primitive control.
//
// It is served as a standalone asset rather than inlined into a page because a
// tool's own UI must be able to load it too: one script tag and one element,
// no build step, no framework (AGENTS.md: 平台只提供原语控件).
//
//go:embed templates/srcos-path-picker.js
var PathPickerJS string

var faviconSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32">
  <rect width="32" height="32" rx="6" fill="#3b6ef5"/>
  <path d="M8 10h6v12H8zm10 0h6v8h-6z" fill="#fff" opacity="0.9"/>
  <circle cx="23" cy="22" r="3" fill="#7aa0ff"/>
</svg>`

func PageShell(siteTitle, title, body string) string {
	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="zh-CN">
<head>
  <meta charset="UTF-8">
  <meta name="viewport" content="width=device-width, initial-scale=1.0">
  <title>%s — %s</title>
  <style>%s</style>
</head>
<body>
%s
<script>%s</script>
</body>
</html>`, esc(title), esc(siteTitle), baseCSS, body, themeScript)
}

const themeScript = `
(function() {
  var key = 'srcos-theme';
  function apply(t) {
    document.documentElement.classList.toggle('dark', t === 'dark');
    var btn = document.getElementById('theme-toggle');
    if (btn) btn.textContent = t === 'dark' ? '☀️' : '🌙';
  }
  var saved = localStorage.getItem(key);
  if (saved === 'dark' || saved === 'light') apply(saved);
  else apply(window.matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light');
  window.toggleTheme = function() {
    var next = document.documentElement.classList.contains('dark') ? 'light' : 'dark';
    localStorage.setItem(key, next);
    apply(next);
  };
})();`

func esc(s string) string {
	return html.EscapeString(s)
}

// jsString renders s as a JavaScript string literal that is also safe inside a
// double-quoted HTML attribute.
//
// HTML-escaping alone is not enough for an inline handler: the browser decodes
// &#39; back to a quote before compiling the handler, so a value containing a
// quote escapes the JavaScript string. json.Marshal handles quotes, backslashes,
// control characters and line separators; html.EscapeString keeps the attribute
// itself well-formed (the browser decodes it back to the JSON literal).
//
// Use it as the whole argument: onclick="f(%s)".
func jsString(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		return `""`
	}
	return html.EscapeString(string(b))
}

func LoginPage(siteTitle, errorMsg, next string) string {
	errBlock := ""
	if errorMsg != "" {
		errBlock = fmt.Sprintf(`<p class="error">%s</p>`, esc(errorMsg))
	}
	body := fmt.Sprintf(loginTpl, esc(siteTitle), errBlock, esc(next))
	return PageShell(siteTitle, "登录", body)
}

// DashboardPlatform aggregates the platform's own facts for the home page
// (UI review P0-2, borrowing Open OnDemand's unified home): the caller's live
// service instances, recent tasks, and granted tools. It is a new block ABOVE
// the manual-forward card grid, never merged into it: config cards and
// platform instances are two different things (plan §0.5), and the drag grid
// only owns the cards.
type DashboardPlatform struct {
	Services []inspect.InstanceView // live (non-terminal) service instances
	Recent   []inspect.InstanceView // newest tasks, any state, capped
	Tools    []DashboardTool        // granted tools, quick links
}

// DashboardTool is one quick-link chip in the home page's tool row.
type DashboardTool struct {
	ID   string
	Name string
	Kind string
}

// CardState carries the manual-forward cards' liveness (P1-3), keyed by
// "host:port" — the card renderer looks up its own endpoint. The value is
// "up" | "down" | "unknown"; unknown is a real answer (a host we did not or
// could not check), not a euphemism for down.
type CardState map[string]string

func DashboardPage(siteTitle, username string, services []config.ServiceConfig, writable, twoFAEnabled, admin bool, platform DashboardPlatform, cards CardState) string {
	grouped := config.GroupServicesByCategory(services)
	bootJSON := marshalScriptJSON(dashboardBoot{
		Username: username,
		Services: services,
		Writable: writable,
	})

	categoriesHTML := renderCategories(grouped, username, writable, cards)
	if categoriesHTML == "" {
		// The primary CTA is the tool platform, not the legacy forwarder
		// (plan D4): a new user's first step is running a tool, not adding a
		// port forward.
		categoriesHTML = `<p class="empty">暂无手工转发。去 <a href="/tools">工具目录</a> 跑第一个任务，或点顶部 + 添加转发。</p>`
	}

	platformHTML := renderPlatform(platform)

	hintText := ""
	readOnlyClass := ""
	if writable {
		hintText = "去工具目录跑任务；下方卡片是手工转发，拖动可排序，点 + 添加。"
	} else {
		hintText = "当前配置不可由网关写入。请执行 <code>srcos passwd</code> 修复权限。"
		readOnlyClass = " read-only"
	}

	// Two-factor status + management link (hint text is rendered as HTML).
	if twoFAEnabled {
		hintText += ` 两步验证已开启 · <a href="/2fa/setup">管理</a>`
	} else {
		hintText += ` 两步验证未开启 · <a href="/2fa/setup">开启</a>`
	}

	// The console link is rendered only for admins: the page itself redirects
	// non-admins, but a link nobody can follow is just noise.
	adminLink := ""
	if admin {
		adminLink = `<a class="admin-link" href="/admin">管理</a>`
	}
	// Every user gets their tasks and their files: both are their own data, and
	// a page no one can find is a page that does not exist. (The `admin-link`
	// class is the header pill style, shared by all three.)
	navLinks := `<a class="admin-link" href="/tasks">任务</a>` +
		`<a class="admin-link" href="/view">资源</a>` +
		`<a class="admin-link" href="/tokens">令牌</a>` + adminLink

	body := fmt.Sprintf(dashboardTpl,
		esc(siteTitle),
		navLinks,
		readOnlyClass,
		hintText,
		platformHTML,
		categoriesHTML,
		bootJSON,
		dashboardScript,
	)
	return PageShell(siteTitle, "仪表盘", body)
}

// renderPlatform renders the home page's platform blocks. Everything here is
// server-rendered (no JS needed to read it); the only script is the stop
// button's fetch, the same shape the task page uses. Sections with no content
// are omitted rather than shown empty.
func renderPlatform(p DashboardPlatform) string {
	var b strings.Builder
	if len(p.Services) > 0 {
		b.WriteString(`<section class="pf"><h2 class="pf-title">平台实例</h2><div class="pf-rows">`)
		for _, v := range p.Services {
			m := stateMeta(v.State)
			name := v.Name
			if name == "" {
				name = v.Tool
			}
			open := ""
			if v.RoutePath != "" && (v.State == "running" || v.State == "idle") {
				open = fmt.Sprintf(`<a class="pf-open" href="%s/">打开</a>`, esc(v.RoutePath))
			}
			fmt.Fprintf(&b, `<div class="pf-row"><span class="tk-tag %s">%s</span><span class="pf-name">%s</span><span class="pf-tool mono">%s</span>%s<a class="pf-detail" href="/tasks/%s">详情</a><button type="button" class="pf-stop" onclick="pfStop(%s)">停止</button></div>`,
				esc(m.Class), esc(m.Label), esc(name), esc(v.Tool), open,
				esc(url.PathEscape(v.ID)), jsString(v.ID))
		}
		b.WriteString(`</div></section>`)
	}
	if len(p.Recent) > 0 {
		b.WriteString(`<section class="pf"><h2 class="pf-title">最近任务</h2><div class="pf-rows">`)
		for _, v := range p.Recent {
			m := stateMeta(v.State)
			name := v.Name
			if name == "" {
				name = v.ID
			}
			fmt.Fprintf(&b, `<div class="pf-row"><span class="tk-tag %s">%s</span><a class="pf-name" href="/tasks/%s">%s</a><span class="pf-tool mono">%s</span><span class="pf-time">%s</span></div>`,
				esc(m.Class), esc(m.Label), esc(url.PathEscape(v.ID)), esc(name), esc(v.Tool), esc(humanTime(v.StartedAt)))
		}
		b.WriteString(`</div><p class="pf-more"><a href="/tasks">全部任务 →</a></p></section>`)
	}
	if len(p.Tools) > 0 {
		b.WriteString(`<section class="pf"><h2 class="pf-title">工具</h2><div class="pf-chips">`)
		for _, t := range p.Tools {
			fmt.Fprintf(&b, `<a class="pf-chip" href="/tools/%s">%s<span class="pf-kind">%s</span></a>`,
				esc(url.PathEscape(t.ID)), esc(t.Name), esc(t.Kind))
		}
		b.WriteString(`</div><p class="pf-more"><a href="/tools">工具目录 →</a></p></section>`)
	}
	if b.Len() == 0 {
		return ""
	}
	// The stop button's fetch: same shape as the task page's tkStop. Installed
	// only when a service row exists.
	script := `<script>
window.pfStop = function (id) {
  if (!confirm('停止这个实例？')) return;
  fetch('/api/jobs/' + encodeURIComponent(id) + '/cancel', {
    method: 'POST', credentials: 'same-origin',
    headers: { 'Content-Type': 'application/json' }, body: '{}'
  }).then(function (r) {
    if (!r.ok) return r.json().then(function (b) { throw new Error(b.error || '停止失败'); });
    location.reload();
  }).catch(function (err) { alert('错误：' + (err.message || err)); });
};
</script>`
	if len(p.Services) == 0 {
		script = ""
	}
	return b.String() + script
}

func NotFoundPage(siteTitle string) string {
	body := notFoundTpl
	return PageShell(siteTitle, "404", body)
}

// NoticePage is a small explanation with a way back.
//
// It is what a page shows when a read is refused or fails while the user is
// still allowed to be where they are: an unknown instance id, an ambiguous
// suffix, a store that is not configured on this host. A bare status code would
// be honest and useless.
func NoticePage(siteTitle, title, message, backHref, backLabel string) string {
	back := ""
	if backHref != "" {
		back = fmt.Sprintf(`<p><a href="%s">%s</a></p>`, esc(backHref), esc(backLabel))
	}
	body := fmt.Sprintf(`<main class="np">
  <h1>%s</h1>
  <p class="np-msg">%s</p>
  %s
</main>
<style>
.np { max-width: 560px; margin: 10vh auto; background: var(--bg-panel); border: 1px solid var(--border);
      border-radius: var(--r-card); padding: 28px; box-shadow: var(--sh-card); }
.np h1 { font-size: 18px; margin: 0 0 10px; }
.np-msg { color: var(--text-muted); font-size: 14px; line-height: 1.7; word-break: break-word; }
.np a { color: var(--accent); }
</style>`, esc(title), esc(message), back)
	return PageShell(siteTitle, title, body)
}

// ServiceStatus is what the gateway shows when a service instance is not (yet)
// serving: a progress page while it starts, and the reason once it is not
// running.
//
// It exists because a proxy request to a service that is still coming up would
// otherwise be a bare 404 or 502 — and "your notebook is starting, here is what
// it has printed so far" is the difference between a platform and a port
// forwarder.
type ServiceStatus struct {
	// User is the registered user the instance belongs to (the page's own path
	// is rebuilt from it).
	User      string
	Instance  string
	Tool      string
	State     string
	Error     string
	Endpoint  string
	StartedAt string
	// Log is the tail of the instance's log, already truncated.
	Log string
	// Retry, when positive, makes the page re-check itself in that many seconds.
	Retry int
}

// ServiceStatusPage renders the progress/failure page for a service instance.
func ServiceStatusPage(siteTitle string, st ServiceStatus) string {
	starting := st.Retry > 0
	icon := `<div class="ss-tip">⏳</div>`
	title := "服务启动中"
	sub := "正在拉起实例，页面会自动刷新"
	if !starting {
		icon = `<div class="ss-tip">⚠️</div>`
		title = "服务未在运行"
		sub = "这个实例当前没有在提供服务"
	}

	errBlock := ""
	if st.Error != "" {
		errBlock = fmt.Sprintf(`<div class="ss-err">%s</div>`, esc(st.Error))
	}

	rows := ""
	add := func(k, v string) {
		if v == "" {
			return
		}
		rows += fmt.Sprintf(`<div class="ss-key">%s</div><div class="ss-val">%s</div>`, esc(k), esc(v))
	}
	add("实例", st.Instance)
	add("工具", st.Tool)
	add("状态", st.State)
	add("端口", st.Endpoint)
	add("启动于", st.StartedAt)

	logBlock := ""
	if strings.TrimSpace(st.Log) != "" {
		logBlock = fmt.Sprintf(`<div class="ss-log-label">日志（末尾）</div><div class="ss-log">%s</div>`, esc(st.Log))
	}

	hint := "实例就绪后本页会自动变成服务本身。"
	if !starting {
		hint = fmt.Sprintf("重新启动：srcos svc start --tool %s；查看日志：srcos job logs %s", st.Tool, st.Instance)
	}

	body := fmt.Sprintf(serviceStatusTpl,
		icon, esc(title), esc(sub), errBlock, rows, logBlock,
		esc(st.SelfPath()), esc(st.Tool), esc(hint))
	if starting {
		body = fmt.Sprintf(`<meta http-equiv="refresh" content="%d">`+"\n", st.Retry) + body
	}
	return PageShell(siteTitle, title, body)
}

// SelfPath is the page's own URL: it is the proxy path of the instance, so a
// refresh re-enters the same resolution and becomes the service as soon as it
// is ready.
func (s ServiceStatus) SelfPath() string {
	return "/proxy/" + s.User + "/" + s.Tool + "/"
}

// TwoFAPage renders the second login step: enter the 6-digit TOTP code.
func TwoFAPage(siteTitle, errorMsg, next string) string {
	errBlock := ""
	if errorMsg != "" {
		errBlock = fmt.Sprintf(`<p class="error">%s</p>`, esc(errorMsg))
	}
	body := fmt.Sprintf(twofaTpl, errBlock, esc(next))
	return PageShell(siteTitle, "两步验证", body)
}

// TwoFASetupPage renders the enrollment page: QR code + secret + verify form.
// When 2FA is already enabled it also shows a disable form.
func TwoFASetupPage(siteTitle, errorMsg, secret string, enabled bool) string {
	errBlock := ""
	if errorMsg != "" {
		errBlock = fmt.Sprintf(`<p class="error">%s</p>`, esc(errorMsg))
	}
	disableBlock := ""
	if enabled {
		disableBlock = `<form method="POST" action="/2fa/disable"><button type="submit" class="cancel-link" style="border:none;background:none;cursor:pointer;margin:0 auto">关闭两步验证</button></form>`
	}
	body := fmt.Sprintf(twofaSetupTpl, errBlock, esc(secret), disableBlock)
	return PageShell(siteTitle, "设置两步验证", body)
}

func FaviconSVG() string {
	return faviconSVG
}

// dashboardBoot is the JSON object embedded as window.__SRCOS_BOOT__.
type dashboardBoot struct {
	Username string                 `json:"username"`
	Services []config.ServiceConfig `json:"services"`
	Writable bool                   `json:"writable"`
}

// marshalScriptJSON serializes v as JSON that is safe to inline inside a
// <script> element. json.Marshal escapes quotes/backslashes/control chars
// correctly, and the extra escaping of "<", ">", "&" and U+2028/U+2029
// prevents untrusted strings (service names, descriptions, categories) from
// closing the script tag or breaking older JS parsers.
func marshalScriptJSON(v interface{}) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	s := string(b)
	s = strings.ReplaceAll(s, "<", `\u003c`)
	s = strings.ReplaceAll(s, ">", `\u003e`)
	s = strings.ReplaceAll(s, "&", `\u0026`)
	s = strings.ReplaceAll(s, "\u2028", `\u2028`)
	s = strings.ReplaceAll(s, "\u2029", `\u2029`)
	return s
}

func renderCategories(groups []config.GroupedServices, username string, writable bool, cardStates CardState) string {
	if len(groups) == 0 {
		return ""
	}
	blocks := make([]string, 0, len(groups))
	for _, g := range groups {
		cardsHTML := make([]string, 0, len(g.Services))
		for _, s := range g.Services {
			cardsHTML = append(cardsHTML, renderCard(s, username, writable, cardStates))
		}
		blocks = append(blocks, fmt.Sprintf(`
    <section class="category-block" data-category="%s">
      <h2 class="category-title">%s</h2>
      <div class="card-grid" data-drop-zone>%s</div>
    </section>`, esc(g.Category), esc(g.Category), strings.Join(cardsHTML, "")))
	}
	return strings.Join(blocks, "")
}

func renderCard(s config.ServiceConfig, username string, writable bool, cards CardState) string {
	proxyURL := fmt.Sprintf("/proxy/%s%s/", username, s.Path)
	desc := ""
	if s.Description != "" {
		desc = fmt.Sprintf(`<p class="card-desc">%s</p>`, esc(s.Description))
	}
	wsBadge := ""
	if s.WebSocket {
		wsBadge = `<span class="badge ws">WebSocket</span>`
	}
	rateBadge := ""
	if s.BWLimit > 0 {
		rateBadge = fmt.Sprintf(`<span class="badge rate">限速 %s</span>`, fmtRate(s.BWLimit))
	}

	toolbar := ""
	if writable {
		toolbar = fmt.Sprintf(`<div class="card-toolbar">
        <span class="drag-handle" draggable="true" data-drag-handle="1" title="拖动排序">⋮⋮</span>
        <div class="card-actions">
          <button type="button" class="card-edit" data-edit-id="%s" title="编辑">✎</button>
          <button type="button" class="card-delete" data-delete-id="%s" title="删除">×</button>
        </div>
      </div>`, esc(s.ID), esc(s.ID))
	}

	firstChar := "?"
	// Decode the first rune, not the first byte: slicing s.Name[:1] on a
	// multi-byte name (Chinese, emoji) would yield invalid UTF-8.
	if r, size := utf8.DecodeRuneInString(s.Name); size > 0 && r != utf8.RuneError {
		firstChar = strings.ToUpper(string(r))
	}

	faviconHTML := renderFavicon(username, s.Path, firstChar)

	// Liveness dot (P1-3): a card is a pointer, so a resting card says nothing
	// about whether the backend is there. The title carries the distinction
	// between "down" and "unknown" — a host we refused to probe is not broken.
	dot := ""
	cardHost := s.Host
	if cardHost == "" {
		cardHost = "127.0.0.1"
	}
	endpoint := net.JoinHostPort(cardHost, strconv.Itoa(s.Port))
	if state, ok := cards[endpoint]; ok {
		label := map[string]string{"up": "可达", "down": "不可达", "unknown": "未探测到"}[state]
		if label == "" {
			label = state
		}
		dot = fmt.Sprintf(`<span class="card-dot %s" title="后端 %s：%s"></span>`, esc(state), esc(endpoint), esc(label))
	}

	return fmt.Sprintf(`
  <div class="service-card" data-id="%s" data-category="%s">
    %s
    <a class="card-link" href="%s" target="_blank" rel="noopener noreferrer">
      <div class="card-icon">%s</div>
      <div class="card-body">
        <h2>%s%s</h2>
        %s
        <div class="card-meta">
          <span class="endpoint">%s:%d</span>
          %s
          %s
        </div>
      </div>
    </a>
  </div>`,
		esc(s.ID),
		esc(ternary(s.Category != "", s.Category, "未分类")),
		toolbar,
		esc(proxyURL),
		faviconHTML,
		esc(s.Name),
		dot,
		desc,
		esc(s.Host), s.Port,
		wsBadge,
		rateBadge,
	)
}

// fmtRate renders a bytes-per-second cap in human-readable units.
func fmtRate(b int64) string {
	const (
		gb = int64(1) << 30
		mb = int64(1) << 20
		kb = int64(1) << 10
	)
	switch {
	case b >= gb:
		return fmt.Sprintf("%.1f GB/s", float64(b)/float64(gb))
	case b >= mb:
		return fmt.Sprintf("%.1f MB/s", float64(b)/float64(mb))
	case b >= kb:
		return fmt.Sprintf("%d KB/s", b/kb)
	default:
		return fmt.Sprintf("%d B/s", b)
	}
}

// faviconOnError advances through the candidate favicon URLs (data-favs,
// space-separated) until one loads; when exhausted it hides the <img> and
// reveals the first-letter block (its next sibling).
const faviconOnError = "var e=this,l=e.getAttribute('data-favs').split(' '),i=+(e.getAttribute('data-fav-idx')||0)+1;if(i<l.length){e.setAttribute('data-fav-idx',i);e.src=l[i];}else{e.style.display='none';e.nextElementSibling.style.display='flex';}"

// renderFavicon builds the card icon: it tries the most common favicon
// locations in turn (favicon.ico, favicon.svg, favicon.png, and the
// -32x32/-16x16 PNG variants used by static-site generators) before falling
// back to the colored first-letter block. This covers modern apps that serve
// /favicon.svg or sized PNGs instead of the legacy .ico.
func renderFavicon(username, servicePath, firstChar string) string {
	base := fmt.Sprintf("/proxy/%s%s", username, servicePath)
	favs := []string{
		base + "/favicon.ico",
		base + "/favicon.svg",
		base + "/favicon.png",
		base + "/favicon-32x32.png",
		base + "/favicon-16x16.png",
	}
	return fmt.Sprintf(`<img src="%s" data-favs="%s" data-fav-idx="0" onerror="%s" alt=""><span class="card-letter" data-letter="%s">%s</span>`,
		esc(favs[0]), esc(strings.Join(favs, " ")), faviconOnError, esc(firstChar), firstChar)
}

func ternary(cond bool, a, b string) string {
	if cond {
		return a
	}
	return b
}
