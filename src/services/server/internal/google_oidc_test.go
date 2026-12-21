package internal

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/oauth2"
)

const testOIDCClientID = "test-client"

type googleTestEnv struct {
	server     *Server
	httpServer *httptest.Server
	client     *http.Client
	provider   *fakeGoogleOIDCProvider
}

// fakeGoogleOIDCProvider is a minimal OIDC provider backed by an in-memory RSA
// key and JWKS endpoint. It lets the production go-oidc verifier be exercised
// end-to-end without contacting Google.
type fakeGoogleOIDCProvider struct {
	server     *httptest.Server
	privateKey *rsa.PrivateKey
	wrongKey   *rsa.PrivateKey

	mu               sync.Mutex
	identity         googleIdentity
	signingKey       *rsa.PrivateKey
	issuerOverride   string
	audienceOverride string
	expiry           time.Time
	nonceOverride    string
	omitIDToken      bool
	nonce            string
}

func newFakeGoogleOIDCProvider(t *testing.T, identity googleIdentity) *fakeGoogleOIDCProvider {
	t.Helper()
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	wrongKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	provider := &fakeGoogleOIDCProvider{
		privateKey: privateKey, wrongKey: wrongKey, identity: identity, signingKey: privateKey,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", provider.handleDiscovery)
	mux.HandleFunc("/keys", provider.handleKeys)
	mux.HandleFunc("/token", provider.handleToken)
	mux.HandleFunc("/auth", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "authorization endpoint not used in tests", http.StatusBadRequest)
	})
	provider.server = httptest.NewServer(mux)
	t.Cleanup(provider.server.Close)
	return provider
}

func (p *fakeGoogleOIDCProvider) configure(fn func(*fakeGoogleOIDCProvider)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	fn(p)
}

func (p *fakeGoogleOIDCProvider) setNonce(nonce string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nonce = nonce
}

func (p *fakeGoogleOIDCProvider) handleDiscovery(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"issuer":                                p.server.URL,
		"authorization_endpoint":                p.server.URL + "/auth",
		"token_endpoint":                        p.server.URL + "/token",
		"jwks_uri":                              p.server.URL + "/keys",
		"response_types_supported":              []string{"code"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
		"scopes_supported":                      []string{"openid", "email", "profile"},
	})
}

func (p *fakeGoogleOIDCProvider) handleKeys(w http.ResponseWriter, r *http.Request) {
	publicKey := p.privateKey.PublicKey
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"keys": []map[string]string{{
			"kty": "RSA",
			"kid": "test-key",
			"use": "sig",
			"alg": "RS256",
			"n":   base64.RawURLEncoding.EncodeToString(publicKey.N.Bytes()),
			"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(publicKey.E)).Bytes()),
		}},
	})
}

func (p *fakeGoogleOIDCProvider) handleToken(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	response := map[string]any{
		"access_token": "fake-google-access",
		"token_type":   "Bearer",
		"expires_in":   3600,
	}
	if !p.omitIDToken {
		rawIDToken, err := p.idTokenLocked()
		if err != nil {
			p.mu.Unlock()
			http.Error(w, "could not sign test id token", http.StatusInternalServerError)
			return
		}
		response["id_token"] = rawIDToken
	}
	p.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}

// idTokenLocked must be called with p.mu held.
func (p *fakeGoogleOIDCProvider) idTokenLocked() (string, error) {
	issuer := p.server.URL
	if p.issuerOverride != "" {
		issuer = p.issuerOverride
	}
	audience := testOIDCClientID
	if p.audienceOverride != "" {
		audience = p.audienceOverride
	}
	expiry := p.expiry
	if expiry.IsZero() {
		expiry = time.Now().Add(time.Hour)
	}
	nonce := p.nonce
	if p.nonceOverride != "" {
		nonce = p.nonceOverride
	}
	claims := jwt.MapClaims{
		"iss":            issuer,
		"aud":            audience,
		"sub":            p.identity.Sub,
		"email":          p.identity.Email,
		"email_verified": p.identity.EmailVerified,
		"name":           p.identity.Name,
		"nonce":          nonce,
		"iat":            time.Now().Add(-time.Minute).Unix(),
		"exp":            expiry.Unix(),
	}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	token.Header["kid"] = "test-key"
	return token.SignedString(p.signingKey)
}

func newGoogleTestEnv(t *testing.T, store *Store, identity googleIdentity) *googleTestEnv {
	t.Helper()
	provider := newFakeGoogleOIDCProvider(t, identity)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := Config{
		Env: "development", Secret: strings.Repeat("s", 32), PublicURL: "http://127.0.0.1",
		AccessTTL: time.Minute, RefreshTTL: time.Hour, CommandTTL: time.Minute, AssetDir: t.TempDir(),
		GoogleClientID: testOIDCClientID, GoogleClientSecret: "test-secret",
		GoogleRedirectURL:     "http://127.0.0.1/api/v1/auth/google/callback",
		GoogleIssuer:          provider.server.URL,
		GoogleDesktopClientID: testOIDCClientID,
		RateLimitDisabled:     true,
	}
	server := NewServer(cfg, store, nil, logger)
	if server.oauth == nil {
		t.Fatal("Google OAuth config was not initialised")
	}
	server.oauth.Endpoint = oauth2.Endpoint{AuthURL: provider.server.URL + "/auth", TokenURL: provider.server.URL + "/token"}
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(func() {
		httpServer.Close()
		_ = server.Close()
	})
	return &googleTestEnv{server: server, httpServer: httpServer, client: oauthTestClient(t), provider: provider}
}

// beginLogin exercises the real start endpoint, verifies the nonce cookie and
// auth URL parameter, and primes the fake provider to issue a matching token.
// idToken returns the provider's current ID token without going through the
// authorization-code exchange.
func (p *fakeGoogleOIDCProvider) idToken(t *testing.T) string {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	token, err := p.idTokenLocked()
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func (e *googleTestEnv) beginLogin(t *testing.T) string {
	t.Helper()
	response, err := e.client.Get(e.httpServer.URL + "/api/v1/auth/google/start")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusFound {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("Google start status = %d, body = %s", response.StatusCode, body)
	}
	location := response.Header.Get("Location")
	authURL, err := url.Parse(location)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(location, e.provider.server.URL+"/auth?") {
		t.Fatalf("Google start redirect = %q", location)
	}
	query := authURL.Query()
	state, nonce, challenge := query.Get("state"), query.Get("nonce"), query.Get("code_challenge")
	if state == "" || nonce == "" || challenge == "" || query.Get("code_challenge_method") != "S256" {
		t.Fatalf("auth URL is missing state/nonce/PKCE: %s", location)
	}
	var nonceCookie *http.Cookie
	for _, cookie := range response.Cookies() {
		if cookie.Name == oauthNonceCookie {
			nonceCookie = cookie
		}
	}
	if nonceCookie == nil || nonceCookie.Value != nonce {
		t.Fatalf("nonce cookie = %+v, want value %q", nonceCookie, nonce)
	}
	if !nonceCookie.HttpOnly || nonceCookie.Path != "/api/v1/auth/google" || nonceCookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("nonce cookie security attributes = %+v", nonceCookie)
	}
	e.provider.setNonce(nonce)
	return state
}

func (e *googleTestEnv) callback(t *testing.T, state string) *http.Response {
	t.Helper()
	response, err := e.client.Get(e.httpServer.URL + "/api/v1/auth/google/callback?state=" + url.QueryEscape(state) + "&code=test-code")
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func (e *googleTestEnv) login(t *testing.T) *http.Response {
	t.Helper()
	return e.callback(t, e.beginLogin(t))
}

// callbackWithoutNonce simulates a callback where the nonce cookie is missing
// while state and PKCE verifier are still present.
func (e *googleTestEnv) callbackWithoutNonce(t *testing.T, state string) *http.Response {
	t.Helper()
	callbackURL, err := url.Parse(e.httpServer.URL + "/api/v1/auth/google/callback")
	if err != nil {
		t.Fatal(err)
	}
	cookies := e.client.Jar.Cookies(callbackURL)
	request, err := http.NewRequest(http.MethodGet, callbackURL.String()+"?state="+url.QueryEscape(state)+"&code=test-code", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, cookie := range cookies {
		if cookie.Name == oauthStateCookie || cookie.Name == oauthVerifierCookie {
			request.AddCookie(cookie)
		}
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
	return response
}

func userCountForEmail(t *testing.T, store *Store, email string) int {
	t.Helper()
	var count int
	if err := store.Pool().QueryRow(context.Background(), `SELECT count(*) FROM users WHERE lower(email)=lower($1)`, email).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func challengeCount(t *testing.T, store *Store) int {
	t.Helper()
	var count int
	if err := store.Pool().QueryRow(context.Background(), `SELECT count(*) FROM oauth_link_challenges`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func refreshTokenCount(t *testing.T, store *Store) int {
	t.Helper()
	var count int
	if err := store.Pool().QueryRow(context.Background(), `SELECT count(*) FROM auth_refresh_tokens`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func assertNoAuthCookies(t *testing.T, response *http.Response) {
	t.Helper()
	for _, name := range []string{"ws_session", "ws_refresh"} {
		if cookie := responseCookie(response, name); cookie != nil && cookie.Value != "" {
			t.Fatalf("unexpected %s cookie on failed OIDC callback", name)
		}
	}
}

func assertNonceCookieCleared(t *testing.T, response *http.Response) {
	t.Helper()
	for _, cookie := range response.Cookies() {
		if cookie.Name == oauthNonceCookie {
			if cookie.Value != "" {
				t.Fatalf("nonce cookie value = %q, want deletion", cookie.Value)
			}
			return
		}
	}
	t.Fatal("nonce cookie deletion was not set on the response")
}

func TestGoogleOIDCTokenFailures(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	cases := []struct {
		name          string
		missingNonce  bool
		prepare       func(*fakeGoogleOIDCProvider)
		wantStatus    int
		wantErrorCode string
	}{
		{
			name: "invalid signature",
			prepare: func(p *fakeGoogleOIDCProvider) {
				p.signingKey = p.wrongKey
			},
			wantStatus: http.StatusUnauthorized, wantErrorCode: "oauth_id_token_invalid",
		},
		{
			name: "wrong audience",
			prepare: func(p *fakeGoogleOIDCProvider) {
				p.audienceOverride = "other-client"
			},
			wantStatus: http.StatusUnauthorized, wantErrorCode: "oauth_id_token_invalid",
		},
		{
			name: "wrong issuer",
			prepare: func(p *fakeGoogleOIDCProvider) {
				p.issuerOverride = "https://issuer.invalid"
			},
			wantStatus: http.StatusUnauthorized, wantErrorCode: "oauth_id_token_invalid",
		},
		{
			name: "expired token",
			prepare: func(p *fakeGoogleOIDCProvider) {
				p.expiry = time.Now().Add(-time.Minute)
			},
			wantStatus: http.StatusUnauthorized, wantErrorCode: "oauth_id_token_invalid",
		},
		{
			name: "nonce mismatch",
			prepare: func(p *fakeGoogleOIDCProvider) {
				p.nonceOverride = "different-nonce"
			},
			wantStatus: http.StatusUnauthorized, wantErrorCode: "invalid_oauth_nonce",
		},
		{
			name: "missing id token",
			prepare: func(p *fakeGoogleOIDCProvider) {
				p.omitIDToken = true
			},
			wantStatus: http.StatusUnauthorized, wantErrorCode: "oauth_id_token_missing",
		},
		{
			name: "unverified email",
			prepare: func(p *fakeGoogleOIDCProvider) {
				p.identity.EmailVerified = false
			},
			wantStatus: http.StatusUnauthorized, wantErrorCode: "google_email_unverified",
		},
		{
			name: "empty subject",
			prepare: func(p *fakeGoogleOIDCProvider) {
				p.identity.Sub = ""
			},
			wantStatus: http.StatusUnauthorized, wantErrorCode: "oauth_id_token_invalid",
		},
		{
			name: "empty email",
			prepare: func(p *fakeGoogleOIDCProvider) {
				p.identity.Email = ""
			},
			wantStatus: http.StatusUnauthorized, wantErrorCode: "oauth_id_token_invalid",
		},
		{
			name:         "missing nonce cookie",
			missingNonce: true,
			wantStatus:   http.StatusBadRequest, wantErrorCode: "invalid_oauth_nonce",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			email := "oidc-fail-" + strings.ReplaceAll(newID(), "-", "") + "@example.com"
			subject := "google-subject-" + newID()
			env := newGoogleTestEnv(t, store, googleIdentity{
				Sub: subject, Email: email, EmailVerified: true, Name: "OIDC Failure",
			})
			state := env.beginLogin(t)
			if tc.prepare != nil {
				env.provider.configure(tc.prepare)
			}
			var response *http.Response
			if tc.missingNonce {
				response = env.callbackWithoutNonce(t, state)
			} else {
				response = env.callback(t, state)
			}
			if response.StatusCode != tc.wantStatus {
				defer response.Body.Close()
				body, _ := io.ReadAll(response.Body)
				t.Fatalf("status = %d, want %d, body = %s", response.StatusCode, tc.wantStatus, body)
			}
			assertNoAuthCookies(t, response)
			assertNonceCookieCleared(t, response)
			apiError := decodeAPIError(t, response)
			if apiError.Error.Code != tc.wantErrorCode {
				t.Fatalf("error code = %q, want %q", apiError.Error.Code, tc.wantErrorCode)
			}
			if got := identityCount(t, pool, "google", subject); got != 0 {
				t.Fatalf("failed callback wrote %d oauth_identities rows", got)
			}
			if got := userCountForEmail(t, store, email); got != 0 {
				t.Fatalf("failed callback created %d users", got)
			}
			if got := challengeCount(t, store); got != 0 {
				t.Fatalf("failed callback created %d link challenges", got)
			}
		})
	}
}

func TestGoogleCallbackReplayAfterSuccessIsRejected(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	email := "oidc-replay-" + strings.ReplaceAll(newID(), "-", "") + "@example.com"
	subject := "google-subject-" + newID()
	env := newGoogleTestEnv(t, store, googleIdentity{
		Sub: subject, Email: email, EmailVerified: true, Name: "OIDC Replay",
	})
	state := env.beginLogin(t)
	first := env.callback(t, state)
	if first.StatusCode != http.StatusFound {
		defer first.Body.Close()
		body, _ := io.ReadAll(first.Body)
		t.Fatalf("first callback status = %d, body = %s", first.StatusCode, body)
	}
	if cookie := responseCookie(first, "ws_session"); cookie == nil || cookie.Value == "" {
		t.Fatal("first callback did not set a session cookie")
	}
	if identityCount(t, pool, "google", subject) != 1 {
		t.Fatal("first callback did not create the identity")
	}
	first.Body.Close()
	before := refreshTokenCount(t, store)

	replay := env.callback(t, state)
	if replay.StatusCode != http.StatusBadRequest {
		defer replay.Body.Close()
		body, _ := io.ReadAll(replay.Body)
		t.Fatalf("replay status = %d, want 400, body = %s", replay.StatusCode, body)
	}
	assertNoAuthCookies(t, replay)
	assertNonceCookieCleared(t, replay)
	_ = decodeAPIError(t, replay)
	if after := refreshTokenCount(t, store); after != before {
		t.Fatalf("replay issued %d new refresh tokens", after-before)
	}
}
