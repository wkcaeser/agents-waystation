package internal

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func nativeSignIn(t *testing.T, client *http.Client, baseURL, idToken, platform string) *http.Response {
	t.Helper()
	return postJSON(t, client, baseURL+"/api/v1/auth/google/native", map[string]any{
		"idToken":  idToken,
		"platform": platform,
	})
}

func decodeNext(t *testing.T, response *http.Response) string {
	t.Helper()
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("native sign-in status = %d, body = %s", response.StatusCode, body)
	}
	var body struct {
		Next string `json:"next"`
	}
	if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	return body.Next
}

func TestGoogleNativeSignsInAndroid(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	subject := "google-native-" + uuid.NewString()
	email := "native-" + strings.ReplaceAll(uuid.NewString(), "-", "") + "@example.com"
	env := newGoogleTestEnv(t, store, googleIdentity{
		Sub: subject, Email: email, EmailVerified: true, Name: "Native User",
	})
	idToken := env.provider.idToken(t)

	next := decodeNext(t, nativeSignIn(t, env.client, env.httpServer.URL, idToken, "android"))
	if !strings.Contains(next, "/auth/app/boot?ticket=") {
		t.Fatalf("next = %q", next)
	}
	parsedNext, err := url.Parse(next)
	if err != nil {
		t.Fatal(err)
	}
	bootURL := env.httpServer.URL + parsedNext.RequestURI()
	boot, err := env.client.Get(bootURL)
	if err != nil {
		t.Fatal(err)
	}
	boot.Body.Close()
	if boot.StatusCode != http.StatusFound || boot.Header.Get("Location") != "/" {
		t.Fatalf("boot status = %d location = %q", boot.StatusCode, boot.Header.Get("Location"))
	}
	if cookie := responseCookie(boot, "ws_session"); cookie == nil || cookie.Value == "" {
		t.Fatal("boot did not set the access cookie")
	}
	me, err := env.client.Get(env.httpServer.URL + "/api/v1/auth/me")
	if err != nil {
		t.Fatal(err)
	}
	defer me.Body.Close()
	if me.StatusCode != http.StatusOK {
		t.Fatalf("auth/me status = %d", me.StatusCode)
	}
	var meBody struct {
		User struct {
			Email         string `json:"email"`
			EmailVerified bool   `json:"emailVerified"`
		} `json:"user"`
	}
	if err := json.NewDecoder(me.Body).Decode(&meBody); err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(meBody.User.Email, email) || !meBody.User.EmailVerified {
		t.Fatalf("signed-in user = %+v", meBody.User)
	}

	// The ticket is single use.
	replay, err := env.client.Get(bootURL)
	if err != nil {
		t.Fatal(err)
	}
	replay.Body.Close()
	if replay.StatusCode != http.StatusBadRequest {
		t.Fatalf("replayed ticket status = %d", replay.StatusCode)
	}
}

func TestGoogleNativeRejectsForeignAudience(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	env := newGoogleTestEnv(t, store, googleIdentity{
		Sub: "google-native-aud-" + uuid.NewString(), Email: "aud-" + uuid.NewString() + "@example.com", EmailVerified: true,
	})
	env.provider.configure(func(p *fakeGoogleOIDCProvider) { p.audienceOverride = "another-client" })
	response := nativeSignIn(t, env.client, env.httpServer.URL, env.provider.idToken(t), "android")
	defer response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("status = %d body = %s", response.StatusCode, body)
	}
}

func TestGoogleNativeLinksExistingAccount(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	subject := "google-native-link-" + uuid.NewString()
	email := "native-link-" + strings.ReplaceAll(uuid.NewString(), "-", "") + "@example.com"
	env := newGoogleTestEnv(t, store, googleIdentity{
		Sub: subject, Email: email, EmailVerified: true, Name: "Native Link",
	})
	registerUser(t, env.client, env.httpServer.URL, email)

	next := decodeNext(t, nativeSignIn(t, env.client, env.httpServer.URL, env.provider.idToken(t), "desktop"))
	if !strings.Contains(next, "/auth/google/native-link?ticket=") {
		t.Fatalf("next = %q", next)
	}
	parsedNext, err := url.Parse(next)
	if err != nil {
		t.Fatal(err)
	}
	page, err := env.client.Get(env.httpServer.URL + parsedNext.RequestURI())
	if err != nil {
		t.Fatal(err)
	}
	pageBody, _ := io.ReadAll(page.Body)
	page.Body.Close()
	if page.StatusCode != http.StatusOK {
		t.Fatalf("link page status = %d", page.StatusCode)
	}
	for _, want := range []string{"确认绑定", email} {
		if !strings.Contains(string(pageBody), want) {
			t.Fatalf("link page missing %q", want)
		}
	}
	form := url.Values{"ticket": {parsedNext.Query().Get("ticket")}, "platform": {"desktop"}}
	response, err := env.client.PostForm(env.httpServer.URL+"/auth/google/native-link", form)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusFound || response.Header.Get("Location") != "/" {
		t.Fatalf("link confirm status = %d location = %q", response.StatusCode, response.Header.Get("Location"))
	}
	if identityCount(t, pool, "google", subject) != 1 {
		t.Fatal("native link did not create the oauth identity")
	}
	if cookie := responseCookie(response, "ws_session"); cookie == nil || cookie.Value == "" {
		t.Fatal("native link did not set the session cookie")
	}
}

func TestGoogleBrowserFallbackCompletesInApp(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	subject := "google-fallback-" + uuid.NewString()
	email := "fallback-" + strings.ReplaceAll(uuid.NewString(), "-", "") + "@example.com"
	env := newGoogleTestEnv(t, store, googleIdentity{
		Sub: subject, Email: email, EmailVerified: true, Name: "Fallback",
	})
	state := env.beginLogin(t)
	setTestCookie(t, env.client, env.httpServer.URL, oauthAppCookie, "android", "/")
	callback := env.callback(t, state)
	callback.Body.Close()
	if callback.StatusCode != http.StatusFound {
		t.Fatalf("callback status = %d", callback.StatusCode)
	}
	location := callback.Header.Get("Location")
	if !strings.Contains(location, "/auth/app/complete?code=") {
		t.Fatalf("callback location = %q", location)
	}
	parsedLocation, err := url.Parse(location)
	if err != nil {
		t.Fatal(err)
	}
	complete, err := env.client.Get(env.httpServer.URL + parsedLocation.RequestURI())
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(complete.Body)
	complete.Body.Close()
	if complete.StatusCode != http.StatusOK || !strings.Contains(string(body), "登录码") {
		t.Fatalf("complete page status = %d body = %s", complete.StatusCode, body)
	}
	code := parsedLocation.Query().Get("code")
	boot, err := env.client.Get(env.httpServer.URL + "/auth/app/boot?code=" + url.QueryEscape(code))
	if err != nil {
		t.Fatal(err)
	}
	boot.Body.Close()
	if boot.StatusCode != http.StatusFound || boot.Header.Get("Location") != "/" {
		t.Fatalf("boot status = %d location = %q", boot.StatusCode, boot.Header.Get("Location"))
	}
	if cookie := responseCookie(boot, "ws_session"); cookie == nil || cookie.Value == "" {
		t.Fatal("browser fallback boot did not set the session cookie")
	}
}

func TestGoogleAppLinkConfirmWithoutPassword(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	subject := "google-app-link-" + uuid.NewString()
	email := "app-link-" + strings.ReplaceAll(uuid.NewString(), "-", "") + "@example.com"
	env := newGoogleTestEnv(t, store, googleIdentity{
		Sub: subject, Email: email, EmailVerified: true, Name: "App Link",
	})
	registerUser(t, env.client, env.httpServer.URL, email)

	// The app opens the browser without a session: the shell-started flow must
	// confirm through the Google-verified email instead of the password.
	if jar, err := cookiejar.New(nil); err == nil {
		env.client.Jar = jar
	}
	state := env.beginLogin(t)
	setTestCookie(t, env.client, env.httpServer.URL, oauthAppCookie, "android", "/")
	callback := env.callback(t, state)
	callback.Body.Close()
	if callback.StatusCode != http.StatusFound || !strings.HasSuffix(callback.Header.Get("Location"), "/auth/google/link") {
		t.Fatalf("callback status = %d location = %q", callback.StatusCode, callback.Header.Get("Location"))
	}
	page, err := env.client.Get(env.httpServer.URL + "/auth/google/link")
	if err != nil {
		t.Fatal(err)
	}
	pageBody, _ := io.ReadAll(page.Body)
	page.Body.Close()
	if page.StatusCode != http.StatusOK {
		t.Fatalf("link page status = %d body = %s", page.StatusCode, pageBody)
	}
	form := url.Values{}
	request, err := http.NewRequest(http.MethodPost, env.httpServer.URL+"/portal/google/link", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := env.client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusSeeOther {
		t.Fatalf("link confirm status = %d", response.StatusCode)
	}
	target := response.Header.Get("Location")
	if !strings.Contains(target, "/auth/app/complete?code=") {
		t.Fatalf("link confirm location = %q", target)
	}
	if identityCount(t, pool, "google", subject) != 1 {
		t.Fatal("app link confirmation did not bind the identity")
	}
}
