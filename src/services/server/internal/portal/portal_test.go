package portal

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

type fakeBackend struct {
	principal                Principal
	authErr                  error
	hosts                    []Host
	loginNext                string
	loginErr                 error
	registerNext             string
	registerErr              error
	registrationRequiresCode bool
	googleEnabled            bool
	pendingGoogleLinkEmail   string
	googleLink               GoogleLink
	googleLinkErr            error
	confirmGoogleLinkErr     error
	confirmGoogleLinkCalls   int
	appCompleteURL           string
}

func (f *fakeBackend) Session(http.ResponseWriter, *http.Request) (Principal, error) {
	return f.principal, f.authErr
}
func (f *fakeBackend) ListHosts(context.Context, string) ([]Host, error) { return f.hosts, nil }
func (f *fakeBackend) Login(http.ResponseWriter, *http.Request, string, string, string) (string, error) {
	return f.loginNext, f.loginErr
}
func (f *fakeBackend) Register(http.ResponseWriter, *http.Request, string, string, string, string, string) (string, error) {
	return f.registerNext, f.registerErr
}
func (f *fakeBackend) RegistrationRequiresCode() bool { return f.registrationRequiresCode }
func (f *fakeBackend) GoogleEnabled() bool            { return f.googleEnabled }
func (f *fakeBackend) GoogleLinkPending(http.ResponseWriter, *http.Request) (GoogleLink, error) {
	return f.googleLink, f.googleLinkErr
}
func (f *fakeBackend) PendingGoogleLinkEmail(http.ResponseWriter, *http.Request) (string, bool) {
	return f.pendingGoogleLinkEmail, f.pendingGoogleLinkEmail != ""
}
func (f *fakeBackend) ConfirmGoogleLink(http.ResponseWriter, *http.Request) (string, error) {
	f.confirmGoogleLinkCalls++
	if f.confirmGoogleLinkErr != nil {
		return "", f.confirmGoogleLinkErr
	}
	if f.appCompleteURL != "" {
		return f.appCompleteURL, nil
	}
	return "/", nil
}
func (f *fakeBackend) Logout(http.ResponseWriter, *http.Request) {}

func TestSanitizeNextOnlyAllowsSameSiteClientPaths(t *testing.T) {
	cases := map[string]string{
		"":                      "/",
		"/":                     "/",
		"/s/abc":                "/s/abc",
		"/s/abc?tab=1":          "/s/abc?tab=1",
		"/portal":               "/portal",
		"/h/abc/":               "/",
		"https://evil.example/": "/",
		"//evil.example/x":      "/",
		"/\\evil.example":       "/",
		"/s/../admin":           "/",
		"javascript:alert(1)":   "/",
		"/login?next=/s/abc":    "/",
		"/portal/login":         "/",
	}
	for input, want := range cases {
		if got := sanitizeNext(input); got != want {
			t.Errorf("sanitizeNext(%q)=%q, want %q", input, got, want)
		}
	}
}

func TestIndexRedirectsWhenUnauthenticated(t *testing.T) {
	p := New(&fakeBackend{authErr: http.ErrNoCookie})
	recorder := httptest.NewRecorder()
	p.Index(recorder, httptest.NewRequest(http.MethodGet, "/portal", nil))
	if recorder.Code != http.StatusFound {
		t.Fatalf("expected redirect, got %d", recorder.Code)
	}
	if location := recorder.Header().Get("Location"); location != "/login?next=%2Fportal" {
		t.Fatalf("unexpected login redirect %q", location)
	}
}

func TestErrorPageHasNoScriptsAndIsSafe(t *testing.T) {
	p := New(&fakeBackend{authErr: http.ErrNoCookie})
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/h/abc/", nil)
	p.Error(recorder, request, http.StatusServiceUnavailable, "host_offline")
	body := recorder.Body.String()
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d", recorder.Code)
	}
	for _, want := range []string{"工作机不在线", "返回宿主列表", "viewport"} {
		if !strings.Contains(body, want) {
			t.Errorf("error page missing %q", want)
		}
	}
	if strings.Contains(strings.ToLower(body), "<script") {
		t.Error("portal pages must not contain inline scripts")
	}
	if got := recorder.Header().Get("Content-Security-Policy"); !strings.Contains(got, "default-src 'none'") {
		t.Errorf("missing strict CSP: %q", got)
	}
	if got := recorder.Header().Get("Referrer-Policy"); got != "no-referrer" {
		t.Errorf("unexpected referrer policy %q", got)
	}
}

func TestLoginPageUsesSameOriginReferrerPolicy(t *testing.T) {
	p := New(&fakeBackend{authErr: http.ErrNoCookie})
	recorder := httptest.NewRecorder()
	p.LoginPage(recorder, httptest.NewRequest(http.MethodGet, "/login", nil))
	if got := recorder.Header().Get("Referrer-Policy"); got != "same-origin" {
		t.Fatalf("login page should keep its own form Origin usable, got policy %q", got)
	}
}

type richBackend struct {
	fakeBackend
}

func TestIndexRendersHostsAgentsAndEmptyState(t *testing.T) {
	backend := &fakeBackend{
		principal: Principal{UserID: "u1", Email: "user@example.com"},
		hosts: []Host{
			{ID: "host-1", Name: "WK-HOME", Kind: "desktop", Online: true,
				Agents: []Agent{{Harness: "codex", State: "ready", Version: "0.167.0"}, {Harness: "claude", State: "unavailable", Reason: "not logged in"}}},
			{ID: "host-2", Name: "offline-box", Kind: "server", Online: false},
		},
	}
	p := New(backend)
	recorder := httptest.NewRecorder()
	p.Index(recorder, httptest.NewRequest(http.MethodGet, "/portal", nil))
	body := recorder.Body.String()
	for _, want := range []string{"WK-HOME", "codex", "unavailable", "not logged in", "offline-box", "工作机不在线"} {
		if !strings.Contains(body, want) {
			t.Errorf("portal index missing %q", want)
		}
	}
	if strings.Contains(body, "/h/") {
		t.Error("portal index must not link to the retired /h/ gateway")
	}
	if strings.Contains(body, "还没有设备") {
		t.Error("host list must not render the empty state")
	}

	empty := New(&fakeBackend{principal: Principal{UserID: "u1", Email: "u@example.com"}})
	recorder = httptest.NewRecorder()
	empty.Index(recorder, httptest.NewRequest(http.MethodGet, "/portal", nil))
	if !strings.Contains(recorder.Body.String(), "还没有设备") {
		t.Error("empty host list must render the install guidance empty state")
	}
}

func loginForm(t *testing.T, origin, fetchSite string) *http.Request {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/portal/login", strings.NewReader("email=user@example.com&password=longenough&next=%2Fportal"))
	request.Host = "portal.example"
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if origin != "" {
		request.Header.Set("Origin", origin)
	}
	if fetchSite != "" {
		request.Header.Set("Sec-Fetch-Site", fetchSite)
	}
	return request
}

func TestLoginSubmitAcceptsNullOriginFromSameOriginForm(t *testing.T) {
	p := New(&fakeBackend{loginNext: "/portal"})
	recorder := httptest.NewRecorder()
	p.LoginSubmit(recorder, loginForm(t, "null", "same-origin"))
	if recorder.Code != http.StatusSeeOther {
		t.Fatalf("null-origin same-origin form post must log in, got %d %s", recorder.Code, recorder.Body.String())
	}
	if location := recorder.Header().Get("Location"); location != "/portal" {
		t.Fatalf("unexpected redirect %q", location)
	}
}

func TestLoginSubmitAcceptsClientWithoutOriginHeaders(t *testing.T) {
	p := New(&fakeBackend{loginNext: "/portal"})
	recorder := httptest.NewRecorder()
	p.LoginSubmit(recorder, loginForm(t, "", ""))
	if recorder.Code != http.StatusSeeOther {
		t.Fatalf("API-style login without Origin must keep working, got %d", recorder.Code)
	}
}

func TestLoginSubmitRedirectsToClientDeepLink(t *testing.T) {
	p := New(&fakeBackend{loginNext: "/s/abc"})
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/portal/login",
		strings.NewReader("email=user@example.com&password=longenough&next=%2Fs%2Fabc"))
	request.Host = "portal.example"
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	p.LoginSubmit(recorder, request)
	if recorder.Code != http.StatusSeeOther {
		t.Fatalf("login must succeed, got %d %s", recorder.Code, recorder.Body.String())
	}
	if location := recorder.Header().Get("Location"); location != "/s/abc" {
		t.Fatalf("login must return to the client deep link, got %q", location)
	}
}

func TestLoginSubmitRejectsNullOriginWithoutFetchMetadata(t *testing.T) {
	p := New(&fakeBackend{loginNext: "/portal"})
	recorder := httptest.NewRecorder()
	p.LoginSubmit(recorder, loginForm(t, "null", ""))
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("null origin without same-origin metadata must be rejected, got %d", recorder.Code)
	}
}

func TestLoginSubmitRejectsCrossSiteFetchMetadata(t *testing.T) {
	p := New(&fakeBackend{loginNext: "/portal"})
	recorder := httptest.NewRecorder()
	p.LoginSubmit(recorder, loginForm(t, "", "cross-site"))
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("cross-site fetch metadata must be rejected, got %d", recorder.Code)
	}
}

func TestLoginSubmitRejectsCrossOrigin(t *testing.T) {
	p := New(&fakeBackend{})
	request := httptest.NewRequest(http.MethodPost, "/portal/login", strings.NewReader("email=a@b.c&password=longenough&next=/portal"))
	request.Host = "portal.example"
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Origin", "https://evil.example")
	recorder := httptest.NewRecorder()
	p.LoginSubmit(recorder, request)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("cross-origin login must be 403, got %d", recorder.Code)
	}
}

// TestSameOriginFormPostOrigins pins the form-origin policy: the bundled Tauri
// app WebView may post the fused login form cross-origin, while every real web
// origin keeps the same-origin rule and opaque (null) origins stay restricted.
func TestPortalSameOriginFormPostOrigins(t *testing.T) {
	cases := []struct {
		name      string
		origin    string
		fetchSite string
		host      string
		want      bool
	}{
		{name: "same origin", origin: "https://portal.example", fetchSite: "same-origin", host: "portal.example", want: true},
		{name: "same host other scheme", origin: "http://portal.example", host: "portal.example", want: true},
		{name: "no origin with same-origin metadata", fetchSite: "same-origin", host: "portal.example", want: true},
		{name: "no origin with no metadata", host: "portal.example", want: true},
		{name: "no origin cross-site metadata", fetchSite: "cross-site", host: "portal.example", want: false},
		{name: "null origin same-origin metadata", origin: "null", fetchSite: "same-origin", host: "portal.example", want: true},
		{name: "null origin none metadata", origin: "null", fetchSite: "none", host: "portal.example", want: true},
		{name: "null origin cross-site metadata", origin: "null", fetchSite: "cross-site", host: "portal.example", want: false},
		{name: "tauri webkitgtk app origin", origin: "tauri://localhost", fetchSite: "cross-site", host: "portal.example", want: true},
		{name: "tauri windows android app origin", origin: "http://tauri.localhost", fetchSite: "cross-site", host: "portal.example", want: true},
		{name: "tauri https app origin", origin: "https://tauri.localhost", fetchSite: "cross-site", host: "portal.example", want: true},
		{name: "tauri app origin uppercase", origin: "HTTP://TAURI.LOCALHOST", fetchSite: "cross-site", host: "portal.example", want: true},
		{name: "foreign origin", origin: "https://evil.example", fetchSite: "cross-site", host: "portal.example", want: false},
		{name: "tauri lookalike host", origin: "https://tauri.localhost.evil.example", fetchSite: "cross-site", host: "portal.example", want: false},
		{name: "tauri scheme foreign host", origin: "tauri://evil.example", fetchSite: "cross-site", host: "portal.example", want: false},
		{name: "tauri-ish scheme", origin: "taurievil://localhost", fetchSite: "cross-site", host: "portal.example", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/portal/login", strings.NewReader(""))
			request.Host = tc.host
			if tc.origin != "" {
				request.Header.Set("Origin", tc.origin)
			}
			if tc.fetchSite != "" {
				request.Header.Set("Sec-Fetch-Site", tc.fetchSite)
			}
			if got := sameOriginFormPost(request); got != tc.want {
				t.Fatalf("sameOriginFormPost(origin=%q, sec-fetch-site=%q) = %v, want %v", tc.origin, tc.fetchSite, got, tc.want)
			}
		})
	}
}

func TestPortalLoginSubmitAcceptsTauriAppOrigin(t *testing.T) {
	for _, origin := range []string{"tauri://localhost", "http://tauri.localhost", "https://tauri.localhost"} {
		t.Run(origin, func(t *testing.T) {
			p := New(&fakeBackend{loginNext: "/"})
			recorder := httptest.NewRecorder()
			request := loginForm(t, origin, "cross-site")
			p.LoginSubmit(recorder, request)
			if recorder.Code != http.StatusSeeOther {
				t.Fatalf("tauri app form post must log in, got %d %s", recorder.Code, recorder.Body.String())
			}
			if location := recorder.Header().Get("Location"); location != "/" {
				t.Fatalf("unexpected redirect %q", location)
			}
		})
	}
}

func TestLoginPageRedirectsWhenAlreadyAuthenticated(t *testing.T) {
	p := New(&fakeBackend{principal: Principal{UserID: "u1", Email: "user@example.com"}})
	recorder := httptest.NewRecorder()
	p.LoginPage(recorder, httptest.NewRequest(http.MethodGet, "/login?next=%2Fs%2Fabc", nil))
	if recorder.Code != http.StatusSeeOther {
		t.Fatalf("authenticated login page must redirect, got %d", recorder.Code)
	}
	if location := recorder.Header().Get("Location"); location != "/s/abc" {
		t.Fatalf("unexpected redirect target %q", location)
	}
}

func TestRegisterPageRedirectsWhenAlreadyAuthenticated(t *testing.T) {
	p := New(&fakeBackend{principal: Principal{UserID: "u1", Email: "user@example.com"}})
	recorder := httptest.NewRecorder()
	p.RegisterPage(recorder, httptest.NewRequest(http.MethodGet, "/register?next=%2Fportal", nil))
	if recorder.Code != http.StatusSeeOther {
		t.Fatalf("authenticated register page must redirect, got %d", recorder.Code)
	}
	if location := recorder.Header().Get("Location"); location != "/portal" {
		t.Fatalf("unexpected redirect target %q", location)
	}
}

func TestLoginPageDefaultsToClientRoot(t *testing.T) {
	p := New(&fakeBackend{authErr: http.ErrNoCookie})
	recorder := httptest.NewRecorder()
	p.LoginPage(recorder, httptest.NewRequest(http.MethodGet, "/login", nil))
	body := recorder.Body.String()
	if !strings.Contains(body, `name="next" value="/"`) {
		t.Fatalf("default next target must be /, got: %s", body)
	}
}

func TestLoginPageHandsUnauthenticatedAppWindowBackToConnect(t *testing.T) {
	p := New(&fakeBackend{authErr: http.ErrNoCookie})
	recorder := httptest.NewRecorder()
	p.LoginPage(recorder, httptest.NewRequest(http.MethodGet, "/login?next=%2F&origin="+url.QueryEscape("http://tauri.localhost"), nil))
	if recorder.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", recorder.Code)
	}
	if location := recorder.Header().Get("Location"); location != "http://tauri.localhost/connect.html?resume=failed" {
		t.Fatalf("location = %q", location)
	}
	cookie := findCookie(recorder.Result().Cookies(), appOriginCookie)
	if cookie == nil || cookie.Value != "http://tauri.localhost" {
		t.Fatalf("origin cookie = %#v", cookie)
	}
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" {
		t.Fatalf("origin cookie attributes = %#v", cookie)
	}
}

func TestLoginPageAppWindowStillReachesNextWhenAuthenticated(t *testing.T) {
	p := New(&fakeBackend{principal: Principal{UserID: "u1", Email: "user@example.com"}})
	recorder := httptest.NewRecorder()
	p.LoginPage(recorder, httptest.NewRequest(http.MethodGet, "/login?next=%2Fs%2Fabc&origin="+url.QueryEscape("tauri://localhost"), nil))
	if recorder.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303", recorder.Code)
	}
	if location := recorder.Header().Get("Location"); location != "/s/abc" {
		t.Fatalf("location = %q", location)
	}
}

func TestLoginPageKeepsFormForUntrustedOrigin(t *testing.T) {
	p := New(&fakeBackend{authErr: http.ErrNoCookie})
	recorder := httptest.NewRecorder()
	p.LoginPage(recorder, httptest.NewRequest(http.MethodGet, "/login?origin="+url.QueryEscape("https://evil.example"), nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	if location := recorder.Header().Get("Location"); location != "" {
		t.Fatalf("untrusted origin must not redirect, got %q", location)
	}
	if strings.Contains(recorder.Body.String(), "evil.example") {
		t.Fatal("login page must not echo an untrusted origin")
	}
}

func TestLoginPageUsesRememberedAppOrigin(t *testing.T) {
	p := New(&fakeBackend{authErr: http.ErrNoCookie})
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/login?next=%2Fs%2Fabc", nil)
	request.AddCookie(&http.Cookie{Name: appOriginCookie, Value: "tauri://localhost"})
	p.LoginPage(recorder, request)
	if recorder.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", recorder.Code)
	}
	if location := recorder.Header().Get("Location"); location != "tauri://localhost/connect.html?resume=failed" {
		t.Fatalf("location = %q", location)
	}
}

func TestLoginPageDropsForgedOriginCookie(t *testing.T) {
	p := New(&fakeBackend{authErr: http.ErrNoCookie})
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/login", nil)
	request.AddCookie(&http.Cookie{Name: appOriginCookie, Value: "https://evil.example"})
	p.LoginPage(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	if location := recorder.Header().Get("Location"); location != "" {
		t.Fatalf("forged origin must not redirect, got %q", location)
	}
}

func TestLoginPageAppWindowKeepsPasswordFormForPendingGoogleLink(t *testing.T) {
	p := New(&fakeBackend{
		googleEnabled:          true,
		pendingGoogleLinkEmail: "me@gmail.com",
		authErr:                errors.New("no session"),
	})
	recorder := httptest.NewRecorder()
	p.LoginPage(recorder, httptest.NewRequest(http.MethodGet, "/login?next=%2Fauth%2Fgoogle%2Flink&origin="+url.QueryEscape("http://tauri.localhost"), nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	if !strings.Contains(recorder.Body.String(), "正在绑定 Google 账号") {
		t.Fatalf("pending link flow must keep the login form: %s", recorder.Body.String())
	}
}

func TestLoginPageOriginCookieIsSecureBehindTLSProxy(t *testing.T) {
	p := New(&fakeBackend{authErr: http.ErrNoCookie})
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/login?origin="+url.QueryEscape("https://tauri.localhost"), nil)
	request.Header.Set("X-Forwarded-Proto", "https")
	p.LoginPage(recorder, request)
	cookie := findCookie(recorder.Result().Cookies(), appOriginCookie)
	if cookie == nil || !cookie.Secure {
		t.Fatalf("origin cookie must be Secure over TLS, got %#v", cookie)
	}
}

func TestTauriAppOriginAcceptsOnlyBundledShells(t *testing.T) {
	allowed := map[string]string{
		"http://tauri.localhost":              "http://tauri.localhost",
		"https://tauri.localhost":             "https://tauri.localhost",
		"tauri://localhost":                   "tauri://localhost",
		"TAURI://LOCALHOST/":                  "tauri://localhost",
		"http://tauri.localhost/connect.html": "http://tauri.localhost",
	}
	for input, want := range allowed {
		if got := tauriAppOrigin(input); got != want {
			t.Errorf("tauriAppOrigin(%q) = %q, want %q", input, got, want)
		}
	}
	for _, input := range []string{
		"",
		"https://tauri.localhost.evil.example",
		"https://tauri.localhost?x=1",
		"https://tauri.localhost#frag",
		"https://user@tauri.localhost",
		"https://tauri.localhost:8443",
		"javascript:alert(1)",
		"//tauri.localhost",
	} {
		if got := tauriAppOrigin(input); got != "" {
			t.Errorf("tauriAppOrigin(%q) = %q, want rejection", input, got)
		}
	}
}

func findCookie(cookies []*http.Cookie, name string) *http.Cookie {
	for _, cookie := range cookies {
		if cookie.Name == name {
			return cookie
		}
	}
	return nil
}

func TestLoginPageEscapesNextAndEmail(t *testing.T) {
	p := New(&fakeBackend{authErr: http.ErrNoCookie})
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/login?next=%2Fs%2Fabc", nil)
	p.LoginPage(recorder, request)
	body := recorder.Body.String()
	if !strings.Contains(body, `value="/s/abc"`) {
		t.Fatalf("login form must preserve the sanitized next target: %s", body)
	}
	if strings.Contains(strings.ToLower(body), "<script") {
		t.Error("login page must not contain inline scripts")
	}
}

func TestRegisterSubmitCreatesAccountAndRedirects(t *testing.T) {
	backend := &fakeBackend{registerNext: "/s/abc"}
	p := New(backend)
	form := url.Values{
		"email":    []string{"new@example.com"},
		"name":     []string{"New User"},
		"password": []string{"password123"},
		"confirm":  []string{"password123"},
		"next":     []string{"/s/abc"},
	}
	req := httptest.NewRequest(http.MethodPost, "http://example.com/portal/register", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://example.com")
	recorder := httptest.NewRecorder()
	p.RegisterSubmit(recorder, req)
	if recorder.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d: %s", recorder.Code, recorder.Body.String())
	}
	if location := recorder.Header().Get("Location"); location != "/s/abc" {
		t.Fatalf("unexpected redirect %q", location)
	}
}

func TestRegisterSubmitRejectsMismatchedPasswords(t *testing.T) {
	p := New(&fakeBackend{})
	form := url.Values{
		"email":    []string{"new@example.com"},
		"password": []string{"password123"},
		"confirm":  []string{"password124"},
	}
	req := httptest.NewRequest(http.MethodPost, "http://example.com/portal/register", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://example.com")
	recorder := httptest.NewRecorder()
	p.RegisterSubmit(recorder, req)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", recorder.Code)
	}
	if !strings.Contains(recorder.Body.String(), "密码不一致") {
		t.Fatalf("expected mismatch error, got %s", recorder.Body.String())
	}
}

func TestRegisterPageShowsInviteCodeFieldWhenRequired(t *testing.T) {
	backend := &fakeBackend{registrationRequiresCode: true, authErr: errors.New("no session")}
	p := New(backend)
	recorder := httptest.NewRecorder()
	p.RegisterPage(recorder, httptest.NewRequest(http.MethodGet, "/register", nil))
	body := recorder.Body.String()
	if !strings.Contains(body, `name="code"`) {
		t.Fatalf("register page is missing the invite code field: %s", body)
	}
	if !strings.Contains(body, "邀请制") {
		t.Fatalf("register page is missing the invite-only notice")
	}
}

func TestRegisterSubmitMapsInviteErrors(t *testing.T) {
	cases := map[error]string{
		ErrRegistrationInviteRequired: "注册需要邀请码",
		ErrRegistrationCodeInvalid:    "注册码无效",
		ErrRegistrationClosed:         "注册人数已达上限",
	}
	for registerErr, want := range cases {
		backend := &fakeBackend{registerErr: registerErr}
		p := New(backend)
		recorder := httptest.NewRecorder()
		body := "email=new%40example.com&password=longenough&confirm=longenough&next=%2F"
		request := httptest.NewRequest(http.MethodPost, "/portal/register", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		p.RegisterSubmit(recorder, request)
		if recorder.Code != http.StatusForbidden {
			t.Fatalf("%v: status = %d, want 403", registerErr, recorder.Code)
		}
		if !strings.Contains(recorder.Body.String(), want) {
			t.Fatalf("%v: body missing %q", registerErr, want)
		}
	}
}

func TestEmailVerifiedPageShowsStatus(t *testing.T) {
	cases := map[string]string{
		"success": "邮箱验证成功",
		"error":   "验证暂时未完成",
		"invalid": "验证链接无效或已过期",
		"":        "验证链接无效或已过期",
		"bogus":   "验证链接无效或已过期",
	}
	p := New(&fakeBackend{})
	for status, want := range cases {
		recorder := httptest.NewRecorder()
		p.EmailVerifiedPage(recorder, httptest.NewRequest(http.MethodGet, "/auth/email/verified?status="+status, nil))
		if recorder.Code != http.StatusOK {
			t.Fatalf("%q: status = %d, want 200", status, recorder.Code)
		}
		if !strings.Contains(recorder.Body.String(), want) {
			t.Fatalf("%q: body missing %q", status, want)
		}
		if got := recorder.Header().Get("Referrer-Policy"); got != "no-referrer" {
			t.Fatalf("%q: Referrer-Policy = %q", status, got)
		}
	}
}

func TestGoogleLinkPageRedirectsAnonymousUsersToLogin(t *testing.T) {
	p := New(&fakeBackend{googleEnabled: true, authErr: errors.New("no session")})
	recorder := httptest.NewRecorder()
	p.GoogleLinkPage(recorder, httptest.NewRequest(http.MethodGet, "/auth/google/link", nil))
	if recorder.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", recorder.Code)
	}
	if got := recorder.Header().Get("Location"); got != "/login?next=%2Fauth%2Fgoogle%2Flink" {
		t.Fatalf("location = %q", got)
	}
}

func TestGoogleLinkPageShowsBothAccounts(t *testing.T) {
	p := New(&fakeBackend{
		principal:     Principal{UserID: "u1", Email: "me@example.com"},
		googleEnabled: true,
		googleLink:    GoogleLink{AccountEmail: "me@example.com", GoogleEmail: "me@gmail.com"},
	})
	recorder := httptest.NewRecorder()
	p.GoogleLinkPage(recorder, httptest.NewRequest(http.MethodGet, "/auth/google/link", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	body := recorder.Body.String()
	for _, want := range []string{"确认绑定", "me@gmail.com", "me@example.com", "/portal/google/link"} {
		if !strings.Contains(body, want) {
			t.Fatalf("body missing %q", want)
		}
	}
}

func TestGoogleLinkPageReportsExpiredChallenge(t *testing.T) {
	p := New(&fakeBackend{
		principal:     Principal{UserID: "u1", Email: "me@example.com"},
		googleEnabled: true,
		googleLinkErr: ErrGoogleLinkExpired,
	})
	recorder := httptest.NewRecorder()
	p.GoogleLinkPage(recorder, httptest.NewRequest(http.MethodGet, "/auth/google/link", nil))
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "已经过期") {
		t.Fatalf("status = %d body = %s", recorder.Code, recorder.Body.String())
	}
}

func TestGoogleLinkPageHiddenWhenGoogleIsNotConfigured(t *testing.T) {
	p := New(&fakeBackend{principal: Principal{UserID: "u1"}})
	recorder := httptest.NewRecorder()
	p.GoogleLinkPage(recorder, httptest.NewRequest(http.MethodGet, "/auth/google/link", nil))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", recorder.Code)
	}
}

func TestGoogleLinkSubmitConfirmsAndRedirects(t *testing.T) {
	backend := &fakeBackend{principal: Principal{UserID: "u1", Email: "me@example.com"}, googleEnabled: true}
	p := New(backend)
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/portal/google/link", strings.NewReader(""))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	p.GoogleLinkSubmit(recorder, request)
	if recorder.Code != http.StatusSeeOther || recorder.Header().Get("Location") != "/" {
		t.Fatalf("status = %d location = %q", recorder.Code, recorder.Header().Get("Location"))
	}
	if backend.confirmGoogleLinkCalls != 1 {
		t.Fatalf("confirm calls = %d", backend.confirmGoogleLinkCalls)
	}
}

func TestGoogleLinkSubmitShowsMismatch(t *testing.T) {
	p := New(&fakeBackend{
		principal:            Principal{UserID: "u1", Email: "me@example.com"},
		googleEnabled:        true,
		googleLink:           GoogleLink{AccountEmail: "me@example.com", GoogleEmail: "me@gmail.com"},
		confirmGoogleLinkErr: ErrGoogleLinkMismatch,
	})
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/portal/google/link", strings.NewReader(""))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	p.GoogleLinkSubmit(recorder, request)
	if recorder.Code != http.StatusConflict || !strings.Contains(recorder.Body.String(), "另一个 Waystation 账号") {
		t.Fatalf("status = %d body = %s", recorder.Code, recorder.Body.String())
	}
}

func TestLoginPageExplainsPendingGoogleLink(t *testing.T) {
	p := New(&fakeBackend{googleEnabled: true, pendingGoogleLinkEmail: "me@gmail.com", authErr: errors.New("no session")})
	recorder := httptest.NewRecorder()
	p.LoginPage(recorder, httptest.NewRequest(http.MethodGet, "/login?next=%2Fauth%2Fgoogle%2Flink", nil))
	body := recorder.Body.String()
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
	if !strings.Contains(body, "正在绑定 Google 账号") || !strings.Contains(body, "me@gmail.com") {
		t.Fatalf("login page missing binding hint: %s", body)
	}
	if !strings.Contains(body, `value="me@gmail.com"`) {
		t.Fatal("login page did not prefill the Google email")
	}
}
