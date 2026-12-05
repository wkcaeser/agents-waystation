package portal

import (
	"html/template"
	"strings"
)

var templateFuncs = template.FuncMap{
	"stateLabel": func(state string) string {
		switch state {
		case "ready":
			return "可用"
		case "read_only":
			return "只读"
		case "unavailable":
			return "不可用"
		case "offline":
			return "离线"
		case "starting":
			return "启动中"
		case "version_mismatch":
			return "版本不兼容"
		}
		return state
	},
	"hostKind": func(kind string) string {
		switch kind {
		case "desktop":
			return "桌面"
		case "server":
			return "服务器"
		}
		return kind
	},
	"joinCaps": func(caps []string) string { return strings.Join(caps, ", ") },
}

const styleBlock = `
:root{color-scheme:light dark;--bg:#f5f4f0;--panel:#ffffff;--ink:#1c1b19;--muted:#6b675f;--line:#ddd8cd;--accent:#1d4ed8;--ok:#15803d;--warn:#b45309;--bad:#b91c1c}
@media (prefers-color-scheme:dark){:root{--bg:#161513;--panel:#201f1c;--ink:#f2efe8;--muted:#a8a296;--line:#3a3731;--accent:#8ab4ff;--ok:#4ade80;--warn:#fbbf24;--bad:#f87171}}
*{box-sizing:border-box}
html,body{margin:0;padding:0}
body{background:var(--bg);color:var(--ink);font:16px/1.55 system-ui,-apple-system,"Segoe UI","Noto Sans SC",sans-serif;min-height:100vh}
a{color:var(--accent)}
a:focus-visible,button:focus-visible,input:focus-visible{outline:3px solid var(--accent);outline-offset:2px;border-radius:6px}
.wrap{max-width:880px;margin:0 auto;padding:24px 16px 64px}
.top{display:flex;flex-wrap:wrap;gap:12px;align-items:center;justify-content:space-between;margin-bottom:24px}
.brand{font-weight:700;letter-spacing:.02em}
.brand small{color:var(--muted);font-weight:400;margin-left:8px}
.who{color:var(--muted);font-size:14px;overflow-wrap:anywhere}
.card{background:var(--panel);border:1px solid var(--line);border-radius:14px;padding:18px;margin:0 0 14px}
.host-head{display:flex;flex-wrap:wrap;gap:10px;align-items:center;justify-content:space-between}
.host-name{font-weight:650;font-size:18px;overflow-wrap:anywhere}
.dot{display:inline-block;width:10px;height:10px;border-radius:50%;margin-right:6px;background:var(--muted)}
.dot.on{background:var(--ok)}.dot.off{background:var(--bad)}
.meta{color:var(--muted);font-size:13px;margin-top:2px;overflow-wrap:anywhere}
.chips{display:flex;flex-wrap:wrap;gap:8px;margin-top:12px;padding:0;list-style:none}
.chip{border:1px solid var(--line);border-radius:999px;padding:4px 10px;font-size:13px;color:var(--muted)}
.chip.ready{color:var(--ok);border-color:currentColor}.chip.read_only{color:var(--warn);border-color:currentColor}.chip.unavailable,.chip.offline{color:var(--bad);border-color:currentColor}
.open{display:inline-block;margin-top:14px;padding:10px 18px;border-radius:10px;background:var(--accent);color:var(--bg);text-decoration:none;font-weight:650}
.open[aria-disabled="true"]{background:var(--line);color:var(--muted);pointer-events:none}
.open:focus-visible{outline-color:var(--ink)}
.empty{text-align:center;padding:36px 18px}
.empty h2{margin:8px 0}
.empty p{color:var(--muted);margin:6px 0}
kbd{font:inherit;border:1px solid var(--line);border-radius:6px;padding:1px 6px}
form.login{max-width:380px;margin:8vh auto 0}
label{display:block;font-size:14px;color:var(--muted);margin:14px 0 6px}
input{width:100%;padding:11px 12px;border:1px solid var(--line);border-radius:10px;background:var(--panel);color:var(--ink);font-size:16px}
button.primary{width:100%;margin-top:20px;padding:12px;border:0;border-radius:10px;background:var(--accent);color:var(--bg);font-size:16px;font-weight:650;cursor:pointer}
a.google{display:flex;align-items:center;justify-content:center;gap:8px;width:100%;margin-top:12px;padding:11px 12px;border:1px solid var(--line);border-radius:10px;background:var(--panel);color:var(--ink);font-size:15px;font-weight:550;text-decoration:none;box-sizing:border-box}
a.google:hover{background:var(--bg)}
a.google svg{width:18px;height:18px;flex:none}
.login-divider{display:flex;align-items:center;gap:10px;color:var(--muted);font-size:12px;margin-top:16px}
.login-divider:before,.login-divider:after{content:"";flex:1;height:1px;background:var(--line)}
.login-hint{color:var(--muted);font-size:12px;margin-top:10px;text-align:center}
.error{color:var(--bad);font-size:14px;margin-top:12px}
.actions{display:flex;flex-wrap:wrap;gap:14px;margin-top:18px}
.err-code{color:var(--muted);font-size:13px;letter-spacing:.08em;text-transform:uppercase}
h1{font-size:22px;margin:6px 0 10px;overflow-wrap:anywhere}
@media (max-width:480px){.wrap{padding:16px 12px 48px}.card{padding:14px}.open{width:100%;text-align:center;padding:12px 16px}}
`

var indexTemplate = template.Must(template.New("index").Funcs(templateFuncs).Parse(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Waystation · 宿主</title><style>` + styleBlock + `</style></head>
<body><main class="wrap">
<header class="top">
  <div class="brand">Waystation<small>宿主门户</small></div>
  <div>
    <span class="who">{{.Email}}</span>
    <form method="post" action="/portal/logout" style="display:inline;margin-left:12px"><button type="submit" style="background:none;border:0;color:var(--accent);cursor:pointer;font:inherit;padding:4px">退出登录</button></form>
  </div>
</header>
{{if .Hosts}}
  <h1 style="font-size:18px;color:var(--muted);font-weight:500">你的设备</h1>
  {{range .Hosts}}
  <section class="card" aria-label="{{.Name}}">
    <div class="host-head">
      <div>
        <div class="host-name"><span class="dot {{if .Online}}on{{else}}off{{end}}" aria-hidden="true"></span>{{.Name}}</div>
        <div class="meta">{{hostKind .Kind}}{{if .Platform}} · {{.Platform}}{{end}}{{if .LastSeen}} · 最近活跃 {{.LastSeen}}{{end}}</div>
      </div>
    </div>
    {{if .Agents}}
    <ul class="chips">
      {{range .Agents}}<li class="chip {{.State}}" title="{{if .Reason}}{{.Reason}}{{else}}能力：{{joinCaps .Capabilities}}{{end}}">{{.Harness}} · {{stateLabel .State}}{{if .Version}} · {{.Version}}{{end}}</li>{{end}}
    </ul>
    {{else}}<div class="meta">尚未上报 Agent 能力。</div>{{end}}
    <a class="open" href="/">打开工作台</a>
    {{if not .Online}}<div class="meta">工作机不在线</div>{{end}}
  </section>
  {{end}}
{{else}}
  <section class="card empty">
    <h2>还没有设备</h2>
    <p>在工作机上启动 Connector 并输入一次性配对码，设备就会出现在这里。</p>
    <p>还没有配对码？在已登录的 Web 客户端里生成 <kbd>pairing code</kbd>。</p>
  </section>
{{end}}
</main></body></html>`))

var loginTemplate = template.Must(template.New("login").Funcs(templateFuncs).Parse(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Waystation · 登录</title><style>` + styleBlock + `</style></head>
<body><main class="wrap">
<header class="top"><div class="brand">Waystation<small>宿主门户</small></div></header>
{{if .LoggedIn}}
<section class="card empty"><h2>你已经登录</h2><p>可以继续进入工作台。</p><div class="actions"><a class="open" href="{{.Next}}">继续</a></div></section>
{{else}}
<form class="card login" method="post" action="/portal/login">
  <h1>登录 Waystation</h1>
  <p class="meta">使用你的邮箱和密码进入设备宿主。</p>
  {{if .GoogleLinkEmail}}
  <p class="meta" data-google-link-hint="true">你正在绑定 Google 账号 <strong>{{.GoogleLinkEmail}}</strong>。请先用这个邮箱对应的 Waystation 账号密码登录，登录后会回到确认页完成绑定。</p>
  {{end}}
  {{if .Error}}<div class="error" role="alert">{{.Error}}</div>{{end}}
  <input type="hidden" name="next" value="{{.Next}}">
  <label for="email">邮箱</label>
  <input id="email" name="email" type="email" autocomplete="email" required value="{{.Email}}">
  <label for="password">密码</label>
  <input id="password" name="password" type="password" autocomplete="current-password" required>
  <button class="primary" type="submit">登录</button>
  {{if .GoogleEnabled}}
  <div class="login-divider">或</div>
  <a class="google" href="/api/v1/auth/google/start">
    <svg viewBox="0 0 48 48" aria-hidden="true"><path fill="#EA4335" d="M24 9.5c3.54 0 6.71 1.22 9.21 3.6l6.85-6.85C35.9 2.38 30.47 0 24 0 14.62 0 6.51 5.38 2.56 13.22l7.98 6.19C12.43 13.72 17.74 9.5 24 9.5z"/><path fill="#4285F4" d="M46.98 24.55c0-1.57-.15-3.09-.38-4.55H24v9.02h12.94c-.58 2.96-2.26 5.48-4.78 7.18l7.73 6c4.51-4.18 7.09-10.36 7.09-17.65z"/><path fill="#FBBC05" d="M10.53 28.59c-.48-1.45-.76-2.99-.76-4.59s.27-3.14.76-4.59l-7.98-6.19C.92 16.46 0 20.12 0 24c0 3.88.92 7.54 2.56 10.78l7.97-6.19z"/><path fill="#34A853" d="M24 48c6.48 0 11.93-2.13 15.89-5.81l-7.73-6c-2.15 1.45-4.92 2.3-8.16 2.3-6.26 0-11.57-4.22-13.47-9.91l-7.98 6.19C6.51 42.62 14.62 48 24 48z"/></svg>
    使用 Google 账号登录 / 注册
  </a>
  <p class="login-hint">首次使用 Google 登录会自动创建账号。</p>
  {{end}}
  <p class="login-hint">还没有账号？<a href="/register?next={{.Next}}">用邮箱注册</a></p>
</form>
{{end}}
</main></body></html>`))

var registerTemplate = template.Must(template.New("register").Funcs(templateFuncs).Parse(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Waystation · 注册</title><style>` + styleBlock + `</style></head>
<body><main class="wrap">
<header class="top"><div class="brand">Waystation<small>宿主门户</small></div></header>
{{if .LoggedIn}}
<section class="card empty"><h2>你已经登录</h2><p>可以继续进入工作台。</p><div class="actions"><a class="open" href="{{.Next}}">继续</a></div></section>
{{else}}
<form class="card login" method="post" action="/portal/register">
  <h1>注册 Waystation</h1>
  <p class="meta">用邮箱创建账号；登录后在工作机启动 Connector 并配对。</p>
  {{if .InviteOnly}}<p class="meta">本服务器为邀请制：请填写管理员下发的注册码。</p>{{end}}
  {{if .Error}}<div class="error" role="alert">{{.Error}}</div>{{end}}
  <input type="hidden" name="next" value="{{.Next}}">
  {{if .InviteOnly}}
  <label for="code">注册码</label>
  <input id="code" name="code" type="text" autocomplete="one-time-code" spellcheck="false" required value="{{.Code}}">
  {{end}}
  <label for="name">显示名称（可选）</label>
  <input id="name" name="name" type="text" autocomplete="nickname" value="{{.Name}}">
  <label for="email">邮箱</label>
  <input id="email" name="email" type="email" autocomplete="email" required value="{{.Email}}">
  <label for="password">密码（至少 8 位）</label>
  <input id="password" name="password" type="password" autocomplete="new-password" minlength="8" required>
  <label for="confirm">确认密码</label>
  <input id="confirm" name="confirm" type="password" autocomplete="new-password" minlength="8" required>
  <button class="primary" type="submit">注册并登录</button>
  {{if .InviteOnly}}
  <p class="login-hint">邀请制期间暂不支持用 Google 创建新账号；已有 Google 账号可以直接登录。</p>
  {{else if .GoogleEnabled}}
  <div class="login-divider">或</div>
  <a class="google" href="/api/v1/auth/google/start">
    <svg viewBox="0 0 48 48" aria-hidden="true"><path fill="#EA4335" d="M24 9.5c3.54 0 6.71 1.22 9.21 3.6l6.85-6.85C35.9 2.38 30.47 0 24 0 14.62 0 6.51 5.38 2.56 13.22l7.98 6.19C12.43 13.72 17.74 9.5 24 9.5z"/><path fill="#4285F4" d="M46.98 24.55c0-1.57-.15-3.09-.38-4.55H24v9.02h12.94c-.58 2.96-2.26 5.48-4.78 7.18l7.73 6c4.51-4.18 7.09-10.36 7.09-17.65z"/><path fill="#FBBC05" d="M10.53 28.59c-.48-1.45-.76-2.99-.76-4.59s.27-3.14.76-4.59l-7.98-6.19C.92 16.46 0 20.12 0 24c0 3.88.92 7.54 2.56 10.78l7.97-6.19z"/><path fill="#34A853" d="M24 48c6.48 0 11.93-2.13 15.89-5.81l-7.73-6c-2.15 1.45-4.92 2.3-8.16 2.3-6.26 0-11.57-4.22-13.47-9.91l-7.98 6.19C6.51 42.62 14.62 48 24 48z"/></svg>
    使用 Google 账号注册 / 登录
  </a>
  {{end}}
  <p class="login-hint">已有账号？<a href="/login?next={{.Next}}">返回登录</a></p>
</form>
{{end}}
</main></body></html>`))

var errorTemplate = template.Must(template.New("error").Funcs(templateFuncs).Parse(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.Title}} · Waystation</title><style>` + styleBlock + `</style>
{{if .Retry}}<meta http-equiv="refresh" content="{{if eq .Code "host_starting"}}3{{else}}5{{end}}">{{end}}</head>
<body><main class="wrap">
<header class="top"><div class="brand">Waystation<small>宿主门户</small></div></header>
<section class="card">
  <div class="err-code">HTTP {{.Status}}{{if .Code}} · {{.Code}}{{end}}</div>
  <h1>{{.Title}}</h1>
  <p class="meta">{{.Message}}</p>
  <div class="actions">
    {{if .Login}}<a class="open" href="/login?next=/portal">去登录</a>{{end}}
    {{if .Retry}}<a class="open" href="{{.Path}}">重试</a>{{end}}
    <a class="open" href="/portal" style="background:transparent;color:var(--accent);border:1px solid var(--line)">返回宿主列表</a>
  </div>
</section>
</main></body></html>`))

var emailVerifiedTemplate = template.Must(template.New("email-verified").Funcs(templateFuncs).Parse(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.Title}} · Waystation</title><style>` + styleBlock + `</style></head>
<body><main class="wrap">
<header class="top"><div class="brand">Waystation<small>{{.Kicker}}</small></div></header>
<section class="card">
  <h1>{{.Title}}</h1>
  <p class="meta">{{.Message}}</p>
  <div class="actions"><a class="open" href="/">进入 Waystation</a></div>
</section>
</main></body></html>`))

var googleLinkTemplate = template.Must(template.New("google-link").Funcs(templateFuncs).Parse(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>绑定 Google 账号 · Waystation</title><style>` + styleBlock + `</style></head>
<body><main class="wrap">
<header class="top"><div class="brand">Waystation<small>Google 账号绑定</small></div></header>
<section class="card">
  <h1>确认绑定 Google 账号</h1>
  {{if .Expired}}
  <p class="meta">这次绑定请求已经过期或不存在。请重新用 Google 登录，再完成一次绑定。</p>
  {{if .Error}}<div class="error" role="alert">{{.Error}}</div>{{end}}
  <div class="actions"><a class="open" href="/login">返回登录</a></div>
  {{else}}
  <p class="meta">这个 Google 邮箱已经对应一个 Waystation 账号。确认后，以后可以直接用 Google 登录。</p>
  <p class="meta">Google 账号：<strong>{{.GoogleEmail}}</strong></p>
  <p class="meta">Waystation 账号：<strong>{{.AccountEmail}}</strong></p>
  {{if .Error}}<div class="error" role="alert">{{.Error}}</div>{{end}}
  <form method="post" action="/portal/google/link">
    <button class="primary" type="submit">确认绑定并继续</button>
  </form>
  <div class="login-hint">绑定的永远是当前登录的账号；不确定的话请先 <a href="/login">换成正确的账号</a>。</div>
  {{end}}
</section>
</main></body></html>`))
