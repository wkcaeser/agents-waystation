package internal

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

type verificationCapture struct {
	mu      sync.Mutex
	to      []string
	links   []string
	sendErr error
}

func (c *verificationCapture) SendVerification(_ context.Context, to, link string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.to = append(c.to, to)
	c.links = append(c.links, link)
	return c.sendErr
}

func (c *verificationCapture) setError(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sendErr = err
}

func (c *verificationCapture) messages() ([]string, []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.to...), append([]string(nil), c.links...)
}

func (c *verificationCapture) latest(t *testing.T) string {
	t.Helper()
	_, links := c.messages()
	if len(links) == 0 {
		t.Fatal("no verification email was sent")
	}
	return links[len(links)-1]
}

func newVerificationTestClient(t *testing.T, store *Store, delivery EmailDelivery) (*httptest.Server, *http.Client) {
	t.Helper()
	cfg := Config{
		Env:                      "development",
		Secret:                   strings.Repeat("s", 32),
		PublicURL:                "http://127.0.0.1",
		AccessTTL:                time.Minute,
		RefreshTTL:               time.Hour,
		RequireEmailVerification: true,
	}
	server := NewServer(cfg, store, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	server.emailDelivery = delivery
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return httpServer, &http.Client{Jar: jar, Timeout: 20 * time.Second}
}

func registerEmailTestUser(t *testing.T, client *http.Client, baseURL string) (string, map[string]any) {
	t.Helper()
	email := "verify-" + strings.ReplaceAll(uuid.NewString(), "-", "") + "@example.com"
	response := postJSON(t, client, baseURL+"/api/v1/auth/register", map[string]any{
		"email": email, "password": "test-password", "displayName": "Verification Test",
	})
	defer response.Body.Close()
	if response.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("register status = %d, body = %s", response.StatusCode, body)
	}
	var body map[string]any
	decoded := decodeResponse[map[string]any](t, response)
	body = decoded
	user, ok := body["user"].(map[string]any)
	if !ok {
		t.Fatalf("register response user = %#v", body["user"])
	}
	verified, present := user["emailVerified"]
	if !present || verified != false {
		t.Fatalf("new user emailVerified = %#v (present=%v)", verified, present)
	}
	return email, user
}

func requestVerificationLink(t *testing.T, baseURL, link string) *http.Response {
	t.Helper()
	parsed, err := url.Parse(link)
	if err != nil {
		t.Fatalf("parse verification link: %v", err)
	}
	client := &http.Client{
		Timeout: 20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	response, err := client.Get(baseURL + parsed.RequestURI())
	if err != nil {
		t.Fatalf("GET verification link: %v", err)
	}
	return response
}

func linkToken(t *testing.T, link string) string {
	t.Helper()
	parsed, err := url.Parse(link)
	if err != nil {
		t.Fatal(err)
	}
	token := parsed.Query().Get("token")
	if token == "" {
		t.Fatalf("verification link has no token: %s", link)
	}
	return token
}

func userByEmail(t *testing.T, pool *pgxpool.Pool, email string) (string, bool) {
	t.Helper()
	var userID string
	var verified bool
	if err := pool.QueryRow(context.Background(), `SELECT id,email_verified_at IS NOT NULL FROM users WHERE lower(email)=lower($1)`, email).Scan(&userID, &verified); err != nil {
		t.Fatal(err)
	}
	return userID, verified
}

func TestEmailVerificationOneTimeFlow(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	delivery := &verificationCapture{}
	httpServer, client := newVerificationTestClient(t, store, delivery)
	ctx := context.Background()

	email, _ := registerEmailTestUser(t, client, httpServer.URL)
	userID, verified := userByEmail(t, pool, email)
	if verified {
		t.Fatal("registered user was verified before opening the link")
	}
	to, links := delivery.messages()
	if len(links) != 1 || len(to) != 1 || to[0] != email {
		t.Fatalf("delivered messages to=%v links=%v", to, links)
	}
	token := linkToken(t, links[0])
	var storedHash string
	var expiresInWindow bool
	if err := pool.QueryRow(ctx, `SELECT token_hash, expires_at BETWEEN now()+interval '23 hours' AND now()+interval '25 hours'
		FROM email_verifications WHERE user_id=$1`, userID).Scan(&storedHash, &expiresInWindow); err != nil {
		t.Fatal(err)
	}
	if storedHash != HashToken(token) || storedHash == token {
		t.Fatal("verification token was not stored as a SHA-256 hash")
	}
	if !expiresInWindow {
		t.Fatal("verification token did not receive the 24-hour expiry")
	}
	var rawCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM email_verifications WHERE token_hash=$1`, token).Scan(&rawCount); err != nil {
		t.Fatal(err)
	}
	if rawCount != 0 {
		t.Fatal("raw verification token was stored in PostgreSQL")
	}

	response := requestVerificationLink(t, httpServer.URL, links[0])
	defer response.Body.Close()
	if response.StatusCode != http.StatusFound {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("verify status = %d, body = %s", response.StatusCode, body)
	}
	if location := response.Header.Get("Location"); location != "http://127.0.0.1/auth/email/verified?status=success" {
		t.Fatalf("verify redirect = %q", location)
	}
	if response.Header.Get("Cache-Control") != "no-store" || response.Header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("verify security headers = %v", response.Header)
	}
	_, verified = userByEmail(t, pool, email)
	if !verified {
		t.Fatal("valid link did not verify the user")
	}
	var consumed bool
	if err := pool.QueryRow(ctx, `SELECT consumed_at IS NOT NULL FROM email_verifications WHERE user_id=$1`, userID).Scan(&consumed); err != nil {
		t.Fatal(err)
	}
	if !consumed {
		t.Fatal("valid link was not consumed")
	}

	replay := requestVerificationLink(t, httpServer.URL, links[0])
	defer replay.Body.Close()
	if replay.StatusCode != http.StatusFound || replay.Header.Get("Location") != "http://127.0.0.1/auth/email/verified?status=invalid" {
		t.Fatalf("replayed link status=%d location=%q", replay.StatusCode, replay.Header.Get("Location"))
	}
}

func TestExpiredEmailVerificationLinkIsRejected(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	ctx := context.Background()
	httpServer, _ := newVerificationTestClient(t, store, &verificationCapture{})
	email := "expired-verify-" + strings.ReplaceAll(uuid.NewString(), "-", "") + "@example.com"
	user, err := store.CreateUser(ctx, email, "hash", "Expired Verification")
	if err != nil {
		t.Fatal(err)
	}
	token, err := store.CreateEmailVerification(ctx, user.ID, time.Hour, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE email_verifications SET expires_at=now()-interval '1 minute' WHERE user_id=$1`, user.ID); err != nil {
		t.Fatal(err)
	}
	link, err := verificationLink("http://127.0.0.1", token)
	if err != nil {
		t.Fatal(err)
	}
	response := requestVerificationLink(t, httpServer.URL, link)
	defer response.Body.Close()
	if response.StatusCode != http.StatusFound || response.Header.Get("Location") != "http://127.0.0.1/auth/email/verified?status=invalid" {
		t.Fatalf("expired link status=%d location=%q", response.StatusCode, response.Header.Get("Location"))
	}
	_, verified := userByEmail(t, pool, email)
	if verified {
		t.Fatal("expired link verified the user")
	}
}

func TestUnverifiedEmailCannotCreatePairingCode(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	delivery := &verificationCapture{}
	httpServer, client := newVerificationTestClient(t, store, delivery)
	ctx := context.Background()

	email, _ := registerEmailTestUser(t, client, httpServer.URL)
	userID, _ := userByEmail(t, pool, email)
	blocked := postJSON(t, client, httpServer.URL+"/api/v1/devices/pairing-code", nil)
	if blocked.StatusCode != http.StatusForbidden {
		body, _ := io.ReadAll(blocked.Body)
		blocked.Body.Close()
		t.Fatalf("unverified pairing status = %d, body = %s", blocked.StatusCode, body)
	}
	errorBody := decodeResponse[map[string]any](t, blocked)
	errorPayload, _ := errorBody["error"].(map[string]any)
	if errorPayload["code"] != "email_verification_required" {
		t.Fatalf("unverified pairing error = %#v", errorBody)
	}
	var before int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pairing_codes WHERE user_id=$1`, userID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if before != 0 {
		t.Fatal("pairing code was persisted for an unverified user")
	}

	verified := requestVerificationLink(t, httpServer.URL, delivery.latest(t))
	verified.Body.Close()
	if verified.StatusCode != http.StatusFound {
		t.Fatalf("verification status = %d", verified.StatusCode)
	}
	allowed := postJSON(t, client, httpServer.URL+"/api/v1/devices/pairing-code", nil)
	defer allowed.Body.Close()
	if allowed.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(allowed.Body)
		t.Fatalf("verified pairing status = %d, body = %s", allowed.StatusCode, body)
	}
	var after int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pairing_codes WHERE user_id=$1`, userID).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != 1 {
		t.Fatalf("pairing code count after verification = %d", after)
	}
}

func TestEmailVerificationResendCooldownAndRotation(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	delivery := &verificationCapture{}
	httpServer, client := newVerificationTestClient(t, store, delivery)
	ctx := context.Background()

	email, _ := registerEmailTestUser(t, client, httpServer.URL)
	userID, _ := userByEmail(t, pool, email)
	_, initialLinks := delivery.messages()
	if len(initialLinks) != 1 {
		t.Fatalf("initial verification emails = %d", len(initialLinks))
	}

	limited := postJSON(t, client, httpServer.URL+"/api/v1/auth/email/resend", nil)
	defer limited.Body.Close()
	if limited.StatusCode != http.StatusTooManyRequests {
		body, _ := io.ReadAll(limited.Body)
		t.Fatalf("resend cooldown status = %d, body = %s", limited.StatusCode, body)
	}
	if retryAfter := limited.Header.Get("Retry-After"); retryAfter != "60" {
		t.Fatalf("Retry-After = %q", retryAfter)
	}

	if _, err := pool.Exec(ctx, `UPDATE email_verifications SET created_at=now()-interval '2 minutes' WHERE user_id=$1`, userID); err != nil {
		t.Fatal(err)
	}
	resent := postJSON(t, client, httpServer.URL+"/api/v1/auth/email/resend", nil)
	defer resent.Body.Close()
	if resent.StatusCode != http.StatusAccepted {
		body, _ := io.ReadAll(resent.Body)
		t.Fatalf("resend status = %d, body = %s", resent.StatusCode, body)
	}
	_, links := delivery.messages()
	if len(links) != 2 {
		t.Fatalf("verification emails after resend = %d", len(links))
	}
	if linkToken(t, links[0]) == linkToken(t, links[1]) {
		t.Fatal("resend reused the old verification token")
	}

	oldLink := requestVerificationLink(t, httpServer.URL, links[0])
	defer oldLink.Body.Close()
	if oldLink.Header.Get("Location") != "http://127.0.0.1/auth/email/verified?status=invalid" {
		t.Fatalf("old link redirect = %q", oldLink.Header.Get("Location"))
	}
	_, verified := userByEmail(t, pool, email)
	if verified {
		t.Fatal("old link verified the user after resend")
	}

	newLink := requestVerificationLink(t, httpServer.URL, links[1])
	defer newLink.Body.Close()
	if newLink.Header.Get("Location") != "http://127.0.0.1/auth/email/verified?status=success" {
		t.Fatalf("new link redirect = %q", newLink.Header.Get("Location"))
	}
	already := postJSON(t, client, httpServer.URL+"/api/v1/auth/email/resend", nil)
	defer already.Body.Close()
	if already.StatusCode != http.StatusConflict {
		body, _ := io.ReadAll(already.Body)
		t.Fatalf("verified resend status = %d, body = %s", already.StatusCode, body)
	}
}

func TestEmailDeliveryFailureDiscardsPendingToken(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	delivery := &verificationCapture{}
	httpServer, client := newVerificationTestClient(t, store, delivery)
	ctx := context.Background()

	email, _ := registerEmailTestUser(t, client, httpServer.URL)
	userID, _ := userByEmail(t, pool, email)
	if _, err := pool.Exec(ctx, `UPDATE email_verifications SET created_at=now()-interval '2 minutes' WHERE user_id=$1`, userID); err != nil {
		t.Fatal(err)
	}
	delivery.setError(errors.New("SMTP unavailable"))
	failed := postJSON(t, client, httpServer.URL+"/api/v1/auth/email/resend", nil)
	defer failed.Body.Close()
	if failed.StatusCode != http.StatusBadGateway {
		body, _ := io.ReadAll(failed.Body)
		t.Fatalf("delivery failure status = %d, body = %s", failed.StatusCode, body)
	}
	var active int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM email_verifications WHERE user_id=$1 AND consumed_at IS NULL`, userID).Scan(&active); err != nil {
		t.Fatal(err)
	}
	if active != 0 {
		t.Fatalf("delivery failure left %d active verification token(s)", active)
	}

	delivery.setError(nil)
	retried := postJSON(t, client, httpServer.URL+"/api/v1/auth/email/resend", nil)
	defer retried.Body.Close()
	if retried.StatusCode != http.StatusAccepted {
		body, _ := io.ReadAll(retried.Body)
		t.Fatalf("immediate retry after delivery failure status = %d, body = %s", retried.StatusCode, body)
	}
}

func TestRegistrationSurvivesEmailDeliveryFailure(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	delivery := &verificationCapture{}
	delivery.setError(errors.New("SMTP unavailable"))
	httpServer, client := newVerificationTestClient(t, store, delivery)
	ctx := context.Background()

	email, _ := registerEmailTestUser(t, client, httpServer.URL)
	userID, verified := userByEmail(t, pool, email)
	if verified {
		t.Fatal("delivery failure unexpectedly verified the user")
	}
	var active int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM email_verifications WHERE user_id=$1 AND consumed_at IS NULL`, userID).Scan(&active); err != nil {
		t.Fatal(err)
	}
	if active != 0 {
		t.Fatalf("failed registration delivery left %d active token(s)", active)
	}

	delivery.setError(nil)
	resent := postJSON(t, client, httpServer.URL+"/api/v1/auth/email/resend", nil)
	defer resent.Body.Close()
	if resent.StatusCode != http.StatusAccepted {
		body, _ := io.ReadAll(resent.Body)
		t.Fatalf("resend after registration delivery failure status = %d, body = %s", resent.StatusCode, body)
	}
}
