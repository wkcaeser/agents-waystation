package internal

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

const (
	testAppOAuthState     = "app-state-0123456789abcdef0123456789"
	testAppOAuthVerifier  = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" // 43 unreserved chars
	testAppOAuthVerifier2 = "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
)

func newAppOAuthTestEnv(t *testing.T) *googleTestEnv {
	t.Helper()
	pool := testStorePool(t)
	store := NewStore(pool)
	subject := "google-app-oauth-" + uuid.NewString()
	email := "app-oauth-" + strings.ReplaceAll(uuid.NewString(), "-", "") + "@example.com"
	return newGoogleTestEnv(t, store, googleIdentity{
		Sub: subject, Email: email, EmailVerified: true, Name: "App OAuth",
	})
}

// startMobileLogin drives the real start endpoint with PKCE parameters and
// primes the fake provider with the nonce from the auth URL. It returns the
// provider's OAuth state (the value the callback must echo).
func startMobileLogin(t *testing.T, env *googleTestEnv, verifier, state string) string {
	t.Helper()
	startURL := env.httpServer.URL + "/api/v1/auth/google/start?app=android" +
		"&redirect_uri=" + url.QueryEscape(appOAuthRedirectURI) +
		"&code_challenge=" + url.QueryEscape(appPKCEChallenge(verifier)) +
		"&code_challenge_method=S256" +
		"&state=" + url.QueryEscape(state)
	response, err := env.client.Get(startURL)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusFound {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("start status = %d, body = %s", response.StatusCode, body)
	}
	location := response.Header.Get("Location")
	if !strings.HasPrefix(location, env.provider.server.URL+"/auth?") {
		t.Fatalf("start redirect = %q", location)
	}
	authURL, err := url.Parse(location)
	if err != nil {
		t.Fatal(err)
	}
	query := authURL.Query()
	env.provider.setNonce(query.Get("nonce"))
	return query.Get("state")
}

func callbackCode(t *testing.T, callback *http.Response) (code, state string) {
	t.Helper()
	defer callback.Body.Close()
	if callback.StatusCode != http.StatusFound {
		body, _ := io.ReadAll(callback.Body)
		t.Fatalf("callback status = %d, body = %s", callback.StatusCode, body)
	}
	location := callback.Header.Get("Location")
	if !strings.HasPrefix(location, appOAuthRedirectURI+"?") {
		t.Fatalf("callback redirect = %q", location)
	}
	parsed, err := url.Parse(location)
	if err != nil {
		t.Fatal(err)
	}
	return parsed.Query().Get("code"), parsed.Query().Get("state")
}

func exchangeAppOAuth(t *testing.T, env *googleTestEnv, code, verifier, redirectURI, clientID string) *http.Response {
	t.Helper()
	if redirectURI == "" {
		redirectURI = appOAuthRedirectURI
	}
	if clientID == "" {
		clientID = appOAuthClientID
	}
	return postJSON(t, env.client, env.httpServer.URL+"/api/v1/auth/app/token", map[string]any{
		"grant_type":    "authorization_code",
		"client_id":     clientID,
		"redirect_uri":  redirectURI,
		"code":          code,
		"code_verifier": verifier,
	})
}

func bootTarget(t *testing.T, response *http.Response) string {
	t.Helper()
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("token status = %d, body = %s", response.StatusCode, body)
	}
	var body struct {
		Next string `json:"next"`
	}
	if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body.Next, appBootPath+"?ticket=") {
		t.Fatalf("next = %q", body.Next)
	}
	return body.Next
}

func TestAppOAuthStartRejectsInvalidParameters(t *testing.T) {
	env := newAppOAuthTestEnv(t)
	challenge := appPKCEChallenge(testAppOAuthVerifier)
	cases := []struct {
		name  string
		query string
	}{
		{"wrong redirect", "app=android&redirect_uri=" + url.QueryEscape("https://evil.example/callback") + "&code_challenge=" + challenge + "&code_challenge_method=S256&state=" + testAppOAuthState},
		{"wrong method", "app=android&redirect_uri=" + url.QueryEscape(appOAuthRedirectURI) + "&code_challenge=" + challenge + "&code_challenge_method=plain&state=" + testAppOAuthState},
		{"short challenge", "app=android&redirect_uri=" + url.QueryEscape(appOAuthRedirectURI) + "&code_challenge=abc&code_challenge_method=S256&state=" + testAppOAuthState},
		{"missing state", "app=android&redirect_uri=" + url.QueryEscape(appOAuthRedirectURI) + "&code_challenge=" + challenge + "&code_challenge_method=S256"},
		{"desktop platform", "app=desktop&redirect_uri=" + url.QueryEscape(appOAuthRedirectURI) + "&code_challenge=" + challenge + "&code_challenge_method=S256&state=" + testAppOAuthState},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			response, err := env.client.Get(env.httpServer.URL + "/api/v1/auth/google/start?" + testCase.query)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			if response.StatusCode != http.StatusBadRequest {
				body, _ := io.ReadAll(response.Body)
				t.Fatalf("status = %d, body = %s", response.StatusCode, body)
			}
			if cookie := responseCookie(response, appOAuthRequestCookie); cookie != nil && cookie.Value != "" {
				t.Fatalf("invalid start set a request cookie: %+v", cookie)
			}
		})
	}
}

func TestAppOAuthStartStoresSignedRequest(t *testing.T) {
	env := newAppOAuthTestEnv(t)
	startMobileLogin(t, env, testAppOAuthVerifier, testAppOAuthState)

	response, err := env.client.Get(env.httpServer.URL + "/api/v1/auth/google/start?app=android" +
		"&redirect_uri=" + url.QueryEscape(appOAuthRedirectURI) +
		"&code_challenge=" + url.QueryEscape(appPKCEChallenge(testAppOAuthVerifier)) +
		"&code_challenge_method=S256&state=" + url.QueryEscape(testAppOAuthState))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	cookie := responseCookie(response, appOAuthRequestCookie)
	if cookie == nil || cookie.Value == "" {
		t.Fatal("start did not set the signed request cookie")
	}
	if !cookie.HttpOnly || cookie.Path != "/" || cookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("request cookie attributes = %+v", cookie)
	}
	request, ok := env.server.parseAppOAuthRequest(cookie.Value)
	if !ok {
		t.Fatal("signed request cookie did not parse")
	}
	if request.Platform != "android" || request.RedirectURI != appOAuthRedirectURI ||
		request.CodeChallenge != appPKCEChallenge(testAppOAuthVerifier) || request.State != testAppOAuthState {
		t.Fatalf("parsed request = %+v", request)
	}
}

func TestAppOAuthRequestSignatureIsRequired(t *testing.T) {
	env := newAppOAuthTestEnv(t)
	response, err := env.client.Get(env.httpServer.URL + "/api/v1/auth/google/start?app=android" +
		"&redirect_uri=" + url.QueryEscape(appOAuthRedirectURI) +
		"&code_challenge=" + url.QueryEscape(appPKCEChallenge(testAppOAuthVerifier)) +
		"&code_challenge_method=S256&state=" + url.QueryEscape(testAppOAuthState))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	cookie := responseCookie(response, appOAuthRequestCookie)
	if cookie == nil {
		t.Fatal("missing request cookie")
	}
	payload, signature, _ := strings.Cut(cookie.Value, ".")
	tamperedPayload := "A"
	if strings.HasPrefix(payload, "A") {
		tamperedPayload = "B"
	}
	if _, ok := env.server.parseAppOAuthRequest(tamperedPayload + payload[1:] + "." + signature); ok {
		t.Fatal("tampered request payload parsed")
	}
	if _, ok := env.server.parseAppOAuthRequest(payload + "." + signature + "A"); ok {
		t.Fatal("tampered request signature parsed")
	}
	expiredRequest := appOAuthRequest{
		Version: appOAuthRequestVersion, Platform: "android", RedirectURI: appOAuthRedirectURI,
		CodeChallenge: appPKCEChallenge(testAppOAuthVerifier), State: testAppOAuthState,
		ExpiresAt: time.Now().Add(-time.Minute).Unix(),
	}
	signed, err := env.server.signAppOAuthRequest(expiredRequest)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := env.server.parseAppOAuthRequest(signed); ok {
		t.Fatal("expired request parsed")
	}
}

func TestAppOAuthCallbackRedirectsToCustomScheme(t *testing.T) {
	env := newAppOAuthTestEnv(t)
	oauthState := startMobileLogin(t, env, testAppOAuthVerifier, testAppOAuthState)
	callback := env.callback(t, oauthState)
	code, state := callbackCode(t, callback)
	if code == "" {
		t.Fatal("callback did not return a code")
	}
	if state != testAppOAuthState {
		t.Fatalf("state = %q", state)
	}
	if cleared := responseCookie(callback, appOAuthRequestCookie); cleared != nil && cleared.MaxAge >= 0 && cleared.Value != "" {
		t.Fatalf("request cookie was not cleared: %+v", cleared)
	}
	if session := responseCookie(callback, "ws_session"); session != nil && session.Value != "" {
		t.Fatal("mobile callback must not sign the browser in")
	}
	if env.server.appOAuthCodes.size() != 1 {
		t.Fatalf("pending codes = %d", env.server.appOAuthCodes.size())
	}
}

func TestAppOAuthTokenExchangesCodeAndSignsIn(t *testing.T) {
	env := newAppOAuthTestEnv(t)
	oauthState := startMobileLogin(t, env, testAppOAuthVerifier, testAppOAuthState)
	callback := env.callback(t, oauthState)
	code, _ := callbackCode(t, callback)

	next := bootTarget(t, exchangeAppOAuth(t, env, code, testAppOAuthVerifier, "", ""))
	bootURL := env.httpServer.URL + next
	boot, err := env.client.Get(bootURL)
	if err != nil {
		t.Fatal(err)
	}
	defer boot.Body.Close()
	if boot.StatusCode != http.StatusFound {
		body, _ := io.ReadAll(boot.Body)
		t.Fatalf("boot status = %d, body = %s", boot.StatusCode, body)
	}
	if cookie := responseCookie(boot, "ws_session"); cookie == nil || cookie.Value == "" {
		t.Fatal("boot did not set a session cookie")
	}
	user, err := env.server.store.GetUserByEmail(context.Background(), env.provider.identity.Email)
	if err != nil {
		t.Fatal(err)
	}
	var platform string
	if err := env.server.store.Pool().QueryRow(context.Background(),
		`SELECT platform FROM devices WHERE user_id=$1 ORDER BY created_at DESC LIMIT 1`, user.ID).Scan(&platform); err != nil {
		t.Fatal(err)
	}
	if platform != "android" {
		t.Fatalf("device platform = %q", platform)
	}
}

func TestAppOAuthTokenRejectsReuse(t *testing.T) {
	env := newAppOAuthTestEnv(t)
	oauthState := startMobileLogin(t, env, testAppOAuthVerifier, testAppOAuthState)
	code, _ := callbackCode(t, env.callback(t, oauthState))

	first := exchangeAppOAuth(t, env, code, testAppOAuthVerifier, "", "")
	bootTarget(t, first)

	second := exchangeAppOAuth(t, env, code, testAppOAuthVerifier, "", "")
	defer second.Body.Close()
	if second.StatusCode != http.StatusBadRequest {
		body, _ := io.ReadAll(second.Body)
		t.Fatalf("reuse status = %d, body = %s", second.StatusCode, body)
	}
	if errBody := decodeAPIError(t, second); errBody.Error.Code != "invalid_grant" {
		t.Fatalf("error = %+v", errBody)
	}
}

func TestAppOAuthTokenBurnsCodeOnVerifierMismatch(t *testing.T) {
	env := newAppOAuthTestEnv(t)
	oauthState := startMobileLogin(t, env, testAppOAuthVerifier, testAppOAuthState)
	code, _ := callbackCode(t, env.callback(t, oauthState))

	wrong := exchangeAppOAuth(t, env, code, testAppOAuthVerifier2, "", "")
	defer wrong.Body.Close()
	if wrong.StatusCode != http.StatusBadRequest {
		t.Fatalf("wrong verifier status = %d", wrong.StatusCode)
	}
	after := exchangeAppOAuth(t, env, code, testAppOAuthVerifier, "", "")
	defer after.Body.Close()
	if after.StatusCode != http.StatusBadRequest {
		t.Fatalf("burned code status = %d", after.StatusCode)
	}
}

func TestAppOAuthCodeExpires(t *testing.T) {
	env := newAppOAuthTestEnv(t)
	oauthState := startMobileLogin(t, env, testAppOAuthVerifier, testAppOAuthState)
	code, _ := callbackCode(t, env.callback(t, oauthState))
	env.server.appOAuthCodes.now = func() time.Time { return time.Now().Add(appOAuthCodeTTL + time.Minute) }
	t.Cleanup(func() { env.server.appOAuthCodes.now = time.Now })

	response := exchangeAppOAuth(t, env, code, testAppOAuthVerifier, "", "")
	defer response.Body.Close()
	if response.StatusCode != http.StatusBadRequest {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("expired status = %d, body = %s", response.StatusCode, body)
	}
}

func TestAppOAuthTokenRejectsWrongClientAndRedirect(t *testing.T) {
	env := newAppOAuthTestEnv(t)
	oauthState := startMobileLogin(t, env, testAppOAuthVerifier, testAppOAuthState)
	code, _ := callbackCode(t, env.callback(t, oauthState))

	wrongClient := exchangeAppOAuth(t, env, code, testAppOAuthVerifier, "", "some-other-client")
	defer wrongClient.Body.Close()
	if wrongClient.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong client status = %d", wrongClient.StatusCode)
	}
	if errBody := decodeAPIError(t, wrongClient); errBody.Error.Code != "invalid_client" {
		t.Fatalf("error = %+v", errBody)
	}

	wrongRedirect := exchangeAppOAuth(t, env, code, testAppOAuthVerifier, "waystation://evil/callback", "")
	defer wrongRedirect.Body.Close()
	if wrongRedirect.StatusCode != http.StatusBadRequest {
		t.Fatalf("wrong redirect status = %d", wrongRedirect.StatusCode)
	}
	if errBody := decodeAPIError(t, wrongRedirect); errBody.Error.Code != "invalid_redirect" {
		t.Fatalf("error = %+v", errBody)
	}
}

func TestAppOAuthCallbackFallsBackForTamperedRequestCookie(t *testing.T) {
	env := newAppOAuthTestEnv(t)
	oauthState := startMobileLogin(t, env, testAppOAuthVerifier, testAppOAuthState)
	// Replace the signed request with a tampered copy; the callback must fall
	// back to the original 8-character hand-off instead of issuing a code.
	callbackURL, err := url.Parse(env.httpServer.URL + "/api/v1/auth/google/callback")
	if err != nil {
		t.Fatal(err)
	}
	cookies := env.client.Jar.Cookies(callbackURL)
	request, err := http.NewRequest(http.MethodGet, env.httpServer.URL+"/api/v1/auth/google/callback?state="+url.QueryEscape(oauthState)+"&code=test-code", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, cookie := range cookies {
		if cookie.Name == appOAuthRequestCookie {
			request.AddCookie(&http.Cookie{Name: cookie.Name, Value: cookie.Value + "x", Path: "/"})
			continue
		}
		request.AddCookie(cookie)
	}
	client := &http.Client{
		Timeout: 20 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusFound {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("status = %d, body = %s", response.StatusCode, body)
	}
	if location := response.Header.Get("Location"); !strings.Contains(location, appCompletePath) {
		t.Fatalf("expected legacy completion redirect, got %q", location)
	}
}

func TestAppOAuthDeepLinkForLinkedAccount(t *testing.T) {
	env := newAppOAuthTestEnv(t)
	// Materialize the account through a normal mobile login first.
	oauthState := startMobileLogin(t, env, testAppOAuthVerifier, testAppOAuthState)
	code, _ := callbackCode(t, env.callback(t, oauthState))
	bootTarget(t, exchangeAppOAuth(t, env, code, testAppOAuthVerifier, "", ""))
	user, err := env.server.store.GetUserByEmail(context.Background(), env.provider.identity.Email)
	if err != nil {
		t.Fatal(err)
	}

	request, err := env.server.signAppOAuthRequest(appOAuthRequest{
		Version: appOAuthRequestVersion, Platform: "android", RedirectURI: appOAuthRedirectURI,
		CodeChallenge: appPKCEChallenge(testAppOAuthVerifier), State: testAppOAuthState,
		ExpiresAt: time.Now().Add(appOAuthRequestTTL).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	httpRequest := httptest.NewRequest(http.MethodPost, "/portal/google/link", nil)
	httpRequest.AddCookie(&http.Cookie{Name: appOAuthRequestCookie, Value: request, Path: "/"})
	recorder := httptest.NewRecorder()
	target, ok := env.server.appOAuthDeepLink(recorder, httpRequest, user.ID)
	if !ok || !strings.HasPrefix(target, appOAuthRedirectURI+"?") {
		t.Fatalf("target = %q ok=%v", target, ok)
	}
	parsed, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Query().Get("state") != testAppOAuthState {
		t.Fatalf("state = %q", parsed.Query().Get("state"))
	}
	if cleared := responseCookie(recorder.Result(), appOAuthRequestCookie); cleared == nil || cleared.MaxAge >= 0 {
		t.Fatalf("request cookie was not cleared: %+v", cleared)
	}
}

func TestLegacyGoogleStartKeepsEightCharacterFlow(t *testing.T) {
	env := newAppOAuthTestEnv(t)
	response, err := env.client.Get(env.httpServer.URL + "/api/v1/auth/google/start?app=android")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusFound {
		t.Fatalf("start status = %d", response.StatusCode)
	}
	if cookie := responseCookie(response, appOAuthRequestCookie); cookie != nil && cookie.Value != "" {
		t.Fatal("legacy start must not set a request cookie")
	}
	location, err := url.Parse(response.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	providerState := location.Query().Get("state")
	env.provider.setNonce(location.Query().Get("nonce"))
	callback := env.callback(t, providerState)
	defer callback.Body.Close()
	if callback.StatusCode != http.StatusFound {
		body, _ := io.ReadAll(callback.Body)
		t.Fatalf("callback status = %d, body = %s", callback.StatusCode, body)
	}
	if redirect := callback.Header.Get("Location"); !strings.Contains(redirect, appCompletePath) {
		t.Fatalf("legacy callback redirect = %q", redirect)
	}
}

func TestAppOAuthChallengeMatchesSHA256(t *testing.T) {
	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	// RFC 7636 appendix B test vector.
	const expected = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	if got := appPKCEChallenge(verifier); got != expected {
		t.Fatalf("challenge = %q, want %q", got, expected)
	}
}

func TestAppOAuthCodeStoreRejectsEmptyVerifier(t *testing.T) {
	store := newAppOAuthCodeStore()
	code, err := store.issue("user", "android", appOAuthRedirectURI, appPKCEChallenge(testAppOAuthVerifier), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := store.consume(code, ""); ok {
		t.Fatal("empty verifier accepted")
	}
	if _, ok := store.consume(code, testAppOAuthVerifier); ok {
		t.Fatal("code was not burned by the failed attempt")
	}
}

func TestAppOAuthCodeIsStoredHashed(t *testing.T) {
	store := newAppOAuthCodeStore()
	code, err := store.issue("user", "android", appOAuthRedirectURI, appPKCEChallenge(testAppOAuthVerifier), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	_, rawExists := store.entries[code]
	_, hashedExists := store.entries[HashToken(code)]
	store.mu.Unlock()
	if rawExists || !hashedExists {
		t.Fatalf("raw code stored=%v hashed stored=%v", rawExists, hashedExists)
	}
	if _, err := base64.RawURLEncoding.DecodeString(code); err != nil {
		t.Fatalf("code is not url safe: %v", err)
	}
}
