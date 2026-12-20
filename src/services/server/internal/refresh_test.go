package internal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func testStorePool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dbURL := strings.TrimSpace(os.Getenv("WAYSTATION_TEST_DB_URL"))
	if dbURL == "" {
		t.Skip("WAYSTATION_TEST_DB_URL is not set; skipping PostgreSQL integration test")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	schema := "waystation_auth_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+quoted); err != nil {
		admin.Close()
		t.Fatalf("create test schema: %v", err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+quoted+" CASCADE")
		admin.Close()
	})

	cfg, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		t.Fatalf("parse test database URL: %v", err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("open schema-scoped test database: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate test schema: %v", err)
	}
	return pool
}

func testAuthClient(t *testing.T, store *Store) (*httptest.Server, *http.Client) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := Config{
		Secret:     strings.Repeat("s", 32),
		PublicURL:  "http://127.0.0.1",
		AccessTTL:  time.Minute,
		RefreshTTL: time.Hour,
		AssetDir:   t.TempDir(),
	}
	server := NewServer(cfg, store, nil, logger)
	t.Cleanup(func() { _ = server.Close() })
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return httpServer, &http.Client{Jar: jar, Timeout: 20 * time.Second}
}

func postJSON(t *testing.T, client *http.Client, target string, body any) *http.Response {
	t.Helper()
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequest(http.MethodPost, target, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("POST %s: %v", target, err)
	}
	return response
}

func decodeResponse[T any](t *testing.T, response *http.Response) T {
	t.Helper()
	defer response.Body.Close()
	var value T
	if err := json.NewDecoder(response.Body).Decode(&value); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return value
}

func responseCookie(response *http.Response, name string) *http.Cookie {
	for _, cookie := range response.Cookies() {
		if cookie.Name == name {
			return cookie
		}
	}
	return nil
}

func registerTestUser(t *testing.T, client *http.Client, baseURL string) string {
	t.Helper()
	email := "user-" + strings.ReplaceAll(uuid.NewString(), "-", "") + "@example.com"
	response := postJSON(t, client, baseURL+"/api/v1/auth/register", map[string]any{
		"email": email, "password": "test-password", "displayName": "Refresh Test",
	})
	if response.StatusCode != http.StatusCreated {
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("register status = %d, body = %s", response.StatusCode, body)
	}
	for _, name := range []string{"ws_session", "ws_refresh"} {
		cookie := responseCookie(response, name)
		if cookie == nil || !cookie.HttpOnly || cookie.Value == "" {
			response.Body.Close()
			t.Fatalf("register cookie %q = %+v", name, cookie)
		}
	}
	body := decodeResponse[map[string]any](t, response)
	if _, ok := body["refreshToken"]; ok {
		t.Fatal("refresh token must not be returned in JSON")
	}
	return email
}

type refreshResponse struct {
	AccessToken string `json:"accessToken"`
	User        struct {
		ID string `json:"id"`
	} `json:"user"`
}

func TestRefreshTokenRotationAndReplayRevocation(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	httpServer, client := testAuthClient(t, store)
	ctx := context.Background()

	email := registerTestUser(t, client, httpServer.URL)
	var userID string
	if err := pool.QueryRow(ctx, `SELECT id FROM users WHERE email=$1`, email).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	firstRefresh := cookieByNameFromJar(t, client, httpServer.URL, "ws_refresh")
	if firstRefresh == "" {
		t.Fatal("register did not set ws_refresh")
	}
	assertStoredHash(t, pool, userID, firstRefresh)

	response := postJSON(t, client, httpServer.URL+"/api/v1/auth/refresh", nil)
	if response.StatusCode != http.StatusOK {
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("refresh status = %d, body = %s", response.StatusCode, body)
	}
	refreshCookie := responseCookie(response, "ws_refresh")
	if refreshCookie == nil || refreshCookie.Value == "" || refreshCookie.Value == firstRefresh {
		t.Fatalf("refresh did not rotate cookie: %+v", refreshCookie)
	}
	if !refreshCookie.HttpOnly || refreshCookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("refresh cookie security attributes = %+v", refreshCookie)
	}
	refreshed := decodeResponse[refreshResponse](t, response)
	if refreshed.AccessToken == "" || refreshed.User.ID != userID {
		t.Fatalf("unexpected refresh response: %+v", refreshed)
	}
	secondRefresh := refreshCookie.Value
	assertStoredHash(t, pool, userID, secondRefresh)

	replayRequest, err := http.NewRequest(http.MethodPost, httpServer.URL+"/api/v1/auth/refresh", nil)
	if err != nil {
		t.Fatal(err)
	}
	replayRequest.AddCookie(&http.Cookie{Name: "ws_refresh", Value: firstRefresh})
	replayResponse, err := http.DefaultClient.Do(replayRequest)
	if err != nil {
		t.Fatal(err)
	}
	if replayResponse.StatusCode != http.StatusUnauthorized {
		defer replayResponse.Body.Close()
		body, _ := io.ReadAll(replayResponse.Body)
		t.Fatalf("replay status = %d, body = %s", replayResponse.StatusCode, body)
	}
	replayResponse.Body.Close()

	afterReplay := postJSON(t, client, httpServer.URL+"/api/v1/auth/refresh", nil)
	if afterReplay.StatusCode != http.StatusUnauthorized {
		afterReplay.Body.Close()
		t.Fatalf("rotated token remained usable after replay: status %d", afterReplay.StatusCode)
	}
	afterReplay.Body.Close()
	var active int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM auth_refresh_tokens WHERE user_id=$1 AND revoked_at IS NULL`, userID).Scan(&active); err != nil {
		t.Fatal(err)
	}
	if active != 0 {
		t.Fatalf("replay left %d active refresh tokens", active)
	}
}

func TestLogoutRevokesRefreshFamily(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	httpServer, client := testAuthClient(t, store)
	ctx := context.Background()

	email := registerTestUser(t, client, httpServer.URL)
	var userID string
	if err := pool.QueryRow(ctx, `SELECT id FROM users WHERE email=$1`, email).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	refreshToken := cookieByNameFromJar(t, client, httpServer.URL, "ws_refresh")
	if refreshToken == "" {
		t.Fatal("register did not set ws_refresh")
	}

	response := postJSON(t, client, httpServer.URL+"/api/v1/auth/logout", nil)
	if response.StatusCode != http.StatusOK {
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("logout status = %d, body = %s", response.StatusCode, body)
	}
	response.Body.Close()

	request, err := http.NewRequest(http.MethodPost, httpServer.URL+"/api/v1/auth/refresh", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.AddCookie(&http.Cookie{Name: "ws_refresh", Value: refreshToken})
	refreshResponse, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	if refreshResponse.StatusCode != http.StatusUnauthorized {
		defer refreshResponse.Body.Close()
		body, _ := io.ReadAll(refreshResponse.Body)
		t.Fatalf("refresh after logout status = %d, body = %s", refreshResponse.StatusCode, body)
	}
	refreshResponse.Body.Close()

	var revoked bool
	if err := pool.QueryRow(ctx, `SELECT revoked_at IS NOT NULL FROM auth_refresh_tokens WHERE user_id=$1`, userID).Scan(&revoked); err != nil {
		t.Fatal(err)
	}
	if !revoked {
		t.Fatal("logout did not revoke refresh token")
	}

	idempotent := postJSON(t, client, httpServer.URL+"/api/v1/auth/logout", nil)
	if idempotent.StatusCode != http.StatusOK {
		idempotent.Body.Close()
		t.Fatalf("second logout status = %d", idempotent.StatusCode)
	}
	idempotent.Body.Close()
}

func TestExpiredAndRevokedDeviceRefreshTokensAreRejected(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	ctx := context.Background()

	expiredUser, err := store.CreateUser(ctx, "expired-"+uuid.NewString()+"@example.com", "hash", "Expired")
	if err != nil {
		t.Fatal(err)
	}
	expiredDevice, err := store.UpsertViewerDevice(ctx, expiredUser.ID, "", "Web", "web")
	if err != nil {
		t.Fatal(err)
	}
	expiredToken, err := store.CreateRefreshToken(ctx, expiredUser.ID, expiredDevice.ID, -time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.RotateRefreshToken(ctx, expiredToken, time.Hour, 0); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expired token error = %v, want ErrUnauthorized", err)
	}

	revokedUser, err := store.CreateUser(ctx, "revoked-"+uuid.NewString()+"@example.com", "hash", "Revoked")
	if err != nil {
		t.Fatal(err)
	}
	revokedDevice, err := store.UpsertViewerDevice(ctx, revokedUser.ID, "", "Web", "web")
	if err != nil {
		t.Fatal(err)
	}
	revokedToken, err := store.CreateRefreshToken(ctx, revokedUser.ID, revokedDevice.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE devices SET revoked_at=now() WHERE id=$1`, revokedDevice.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RotateRefreshToken(ctx, revokedToken, time.Hour, 0); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("revoked device token error = %v, want ErrUnauthorized", err)
	}
	var active int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM auth_refresh_tokens WHERE user_id=$1 AND revoked_at IS NULL`, revokedUser.ID).Scan(&active); err != nil {
		t.Fatal(err)
	}
	if active != 0 {
		t.Fatalf("revoked device left %d active refresh tokens", active)
	}
}

func assertStoredHash(t *testing.T, pool *pgxpool.Pool, userID, rawToken string) {
	t.Helper()
	var stored string
	if err := pool.QueryRow(context.Background(), `SELECT token_hash FROM auth_refresh_tokens WHERE user_id=$1 AND token_hash=$2`, userID, HashToken(rawToken)).Scan(&stored); err != nil {
		t.Fatalf("lookup stored refresh token hash: %v", err)
	}
	if stored == rawToken || stored != HashToken(rawToken) {
		t.Fatal("refresh token was not stored as a SHA-256 hash")
	}
	var plaintext int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM auth_refresh_tokens WHERE token_hash=$1`, rawToken).Scan(&plaintext); err != nil {
		t.Fatal(err)
	}
	if plaintext != 0 {
		t.Fatal("raw refresh token was stored in the database")
	}
}

func cookieByNameFromJar(t *testing.T, client *http.Client, rawURL, name string) string {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, cookie := range client.Jar.Cookies(request.URL) {
		if cookie.Name == name {
			return cookie.Value
		}
	}
	return ""
}
