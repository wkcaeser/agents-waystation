package internal

import (
	"context"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// App sign-in hand-off.
//
// Google forbids completing OAuth inside an embedded WebView. The desktop and
// Android shells therefore finish the Google flow outside the WebView (native
// Credential Manager / system browser) and hand the result back to the Server
// for two things only:
//
//   - native sign-in posts the verified Google ID token, the Server resolves the
//     account and returns a short-lived URL,
//   - the browser fallback receives an 8-character code on a completion page.
//
// Both end at /auth/app/boot, which consumes the one-time value and issues the
// normal session cookies inside the app WebView (a top-level navigation), so no
// token or cookie ever crosses a cross-origin fetch.

const (
	oauthAppCookie    = "ws_oauth_app"
	appCompletePath   = "/auth/app/complete"
	appBootPath       = "/auth/app/boot"
	nativeLinkPath    = "/auth/google/native-link"
	nativeAuthPath    = "/api/v1/auth/google/native"
	appHandoffCodeTTL = 2 * time.Minute
	appNativeLinkTTL  = 5 * time.Minute
)

type appHandoffEntry struct {
	UserID    string
	Platform  string
	ExpiresAt time.Time
}

type appCodeStore struct {
	mu      sync.Mutex
	entries map[string]appHandoffEntry
	now     func() time.Time
}

func newAppCodeStore() *appCodeStore {
	return &appCodeStore{entries: map[string]appHandoffEntry{}, now: time.Now}
}

func (s *appCodeStore) issueCode(userID, platform string, ttl time.Duration) (string, error) {
	for attempt := 0; attempt < 8; attempt++ {
		code, err := RandomPairingCode()
		if err != nil {
			return "", err
		}
		if s.store(HashToken(code), appHandoffEntry{UserID: userID, Platform: platform, ExpiresAt: s.now().Add(ttl)}) {
			return code, nil
		}
	}
	return "", errors.New("could not allocate a hand-off code")
}

func (s *appCodeStore) issueToken(userID, platform string, ttl time.Duration) (string, error) {
	token, err := RandomToken(24)
	if err != nil {
		return "", err
	}
	if !s.store(HashToken(token), appHandoffEntry{UserID: userID, Platform: platform, ExpiresAt: s.now().Add(ttl)}) {
		return "", errors.New("could not allocate a hand-off token")
	}
	return token, nil
}

func (s *appCodeStore) store(key string, entry appHandoffEntry) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for candidate, existing := range s.entries {
		if now.After(existing.ExpiresAt) {
			delete(s.entries, candidate)
		}
	}
	if _, exists := s.entries[key]; exists {
		return false
	}
	s.entries[key] = entry
	return true
}

func (s *appCodeStore) peek(raw string) (appHandoffEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := HashToken(raw)
	entry, ok := s.entries[key]
	if !ok {
		return appHandoffEntry{}, false
	}
	if s.now().After(entry.ExpiresAt) {
		delete(s.entries, key)
		return appHandoffEntry{}, false
	}
	return entry, true
}

func (s *appCodeStore) consume(raw string) (appHandoffEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := HashToken(raw)
	entry, ok := s.entries[key]
	if !ok {
		return appHandoffEntry{}, false
	}
	delete(s.entries, key)
	if s.now().After(entry.ExpiresAt) {
		return appHandoffEntry{}, false
	}
	return entry, true
}

func (s *appCodeStore) size() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}

// normalizeAppPlatform only accepts the two shells this deployment supports.
func normalizeAppPlatform(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "android":
		return "android"
	case "desktop", "windows", "macos", "linux":
		return "desktop"
	}
	return ""
}

// requestedAppPlatform maps "?app=1" (from the login screen) to a platform. A
// bare app=1 is resolved from the user agent because the connect screen is the
// same document on both shells.
func requestedAppPlatform(r *http.Request) string {
	raw := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("app")))
	switch raw {
	case "android":
		return "android"
	case "desktop":
		return "desktop"
	case "1", "true", "yes":
		if strings.Contains(strings.ToLower(r.UserAgent()), "android") {
			return "android"
		}
		return "desktop"
	}
	return ""
}

func (s *Server) setOAuthAppCookie(w http.ResponseWriter, platform string) {
	http.SetCookie(w, &http.Cookie{
		Name: oauthAppCookie, Value: platform, Path: "/", MaxAge: int(oauthFlowTTL.Seconds()),
		HttpOnly: true, Secure: s.secureCookie(), SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) clearOAuthAppCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name: oauthAppCookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: s.secureCookie(), SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) oauthAppPlatform(r *http.Request) string {
	cookie, err := r.Cookie(oauthAppCookie)
	if err != nil {
		return ""
	}
	return normalizeAppPlatform(cookie.Value)
}

// appCompleteURL issues a code for the browser fallback and returns its page.
func (s *Server) appCompleteURL(r *http.Request, userID string) (string, bool) {
	platform := s.oauthAppPlatform(r)
	if platform == "" {
		return "", false
	}
	code, err := s.appCodes.issueCode(userID, platform, appHandoffCodeTTL)
	if err != nil {
		return "", false
	}
	return strings.TrimRight(s.cfg.PublicURL, "/") + appCompletePath + "?code=" + url.QueryEscape(code), true
}

// appCompletePath returns the shell completion page as a same-site path, so
// it can be used as a redirect target without tripping the open-redirect guard.
func (s *Server) appCompletePath(r *http.Request, userID string) (string, bool) {
	platform := s.oauthAppPlatform(r)
	if platform == "" {
		return "", false
	}
	code, err := s.appCodes.issueCode(userID, platform, appHandoffCodeTTL)
	if err != nil {
		return "", false
	}
	return appCompletePath + "?code=" + url.QueryEscape(code), true
}

func (s *Server) appDevice(platform string) (name, kind string) {
	if platform == "android" {
		return "Android App", "android"
	}
	return "Desktop App", "desktop"
}

// handleAppBoot consumes the one-time hand-off value and signs the WebView in.
// It never accepts a redirect target.
func (s *Server) handleAppBoot(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSpace(r.URL.Query().Get("ticket"))
	if raw == "" {
		raw = normalizeHandoffCode(r.URL.Query().Get("code"))
	}
	entry, ok := s.appCodes.consume(raw)
	if !ok {
		renderAppErrorPage(w, http.StatusBadRequest, "登录码无效或已过期", "请回到 Agents Waystation App，重新点一次 Google 登录。")
		return
	}
	user, err := s.store.GetUserByID(r.Context(), entry.UserID)
	if err != nil {
		s.requestLogger(r.Context()).Error("app boot user lookup", "error", err)
		renderAppErrorPage(w, http.StatusInternalServerError, "登录暂时失败", "服务器没有找到对应的账号，请回到 App 重试。")
		return
	}
	name, kind := s.appDevice(entry.Platform)
	device, err := s.store.UpsertViewerDevice(r.Context(), user.ID, "", name, kind)
	if err != nil {
		s.requestLogger(r.Context()).Error("app boot device", "error", err)
		renderAppErrorPage(w, http.StatusInternalServerError, "登录暂时失败", "服务器无法登记这台设备，请稍后重试。")
		return
	}
	accessToken, refreshToken, err := s.newSessionTokens(r.Context(), user, device)
	if err != nil {
		s.requestLogger(r.Context()).Error("app boot token", "error", err)
		renderAppErrorPage(w, http.StatusInternalServerError, "登录暂时失败", "服务器无法签发会话，请稍后重试。")
		return
	}
	s.clearOAuthAppCookie(w)
	s.clearOAuthLinkCookie(w)
	s.setAuthCookies(w, r, accessToken, refreshToken)
	s.triggerRefreshTokenCleanup()
	s.audit(r.Context(), user.ID, auditActionLogin, "user", user.ID, map[string]any{"via": "app_boot"}, r)
	http.Redirect(w, r, "/", http.StatusFound)
}

func normalizeHandoffCode(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(raw)) {
		switch r {
		case '-', ' ', '\t', '\n', '\r':
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// handleAppComplete shows the 8-character code after the browser fallback.
func (s *Server) handleAppComplete(w http.ResponseWriter, r *http.Request) {
	code := normalizeHandoffCode(r.URL.Query().Get("code"))
	if code == "" {
		renderAppErrorPage(w, http.StatusBadRequest, "缺少登录码", "请回到 App 重新发起 Google 登录。")
		return
	}
	valid := false
	if _, ok := s.appCodes.peek(code); ok {
		valid = true
	}
	view := struct {
		Code    string
		Expired bool
	}{Code: code, Expired: !valid}
	writeHTMLPage(w, http.StatusOK, "完成登录 · Waystation", appCompleteTemplate, view)
}

// handleGoogleNative signs an app in with a Google ID token obtained by the
// native flow. It never issues cookies: the app navigates to the returned URL,
// which is same-origin with the Server and therefore receives the cookies.
func (s *Server) handleGoogleNative(w http.ResponseWriter, r *http.Request) {
	var body struct {
		IDToken  string `json:"idToken"`
		Platform string `json:"platform"`
	}
	limited := io.LimitReader(r.Body, 16<<10)
	if err := json.NewDecoder(limited).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body is not valid JSON", false, "")
		return
	}
	platform := normalizeAppPlatform(body.Platform)
	if platform == "" {
		writeError(w, http.StatusBadRequest, "invalid_platform", "platform must be android or desktop", false, "")
		return
	}
	audience := ""
	switch platform {
	case "android":
		// Credential Manager signs the ID token for the Web client passed as
		// serverClientId; the Android OAuth client only proves the app.
		audience = strings.TrimSpace(s.cfg.GoogleClientID)
	case "desktop":
		audience = strings.TrimSpace(s.cfg.GoogleDesktopClientID)
	}
	if audience == "" {
		writeError(w, http.StatusNotImplemented, "google_native_not_configured", "native Google sign-in is not configured", false, "")
		return
	}
	rawIDToken := strings.TrimSpace(body.IDToken)
	if rawIDToken == "" {
		writeError(w, http.StatusBadRequest, "invalid_google_token", "ID token is required", false, "")
		return
	}
	verifyCtx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	verifier, err := s.googleNativeVerifier(verifyCtx, audience)
	if err != nil {
		cancel()
		s.requestLogger(r.Context()).Warn("google native verifier unavailable", "error", err)
		writeError(w, http.StatusServiceUnavailable, "oauth_provider_unavailable", "Google OIDC provider is unavailable", true, "")
		return
	}
	identity, err := verifier.Verify(verifyCtx, rawIDToken)
	cancel()
	if err != nil {
		s.requestLogger(r.Context()).Warn("google native id token verification failed")
		writeError(w, http.StatusUnauthorized, "oauth_id_token_invalid", "Google ID token is invalid", false, "")
		return
	}
	if !identity.EmailVerified {
		writeError(w, http.StatusUnauthorized, "google_email_unverified", "Google account email must be verified", false, "")
		return
	}
	if identity.Sub == "" || identity.Email == "" {
		writeError(w, http.StatusUnauthorized, "oauth_id_token_invalid", "Google ID token is missing required claims", false, "")
		return
	}

	newAccount := false
	if _, err := s.store.GetOAuthUser(r.Context(), "google", identity.Sub); errors.Is(err, ErrNotFound) {
		if _, err := s.store.GetUserByEmail(r.Context(), identity.Email); errors.Is(err, ErrNotFound) {
			newAccount = true
		}
	}
	if newAccount {
		if s.registrationInviteOnly() {
			writeError(w, http.StatusForbidden, "registration_invite_required", "registration requires an invite code", false, "")
			return
		}
		if s.registrationClosed(r.Context()) {
			writeError(w, http.StatusForbidden, "registration_closed", "registration is closed", false, "")
			return
		}
	}
	login, err := s.resolveGoogleLogin(r.Context(), identity)
	if err != nil {
		s.requestLogger(r.Context()).Error("google native account", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not sign in", false, "")
		return
	}
	publicURL := strings.TrimRight(s.cfg.PublicURL, "/")
	if login.LinkRequired {
		challenge, err := s.store.CreateOAuthLinkChallenge(r.Context(), login.User.ID, "google", identity.Sub, identity.Email, appNativeLinkTTL)
		if err != nil {
			s.requestLogger(r.Context()).Error("create native google link", "error", err)
			writeError(w, http.StatusInternalServerError, "internal", "could not start account link", false, "")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"next": publicURL + nativeLinkPath + "?ticket=" + url.QueryEscape(challenge) + "&platform=" + url.QueryEscape(platform),
		})
		return
	}
	if strings.EqualFold(login.User.Email, identity.Email) && login.User.EmailVerifiedAt == nil {
		if _, err := s.store.MarkEmailVerified(r.Context(), login.User.ID); err != nil {
			s.requestLogger(r.Context()).Warn("mark email verified after native google", "error", err)
		}
	}
	token, err := s.appCodes.issueToken(login.User.ID, platform, appHandoffCodeTTL)
	if err != nil {
		s.requestLogger(r.Context()).Error("issue app handoff", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not complete sign in", true, "")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"next": publicURL + appBootPath + "?ticket=" + url.QueryEscape(token),
	})
}

// handleNativeLinkPage shows the explicit bind confirmation for an existing
// account reached through the native flow (the Google email is already
// verified, so no password is required; the user still confirms explicitly).
func (s *Server) handleNativeLinkPage(w http.ResponseWriter, r *http.Request) {
	ticket := strings.TrimSpace(r.URL.Query().Get("ticket"))
	platform := normalizeAppPlatform(r.URL.Query().Get("platform"))
	challenge, err := s.store.PeekOAuthLinkChallenge(r.Context(), ticket)
	if err != nil || platform == "" {
		renderAppErrorPage(w, http.StatusBadRequest, "绑定已过期", "这次 Google 绑定请求已经过期，请回到 App 重新点一次 Google 登录。")
		return
	}
	user, err := s.store.GetUserByID(r.Context(), challenge.UserID)
	if err != nil {
		renderAppErrorPage(w, http.StatusBadRequest, "账号不可用", "没有找到要绑定的 Waystation 账号，请回到 App 重试。")
		return
	}
	view := struct {
		Ticket       string
		Platform     string
		GoogleEmail  string
		AccountEmail string
	}{Ticket: ticket, Platform: platform, GoogleEmail: challenge.Email, AccountEmail: user.Email}
	writeHTMLPage(w, http.StatusOK, "确认绑定 Google 账号 · Waystation", nativeLinkTemplate, view)
}

// handleNativeLinkConfirm binds the Google identity to the account carried by
// the one-time ticket and signs the WebView in.
func (s *Server) handleNativeLinkConfirm(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		renderAppErrorPage(w, http.StatusBadRequest, "请求无法解析", "请回到 App 重新发起 Google 登录。")
		return
	}
	ticket := strings.TrimSpace(r.PostForm.Get("ticket"))
	platform := normalizeAppPlatform(r.PostForm.Get("platform"))
	challenge, err := s.store.PeekOAuthLinkChallenge(r.Context(), ticket)
	if err != nil || platform == "" {
		renderAppErrorPage(w, http.StatusBadRequest, "绑定已过期", "这次 Google 绑定请求已经过期，请回到 App 重新点一次 Google 登录。")
		return
	}
	linked, err := s.store.ConfirmOAuthLink(r.Context(), ticket, challenge.UserID)
	switch {
	case errors.Is(err, ErrUnauthorized):
		renderAppErrorPage(w, http.StatusBadRequest, "绑定已过期", "这次 Google 绑定请求已经过期，请回到 App 重新点一次 Google 登录。")
		return
	case errors.Is(err, ErrForbidden):
		renderAppErrorPage(w, http.StatusConflict, "不能绑定到当前账号", "这个 Google 账号属于另一个 Waystation 账号。")
		return
	case errors.Is(err, ErrConflict):
		renderAppErrorPage(w, http.StatusConflict, "这个 Google 身份已被占用", "该 Google 身份已经绑定到其它账号，请换一个 Google 账号。")
		return
	case err != nil:
		s.requestLogger(r.Context()).Error("native google link", "error", err)
		renderAppErrorPage(w, http.StatusInternalServerError, "绑定暂时失败", "服务器无法完成绑定，请稍后重试。")
		return
	}
	if _, err := s.store.MarkEmailVerified(r.Context(), linked.ID); err != nil {
		s.requestLogger(r.Context()).Warn("mark email verified after native link", "error", err)
	}
	s.audit(r.Context(), linked.ID, auditActionGoogleLink, "user", linked.ID, map[string]any{"provider": "google", "via": "native"}, r)
	name, kind := s.appDevice(platform)
	device, err := s.store.UpsertViewerDevice(r.Context(), linked.ID, "", name, kind)
	if err != nil {
		s.requestLogger(r.Context()).Error("native link device", "error", err)
		renderAppErrorPage(w, http.StatusInternalServerError, "登录暂时失败", "服务器无法登记这台设备，请稍后重试。")
		return
	}
	accessToken, refreshToken, err := s.newSessionTokens(r.Context(), linked, device)
	if err != nil {
		s.requestLogger(r.Context()).Error("native link token", "error", err)
		renderAppErrorPage(w, http.StatusInternalServerError, "登录暂时失败", "服务器无法签发会话，请稍后重试。")
		return
	}
	s.clearOAuthAppCookie(w)
	s.clearOAuthLinkCookie(w)
	s.setAuthCookies(w, r, accessToken, refreshToken)
	s.triggerRefreshTokenCleanup()
	http.Redirect(w, r, "/", http.StatusFound)
}

func writeHTMLPage(w http.ResponseWriter, status int, title string, tmpl *template.Template, view any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'")
	w.WriteHeader(status)
	_ = tmpl.Execute(w, struct {
		Title string
		Data  any
	}{Title: title, Data: view})
}

func renderAppErrorPage(w http.ResponseWriter, status int, title, message string) {
	writeHTMLPage(w, status, title+" · Waystation", appErrorTemplate, struct {
		Title   string
		Message string
	}{Title: title, Message: message})
}

const appPageStyle = `
:root{color-scheme:light dark;--bg:#f5f4f0;--panel:#fff;--ink:#1c1b19;--muted:#6b675f;--line:#ddd8cd;--accent:#1d4ed8}
@media (prefers-color-scheme:dark){:root{--bg:#161513;--panel:#201f1c;--ink:#f2efe8;--muted:#a8a296;--line:#3a3731;--accent:#8ab4ff}}
*{box-sizing:border-box}html,body{margin:0;padding:0}
body{background:var(--bg);color:var(--ink);font:16px/1.55 system-ui,-apple-system,"Segoe UI","Noto Sans SC",sans-serif;min-height:100vh}
main{max-width:560px;margin:0 auto;padding:32px 16px}
.card{background:var(--panel);border:1px solid var(--line);border-radius:14px;padding:22px}
h1{font-size:20px;margin:0 0 10px}
p{color:var(--muted);margin:0 0 12px}
.code{font:700 30px/1.2 ui-monospace,SFMono-Regular,Menlo,monospace;letter-spacing:.18em;text-align:center;padding:16px;border:1px solid var(--line);border-radius:10px;background:var(--bg);margin:16px 0}
a.open,button{display:inline-block;padding:11px 18px;border:0;border-radius:10px;background:var(--accent);color:var(--bg);text-decoration:none;font-weight:650;font-size:15px;cursor:pointer}
button{width:100%}
.kv{font-size:14px;margin:6px 0;color:var(--ink)}
.kv b{font-weight:650}
`

var appCompleteTemplate = template.Must(template.New("app-complete").Parse(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.Title}}</title><style>` + appPageStyle + `</style></head>
<body><main><section class="card">
{{with .Data}}
<h1>回到 App 完成登录</h1>
{{if .Expired}}
<p>这个登录码已经过期或不存在。请回到 App，重新点一次 Google 登录。</p>
{{else}}
<p>在 Agents Waystation App 的登录页输入下面这 8 位登录码：</p>
<div class="code">{{.Code}}</div>
<p>登录码 2 分钟内有效，只能用一次。完成后可以关闭这个页面。</p>
{{end}}
{{end}}
</section></main></body></html>`))

var appErrorTemplate = template.Must(template.New("app-error").Parse(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.Title}}</title><style>` + appPageStyle + `</style></head>
<body><main><section class="card">
{{with .Data}}
<h1>{{.Title}}</h1>
<p>{{.Message}}</p>
{{end}}
</section></main></body></html>`))

var nativeLinkTemplate = template.Must(template.New("native-link").Parse(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.Title}}</title><style>` + appPageStyle + `</style></head>
<body><main><section class="card">
{{with .Data}}
<h1>确认绑定 Google 账号</h1>
<p>这个 Google 邮箱已经对应一个 Waystation 账号。确认后，以后可以直接用 Google 登录。</p>
<p class="kv">Google 账号：<b>{{.GoogleEmail}}</b></p>
<p class="kv">Waystation 账号：<b>{{.AccountEmail}}</b></p>
<form method="post" action="` + nativeLinkPath + `">
  <input type="hidden" name="ticket" value="{{.Ticket}}">
  <input type="hidden" name="platform" value="{{.Platform}}">
  <button type="submit">确认绑定并进入</button>
</form>
<p style="margin-top:14px">绑定的永远是上面这个账号；不确定的话请回到 App 取消。</p>
{{end}}
</section></main></body></html>`))
