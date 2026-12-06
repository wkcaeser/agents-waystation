package internal

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Mobile OAuth hand-off.
//
// The Android shell opens the system browser with a PKCE challenge; after
// Google sign-in the Server redirects to waystation://oauth/callback with a
// one-time authorization code bound to that challenge. The Connect screen
// exchanges the code for a short-lived /auth/app/boot ticket, which sets the
// normal session cookies inside the app WebView.
//
// The request (challenge/state/redirect) is carried in a signed cookie so the
// Google callback can complete without server-side state, and the code never
// contains a token: intercepting the custom-scheme URL is useless without the
// code verifier held by the Connect screen.

const (
	appOAuthClientID       = "waystation-android"
	appOAuthRedirectURI    = "waystation://oauth/callback"
	appOAuthRequestCookie  = "ws_oauth_req"
	appOAuthRequestVersion = 1
	appOAuthRequestTTL     = 10 * time.Minute
	appOAuthCodeTTL        = 5 * time.Minute
	appOAuthRequestContext = "waystation/app-oauth-request/v1"
)

var (
	// base64url(SHA-256(verifier)) without padding is always 43 characters.
	appOAuthChallengePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	// RFC 7636 code verifier: 43-128 unreserved characters.
	appOAuthVerifierPattern = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)
)

type appOAuthRequest struct {
	Version       int    `json:"v"`
	Platform      string `json:"platform"`
	RedirectURI   string `json:"redirect"`
	CodeChallenge string `json:"challenge"`
	State         string `json:"state"`
	ExpiresAt     int64  `json:"exp"`
}

// appPKCEChallenge derives the S256 challenge for a verifier.
func appPKCEChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (s *Server) appOAuthSigningKey() []byte {
	mac := hmac.New(sha256.New, []byte(s.cfg.Secret))
	_, _ = mac.Write([]byte(appOAuthRequestContext))
	return mac.Sum(nil)
}

func (s *Server) signAppOAuthRequest(request appOAuthRequest) (string, error) {
	raw, err := json.Marshal(request)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, s.appOAuthSigningKey())
	_, _ = mac.Write([]byte(payload))
	signature := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return payload + "." + signature, nil
}

func (s *Server) parseAppOAuthRequest(raw string) (appOAuthRequest, bool) {
	payload, signature, ok := strings.Cut(strings.TrimSpace(raw), ".")
	if !ok || payload == "" || signature == "" {
		return appOAuthRequest{}, false
	}
	mac := hmac.New(sha256.New, s.appOAuthSigningKey())
	_, _ = mac.Write([]byte(payload))
	expected := mac.Sum(nil)
	provided, err := base64.RawURLEncoding.DecodeString(signature)
	if err != nil || len(provided) != len(expected) {
		return appOAuthRequest{}, false
	}
	if subtle.ConstantTimeCompare(provided, expected) != 1 {
		return appOAuthRequest{}, false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return appOAuthRequest{}, false
	}
	var request appOAuthRequest
	if err := json.Unmarshal(decoded, &request); err != nil {
		return appOAuthRequest{}, false
	}
	if !validAppOAuthRequest(request, time.Now()) {
		return appOAuthRequest{}, false
	}
	return request, true
}

func validAppOAuthRequest(request appOAuthRequest, now time.Time) bool {
	if request.Version != appOAuthRequestVersion {
		return false
	}
	if request.Platform != "android" || request.RedirectURI != appOAuthRedirectURI {
		return false
	}
	if !appOAuthChallengePattern.MatchString(request.CodeChallenge) {
		return false
	}
	if len(request.State) < appOAuthStateMinLength || len(request.State) > appOAuthStateMaxLength {
		return false
	}
	return now.Unix() < request.ExpiresAt
}

const (
	appOAuthStateMinLength = 16
	appOAuthStateMaxLength = 256
)

// appOAuthStartRequest parses the optional PKCE parameters of
// GET /api/v1/auth/google/start. absent reports whether the request is a
// mobile hand-off at all; an error means the parameters were supplied but are
// invalid, so the start request must be rejected instead of silently falling
// back to the 8-character code flow.
func appOAuthStartRequest(r *http.Request) (request appOAuthRequest, present bool, err error) {
	query := r.URL.Query()
	redirect := strings.TrimSpace(query.Get("redirect_uri"))
	challenge := strings.TrimSpace(query.Get("code_challenge"))
	method := strings.ToUpper(strings.TrimSpace(query.Get("code_challenge_method")))
	state := query.Get("state")
	if redirect == "" && challenge == "" && method == "" && state == "" {
		return appOAuthRequest{}, false, nil
	}
	platform := requestedAppPlatform(r)
	if platform != "android" {
		return appOAuthRequest{}, true, errors.New("app must be android for the PKCE hand-off")
	}
	if redirect != appOAuthRedirectURI {
		return appOAuthRequest{}, true, errors.New("redirect_uri is not allowed")
	}
	if method != "" && method != "S256" {
		return appOAuthRequest{}, true, errors.New("code_challenge_method must be S256")
	}
	if !appOAuthChallengePattern.MatchString(challenge) {
		return appOAuthRequest{}, true, errors.New("code_challenge is invalid")
	}
	if len(state) < appOAuthStateMinLength || len(state) > appOAuthStateMaxLength {
		return appOAuthRequest{}, true, errors.New("state is missing or too long")
	}
	return appOAuthRequest{
		Version:       appOAuthRequestVersion,
		Platform:      platform,
		RedirectURI:   redirect,
		CodeChallenge: challenge,
		State:         state,
		ExpiresAt:     time.Now().Add(appOAuthRequestTTL).Unix(),
	}, true, nil
}

func (s *Server) setAppOAuthRequestCookie(w http.ResponseWriter, request appOAuthRequest) {
	value, err := s.signAppOAuthRequest(request)
	if err != nil {
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: appOAuthRequestCookie, Value: value, Path: "/",
		MaxAge:   int(appOAuthRequestTTL.Seconds()),
		HttpOnly: true, Secure: s.secureCookie(), SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) clearAppOAuthRequestCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name: appOAuthRequestCookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: s.secureCookie(), SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) appOAuthRequestFromCookie(r *http.Request) (appOAuthRequest, bool) {
	cookie, err := r.Cookie(appOAuthRequestCookie)
	if err != nil || strings.TrimSpace(cookie.Value) == "" {
		return appOAuthRequest{}, false
	}
	return s.parseAppOAuthRequest(cookie.Value)
}

// appOAuthDeepLink issues a one-time code for an already authenticated user and
// returns the custom-scheme redirect target. It is used by the Google callback
// and, when a Google identity has to be linked to an existing account first, by
// the portal confirmation handler.
func (s *Server) appOAuthDeepLink(w http.ResponseWriter, r *http.Request, userID string) (string, bool) {
	request, ok := s.appOAuthRequestFromCookie(r)
	if !ok {
		return "", false
	}
	code, err := s.appOAuthCodes.issue(userID, request.Platform, request.RedirectURI, request.CodeChallenge, appOAuthCodeTTL)
	if err != nil {
		s.requestLogger(r.Context()).Error("issue app oauth code", "error", err)
		return "", false
	}
	s.clearAppOAuthRequestCookie(w)
	s.clearOAuthAppCookie(w)
	s.clearOAuthLinkCookie(w)
	return appOAuthRedirectURL(request.RedirectURI, code, request.State), true
}

func appOAuthRedirectURL(redirectURI, code, state string) string {
	return redirectURI + "?code=" + url.QueryEscape(code) + "&state=" + url.QueryEscape(state)
}

// appOAuthCodeEntry is one outstanding PKCE authorization code. The code itself
// is only stored hashed, like every other hand-off value in this package.
type appOAuthCodeEntry struct {
	UserID        string
	Platform      string
	RedirectURI   string
	CodeChallenge string
	ExpiresAt     time.Time
}

type appOAuthCodeStore struct {
	mu      sync.Mutex
	entries map[string]appOAuthCodeEntry
	now     func() time.Time
}

func newAppOAuthCodeStore() *appOAuthCodeStore {
	return &appOAuthCodeStore{entries: map[string]appOAuthCodeEntry{}, now: time.Now}
}

func (s *appOAuthCodeStore) issue(userID, platform, redirectURI, challenge string, ttl time.Duration) (string, error) {
	token, err := RandomToken(32)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for candidate, existing := range s.entries {
		if now.After(existing.ExpiresAt) {
			delete(s.entries, candidate)
		}
	}
	s.entries[HashToken(token)] = appOAuthCodeEntry{
		UserID: userID, Platform: platform, RedirectURI: redirectURI,
		CodeChallenge: challenge, ExpiresAt: now.Add(ttl),
	}
	return token, nil
}

// consume atomically validates the PKCE verifier and burns the code. A mismatch
// also consumes the code: a code may only be redeemed by the client that holds
// the verifier, and repeated guessing must not be possible.
func (s *appOAuthCodeStore) consume(rawCode, codeVerifier string) (appOAuthCodeEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := HashToken(rawCode)
	entry, ok := s.entries[key]
	if !ok {
		return appOAuthCodeEntry{}, false
	}
	delete(s.entries, key)
	if s.now().After(entry.ExpiresAt) {
		return appOAuthCodeEntry{}, false
	}
	if !appOAuthVerifierPattern.MatchString(codeVerifier) {
		return appOAuthCodeEntry{}, false
	}
	if subtle.ConstantTimeCompare([]byte(appPKCEChallenge(codeVerifier)), []byte(entry.CodeChallenge)) != 1 {
		return appOAuthCodeEntry{}, false
	}
	return entry, true
}

func (s *appOAuthCodeStore) size() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}

// handleAppOAuthToken exchanges a PKCE authorization code for a one-time
// /auth/app/boot ticket. The ticket is consumed by a top-level navigation in the
// app WebView, so the session cookies are set same-origin even on plain-HTTP
// self-hosted servers.
func (s *Server) handleAppOAuthToken(w http.ResponseWriter, r *http.Request) {
	var body struct {
		GrantType    string `json:"grant_type"`
		ClientID     string `json:"client_id"`
		RedirectURI  string `json:"redirect_uri"`
		Code         string `json:"code"`
		CodeVerifier string `json:"code_verifier"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body is not valid JSON", false, "")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if body.GrantType != "authorization_code" {
		writeError(w, http.StatusBadRequest, "unsupported_grant_type", "grant_type must be authorization_code", false, "")
		return
	}
	if body.ClientID != appOAuthClientID {
		writeError(w, http.StatusUnauthorized, "invalid_client", "unknown client", false, "")
		return
	}
	if body.RedirectURI != appOAuthRedirectURI {
		writeError(w, http.StatusBadRequest, "invalid_redirect", "redirect_uri does not match the registered value", false, "")
		return
	}
	code := strings.TrimSpace(body.Code)
	verifier := strings.TrimSpace(body.CodeVerifier)
	if code == "" || verifier == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "code and code_verifier are required", false, "")
		return
	}
	entry, ok := s.appOAuthCodes.consume(code, verifier)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_grant", "the authorization code is invalid, expired or already used", false, "")
		return
	}
	ticket, err := s.appCodes.issueToken(entry.UserID, entry.Platform, appHandoffCodeTTL)
	if err != nil {
		s.requestLogger(r.Context()).Error("issue app oauth ticket", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not complete sign in", true, "")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"next": appBootPath + "?ticket=" + url.QueryEscape(ticket),
	})
}
