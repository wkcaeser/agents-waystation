package internal

import (
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func oauthTestClient(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{
		Jar:     jar,
		Timeout: 20 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func registerUser(t *testing.T, client *http.Client, baseURL, email string) {
	t.Helper()
	response := postJSON(t, client, baseURL+"/api/v1/auth/register", map[string]any{
		"email": email, "password": "test-password", "displayName": "Google Link Test",
	})
	defer response.Body.Close()
	if response.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("register status = %d, body = %s", response.StatusCode, body)
	}
}

func setTestCookie(t *testing.T, client *http.Client, baseURL, name, value, path string) {
	t.Helper()
	target, err := url.Parse(baseURL)
	if err != nil {
		t.Fatal(err)
	}
	client.Jar.SetCookies(target, []*http.Cookie{{Name: name, Value: value, Path: path}})
}

func identityCount(t *testing.T, pool *pgxpool.Pool, provider, subject string) int {
	t.Helper()
	var count int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM oauth_identities WHERE provider=$1 AND subject=$2`, provider, subject).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestGoogleSameEmailRequiresExplicitConfirmation(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	ctx := context.Background()
	email := "existing-" + strings.ReplaceAll(uuid.NewString(), "-", "") + "@example.com"
	subject := "google-subject-" + uuid.NewString()
	env := newGoogleTestEnv(t, store, googleIdentity{
		Sub: subject, Email: email, EmailVerified: true, Name: "Existing User",
	})
	httpServer, client := env.httpServer, env.client

	registerUser(t, client, httpServer.URL, email)
	var userID string
	if err := pool.QueryRow(ctx, `SELECT id FROM users WHERE lower(email)=lower($1)`, email).Scan(&userID); err != nil {
		t.Fatal(err)
	}

	callback := env.login(t)
	defer callback.Body.Close()
	if callback.StatusCode != http.StatusFound {
		body, _ := io.ReadAll(callback.Body)
		t.Fatalf("callback status = %d, body = %s", callback.StatusCode, body)
	}
	if location := callback.Header.Get("Location"); location != "http://127.0.0.1/auth/google/link" {
		t.Fatalf("callback location = %q", location)
	}
	if cookie := responseCookie(callback, "ws_session"); cookie != nil {
		t.Fatal("same-email callback unexpectedly set an access session cookie")
	}
	if cookie := responseCookie(callback, "ws_refresh"); cookie != nil {
		t.Fatal("same-email callback unexpectedly set a refresh cookie")
	}
	challenge := responseCookie(callback, oauthLinkCookie)
	if challenge == nil || challenge.Value == "" {
		t.Fatal("same-email callback did not set a link challenge cookie")
	}
	if !challenge.HttpOnly || challenge.Path != "/" || challenge.SameSite != http.SameSiteLaxMode {
		t.Fatalf("link cookie security attributes = %+v", challenge)
	}
	if identityCount(t, pool, "google", subject) != 0 {
		t.Fatal("same-email callback silently created an OAuth identity")
	}
	var storedHash string
	if err := pool.QueryRow(ctx, `SELECT token_hash FROM oauth_link_challenges WHERE user_id=$1`, userID).Scan(&storedHash); err != nil {
		t.Fatal(err)
	}
	if storedHash == challenge.Value || storedHash != HashToken(challenge.Value) {
		t.Fatal("link challenge was not stored as a SHA-256 hash")
	}
	var rawStored int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM oauth_link_challenges WHERE token_hash=$1`, challenge.Value).Scan(&rawStored); err != nil {
		t.Fatal(err)
	}
	if rawStored != 0 {
		t.Fatal("raw link challenge was stored in the database")
	}

	linkResponse := postJSON(t, client, httpServer.URL+"/api/v1/auth/google/link", nil)
	if linkResponse.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(linkResponse.Body)
		linkResponse.Body.Close()
		t.Fatalf("link status = %d, body = %s", linkResponse.StatusCode, body)
	}
	linkBody := decodeResponse[map[string]any](t, linkResponse)
	linkedUser, _ := linkBody["user"].(map[string]any)
	if linkedUser["id"] != userID {
		t.Fatalf("link response user = %+v, want %s", linkedUser, userID)
	}
	if linkedUser["emailVerified"] != true {
		t.Fatalf("linked user emailVerified = %#v", linkedUser["emailVerified"])
	}
	if identityCount(t, pool, "google", subject) != 1 {
		t.Fatal("confirmation did not create the OAuth identity")
	}
	var linkedUserID string
	if err := pool.QueryRow(ctx, `SELECT user_id FROM oauth_identities WHERE provider='google' AND subject=$1`, subject).Scan(&linkedUserID); err != nil {
		t.Fatal(err)
	}
	if linkedUserID != userID {
		t.Fatalf("OAuth identity bound to %s, want %s", linkedUserID, userID)
	}
	var emailVerified bool
	if err := pool.QueryRow(ctx, `SELECT email_verified_at IS NOT NULL FROM users WHERE id=$1`, userID).Scan(&emailVerified); err != nil {
		t.Fatal(err)
	}
	if !emailVerified {
		t.Fatal("linking a verified Google email did not verify the existing account email")
	}
	var consumed bool
	if err := pool.QueryRow(ctx, `SELECT consumed_at IS NOT NULL FROM oauth_link_challenges WHERE user_id=$1`, userID).Scan(&consumed); err != nil {
		t.Fatal(err)
	}
	if !consumed {
		t.Fatal("successful confirmation did not consume the challenge")
	}

	setTestCookie(t, client, httpServer.URL, oauthLinkCookie, challenge.Value, challenge.Path)
	replay := postJSON(t, client, httpServer.URL+"/api/v1/auth/google/link", nil)
	if replay.StatusCode != http.StatusBadRequest {
		replay.Body.Close()
		t.Fatalf("consumed challenge status = %d, want 400", replay.StatusCode)
	}
	replay.Body.Close()
	if identityCount(t, pool, "google", subject) != 1 {
		t.Fatal("consumed challenge replay changed OAuth identities")
	}

	loginCallback := env.login(t)
	defer loginCallback.Body.Close()
	if loginCallback.StatusCode != http.StatusFound {
		t.Fatalf("post-link callback status = %d", loginCallback.StatusCode)
	}
	if location := loginCallback.Header.Get("Location"); location != "http://127.0.0.1/" {
		t.Fatalf("post-link callback location = %q", location)
	}
	if cookie := responseCookie(loginCallback, "ws_session"); cookie == nil || cookie.Value == "" {
		t.Fatal("linked Google login did not set an access session cookie")
	}
	if cookie := responseCookie(loginCallback, "ws_refresh"); cookie == nil || cookie.Value == "" {
		t.Fatal("linked Google login did not set a refresh cookie")
	}
	var userCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM users WHERE lower(email)=lower($1)`, email).Scan(&userCount); err != nil {
		t.Fatal(err)
	}
	if userCount != 1 {
		t.Fatalf("linked Google login created %d users for the same email", userCount)
	}
}

func TestGoogleLinkChallengeCannotBeConsumedByAnotherUser(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	ctx := context.Background()
	email := "link-owner-" + strings.ReplaceAll(uuid.NewString(), "-", "") + "@example.com"
	subject := "google-subject-" + uuid.NewString()
	env := newGoogleTestEnv(t, store, googleIdentity{
		Sub: subject, Email: email, EmailVerified: true, Name: "Link Owner",
	})
	httpServer, ownerClient := env.httpServer, env.client
	registerUser(t, ownerClient, httpServer.URL, email)
	var ownerID string
	if err := pool.QueryRow(ctx, `SELECT id FROM users WHERE lower(email)=lower($1)`, email).Scan(&ownerID); err != nil {
		t.Fatal(err)
	}

	callback := env.login(t)
	defer callback.Body.Close()
	challenge := responseCookie(callback, oauthLinkCookie)
	if callback.StatusCode != http.StatusFound || challenge == nil {
		t.Fatalf("callback did not create a link challenge: status=%d cookie=%+v", callback.StatusCode, challenge)
	}

	otherClient := oauthTestClient(t)
	otherEmail := "other-" + strings.ReplaceAll(uuid.NewString(), "-", "") + "@example.com"
	registerUser(t, otherClient, httpServer.URL, otherEmail)
	setTestCookie(t, otherClient, httpServer.URL, oauthLinkCookie, challenge.Value, challenge.Path)
	response := postJSON(t, otherClient, httpServer.URL+"/api/v1/auth/google/link", nil)
	defer response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("other user status = %d, body = %s", response.StatusCode, body)
	}
	if identityCount(t, pool, "google", subject) != 0 {
		t.Fatal("other user consumed the link challenge")
	}
	var consumed bool
	if err := pool.QueryRow(ctx, `SELECT consumed_at IS NOT NULL FROM oauth_link_challenges WHERE user_id=$1`, ownerID).Scan(&consumed); err != nil {
		t.Fatal(err)
	}
	if consumed {
		t.Fatal("rejected link attempt consumed the owner's challenge")
	}

	ownerResponse := postJSON(t, ownerClient, httpServer.URL+"/api/v1/auth/google/link", nil)
	if ownerResponse.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(ownerResponse.Body)
		ownerResponse.Body.Close()
		t.Fatalf("owner link status = %d, body = %s", ownerResponse.StatusCode, body)
	}
	ownerResponse.Body.Close()
	if identityCount(t, pool, "google", subject) != 1 {
		t.Fatal("owner could not consume the challenge after a mismatch attempt")
	}
}

func TestExpiredGoogleLinkChallengeIsRejected(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	ctx := context.Background()
	email := "expired-" + strings.ReplaceAll(uuid.NewString(), "-", "") + "@example.com"
	subject := "google-subject-" + uuid.NewString()
	env := newGoogleTestEnv(t, store, googleIdentity{
		Sub: subject, Email: email, EmailVerified: true, Name: "Expired Link",
	})
	httpServer, client := env.httpServer, env.client
	registerUser(t, client, httpServer.URL, email)
	var userID string
	if err := pool.QueryRow(ctx, `SELECT id FROM users WHERE lower(email)=lower($1)`, email).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	challenge, err := store.CreateOAuthLinkChallenge(ctx, userID, "google", subject, email, -time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	setTestCookie(t, client, httpServer.URL, oauthLinkCookie, challenge, "/api/v1/auth/google")
	response := postJSON(t, client, httpServer.URL+"/api/v1/auth/google/link", nil)
	defer response.Body.Close()
	if response.StatusCode != http.StatusBadRequest {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("expired challenge status = %d, body = %s", response.StatusCode, body)
	}
	if identityCount(t, pool, "google", subject) != 0 {
		t.Fatal("expired challenge created an OAuth identity")
	}

	setTestCookie(t, client, httpServer.URL, oauthLinkCookie, "missing-"+uuid.NewString(), "/api/v1/auth/google")
	missing := postJSON(t, client, httpServer.URL+"/api/v1/auth/google/link", nil)
	defer missing.Body.Close()
	if missing.StatusCode != http.StatusBadRequest {
		body, _ := io.ReadAll(missing.Body)
		t.Fatalf("missing challenge status = %d, body = %s", missing.StatusCode, body)
	}
	if identityCount(t, pool, "google", subject) != 0 {
		t.Fatal("missing challenge created an OAuth identity")
	}
}

func TestNewGoogleEmailCreatesUserAndSession(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	ctx := context.Background()
	email := "new-google-" + strings.ReplaceAll(uuid.NewString(), "-", "") + "@example.com"
	subject := "google-subject-" + uuid.NewString()
	env := newGoogleTestEnv(t, store, googleIdentity{
		Sub: subject, Email: email, EmailVerified: true, Name: "New Google User",
	})

	callback := env.login(t)
	defer callback.Body.Close()
	if callback.StatusCode != http.StatusFound {
		t.Fatalf("callback status = %d", callback.StatusCode)
	}
	if location := callback.Header.Get("Location"); location != "http://127.0.0.1/" {
		t.Fatalf("callback location = %q", location)
	}
	if cookie := responseCookie(callback, "ws_session"); cookie == nil || cookie.Value == "" {
		t.Fatal("new Google login did not set an access session cookie")
	}
	if cookie := responseCookie(callback, "ws_refresh"); cookie == nil || cookie.Value == "" {
		t.Fatal("new Google login did not set a refresh cookie")
	}
	if identityCount(t, pool, "google", subject) != 1 {
		t.Fatal("new Google login did not create an OAuth identity")
	}
	var verified bool
	if err := pool.QueryRow(ctx, `SELECT email_verified_at IS NOT NULL FROM users WHERE lower(email)=lower($1)`, email).Scan(&verified); err != nil {
		t.Fatal(err)
	}
	if !verified {
		t.Fatal("new Google user email was not marked verified")
	}
	var challenges int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM oauth_link_challenges`).Scan(&challenges); err != nil {
		t.Fatal(err)
	}
	if challenges != 0 {
		t.Fatalf("new Google login created %d link challenges", challenges)
	}
}

func TestExistingGoogleIdentityVerifiesLegacyUnverifiedEmail(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	ctx := context.Background()
	email := "legacy-google-" + strings.ReplaceAll(uuid.NewString(), "-", "") + "@example.com"
	subject := "google-subject-" + uuid.NewString()
	user, err := store.CreateUser(ctx, email, "hash", "Legacy Google")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO oauth_identities(id,user_id,provider,subject,email) VALUES($1,$2,'google',$3,$4)`, uuid.NewString(), user.ID, subject, email); err != nil {
		t.Fatal(err)
	}
	env := newGoogleTestEnv(t, store, googleIdentity{
		Sub: subject, Email: email, EmailVerified: true, Name: "Legacy Google",
	})
	callback := env.login(t)
	defer callback.Body.Close()
	if callback.StatusCode != http.StatusFound {
		body, _ := io.ReadAll(callback.Body)
		t.Fatalf("callback status = %d, body = %s", callback.StatusCode, body)
	}
	if cookie := responseCookie(callback, "ws_session"); cookie == nil || cookie.Value == "" {
		t.Fatal("existing Google identity did not sign in")
	}
	var verified bool
	if err := pool.QueryRow(ctx, `SELECT email_verified_at IS NOT NULL FROM users WHERE id=$1`, user.ID).Scan(&verified); err != nil {
		t.Fatal(err)
	}
	if !verified {
		t.Fatal("verified Google email did not mark the existing account verified")
	}
}

func TestGoogleLinkPageConfirmsExistingAccount(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	email := "portal-link-" + strings.ReplaceAll(uuid.NewString(), "-", "") + "@example.com"
	subject := "google-subject-" + uuid.NewString()
	env := newGoogleTestEnv(t, store, googleIdentity{
		Sub: subject, Email: email, EmailVerified: true, Name: "Portal Link",
	})
	httpServer, client := env.httpServer, env.client

	registerUser(t, client, httpServer.URL, email)
	callback := env.login(t)
	callback.Body.Close()
	if callback.StatusCode != http.StatusFound {
		t.Fatalf("callback status = %d", callback.StatusCode)
	}
	if location := callback.Header.Get("Location"); !strings.HasSuffix(location, "/auth/google/link") {
		t.Fatalf("callback location = %q", location)
	}

	page, err := client.Get(httpServer.URL + "/auth/google/link")
	if err != nil {
		t.Fatal(err)
	}
	pageBody, _ := io.ReadAll(page.Body)
	page.Body.Close()
	if page.StatusCode != http.StatusOK {
		t.Fatalf("link page status = %d", page.StatusCode)
	}
	for _, want := range []string{"确认绑定", email, "/portal/google/link"} {
		if !strings.Contains(string(pageBody), want) {
			t.Fatalf("link page missing %q", want)
		}
	}

	form := url.Values{}
	request, err := http.NewRequest(http.MethodPost, httpServer.URL+"/portal/google/link", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusSeeOther || response.Header.Get("Location") != "/" {
		t.Fatalf("link submit status = %d location = %q", response.StatusCode, response.Header.Get("Location"))
	}
	if identityCount(t, pool, "google", subject) != 1 {
		t.Fatal("confirmation page did not link the Google identity")
	}

	again, err := client.Get(httpServer.URL + "/auth/google/link")
	if err != nil {
		t.Fatal(err)
	}
	againBody, _ := io.ReadAll(again.Body)
	again.Body.Close()
	if !strings.Contains(string(againBody), "已经过期") {
		t.Fatal("consumed link challenge did not render the expired state")
	}
}
