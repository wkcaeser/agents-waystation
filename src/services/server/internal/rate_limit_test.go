package internal

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func newRateLimitTestServer(t *testing.T, store *Store, configure func(*Server)) (*Server, *httptest.Server) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	server := NewServer(Config{
		Env: "development", Secret: strings.Repeat("s", 32), PublicURL: "http://127.0.0.1",
		AccessTTL: time.Minute, RefreshTTL: time.Hour, CommandTTL: time.Minute,
		AssetDir: t.TempDir(),
	}, store, nil, logger)
	if configure != nil {
		configure(server)
	}
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(func() {
		httpServer.Close()
		_ = server.Close()
	})
	if server.assets != nil {
		server.assets.publicURL = httpServer.URL
		server.cfg.PublicURL = httpServer.URL
	}
	return server, httpServer
}

func TestRateLimiterFixedWindowMemory(t *testing.T) {
	clock := time.Unix(1_700_000_000, 0)
	limiter := newRateLimiter(nil, true)
	limiter.now = func() time.Time { return clock }
	rule := rateLimitRule{Limit: 2, Window: time.Minute}
	ctx := context.Background()

	for i := 0; i < 2; i++ {
		decision := limiter.allow(ctx, "test", "user:1", rule)
		if !decision.Allowed || decision.Count != int64(i+1) {
			t.Fatalf("request %d decision = %+v", i, decision)
		}
	}
	denied := limiter.allow(ctx, "test", "user:1", rule)
	if denied.Allowed || denied.Count != 3 || denied.RetryAfter <= 0 || denied.RetryAfter > time.Minute {
		t.Fatalf("third decision = %+v", denied)
	}
	if decision := limiter.allow(ctx, "test", "user:2", rule); !decision.Allowed {
		t.Fatalf("separate key decision = %+v", decision)
	}
	clock = clock.Add(30 * time.Second)
	if decision := limiter.allow(ctx, "test", "user:1", rule); decision.Allowed {
		t.Fatalf("decision inside window = %+v", decision)
	}
	clock = clock.Add(31 * time.Second)
	if decision := limiter.allow(ctx, "test", "user:1", rule); !decision.Allowed || decision.Count != 1 {
		t.Fatalf("decision after reset = %+v", decision)
	}

	disabled := newRateLimiter(nil, false)
	if decision := disabled.allow(ctx, "test", "user:1", rule); !decision.Allowed {
		t.Fatalf("disabled limiter denied: %+v", decision)
	}
	if decision := limiter.allow(ctx, "test", "user:1", rateLimitRule{}); !decision.Allowed {
		t.Fatalf("zero rule denied: %+v", decision)
	}
}

func TestMemoryRateLimiterBounded(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	memory := newMemoryRateLimiter(3)
	for i := 0; i < 10; i++ {
		memory.incr(fmt.Sprintf("key-%d", i), time.Minute, now)
	}
	if len(memory.windows) > 3 {
		t.Fatalf("memory rate limiter grew to %d entries", len(memory.windows))
	}
}

func TestClientIPTrustProxy(t *testing.T) {
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.RemoteAddr = "203.0.113.9:1234"
	request.Header.Set("X-Forwarded-For", "198.51.100.7, 10.0.0.1")

	untrusted := &Server{}
	if got := untrusted.clientIP(request); got != "203.0.113.9" {
		t.Fatalf("untrusted clientIP = %q", got)
	}
	trusted := &Server{cfg: Config{TrustProxy: true}}
	// The trusted proxy appends the real peer as the rightmost hop. A
	// client-supplied leftmost value must not control the rate-limit key.
	if got := trusted.clientIP(request); got != "10.0.0.1" {
		t.Fatalf("trusted clientIP = %q", got)
	}
	request.Header.Set("X-Forwarded-For", "198.51.100.7, not-an-ip")
	if got := trusted.clientIP(request); got != "203.0.113.9" {
		t.Fatalf("invalid rightmost forwarded IP clientIP = %q", got)
	}
	request.Header.Set("X-Forwarded-For", "not-an-ip")
	if got := trusted.clientIP(request); got != "203.0.113.9" {
		t.Fatalf("invalid forwarded IP clientIP = %q", got)
	}
}

func TestRegisterRateLimitRejectsBeforeHandler(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	_, httpServer := newRateLimitTestServer(t, store, func(server *Server) {
		server.rateLimits.Register = rateLimitRule{Limit: 1, Window: time.Minute}
	})
	client := newAssetTestClient(t)

	firstEmail := "rl-first-" + strings.ReplaceAll(newID(), "-", "") + "@example.com"
	first := postJSON(t, client, httpServer.URL+"/api/v1/auth/register", map[string]any{
		"email": firstEmail, "password": "test-password", "displayName": "First",
	})
	if first.StatusCode != http.StatusCreated {
		defer first.Body.Close()
		body, _ := io.ReadAll(first.Body)
		t.Fatalf("first register status = %d, body = %s", first.StatusCode, body)
	}
	first.Body.Close()

	secondEmail := "rl-second-" + strings.ReplaceAll(newID(), "-", "") + "@example.com"
	second := postJSON(t, client, httpServer.URL+"/api/v1/auth/register", map[string]any{
		"email": secondEmail, "password": "test-password", "displayName": "Second",
	})
	if second.StatusCode != http.StatusTooManyRequests {
		defer second.Body.Close()
		body, _ := io.ReadAll(second.Body)
		t.Fatalf("second register status = %d, body = %s", second.StatusCode, body)
	}
	if second.Header.Get("Retry-After") == "" {
		t.Fatal("429 response is missing Retry-After")
	}
	if second.Header.Get("X-Request-Id") == "" {
		t.Fatal("429 response is missing X-Request-Id")
	}
	apiError := decodeAPIError(t, second)
	if apiError.Error.Code != "rate_limited" || !apiError.Error.Retryable {
		t.Fatalf("rate limit error = %+v", apiError.Error)
	}

	var users int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM users WHERE lower(email)=lower($1)`, secondEmail).Scan(&users); err != nil {
		t.Fatal(err)
	}
	if users != 0 {
		t.Fatalf("rate-limited register created %d user rows", users)
	}

	metrics := doAssetRequest(t, client, http.MethodGet, httpServer.URL+"/metrics", "")
	if metrics.StatusCode != http.StatusOK {
		metrics.Body.Close()
		t.Fatalf("metrics status = %d", metrics.StatusCode)
	}
	body, _ := io.ReadAll(metrics.Body)
	metrics.Body.Close()
	if !strings.Contains(string(body), `waystation_rate_limited_total{scope="auth.register"} 1`) {
		t.Fatalf("rate-limit metric missing:\n%s", body)
	}
}

func TestAssetUploadRateLimitIsPerUser(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	_, httpServer := newRateLimitTestServer(t, store, func(server *Server) {
		server.rateLimits.Register = rateLimitRule{Limit: 100, Window: time.Minute}
		server.rateLimits.AssetUpload = rateLimitRule{Limit: 1, Window: time.Minute}
	})
	firstClient := newAssetTestClient(t)
	secondClient := newAssetTestClient(t)
	registerTestUser(t, firstClient, httpServer.URL)
	registerTestUser(t, secondClient, httpServer.URL)

	first := postAssetUpload(t, firstClient, httpServer.URL, "", "one.png", "", "", testPNG(16))
	if first.StatusCode != http.StatusCreated {
		first.Body.Close()
		t.Fatalf("first user first upload status = %d", first.StatusCode)
	}
	firstAsset := decodeAssetResponse(t, first)
	second := postAssetUpload(t, firstClient, httpServer.URL, "", "two.png", "", "", testPNG(17))
	if second.StatusCode != http.StatusTooManyRequests {
		second.Body.Close()
		t.Fatalf("first user second upload status = %d", second.StatusCode)
	}
	if second.Header.Get("Retry-After") == "" {
		t.Fatal("asset 429 response is missing Retry-After")
	}
	if code := decodeAPIError(t, second).Error.Code; code != "rate_limited" {
		t.Fatalf("asset 429 code = %q", code)
	}
	other := postAssetUpload(t, secondClient, httpServer.URL, "", "other.png", "", "", testPNG(18))
	if other.StatusCode != http.StatusCreated {
		other.Body.Close()
		t.Fatalf("second user upload status = %d", other.StatusCode)
	}
	other.Body.Close()

	var rows int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM attachments WHERE id=$1`, firstAsset.ID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("first asset rows = %d", rows)
	}
}

func postLoginWithForwarded(t *testing.T, baseURL, email, password, forwarded string) *http.Response {
	t.Helper()
	encoded, err := json.Marshal(map[string]any{"email": email, "password": password})
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest(http.MethodPost, baseURL+"/api/v1/auth/login", strings.NewReader(string(encoded)))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	if forwarded != "" {
		request.Header.Set("X-Forwarded-For", forwarded)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	return response
}

func TestLoginRateLimitPerIPAndTrustProxy(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	ctx := context.Background()
	email := "rl-login-" + strings.ReplaceAll(newID(), "-", "") + "@example.com"
	hash, err := DefaultPasswordHasher().Hash("test-password")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateUser(ctx, email, hash, "Login"); err != nil {
		t.Fatal(err)
	}

	_, httpServer := newRateLimitTestServer(t, store, func(server *Server) {
		server.rateLimits.Login = rateLimitRule{Limit: 1, Window: time.Minute}
	})
	first := postLoginWithForwarded(t, httpServer.URL, email, "test-password", "")
	if first.StatusCode != http.StatusOK {
		first.Body.Close()
		t.Fatalf("first login status = %d", first.StatusCode)
	}
	first.Body.Close()
	second := postLoginWithForwarded(t, httpServer.URL, email, "test-password", "198.51.100.7")
	if second.StatusCode != http.StatusTooManyRequests {
		second.Body.Close()
		t.Fatalf("spoofed XFF changed the untrusted key: status = %d", second.StatusCode)
	}
	second.Body.Close()

	// A second server with the proxy explicitly trusted allows a different
	// forwarded client IP.
	_, trustedServer := newRateLimitTestServer(t, store, func(server *Server) {
		server.cfg.TrustProxy = true
		server.rateLimits.Login = rateLimitRule{Limit: 1, Window: time.Minute}
	})
	clientA := postLoginWithForwarded(t, trustedServer.URL, email, "test-password", "198.51.100.10")
	if clientA.StatusCode != http.StatusOK {
		clientA.Body.Close()
		t.Fatalf("trusted client A login status = %d", clientA.StatusCode)
	}
	clientA.Body.Close()
	clientB := postLoginWithForwarded(t, trustedServer.URL, email, "test-password", "198.51.100.11")
	if clientB.StatusCode != http.StatusOK {
		clientB.Body.Close()
		t.Fatalf("trusted client B login status = %d", clientB.StatusCode)
	}
	clientB.Body.Close()
}

func TestWSCommandRateLimitAndFloodClose(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	fixture := setupCommandFixture(t, store)
	server := newAssetCommandTestServer(t, store)
	server.rateLimiter = newRateLimiter(nil, true)
	server.rateLimits.WSCommand = rateLimitRule{Limit: 1, Window: time.Minute}
	ctx := context.Background()

	viewer := newClientConnV2(nil, fixture.user.ID, fixture.viewer.ID)
	server.hubV2.AddClient(viewer)
	host := newConnectorConnV2(nil, fixture.host.ID, fixture.user.ID, fixture.host.ID)
	server.hubV2.AddConnector(host)

	firstFrame := sendCommandFrame("cmd-rl-first", "msg-rl-first", fixture.session, "hello")
	server.handleClientCommand(ctx, viewer, firstFrame.GetCommand(), firstFrame.GetRequestId())
	if result := nextServerFrame(t, viewer).GetCommandResult(); result.GetState() != commandDispatched {
		t.Fatalf("first command result = %+v", result)
	}
	route := nextConnectorFrame(t, host)
	if route.GetCommand().GetCommandId() != "cmd-rl-first" {
		t.Fatalf("first connector command = %+v", route.GetCommand())
	}

	deniedFrame := sendCommandFrame("cmd-rl-denied", "msg-rl-denied", fixture.session, "hello again")
	server.handleClientCommand(ctx, viewer, deniedFrame.GetCommand(), deniedFrame.GetRequestId())
	errFrame := nextServerFrame(t, viewer).GetError()
	if errFrame == nil || errFrame.GetCode() != "rate_limited" || !errFrame.GetRetryable() {
		t.Fatalf("rate limited error frame = %+v", errFrame)
	}
	assertNoConnectorFrame(t, host)
	var commands int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM commands WHERE user_id=$1`, fixture.user.ID).Scan(&commands); err != nil {
		t.Fatal(err)
	}
	if commands != 1 {
		t.Fatalf("rate-limited command reached persistence: %d rows", commands)
	}

	for i := 1; i < wsCommandRateLimitCloseAfter; i++ {
		frame := sendCommandFrame(fmt.Sprintf("cmd-rl-flood-%d", i), fmt.Sprintf("msg-rl-flood-%d", i), fixture.session, "flood")
		server.handleClientCommand(ctx, viewer, frame.GetCommand(), frame.GetRequestId())
	}
	select {
	case <-viewer.done:
	case <-time.After(time.Second):
		t.Fatal("connection was not closed after sustained command flooding")
	}
}

func TestWSConnectionRateLimit(t *testing.T) {
	_, httpServer := newRateLimitTestServer(t, nil, func(server *Server) {
		server.rateLimits.WSConnect = rateLimitRule{Limit: 1, Window: time.Minute}
	})
	client := &http.Client{Timeout: 20 * time.Second}
	first, err := client.Get(httpServer.URL + "/api/v1/realtime")
	if err != nil {
		t.Fatal(err)
	}
	first.Body.Close()
	if first.StatusCode == http.StatusTooManyRequests {
		t.Fatalf("first WS connection was already rate limited")
	}
	second, err := client.Get(httpServer.URL + "/api/v1/realtime")
	if err != nil {
		t.Fatal(err)
	}
	defer second.Body.Close()
	if second.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second WS connection status = %d", second.StatusCode)
	}
	if second.Header.Get("Retry-After") == "" {
		t.Fatal("WS 429 response is missing Retry-After")
	}
	if code := decodeAPIError(t, second).Error.Code; code != "rate_limited" {
		t.Fatalf("WS 429 code = %q", code)
	}
}

func TestRateLimiterRedisFixedWindow(t *testing.T) {
	rawURL := strings.TrimSpace(os.Getenv("WAYSTATION_TEST_REDIS_URL"))
	if rawURL == "" {
		t.Skip("WAYSTATION_TEST_REDIS_URL is not set; skipping Redis rate-limit integration test")
	}
	cache, err := NewCache(rawURL)
	if err != nil {
		t.Fatalf("connect test redis: %v", err)
	}
	if !cache.Enabled() {
		cache.Close()
		t.Skip("test redis is not reachable; skipping Redis rate-limit integration test")
	}
	t.Cleanup(func() { _ = cache.Close() })
	key := "test-" + newID()
	t.Cleanup(func() { _ = cache.rdb.Del(context.Background(), "rl:test:"+key).Err() })

	limiter := newRateLimiter(cache, true)
	rule := rateLimitRule{Limit: 2, Window: time.Minute}
	for i := 0; i < 2; i++ {
		decision := limiter.allow(context.Background(), "test", key, rule)
		if !decision.Allowed {
			t.Fatalf("redis request %d denied: %+v", i, decision)
		}
	}
	denied := limiter.allow(context.Background(), "test", key, rule)
	if denied.Allowed || denied.Count != 3 || denied.RetryAfter <= 0 {
		t.Fatalf("redis third request = %+v", denied)
	}
}
