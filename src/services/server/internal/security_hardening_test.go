package internal

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func postPortalForm(t *testing.T, client *http.Client, baseURL, path string, values url.Values) *http.Response {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, baseURL+path, strings.NewReader(values.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	return response
}

func TestPortalRoutesShareRateLimitsWithAPI(t *testing.T) {
	store := NewStore(testStorePool(t))
	_, httpServer := newRateLimitTestServer(t, store, func(server *Server) {
		server.rateLimits.Login = rateLimitRule{Limit: 1, Window: time.Minute}
		server.rateLimits.Register = rateLimitRule{Limit: 1, Window: time.Minute}
	})
	client := &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	// POST /portal/login is limited before the handler runs, and shares the
	// auth.login scope/counter with POST /api/v1/auth/login.
	first := postPortalForm(t, client, httpServer.URL, "/portal/login", url.Values{
		"email": {"nobody-" + uuid.NewString() + "@example.com"}, "password": {"wrong-password"},
	})
	first.Body.Close()
	if first.StatusCode != http.StatusUnauthorized {
		t.Fatalf("first portal login status = %d, want 401 from the handler", first.StatusCode)
	}
	second := postPortalForm(t, client, httpServer.URL, "/portal/login", url.Values{
		"email": {"nobody-" + uuid.NewString() + "@example.com"}, "password": {"wrong-password"},
	})
	if second.StatusCode != http.StatusTooManyRequests {
		body, _ := io.ReadAll(second.Body)
		second.Body.Close()
		t.Fatalf("second portal login status = %d, want 429 (body=%s)", second.StatusCode, body)
	}
	if second.Header.Get("Retry-After") == "" {
		second.Body.Close()
		t.Fatal("portal login 429 missing Retry-After")
	}
	if apiErr := decodeAPIError(t, second); apiErr.Error.Code != "rate_limited" {
		t.Fatalf("portal login 429 code = %q", apiErr.Error.Code)
	}
	apiResponse := postLoginWithForwarded(t, httpServer.URL, "nobody@example.com", "wrong-password", "")
	apiResponse.Body.Close()
	if apiResponse.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("API login after portal attempts status = %d, want shared 429", apiResponse.StatusCode)
	}

	// POST /portal/register shares auth.register with POST /api/v1/auth/register.
	firstRegister := postPortalForm(t, client, httpServer.URL, "/portal/register", url.Values{
		"email": {"not-an-email"}, "password": {"longenough"}, "confirm": {"longenough"},
	})
	firstRegister.Body.Close()
	if firstRegister.StatusCode == http.StatusTooManyRequests {
		t.Fatalf("first portal register was rate limited: %d", firstRegister.StatusCode)
	}
	secondRegister := postPortalForm(t, client, httpServer.URL, "/portal/register", url.Values{
		"email": {"not-an-email"}, "password": {"longenough"}, "confirm": {"longenough"},
	})
	if secondRegister.StatusCode != http.StatusTooManyRequests {
		body, _ := io.ReadAll(secondRegister.Body)
		secondRegister.Body.Close()
		t.Fatalf("second portal register status = %d, want 429 (body=%s)", secondRegister.StatusCode, body)
	}
	secondRegister.Body.Close()
	registerBody := strings.NewReader(`{"email":"api-after-portal@example.com","password":"longenough"}`)
	apiRegister, err := http.NewRequest(http.MethodPost, httpServer.URL+"/api/v1/auth/register", registerBody)
	if err != nil {
		t.Fatal(err)
	}
	apiRegister.Header.Set("Content-Type", "application/json")
	apiRegisterResponse, err := client.Do(apiRegister)
	if err != nil {
		t.Fatal(err)
	}
	apiRegisterResponse.Body.Close()
	if apiRegisterResponse.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("API register after portal attempts status = %d, want shared 429", apiRegisterResponse.StatusCode)
	}
}

func TestConnectorWSRejectsQueryTokenFallback(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	server := NewServer(Config{
		Env: "development", Secret: strings.Repeat("s", 32), PublicURL: "http://127.0.0.1",
		MaxFrameBytes: 256 * 1024, RateLimitDisabled: true,
	}, nil, nil, logger)
	t.Cleanup(func() { _ = server.Close() })
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)

	response, err := http.Get(httpServer.URL + "/api/v1/connector/ws?token=leaked-in-url")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("query-token connector WS status = %d, want 401", response.StatusCode)
	}
	var payload struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if payload.Error.Code != "unauthenticated" {
		t.Fatalf("query-token error code = %q, want unauthenticated", payload.Error.Code)
	}
}

func TestValidatePushEndpoint(t *testing.T) {
	t.Setenv(pushAllowedHostsEnv, "")
	cases := []struct {
		name     string
		endpoint string
		wantErr  bool
	}{
		{name: "fcm chrome", endpoint: "https://fcm.googleapis.com/fcm/send/abc"},
		{name: "mozilla", endpoint: "https://updates.push.services.mozilla.com/wpush/v2/abc"},
		{name: "mozilla wildcard", endpoint: "https://push.push.services.mozilla.com/abc"},
		{name: "apple", endpoint: "https://web.push.apple.com/abc"},
		{name: "apple wildcard", endpoint: "https://api.push.apple.com/abc"},
		{name: "windows wns", endpoint: "https://wns2-by3p.notify.windows.com/w/?token=abc"},
		{name: "plain http", endpoint: "http://fcm.googleapis.com/fcm/send/abc", wantErr: true},
		{name: "ftp", endpoint: "ftp://fcm.googleapis.com/push", wantErr: true},
		{name: "ipv4 loopback", endpoint: "https://127.0.0.1/push", wantErr: true},
		{name: "ipv6 loopback", endpoint: "https://[::1]/push", wantErr: true},
		{name: "private ipv4", endpoint: "https://10.0.0.5/push", wantErr: true},
		{name: "private ipv4 range", endpoint: "https://192.168.1.20/push", wantErr: true},
		{name: "localhost", endpoint: "https://localhost/push", wantErr: true},
		{name: "dot local", endpoint: "https://push.local/push", wantErr: true},
		{name: "dot internal", endpoint: "https://metadata.google.internal/push", wantErr: true},
		{name: "unknown host", endpoint: "https://evil.example.com/push", wantErr: true},
		{name: "suffix trick", endpoint: "https://fcm.googleapis.com.evil.example/push", wantErr: true},
		{name: "prefix trick", endpoint: "https://notfcm.googleapis.com/push", wantErr: true},
		{name: "credentials", endpoint: "https://user:pass@fcm.googleapis.com/push", wantErr: true},
		{name: "relative", endpoint: "/relative/push", wantErr: true},
		{name: "empty", endpoint: "", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validatePushEndpoint(tc.endpoint)
			if tc.wantErr && err == nil {
				t.Fatalf("validatePushEndpoint(%q) succeeded, want error", tc.endpoint)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("validatePushEndpoint(%q) error = %v", tc.endpoint, err)
			}
		})
	}
}

func TestValidatePushEndpointEnvOverride(t *testing.T) {
	t.Setenv(pushAllowedHostsEnv, "push.example.test, *.notify.example.com")
	allowed := []string{
		"https://push.example.test/sub",
		"https://a.notify.example.com/sub",
		"https://fcm.googleapis.com/fcm/send/abc",
	}
	for _, endpoint := range allowed {
		if err := validatePushEndpoint(endpoint); err != nil {
			t.Fatalf("validatePushEndpoint(%q) error = %v, want allowed", endpoint, err)
		}
	}
	rejected := []string{
		"https://notify.example.com/sub",
		"https://evilsub.push.example.test/sub",
		"https://other.example.test/sub",
		"http://push.example.test/sub",
	}
	for _, endpoint := range rejected {
		if err := validatePushEndpoint(endpoint); err == nil {
			t.Fatalf("validatePushEndpoint(%q) succeeded, want rejected", endpoint)
		}
	}
}

func TestPushSubscribeRejectsDisallowedEndpoint(t *testing.T) {
	server := &Server{}
	body := `{"endpoint":"http://127.0.0.1/push","keys":{"p256dh":"key","auth":"auth"}}`
	request := httptest.NewRequest(http.MethodPost, "/api/v1/push/subscriptions", strings.NewReader(body))
	recorder := httptest.NewRecorder()
	server.handlePushSubscribe(recorder, request, User{ID: "user-1"})
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("disallowed push endpoint status = %d, want 400", recorder.Code)
	}
	if !strings.Contains(recorder.Body.String(), "invalid_request") {
		t.Fatalf("disallowed push endpoint body = %s", recorder.Body.String())
	}
}

func TestAccessTokenRejectsRevokedAndForeignDevice(t *testing.T) {
	store := NewStore(testStorePool(t))
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	server := NewServer(Config{
		Secret: strings.Repeat("s", 32), PublicURL: "http://127.0.0.1",
		AccessTTL: time.Minute, RefreshTTL: time.Hour, AssetDir: t.TempDir(),
	}, store, nil, logger)
	t.Cleanup(func() { _ = server.Close() })
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)

	user, err := store.CreateUser(ctx, "device-revoke-"+uuid.NewString()+"@example.com", "hash", "Device")
	if err != nil {
		t.Fatal(err)
	}
	device, err := store.UpsertViewerDevice(ctx, user.ID, uuid.NewString(), "Viewer", "web")
	if err != nil {
		t.Fatal(err)
	}
	token, err := server.auth.Issue(user.ID, user.Email, device.ID)
	if err != nil {
		t.Fatal(err)
	}
	meStatus := func(token string) int {
		request, err := http.NewRequest(http.MethodGet, httpServer.URL+"/api/v1/auth/me", nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer "+token)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response.StatusCode
	}
	if status := meStatus(token); status != http.StatusOK {
		t.Fatalf("active device token status = %d, want 200", status)
	}

	otherUser, err := store.CreateUser(ctx, "device-other-"+uuid.NewString()+"@example.com", "hash", "Other")
	if err != nil {
		t.Fatal(err)
	}
	otherDevice, err := store.UpsertViewerDevice(ctx, otherUser.ID, uuid.NewString(), "Other", "web")
	if err != nil {
		t.Fatal(err)
	}
	foreignToken, err := server.auth.Issue(user.ID, user.Email, otherDevice.ID)
	if err != nil {
		t.Fatal(err)
	}
	if status := meStatus(foreignToken); status != http.StatusUnauthorized {
		t.Fatalf("foreign device claim token status = %d, want 401", status)
	}

	if _, err := store.Pool().Exec(ctx, `UPDATE devices SET revoked_at=now() WHERE id=$1`, device.ID); err != nil {
		t.Fatal(err)
	}
	if status := meStatus(token); status != http.StatusUnauthorized {
		t.Fatalf("revoked device token status = %d, want 401", status)
	}

	// The WebSocket auth path uses the same cookie/token verification.
	wsDevice, err := store.UpsertViewerDevice(ctx, user.ID, uuid.NewString(), "WS Viewer", "web")
	if err != nil {
		t.Fatal(err)
	}
	wsToken, err := server.auth.Issue(user.ID, user.Email, wsDevice.ID)
	if err != nil {
		t.Fatal(err)
	}
	wsRequest := func() *http.Request {
		request := httptest.NewRequest(http.MethodGet, "/api/v1/realtime", nil)
		request.AddCookie(&http.Cookie{Name: "ws_session", Value: wsToken})
		return request
	}
	authFrame := &waystationv2.AuthFrame{DeviceId: wsDevice.ID}
	if _, _, _, err := server.authenticateV2Viewer(ctx, wsRequest(), authFrame); err != nil {
		t.Fatalf("active WS device auth failed: %v", err)
	}
	if _, err := store.Pool().Exec(ctx, `UPDATE devices SET revoked_at=now() WHERE id=$1`, wsDevice.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := server.authenticateV2Viewer(ctx, wsRequest(), authFrame); err == nil {
		t.Fatal("revoked WS device authenticated")
	}
}

func TestWebSocketConnectionRevalidatesExpiryAndDeviceRevocation(t *testing.T) {
	store := NewStore(testStorePool(t))
	ctx := context.Background()
	user, err := store.CreateUser(ctx, "ws-revalidate-"+uuid.NewString()+"@example.com", "hash", "WS Revalidate")
	if err != nil {
		t.Fatal(err)
	}
	device, err := store.UpsertViewerDevice(ctx, user.ID, uuid.NewString(), "WS Viewer", "web")
	if err != nil {
		t.Fatal(err)
	}
	server := newV2TestServer(t, store)

	client := newClientConnV2(nil, user.ID, device.ID)
	client.tokenExpiresAt = time.Now().Add(-time.Second)
	if err := server.revalidateClientAuth(ctx, client, true); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expired token revalidation error = %v, want unauthorized", err)
	}
	client.tokenExpiresAt = time.Now().Add(time.Hour)
	if err := server.revalidateClientAuth(ctx, client, true); err != nil {
		t.Fatalf("active device revalidation failed: %v", err)
	}
	if _, err := store.Pool().Exec(ctx, `UPDATE devices SET revoked_at=now() WHERE id=$1`, device.ID); err != nil {
		t.Fatal(err)
	}
	if err := server.revalidateClientAuth(ctx, client, true); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("revoked device revalidation error = %v, want unauthorized", err)
	}

	// A non-command frame on an expired connection closes it instead of being
	// handled normally (no pong is enqueued).
	expired := newClientConnV2(nil, user.ID, device.ID)
	expired.send = make(chan []byte, 1)
	expired.tokenExpiresAt = time.Now().Add(-time.Second)
	server.handleV2ClientFrame(ctx, expired, &waystationv2.ClientFrame{
		Body: &waystationv2.ClientFrame_Ping{Ping: &waystationv2.PingFrame{}},
	})
	select {
	case <-expired.done:
	default:
		t.Fatal("expired websocket connection was not closed on frame revalidation")
	}
	if len(expired.send) != 0 {
		t.Fatal("expired websocket connection still handled a ping")
	}
}

type fakeRateLimitStore struct {
	mu    sync.Mutex
	calls int
	block bool
	err   error
	count int64
	retry time.Duration
}

func (f *fakeRateLimitStore) Enabled() bool { return true }

func (f *fakeRateLimitStore) IncrWindow(ctx context.Context, key string, window time.Duration) (int64, time.Duration, error) {
	f.mu.Lock()
	f.calls++
	block, err, count, retry := f.block, f.err, f.count, f.retry
	f.mu.Unlock()
	if block {
		select {
		case <-ctx.Done():
			return 0, 0, ctx.Err()
		case <-time.After(5 * time.Second):
			return 0, 0, errors.New("fake store slept past context deadline")
		}
	}
	if err != nil {
		return 0, 0, err
	}
	if count <= 0 {
		count = 1
	}
	if retry <= 0 {
		retry = window
	}
	return count, retry, nil
}

func (f *fakeRateLimitStore) set(block bool, err error, count int64) {
	f.mu.Lock()
	f.block, f.err, f.count = block, err, count
	f.mu.Unlock()
}

func (f *fakeRateLimitStore) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func TestRateLimiterRedisTimeoutFallsBackAndBreakerRecovers(t *testing.T) {
	clock := time.Unix(1_700_000_000, 0)
	limiter := newRateLimiter(nil, true)
	limiter.now = func() time.Time { return clock }
	limiter.redisTimeout = 40 * time.Millisecond
	limiter.breakerCooldown = time.Minute
	fake := &fakeRateLimitStore{block: true}
	limiter.cache = fake
	rule := rateLimitRule{Limit: 5, Window: time.Minute}
	ctx := context.Background()

	start := time.Now()
	decision := limiter.allow(ctx, "test", "key", rule)
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("allow stalled %v on a hung Redis", elapsed)
	}
	if !decision.Allowed || decision.Count != 1 {
		t.Fatalf("timeout fallback decision = %+v", decision)
	}
	if fake.callCount() != 1 {
		t.Fatalf("redis calls = %d, want 1", fake.callCount())
	}
	// The breaker is open: the next call goes straight to memory.
	second := limiter.allow(ctx, "test", "key", rule)
	if !second.Allowed || second.Count != 2 {
		t.Fatalf("memory fallback decision = %+v", second)
	}
	if fake.callCount() != 1 {
		t.Fatalf("redis calls while breaker open = %d, want 1", fake.callCount())
	}

	// After cooldown a probe reaches the recovered store and uses its count.
	clock = clock.Add(2 * time.Minute)
	fake.set(false, nil, 9)
	probe := limiter.allow(ctx, "test", "key", rule)
	if probe.Allowed || probe.Count != 9 {
		t.Fatalf("recovered redis decision = %+v, want denied count 9", probe)
	}
	if fake.callCount() != 2 {
		t.Fatalf("redis calls after cooldown = %d, want 2", fake.callCount())
	}
	fake.set(false, nil, 1)
	recovered := limiter.allow(ctx, "test", "key", rule)
	if !recovered.Allowed || recovered.Count != 1 || fake.callCount() != 3 {
		t.Fatalf("redis success decision = %+v calls=%d", recovered, fake.callCount())
	}
}

func TestRateLimiterBreakerTripsOnErrorAndResetsOnSuccess(t *testing.T) {
	clock := time.Unix(1_700_000_000, 0)
	limiter := newRateLimiter(nil, true)
	limiter.now = func() time.Time { return clock }
	limiter.redisTimeout = 50 * time.Millisecond
	limiter.breakerCooldown = 30 * time.Second
	fake := &fakeRateLimitStore{err: errors.New("redis down")}
	limiter.cache = fake
	rule := rateLimitRule{Limit: 10, Window: time.Minute}
	ctx := context.Background()

	first := limiter.allow(ctx, "test", "key", rule)
	if !first.Allowed || first.Count != 1 || fake.callCount() != 1 {
		t.Fatalf("first fallback = %+v calls=%d", first, fake.callCount())
	}
	second := limiter.allow(ctx, "test", "key", rule)
	if !second.Allowed || second.Count != 2 || fake.callCount() != 1 {
		t.Fatalf("second (breaker open) = %+v calls=%d", second, fake.callCount())
	}
	clock = clock.Add(31 * time.Second)
	fake.set(false, nil, 1)
	third := limiter.allow(ctx, "test", "key", rule)
	if !third.Allowed || third.Count != 1 || fake.callCount() != 2 {
		t.Fatalf("probe after cooldown = %+v calls=%d", third, fake.callCount())
	}
	fake.set(false, errors.New("redis down again"), 0)
	fourth := limiter.allow(ctx, "test", "key", rule)
	if !fourth.Allowed || fake.callCount() != 3 {
		t.Fatalf("failure after success = %+v calls=%d", fourth, fake.callCount())
	}
	fifth := limiter.allow(ctx, "test", "key", rule)
	if !fifth.Allowed || fake.callCount() != 3 {
		t.Fatalf("breaker should reopen after failure: %+v calls=%d", fifth, fake.callCount())
	}
}

func TestPushSubscribeAcceptsKnownServiceEndpoint(t *testing.T) {
	store := NewStore(testStorePool(t))
	ctx := context.Background()
	user, err := store.CreateUser(ctx, "push-allow-"+uuid.NewString()+"@example.com", "hash", "Push Allow")
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{store: store}
	endpoint := "https://fcm.googleapis.com/fcm/send/" + uuid.NewString()
	body := `{"endpoint":"` + endpoint + `","keys":{"p256dh":"key","auth":"auth"}}`
	request := httptest.NewRequest(http.MethodPost, "/api/v1/push/subscriptions", strings.NewReader(body))
	recorder := httptest.NewRecorder()
	server.handlePushSubscribe(recorder, request, User{ID: user.ID})
	if recorder.Code != http.StatusCreated {
		t.Fatalf("allowed push endpoint status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	subs, err := store.ListPushSubscriptions(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(subs) != 1 || subs[0].Endpoint != endpoint {
		t.Fatalf("stored push subscriptions = %+v", subs)
	}
}
