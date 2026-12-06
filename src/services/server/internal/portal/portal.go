// Package portal renders the server-side Waystation entry page and error
// pages. It uses html/template only: no frontend framework, no build step, no
// inline scripts, so it works with a strict CSP and on a 375px viewport.
package portal

import (
	"context"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strings"
)

var (
	ErrRegistrationConflict = errors.New("email already registered")
	ErrRegistrationInvalid  = errors.New("invalid registration")
	// ErrRegistrationInviteRequired means the server only accepts sign-ups
	// that carry a registration code.
	ErrRegistrationInviteRequired = errors.New("registration requires an invite code")
	// ErrRegistrationCodeInvalid means the code is unknown, expired or used.
	ErrRegistrationCodeInvalid = errors.New("registration code is invalid")
	// ErrRegistrationClosed means the configured account cap is reached.
	ErrRegistrationClosed = errors.New("registration is closed")
)

// Principal is the logged-in Waystation user.
type Principal struct {
	UserID   string
	Email    string
	DeviceID string
}

// Agent is one harness on a host, in the capability-driven shape the server
// reports. State is ready / read_only / unavailable / offline.
type Agent struct {
	Harness      string
	State        string
	Version      string
	Reason       string
	Capabilities []string
}

// Host is one visible host with its agents. The managed DSH web state and the
// /h/ gateway that reported it are retired.
type Host struct {
	ID       string
	Name     string
	Kind     string
	Platform string
	Online   bool
	LastSeen string
	Agents   []Agent
}

// Backend is implemented by the Server package.
type Backend interface {
	// Session resolves the existing session cookie (refreshing it when
	// possible). The response writer is passed so refreshed cookies can be set.
	Session(w http.ResponseWriter, r *http.Request) (Principal, error)
	ListHosts(ctx context.Context, userID string) ([]Host, error)
	// Login verifies email+password, issues the existing auth cookies and
	// returns the sanitized redirect target.
	Login(w http.ResponseWriter, r *http.Request, email, password, next string) (string, error)
	// Register creates an email/password account, signs it in and returns the
	// sanitized redirect target. code is the optional invite code.
	Register(w http.ResponseWriter, r *http.Request, email, password, displayName, code, next string) (string, error)
	// RegistrationRequiresCode reports whether the server is invite-only.
	RegistrationRequiresCode() bool
	// GoogleEnabled reports whether Google OIDC login is configured.
	GoogleEnabled() bool
	// GoogleLinkPending describes the pending Google link challenge for the
	// signed-in account, or ErrGoogleLinkExpired when none is pending.
	GoogleLinkPending(w http.ResponseWriter, r *http.Request) (GoogleLink, error)
	// PendingGoogleLinkEmail reports the Google email waiting to be linked in
	// this browser, so the login page can explain the detour and prefill it.
	PendingGoogleLinkEmail(w http.ResponseWriter, r *http.Request) (string, bool)
	// ConfirmGoogleLink consumes the pending challenge. It returns the redirect
	// target (the app completion page for shell-started logins, "/" otherwise).
	ConfirmGoogleLink(w http.ResponseWriter, r *http.Request) (string, error)
	Logout(w http.ResponseWriter, r *http.Request)
}

// GoogleLink is the pending "link this Google identity" confirmation: the
// Google address that was just authorised and the Waystation account it maps
// to by email.
type GoogleLink struct {
	AccountEmail string
	GoogleEmail  string
	// AppFlow is true when the challenge belongs to a desktop/Android shell
	// login; those confirm without a password because Google already verified
	// the email and the shell asked for the binding explicitly.
	AppFlow bool
}

var (
	ErrGoogleLinkExpired  = errors.New("google link challenge expired")
	ErrGoogleLinkMismatch = errors.New("google link belongs to another account")
	ErrGoogleLinkConflict = errors.New("google identity already linked")
)

// Portal renders the entry pages.
type Portal struct {
	backend Backend
}

// New creates a Portal.
func New(backend Backend) *Portal { return &Portal{backend: backend} }

// Index serves GET /portal.
func (p *Portal) Index(w http.ResponseWriter, r *http.Request) {
	principal, err := p.backend.Session(w, r)
	if err != nil {
		p.redirectLogin(w, r, "/portal")
		return
	}
	hosts, err := p.backend.ListHosts(r.Context(), principal.UserID)
	if err != nil {
		p.Error(w, r, http.StatusServiceUnavailable, "host_lookup_failed")
		return
	}
	view := struct {
		Email string
		Hosts []Host
	}{Email: principal.Email, Hosts: hosts}
	p.render(w, http.StatusOK, indexTemplate, view)
}

// LoginPage serves GET /login and GET /portal/login.
func (p *Portal) LoginPage(w http.ResponseWriter, r *http.Request) {
	next := sanitizeNext(r.URL.Query().Get("next"))
	appOrigin := appReturnOrigin(w, r)
	view := struct {
		Next            string
		Email           string
		Error           string
		LoggedIn        bool
		GoogleEnabled   bool
		GoogleLinkEmail string
	}{Next: next, GoogleEnabled: p.backend.GoogleEnabled()}
	linkPending := false
	if email, ok := p.backend.PendingGoogleLinkEmail(w, r); ok {
		view.GoogleLinkEmail = email
		view.Email = email
		linkPending = true
	}
	if _, err := p.backend.Session(w, r); err == nil {
		// A returning browser with a valid refresh cookie should land on the
		// requested page directly; do not make the user click "continue" on a
		// second login screen. The shell's Connect screen uses this redirect as
		// its automatic resume: the session cookie, not a client-side flag,
		// decides whether the window continues into the workspace.
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	// Google rejects OAuth inside the bundled WebViews, so the Connect screen
	// owns the native Google flow and the one-time code. An unauthenticated app
	// window goes back there instead of being shown a form it may not be able
	// to complete; a browser keeps the normal form. The pending Google link
	// confirmation still needs the password form, so it is exempt.
	if appOrigin != "" && !linkPending {
		http.Redirect(w, r, appOrigin+"/connect.html?resume=failed", http.StatusFound)
		return
	}
	p.renderWithReferrer(w, http.StatusOK, loginTemplate, view, "same-origin")
}

// appOriginCookie remembers which bundled app asked for a login page. It is a
// routing hint, not a credential: it only lets a later document navigation in
// that WebView (an expired workspace session, or a sign-out) return to the app
// login screen. It is deliberately a session cookie, so a hint left behind by a
// one-off visit cannot outlive the browser session it was created in.
const appOriginCookie = "ws_app_origin"

// appReturnOrigin resolves the bundled app origin that an unauthenticated
// WebView should be sent back to. The Connect screen appends ?origin= to its
// automatic resume; the answered origin is remembered in a cookie so the
// redirect still works when the app itself starts the navigation (the web
// client sends an expired session to /login?next=... without the parameter).
func appReturnOrigin(w http.ResponseWriter, r *http.Request) string {
	if origin := tauriAppOrigin(r.URL.Query().Get("origin")); origin != "" {
		http.SetCookie(w, &http.Cookie{
			Name:     appOriginCookie,
			Value:    origin,
			Path:     "/",
			HttpOnly: true,
			Secure:   requestIsHTTPS(r),
			SameSite: http.SameSiteLaxMode,
		})
		return origin
	}
	if cookie, err := r.Cookie(appOriginCookie); err == nil {
		return tauriAppOrigin(cookie.Value)
	}
	return ""
}

// requestIsHTTPS reports whether the browser reached us over TLS, either
// directly or through the documented reverse-proxy header.
func requestIsHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

// LoginSubmit serves POST /portal/login.
func (p *Portal) LoginSubmit(w http.ResponseWriter, r *http.Request) {
	if !sameOriginFormPost(r) {
		p.renderWithReferrer(w, http.StatusForbidden, loginTemplate, map[string]any{"Error": "跨站登录请求已被拒绝。", "Next": "/"}, "same-origin")
		return
	}
	if err := r.ParseForm(); err != nil {
		p.renderWithReferrer(w, http.StatusBadRequest, loginTemplate, map[string]any{"Error": "表单无法解析，请重试。", "Next": "/"}, "same-origin")
		return
	}
	email := strings.TrimSpace(r.PostForm.Get("email"))
	password := r.PostForm.Get("password")
	next := sanitizeNext(r.PostForm.Get("next"))
	if email == "" || password == "" {
		p.renderWithReferrer(w, http.StatusBadRequest, loginTemplate, map[string]any{"Error": "请输入邮箱和密码。", "Email": email, "Next": next}, "same-origin")
		return
	}
	target, err := p.backend.Login(w, r, email, password, next)
	if err != nil {
		p.renderWithReferrer(w, http.StatusUnauthorized, loginTemplate, map[string]any{"Error": "邮箱或密码不正确。", "Email": email, "Next": next}, "same-origin")
		return
	}
	http.Redirect(w, r, sanitizeNext(target), http.StatusSeeOther)
}

// RegisterPage serves GET /register and GET /portal/register.
func (p *Portal) RegisterPage(w http.ResponseWriter, r *http.Request) {
	next := sanitizeNext(r.URL.Query().Get("next"))
	view := struct {
		Next          string
		Email         string
		Name          string
		Code          string
		Error         string
		LoggedIn      bool
		InviteOnly    bool
		GoogleEnabled bool
	}{Next: next, InviteOnly: p.backend.RegistrationRequiresCode(), GoogleEnabled: p.backend.GoogleEnabled()}
	switch strings.TrimSpace(r.URL.Query().Get("error")) {
	case "invite_only":
		view.Error = "邀请制期间仅支持使用服务器下发的注册码注册；已有账号可以直接登录。"
	case "registration_closed":
		view.Error = "注册人数已达上限，请联系管理员。"
	}
	if _, err := p.backend.Session(w, r); err == nil {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	p.renderWithReferrer(w, http.StatusOK, registerTemplate, view, "same-origin")
}

// RegisterSubmit serves POST /portal/register.
func (p *Portal) RegisterSubmit(w http.ResponseWriter, r *http.Request) {
	if !sameOriginFormPost(r) {
		p.renderWithReferrer(w, http.StatusForbidden, registerTemplate, map[string]any{"Error": "跨站注册请求已被拒绝。", "Next": "/"}, "same-origin")
		return
	}
	if err := r.ParseForm(); err != nil {
		p.renderWithReferrer(w, http.StatusBadRequest, registerTemplate, map[string]any{"Error": "表单无法解析，请重试。", "Next": "/"}, "same-origin")
		return
	}
	email := strings.TrimSpace(r.PostForm.Get("email"))
	displayName := strings.TrimSpace(r.PostForm.Get("name"))
	password := r.PostForm.Get("password")
	confirm := r.PostForm.Get("confirm")
	next := sanitizeNext(r.PostForm.Get("next"))
	code := strings.TrimSpace(r.PostForm.Get("code"))
	view := map[string]any{"Email": email, "Name": displayName, "Next": next, "Code": code, "InviteOnly": p.backend.RegistrationRequiresCode()}
	if email == "" || password == "" {
		view["Error"] = "请输入邮箱和密码。"
		p.renderWithReferrer(w, http.StatusBadRequest, registerTemplate, view, "same-origin")
		return
	}
	if len(password) < 8 {
		view["Error"] = "密码至少需要 8 个字符。"
		p.renderWithReferrer(w, http.StatusBadRequest, registerTemplate, view, "same-origin")
		return
	}
	if password != confirm {
		view["Error"] = "两次输入的密码不一致。"
		p.renderWithReferrer(w, http.StatusBadRequest, registerTemplate, view, "same-origin")
		return
	}
	target, err := p.backend.Register(w, r, email, password, displayName, code, next)
	if err != nil {
		status := http.StatusBadRequest
		message := "注册失败，请检查邮箱格式后重试。"
		switch {
		case errors.Is(err, ErrRegistrationConflict):
			status = http.StatusConflict
			message = "该邮箱已注册，请直接登录。"
		case errors.Is(err, ErrRegistrationInviteRequired):
			status = http.StatusForbidden
			message = "注册需要邀请码，请输入服务器下发的注册码。"
		case errors.Is(err, ErrRegistrationCodeInvalid):
			status = http.StatusForbidden
			message = "注册码无效、已过期或已被使用。"
		case errors.Is(err, ErrRegistrationClosed):
			status = http.StatusForbidden
			message = "注册人数已达上限，请联系管理员。"
		}
		view["Error"] = message
		p.renderWithReferrer(w, status, registerTemplate, view, "same-origin")
		return
	}
	http.Redirect(w, r, sanitizeNext(target), http.StatusSeeOther)
}

// Logout serves POST /portal/logout.
func (p *Portal) Logout(w http.ResponseWriter, r *http.Request) {
	p.backend.Logout(w, r)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// googleLinkView is the confirmation page state.
type googleLinkView struct {
	GoogleEmail  string
	AccountEmail string
	Error        string
	Expired      bool
}

// GoogleLinkPage serves GET /auth/google/link: the explicit confirmation step
// when the Google email already belongs to a Waystation account (the server
// never merges accounts silently).
func (p *Portal) GoogleLinkPage(w http.ResponseWriter, r *http.Request) {
	if !p.backend.GoogleEnabled() {
		p.Error(w, r, http.StatusNotFound, "google_not_configured")
		return
	}
	link, err := p.backend.GoogleLinkPending(w, r)
	if err != nil {
		if !errors.Is(err, ErrGoogleLinkExpired) {
			p.Error(w, r, http.StatusInternalServerError, "internal")
			return
		}
		p.renderWithReferrer(w, http.StatusOK, googleLinkTemplate, googleLinkView{Expired: true}, "same-origin")
		return
	}
	// A normal browser login still proves account control with the password; a
	// shell-started login already proved it through Google and confirms inside
	// the app WebView, so it does not need an existing session.
	if _, err := p.backend.Session(w, r); err != nil && !link.AppFlow {
		p.redirectLogin(w, r, "/auth/google/link")
		return
	}
	p.renderWithReferrer(w, http.StatusOK, googleLinkTemplate, googleLinkView{
		GoogleEmail:  link.GoogleEmail,
		AccountEmail: link.AccountEmail,
	}, "same-origin")
}

// GoogleLinkSubmit serves POST /portal/google/link from the confirmation page.
func (p *Portal) GoogleLinkSubmit(w http.ResponseWriter, r *http.Request) {
	if !p.backend.GoogleEnabled() {
		p.Error(w, r, http.StatusNotFound, "google_not_configured")
		return
	}
	if !sameOriginFormPost(r) {
		p.renderWithReferrer(w, http.StatusForbidden, googleLinkTemplate, googleLinkView{Expired: true, Error: "跨站请求已被拒绝，请重新用 Google 登录。"}, "same-origin")
		return
	}
	target, err := p.backend.ConfirmGoogleLink(w, r)
	if err == nil {
		http.Redirect(w, r, sanitizeNext(target), http.StatusSeeOther)
		return
	}
	link, pendingErr := p.backend.GoogleLinkPending(w, r)
	view := googleLinkView{Expired: errors.Is(err, ErrGoogleLinkExpired) || pendingErr != nil}
	if pendingErr == nil {
		view.GoogleEmail = link.GoogleEmail
		view.AccountEmail = link.AccountEmail
	}
	switch {
	case errors.Is(err, ErrGoogleLinkExpired):
		view.Expired = true
		view.Error = "绑定已过期，请重新用 Google 登录。"
		p.renderWithReferrer(w, http.StatusBadRequest, googleLinkTemplate, view, "same-origin")
	case errors.Is(err, ErrGoogleLinkMismatch):
		view.Error = "这个 Google 账号属于另一个 Waystation 账号，不能在这里绑定。"
		p.renderWithReferrer(w, http.StatusConflict, googleLinkTemplate, view, "same-origin")
	case errors.Is(err, ErrGoogleLinkConflict):
		view.Error = "这个 Google 身份已经绑定到其它账号。"
		p.renderWithReferrer(w, http.StatusConflict, googleLinkTemplate, view, "same-origin")
	default:
		p.Error(w, r, http.StatusInternalServerError, "internal")
	}
}

// EmailVerifiedPage serves GET /auth/email/verified, the landing page behind
// the one-time link in the verification email. It is a static result page for
// every client (browser, desktop shell, Android WebView), because the link is
// opened outside the app and the app itself only needs to see the account
// become verified.
func (p *Portal) EmailVerifiedPage(w http.ResponseWriter, r *http.Request) {
	view := struct {
		Kicker  string
		Title   string
		Message string
	}{Kicker: "邮箱验证", Title: "验证链接无效或已过期", Message: "这个链接只能使用一次，并在 24 小时后失效。请回到 Waystation，在页面底部的提示条里重新发送验证邮件。"}
	switch strings.ToLower(strings.TrimSpace(r.URL.Query().Get("status"))) {
	case "success":
		view.Title = "邮箱验证成功"
		view.Message = "你的邮箱已验证，现在可以创建 Host、连接机器了。"
	case "error":
		view.Title = "验证暂时未完成"
		view.Message = "服务器没能完成这次验证。请回到 Waystation 重试，或稍后重新发送验证邮件。"
	}
	p.render(w, http.StatusOK, emailVerifiedTemplate, view)
}

func (p *Portal) redirectLogin(w http.ResponseWriter, r *http.Request, next string) {
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, "/login?next="+url.QueryEscape(sanitizeNext(next)), http.StatusFound)
}

// RenderError writes one server-rendered error page. code is a stable machine
// code; status decides the title and suggested action.
func (p *Portal) RenderError(w http.ResponseWriter, r *http.Request, status int, code string) {
	p.Error(w, r, status, code)
}

// Error renders a standalone error page.
func (p *Portal) Error(w http.ResponseWriter, r *http.Request, status int, code string) {
	page := errorText(code, status)
	view := struct {
		Status  int
		Code    string
		Title   string
		Message string
		Action  string
		Retry   bool
		Login   bool
		Path    string
	}{Status: status, Code: code, Title: page.title, Message: page.message, Action: page.action,
		Retry: page.retry, Login: status == http.StatusUnauthorized, Path: r.URL.Path}
	p.render(w, status, errorTemplate, view)
}

type pageText struct {
	title, message, action string
	retry                  bool
}

func errorText(code string, status int) pageText {
	switch code {
	case "host_not_found":
		return pageText{"设备不存在", "这台设备不在你的账号下，或已经被移除。", "返回宿主列表", false}
	case "host_forbidden":
		return pageText{"无权访问这台设备", "当前账号没有这台设备的访问权限。", "切换账号或返回宿主列表", false}
	case "host_offline":
		return pageText{"工作机不在线", "工作机上的 Connector 没有连接。启动 Connector 后重试。", "重新检查", true}
	case "host_starting":
		return pageText{"DSH 正在启动", "受管 DSH Web 还没有就绪，通常几秒内完成。", "正在自动重试…", true}
	case "version_mismatch":
		return pageText{"DSH 版本不兼容", "工作机上的 DSH 版本与网关要求不一致，请升级后重试。", "返回宿主列表", false}
	case "host_unavailable":
		return pageText{"这台设备暂不支持网关", "Connector 需要升级到支持宿主流的版本。", "返回宿主列表", false}
	case "host_busy":
		return pageText{"设备繁忙", "这台设备打开的会话过多，请稍后重试。", "重试", true}
	case "tunnel_timeout":
		return pageText{"连接超时", "网关等待工作机响应超时，已释放连接。", "重试", true}
	case "dsh_unauthorized":
		return pageText{"DSH 会话已过期", "网关无法用新的启动令牌连接 DSH。请确认工作机上的 DSH 正常运行后重试。", "重新连接", true}
	case "not_authenticated":
		return pageText{"登录已过期", "请重新登录后继续。", "去登录", true}
	case "invalid_path":
		return pageText{"请求路径不合法", "路径包含不允许的字符或编码。", "返回宿主列表", true}
	case "method_not_allowed":
		return pageText{"方法不被允许", "这个地址不支持该 HTTP 方法。", "返回宿主列表", false}
	case "body_too_large":
		return pageText{"上传内容过大", "单个请求的上限是 100 MB。", "返回", false}
	case "upstream_error":
		return pageText{"工作机返回错误", "工作机的 DSH Web 返回了服务器错误，网关没有转发内部细节。", "重试", true}
	case "rate_limited":
		return pageText{"请求过于频繁", "这个账号或地址一分钟内的请求过多，请稍后再试。", "稍后重试", true}
	case "cross_origin_websocket":
		return pageText{"跨源连接被拒绝", "WebSocket 的 Origin 与网关不一致。", "返回宿主列表", false}
	}
	switch status {
	case http.StatusUnauthorized:
		return pageText{"登录已过期", "请重新登录后继续。", "去登录", true}
	case http.StatusForbidden:
		return pageText{"无权访问", "当前账号没有访问这个资源的权限。", "返回宿主列表", false}
	case http.StatusNotFound:
		return pageText{"页面不存在", "请求的设备或页面不存在。", "返回宿主列表", false}
	case http.StatusConflict:
		return pageText{"状态不兼容", "设备状态与网关要求不一致。", "重试", true}
	case http.StatusServiceUnavailable:
		return pageText{"服务暂不可用", "工作机暂时不可用，请稍后重试。", "重试", true}
	case http.StatusGatewayTimeout:
		return pageText{"连接超时", "工作机响应超时。", "重试", true}
	default:
		return pageText{"网关错误", "请求没有完成。", "返回宿主列表", true}
	}
}

// sameOriginFormPost protects the login form without rejecting the browser's
// own submissions. Chromium sends `Origin: null` for a form post from a page
// served with Referrer-Policy: no-referrer (and some privacy configurations do
// the same), so a null origin is accepted only when Fetch Metadata proves the
// request came from this same origin. An explicit foreign origin is always
// rejected.
//
// The desktop/Android Tauri shell is the one deliberate exception: its bundled
// connect.html is served from an app origin (tauri://localhost or
// http(s)://tauri.localhost), and it posts the fused login form to the remote
// server. Those origins are explicitly allow-listed below; the null origin is
// NOT widened, so a sandboxed/opaque-origin web page still cannot post here.
// See isTauriOrigin in internal/server.go for the same origin set used by the
// cookie policy.
func sameOriginFormPost(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	fetchSite := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
	if origin == "" {
		switch fetchSite {
		case "", "same-origin", "none":
			return true
		default:
			return false
		}
	}
	if strings.EqualFold(origin, "null") {
		return fetchSite == "same-origin" || fetchSite == "none"
	}
	if isTauriAppOrigin(origin) {
		return true
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Host == "" {
		return false
	}
	return strings.EqualFold(parsed.Host, r.Host)
}

// tauriAppOrigin normalizes a bundled app origin to scheme://host, or returns
// "" for anything else. Tauri 2 serves bundled assets from tauri://localhost on
// WebKitGTK/WKWebView and from http(s)://tauri.localhost on WebView2 and the
// Android WebView. Only those exact origins are accepted: any path is dropped,
// and a query, fragment, userinfo, port or a look-alike host such as
// https://tauri.localhost.evil.example is rejected, so the returned value is
// safe to use as a redirect target.
func tauriAppOrigin(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" || parsed.User != nil {
		return ""
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return ""
	}
	switch {
	case strings.EqualFold(parsed.Scheme, "tauri") && strings.EqualFold(parsed.Host, "localhost"):
		return "tauri://localhost"
	case strings.EqualFold(parsed.Scheme, "http") && strings.EqualFold(parsed.Host, "tauri.localhost"):
		return "http://tauri.localhost"
	case strings.EqualFold(parsed.Scheme, "https") && strings.EqualFold(parsed.Host, "tauri.localhost"):
		return "https://tauri.localhost"
	}
	return ""
}

// isTauriAppOrigin reports whether origin is the bundled app WebView rather
// than a real web origin.
func isTauriAppOrigin(origin string) bool { return tauriAppOrigin(origin) != "" }

func (p *Portal) render(w http.ResponseWriter, status int, tmpl *template.Template, view any) {
	p.renderWithReferrer(w, status, tmpl, view, "no-referrer")
}

func (p *Portal) renderWithReferrer(w http.ResponseWriter, status int, tmpl *template.Template, view any, referrerPolicy string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", referrerPolicy)
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; img-src data:; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	w.WriteHeader(status)
	_ = tmpl.Execute(w, view)
}

// sanitizeNext only allows same-site client paths, preventing an open redirect
// through ?next=. The fused client owns "/", "/s/:id" and every other client
// history route, so the default is "/" rather than the legacy /portal page.
// Paths under the retired /h/ prefix and the login endpoints themselves are
// rejected to avoid dead links and redirect loops.
func sanitizeNext(next string) string {
	next = strings.TrimSpace(next)
	if next == "" {
		return "/"
	}
	if strings.ContainsAny(next, "\\\r\n") || strings.Contains(next, "..") {
		return "/"
	}
	parsed, err := url.Parse(next)
	if err != nil || parsed.IsAbs() || parsed.Host != "" || parsed.User != nil {
		return "/"
	}
	path := parsed.Path
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") {
		return "/"
	}
	if path == "/h" || strings.HasPrefix(path, "/h/") {
		return "/"
	}
	if path == "/login" || path == "/portal/login" {
		return "/"
	}
	return next
}
