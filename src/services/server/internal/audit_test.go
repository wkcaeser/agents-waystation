package internal

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func auditRawRow(t *testing.T, store *Store, action string) (userID *string, metadata, ip, userAgent string) {
	t.Helper()
	err := store.Pool().QueryRow(context.Background(),
		`SELECT user_id, metadata::text, ip, user_agent FROM audit_events WHERE action=$1 ORDER BY created_at DESC, id DESC LIMIT 1`,
		action).Scan(&userID, &metadata, &ip, &userAgent)
	if err != nil {
		t.Fatalf("read audit row for %s: %v", action, err)
	}
	return userID, metadata, ip, userAgent
}

func TestAuditStoreAppendListScopeOrderPaginationAndActionFilter(t *testing.T) {
	store := NewStore(testStorePool(t))
	ctx := context.Background()
	userA, err := store.CreateUser(ctx, "audit-a-"+uuid.NewString()+"@example.com", "hash", "Audit A")
	if err != nil {
		t.Fatal(err)
	}
	userB, err := store.CreateUser(ctx, "audit-b-"+uuid.NewString()+"@example.com", "hash", "Audit B")
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	type seed struct {
		id       string
		userID   string
		action   string
		resource string
		metadata map[string]any
		created  time.Time
		ip       string
		ua       string
	}
	seeds := []seed{
		{id: "a1", userID: userA.ID, action: auditActionQueueAdd, resource: "session-a", metadata: map[string]any{"itemId": "i1"}, created: base.Add(1 * time.Minute), ip: "198.51.100.1", ua: "agent/1"},
		{id: "a2", userID: userA.ID, action: auditActionLogin, resource: userA.ID, created: base.Add(2 * time.Minute)},
		{id: "a3", userID: userA.ID, action: auditActionQueueAdd, resource: "session-a", metadata: map[string]any{"itemId": "i2"}, created: base.Add(3 * time.Minute)},
		{id: "a4", userID: userA.ID, action: auditActionQueueRemove, resource: "session-a", created: base.Add(4 * time.Minute)},
		{id: "a5", userID: userA.ID, action: auditActionQueueUpdate, resource: "session-a", created: base.Add(5 * time.Minute)},
		{id: "b1", userID: userB.ID, action: auditActionQueueAdd, resource: "session-b", created: base.Add(6 * time.Minute)},
		{id: "b2", userID: userB.ID, action: auditActionLogin, resource: userB.ID, created: base.Add(7 * time.Minute)},
		// Failed/unauthenticated events have a NULL user id and are never
		// returned by the user-scoped list API.
		{id: "f1", userID: "", action: auditActionLoginFailed, resource: "", created: base.Add(8 * time.Minute)},
	}
	for _, item := range seeds {
		event := AuditEvent{
			ID: item.id, UserID: item.userID, Action: item.action, ResourceType: "session",
			ResourceID: item.resource, Metadata: item.metadata, CreatedAt: item.created, IP: item.ip, UserAgent: item.ua,
		}
		if err := store.AppendAuditEvent(ctx, event); err != nil {
			t.Fatalf("append %s: %v", item.id, err)
		}
	}
	// A NULL metadata map is stored as an empty JSON object.
	var metadataText string
	if err := store.Pool().QueryRow(ctx, `SELECT metadata::text FROM audit_events WHERE id='a2'`).Scan(&metadataText); err != nil {
		t.Fatal(err)
	}
	if metadataText != "{}" {
		t.Fatalf("nil metadata stored as %q, want {}", metadataText)
	}
	var failedUserID *string
	if err := store.Pool().QueryRow(ctx, `SELECT user_id FROM audit_events WHERE id='f1'`).Scan(&failedUserID); err != nil {
		t.Fatal(err)
	}
	if failedUserID != nil {
		t.Fatalf("failed event user_id = %v, want NULL", *failedUserID)
	}

	// User A's timeline is newest first and paginates with an opaque cursor.
	page1, cursor1, err := store.ListAuditEvents(ctx, userA.ID, "", 2, "")
	if err != nil {
		t.Fatal(err)
	}
	if ids := auditEventIDs(page1); len(ids) != 2 || ids[0] != "a5" || ids[1] != "a4" || cursor1 == "" {
		t.Fatalf("page 1 = %v cursor=%q", auditEventIDs(page1), cursor1)
	}
	page2, cursor2, err := store.ListAuditEvents(ctx, userA.ID, "", 2, cursor1)
	if err != nil {
		t.Fatal(err)
	}
	if ids := auditEventIDs(page2); len(ids) != 2 || ids[0] != "a3" || ids[1] != "a2" || cursor2 == "" {
		t.Fatalf("page 2 = %v cursor=%q", auditEventIDs(page2), cursor2)
	}
	page3, cursor3, err := store.ListAuditEvents(ctx, userA.ID, "", 2, cursor2)
	if err != nil {
		t.Fatal(err)
	}
	if ids := auditEventIDs(page3); len(ids) != 1 || ids[0] != "a1" || cursor3 != "" {
		t.Fatalf("page 3 = %v cursor=%q", auditEventIDs(page3), cursor3)
	}
	if page3[0].IP != "198.51.100.1" || page3[0].UserAgent != "agent/1" || page3[0].Metadata["itemId"] != "i1" {
		t.Fatalf("page 3 event = %+v", page3[0])
	}
	// Reading user A never exposes user B or the NULL-user failed event.
	allA, _, err := store.ListAuditEvents(ctx, userA.ID, "", 100, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range allA {
		if event.ID == "b1" || event.ID == "b2" || event.ID == "f1" {
			t.Fatalf("user A timeline leaked %s", event.ID)
		}
	}

	// Action filter is exact and remains user-scoped.
	addA, _, err := store.ListAuditEvents(ctx, userA.ID, auditActionQueueAdd, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	if ids := auditEventIDs(addA); len(ids) != 2 || ids[0] != "a3" || ids[1] != "a1" {
		t.Fatalf("filtered queue.add for A = %v", ids)
	}
	addB, _, err := store.ListAuditEvents(ctx, userB.ID, auditActionQueueAdd, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	if ids := auditEventIDs(addB); len(ids) != 1 || ids[0] != "b1" {
		t.Fatalf("filtered queue.add for B = %v", ids)
	}
	if failed, _, err := store.ListAuditEvents(ctx, userA.ID, auditActionLoginFailed, 100, ""); err != nil || len(failed) != 0 {
		t.Fatalf("failed events visible to user = %v, err=%v", auditEventIDs(failed), err)
	}

	// Non-positive limits fall back to the default (50), not an unbounded read.
	defaults, _, err := store.ListAuditEvents(ctx, userA.ID, "", 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(defaults) != 5 {
		t.Fatalf("default limit returned %d events, want 5", len(defaults))
	}
	if _, _, err := store.ListAuditEvents(ctx, userA.ID, "", 10, "not-a-cursor"); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("invalid cursor error = %v, want ErrInvalidCursor", err)
	}
}

func auditEventIDs(events []AuditEvent) []string {
	ids := make([]string, len(events))
	for i, event := range events {
		ids[i] = event.ID
	}
	return ids
}

func TestAuditPaginationStableWithTiedTimestampsAndLimitClamping(t *testing.T) {
	store := NewStore(testStorePool(t))
	ctx := context.Background()
	user, err := store.CreateUser(ctx, "audit-ties-"+uuid.NewString()+"@example.com", "hash", "Audit Ties")
	if err != nil {
		t.Fatal(err)
	}
	tie := time.Date(2026, 4, 2, 8, 0, 0, 123456000, time.UTC)
	for _, id := range []string{"tie-a", "tie-b", "tie-c"} {
		if err := store.AppendAuditEvent(ctx, AuditEvent{ID: id, UserID: user.ID, Action: "test.tie", CreatedAt: tie}); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	cursor := ""
	for page := 0; page < 10; page++ {
		events, next, err := store.ListAuditEvents(ctx, user.ID, "test.tie", 1, cursor)
		if err != nil {
			t.Fatal(err)
		}
		for _, event := range events {
			got = append(got, event.ID)
		}
		if next == "" {
			break
		}
		cursor = next
	}
	want := []string{"tie-c", "tie-b", "tie-a"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("tied timestamp pagination = %v, want %v", got, want)
	}

	if _, err := store.Pool().Exec(ctx, `INSERT INTO audit_events(id,user_id,action,created_at)
		SELECT 'bulk-' || g, $1, 'test.bulk', now() - make_interval(secs => g)
		FROM generate_series(1, 205) g`, user.ID); err != nil {
		t.Fatal(err)
	}
	events, next, err := store.ListAuditEvents(ctx, user.ID, "test.bulk", 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 50 || next == "" {
		t.Fatalf("default audit limit = %d events next=%q, want 50 and a cursor", len(events), next)
	}
	events, next, err = store.ListAuditEvents(ctx, user.ID, "test.bulk", 500, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 200 || next == "" {
		t.Fatalf("clamped audit limit = %d events next=%q, want 200 and a cursor", len(events), next)
	}
}

func TestAuditHTTPRouteRequiresAuthScopesToUserAndPaginates(t *testing.T) {
	store := NewStore(testStorePool(t))
	ctx := context.Background()
	userA, err := store.CreateUser(ctx, "audit-http-a-"+uuid.NewString()+"@example.com", "hash", "HTTP A")
	if err != nil {
		t.Fatal(err)
	}
	userB, err := store.CreateUser(ctx, "audit-http-b-"+uuid.NewString()+"@example.com", "hash", "HTTP B")
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC)
	for _, event := range []AuditEvent{
		{ID: "http-a1", UserID: userA.ID, Action: auditActionLogin, CreatedAt: base.Add(time.Minute)},
		{ID: "http-a2", UserID: userA.ID, Action: auditActionQueueAdd, ResourceType: "session", ResourceID: "sess", Metadata: map[string]any{"itemId": "i1"}, CreatedAt: base.Add(2 * time.Minute)},
		{ID: "http-a3", UserID: userA.ID, Action: auditActionQueueAdd, CreatedAt: base.Add(3 * time.Minute)},
		{ID: "http-b1", UserID: userB.ID, Action: auditActionLogin, CreatedAt: base.Add(4 * time.Minute)},
	} {
		if err := store.AppendAuditEvent(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	server := NewServer(Config{
		Secret: strings.Repeat("s", 32), PublicURL: "http://127.0.0.1",
		AccessTTL: time.Minute, RefreshTTL: time.Hour, AssetDir: t.TempDir(), RateLimitDisabled: true,
	}, store, nil, logger)
	t.Cleanup(func() { _ = server.Close() })
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)
	token, err := server.auth.Issue(userA.ID, userA.Email, "")
	if err != nil {
		t.Fatal(err)
	}
	get := func(t *testing.T, target, bearer string) *http.Response {
		t.Helper()
		request, err := http.NewRequest(http.MethodGet, httpServer.URL+target, nil)
		if err != nil {
			t.Fatal(err)
		}
		if bearer != "" {
			request.Header.Set("Authorization", "Bearer "+bearer)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		return response
	}

	for _, bearer := range []string{"", "not-a-token"} {
		response := get(t, "/api/v1/audit", bearer)
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if response.StatusCode != http.StatusUnauthorized {
			t.Fatalf("GET /api/v1/audit bearer=%q status = %d body=%s, want 401", bearer, response.StatusCode, body)
		}
	}

	var before int
	if err := store.Pool().QueryRow(ctx, `SELECT count(*) FROM audit_events`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	response := get(t, "/api/v1/audit?limit=2", token)
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		t.Fatalf("audit list status = %d body=%s", response.StatusCode, body)
	}
	var first struct {
		Events     []AuditEvent `json:"events"`
		NextCursor string       `json:"nextCursor"`
	}
	if err := json.NewDecoder(response.Body).Decode(&first); err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if len(first.Events) != 2 || first.Events[0].ID != "http-a3" || first.Events[1].ID != "http-a2" || first.NextCursor == "" {
		t.Fatalf("first audit page = %+v cursor=%q", auditEventIDs(first.Events), first.NextCursor)
	}
	if first.Events[1].Metadata["itemId"] != "i1" || first.Events[1].ResourceType != "session" || first.Events[1].ResourceID != "sess" {
		t.Fatalf("audit event view = %+v", first.Events[1])
	}

	// Follow the cursor; the final page must omit nextCursor and never expose
	// another user's rows.
	response = get(t, "/api/v1/audit?limit=2&cursor="+first.NextCursor, token)
	var raw map[string]json.RawMessage
	if err := json.NewDecoder(response.Body).Decode(&raw); err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	var second struct {
		Events []AuditEvent `json:"events"`
	}
	if err := json.Unmarshal(raw["events"], &second.Events); err != nil {
		t.Fatal(err)
	}
	if len(second.Events) != 1 || second.Events[0].ID != "http-a1" {
		t.Fatalf("second audit page = %v", auditEventIDs(second.Events))
	}
	if _, present := raw["nextCursor"]; present {
		t.Fatal("final audit page included nextCursor")
	}
	if strings.Contains(string(raw["events"]), "http-b1") {
		t.Fatal("audit list exposed another user's event")
	}

	// Action filter stays inside the authenticated user's rows.
	response = get(t, "/api/v1/audit?action=queue.add", token)
	var filtered struct {
		Events []AuditEvent `json:"events"`
	}
	if err := json.NewDecoder(response.Body).Decode(&filtered); err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if ids := auditEventIDs(filtered.Events); len(ids) != 2 || ids[0] != "http-a3" || ids[1] != "http-a2" {
		t.Fatalf("filtered audit events = %v", ids)
	}

	response = get(t, "/api/v1/audit?cursor=not-a-cursor", token)
	if response.StatusCode != http.StatusBadRequest {
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		t.Fatalf("invalid audit cursor status = %d body=%s, want 400", response.StatusCode, body)
	}
	response.Body.Close()

	var after int
	if err := store.Pool().QueryRow(ctx, `SELECT count(*) FROM audit_events`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("reading the audit log wrote %d new events", after-before)
	}
}

func TestAuditHelperSanitizesMetadataAndUsesRequestInfo(t *testing.T) {
	store := NewStore(testStorePool(t))
	ctx := context.Background()
	user, err := store.CreateUser(ctx, "audit-helper-"+uuid.NewString()+"@example.com", "hash", "Audit Helper")
	if err != nil {
		t.Fatal(err)
	}
	server := newCommandTestServer(t, store)
	t.Cleanup(func() { _ = server.Close() })
	request := httptest.NewRequest(http.MethodPost, "/api/v1/test", nil)
	request.RemoteAddr = "203.0.113.7:5555"
	request.Header.Set("User-Agent", "audit-test-agent/1.0")
	request.Header.Set("X-Forwarded-For", "198.51.100.9")
	server.audit(ctx, user.ID, "test.sanitize", "user", user.ID, map[string]any{
		"sessionId":   "sess-1",
		"count":       3,
		"ok":          true,
		"name":        "visible name",
		"long":        strings.Repeat("x", 400),
		"password":    "hunter2-secret",
		"accessToken": "tok-secret-value",
		"email":       "private@example.com",
		"promptText":  "private prompt",
		"content":     "private content",
		"nested":      map[string]any{"inner": "private nested"},
	}, request)
	events, _, err := store.ListAuditEvents(ctx, user.ID, "test.sanitize", 10, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("audit events = %d, want 1", len(events))
	}
	event := events[0]
	if event.IP != "203.0.113.7" || event.UserAgent != "audit-test-agent/1.0" {
		t.Fatalf("audit request info = ip %q ua %q", event.IP, event.UserAgent)
	}
	if event.Metadata["sessionId"] != "sess-1" || event.Metadata["count"] != float64(3) || event.Metadata["ok"] != true || event.Metadata["name"] != "visible name" {
		t.Fatalf("sanitized metadata = %+v", event.Metadata)
	}
	if got := event.Metadata["long"].(string); len([]rune(got)) != auditMaxMetadataValue {
		t.Fatalf("long metadata value length = %d, want %d", len([]rune(got)), auditMaxMetadataValue)
	}
	for _, blocked := range []string{"password", "accessToken", "email", "promptText", "content", "nested"} {
		if _, present := event.Metadata[blocked]; present {
			t.Fatalf("blocked metadata key %q was stored", blocked)
		}
	}
	_, rawMetadata, _, _ := auditRawRow(t, store, "test.sanitize")
	for _, secret := range []string{"hunter2-secret", "tok-secret-value", "private@example.com", "private prompt", "private content", "private nested"} {
		if strings.Contains(rawMetadata, secret) {
			t.Fatalf("audit metadata leaked %q: %s", secret, rawMetadata)
		}
	}

	// Nil store/receiver and a failing writer must never panic or fail the
	// business response.
	(&Server{}).audit(ctx, user.ID, "test.nil_store", "user", user.ID, nil, request)
	var nilServer *Server
	nilServer.audit(ctx, user.ID, "test.nil_server", "user", user.ID, nil, request)
	// Failed audit writes are swallowed by the helper itself.
	server.auditSink = func(context.Context, AuditEvent) error { return errors.New("audit unavailable") }
	recorder := httptest.NewRecorder()
	unsubscribe := httptest.NewRequest(http.MethodDelete, "/api/v1/push/subscriptions", strings.NewReader(`{"endpoint":"https://push.example/abc"}`))
	server.handlePushUnsubscribe(recorder, unsubscribe, user)
	if recorder.Code != http.StatusOK {
		t.Fatalf("handler status with failing audit sink = %d body=%s", recorder.Code, recorder.Body.String())
	}
}

func TestAuditHooksRecordAuthLifecycleWithoutSecrets(t *testing.T) {
	store := NewStore(testStorePool(t))
	httpServer, client := testAuthClient(t, store)
	ctx := context.Background()
	email := "audit-auth-" + strings.ReplaceAll(uuid.NewString(), "-", "") + "@example.com"
	password := "super-secret-password-123"
	register := postJSON(t, client, httpServer.URL+"/api/v1/auth/register", map[string]any{
		"email": email, "password": password, "displayName": "Audit Auth",
	})
	if register.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(register.Body)
		register.Body.Close()
		t.Fatalf("register status = %d body=%s", register.StatusCode, body)
	}
	register.Body.Close()
	var userID string
	if err := store.Pool().QueryRow(ctx, `SELECT id FROM users WHERE email=$1`, email).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	registeredUser, metadata, _, _ := auditRawRow(t, store, auditActionRegister)
	if registeredUser == nil || *registeredUser != userID {
		t.Fatalf("register audit user_id = %v, want %s", registeredUser, userID)
	}
	if !strings.Contains(metadata, `"via": "api"`) || strings.Contains(metadata, email) || strings.Contains(metadata, password) {
		t.Fatalf("register audit metadata = %s", metadata)
	}

	logout := postJSON(t, client, httpServer.URL+"/api/v1/auth/logout", nil)
	if logout.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(logout.Body)
		logout.Body.Close()
		t.Fatalf("logout status = %d body=%s", logout.StatusCode, body)
	}
	logout.Body.Close()
	logoutUser, _, _, _ := auditRawRow(t, store, auditActionLogout)
	if logoutUser == nil || *logoutUser != userID {
		t.Fatalf("logout audit user_id = %v, want %s", logoutUser, userID)
	}

	failedLogin := postJSON(t, client, httpServer.URL+"/api/v1/auth/login", map[string]any{
		"email": email, "password": "wrong-password-value",
	})
	if failedLogin.StatusCode != http.StatusUnauthorized {
		failedLogin.Body.Close()
		t.Fatalf("failed login status = %d, want 401", failedLogin.StatusCode)
	}
	failedLogin.Body.Close()
	failedUser, failedMetadata, _, _ := auditRawRow(t, store, auditActionLoginFailed)
	if failedUser != nil {
		t.Fatalf("failed login audit user_id = %v, want NULL", *failedUser)
	}
	if strings.Contains(failedMetadata, email) || strings.Contains(failedMetadata, password) || strings.Contains(failedMetadata, "wrong-password-value") {
		t.Fatalf("failed login audit metadata leaked credentials: %s", failedMetadata)
	}
	var failedRaw string
	if err := store.Pool().QueryRow(ctx, `SELECT coalesce(user_id,'') || '|' || resource_type || '|' || resource_id || '|' || metadata::text || '|' || ip || '|' || user_agent
		FROM audit_events WHERE action=$1 ORDER BY created_at DESC, id DESC LIMIT 1`, auditActionLoginFailed).Scan(&failedRaw); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(failedRaw, email) || strings.Contains(failedRaw, password) || strings.Contains(failedRaw, "wrong-password-value") {
		t.Fatalf("failed login audit row leaked credentials: %s", failedRaw)
	}

	login := postJSON(t, client, httpServer.URL+"/api/v1/auth/login", map[string]any{
		"email": email, "password": password,
	})
	if login.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(login.Body)
		login.Body.Close()
		t.Fatalf("login status = %d body=%s", login.StatusCode, body)
	}
	login.Body.Close()
	loginUser, loginMetadata, _, _ := auditRawRow(t, store, auditActionLogin)
	if loginUser == nil || *loginUser != userID {
		t.Fatalf("login audit user_id = %v, want %s", loginUser, userID)
	}
	if strings.Contains(loginMetadata, email) || strings.Contains(loginMetadata, password) {
		t.Fatalf("login audit metadata leaked credentials: %s", loginMetadata)
	}
	var failedCount int
	if err := store.Pool().QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE action=$1 AND user_id IS NULL`, auditActionLoginFailed).Scan(&failedCount); err != nil {
		t.Fatal(err)
	}
	if failedCount != 1 {
		t.Fatalf("failed login audit rows = %d, want 1", failedCount)
	}

	// A logout that only carries the refresh cookie (expired/absent access
	// token) still attributes the event to the token's owner.
	refreshToken := cookieByNameFromJar(t, client, httpServer.URL, "ws_refresh")
	if refreshToken == "" {
		t.Fatal("login did not store a refresh cookie")
	}
	refreshOnly, err := http.NewRequest(http.MethodPost, httpServer.URL+"/api/v1/auth/logout", nil)
	if err != nil {
		t.Fatal(err)
	}
	refreshOnly.AddCookie(&http.Cookie{Name: "ws_refresh", Value: refreshToken})
	refreshResponse, err := http.DefaultClient.Do(refreshOnly)
	if err != nil {
		t.Fatal(err)
	}
	refreshResponse.Body.Close()
	if refreshResponse.StatusCode != http.StatusOK {
		t.Fatalf("refresh-only logout status = %d", refreshResponse.StatusCode)
	}
	var logoutCount int
	if err := store.Pool().QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE action=$1 AND user_id=$2`,
		auditActionLogout, userID).Scan(&logoutCount); err != nil {
		t.Fatal(err)
	}
	if logoutCount != 2 {
		t.Fatalf("attributed logout audit rows = %d, want 2", logoutCount)
	}

	// The authenticated audit route never returns the NULL-user failed event.
	response, err := client.Get(httpServer.URL + "/api/v1/audit?limit=50")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("audit route status = %d", response.StatusCode)
	}
	var listing struct {
		Events []AuditEvent `json:"events"`
	}
	if err := json.NewDecoder(response.Body).Decode(&listing); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, event := range listing.Events {
		seen[event.Action] = true
		if event.Action == auditActionLoginFailed {
			t.Fatal("audit route returned a NULL-user failed login event")
		}
	}
	for _, action := range []string{auditActionRegister, auditActionLogout, auditActionLogin} {
		if !seen[action] {
			t.Fatalf("audit route missing %s (seen %v)", action, seen)
		}
	}
}

func TestAuditHooksRecordQueueAndHostMutations(t *testing.T) {
	fixture := setupQueueHTTPFixture(t, true)
	response, body := fixture.do(t, http.MethodPost, "/api/v1/sessions/"+fixture.session+"/queue", map[string]any{
		"clientItemId": "client-audit-1",
		"content":      queueHTTPContent(t, "private queue prompt text"),
	})
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("queue add status = %d body=%s", response.StatusCode, body)
	}
	ctx := context.Background()
	queueEvents, _, err := fixture.store.ListAuditEvents(ctx, fixture.user.ID, auditActionQueueAdd, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(queueEvents) != 1 || queueEvents[0].ResourceType != "session" || queueEvents[0].ResourceID != fixture.session {
		t.Fatalf("queue.add audit events = %+v", queueEvents)
	}
	_, queueMetadata, _, _ := auditRawRow(t, fixture.store, auditActionQueueAdd)
	if strings.Contains(queueMetadata, "private queue prompt text") {
		t.Fatalf("queue audit metadata leaked prompt text: %s", queueMetadata)
	}
	if !strings.Contains(queueMetadata, `"itemId"`) || !strings.Contains(queueMetadata, `"revision"`) {
		t.Fatalf("queue audit metadata missing safe identifiers: %s", queueMetadata)
	}

	response, body = fixture.do(t, http.MethodPatch, "/api/v1/hosts/"+fixture.host.ID, map[string]any{"name": "Audited Host"})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("rename host status = %d body=%s", response.StatusCode, body)
	}
	renameEvents, _, err := fixture.store.ListAuditEvents(ctx, fixture.user.ID, auditActionHostRename, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(renameEvents) != 1 || renameEvents[0].ResourceID != fixture.host.ID || renameEvents[0].Metadata["name"] != "Audited Host" {
		t.Fatalf("host.rename audit events = %+v", renameEvents)
	}

	response, body = fixture.do(t, http.MethodPost, "/api/v1/sessions/"+fixture.session+"/archive", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("archive status = %d body=%s", response.StatusCode, body)
	}
	archiveEvents, _, err := fixture.store.ListAuditEvents(ctx, fixture.user.ID, auditActionSessionArchive, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(archiveEvents) != 1 || archiveEvents[0].ResourceID != fixture.session {
		t.Fatalf("session.archive audit events = %+v", archiveEvents)
	}
}

func TestClientCommandAuditRecordsMetadataWithoutPromptText(t *testing.T) {
	store := NewStore(testStorePool(t))
	fixture := setupCommandFixture(t, store)
	server := newCommandTestServer(t, store)
	t.Cleanup(func() { _ = server.Close() })
	ctx := context.Background()
	viewer := newClientConnV2(nil, fixture.user.ID, fixture.viewer.ID)
	server.hubV2.AddClient(viewer)
	host := newConnectorConnV2(nil, fixture.host.ID, fixture.user.ID, fixture.host.ID)
	server.hubV2.AddConnector(host)

	clientFrame := sendCommandFrame("cmd-audit", "client-msg-audit", fixture.session, "secret prompt text")
	server.handleClientCommand(ctx, viewer, clientFrame.GetCommand(), clientFrame.GetRequestId())
	events, _, err := store.ListAuditEvents(ctx, fixture.user.ID, auditActionCommandSend, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("command.send_message audit events = %d, want 1", len(events))
	}
	event := events[0]
	if event.ResourceType != "command" || event.ResourceID != "cmd-audit" || event.Metadata["kind"] != "session.send" ||
		event.Metadata["sessionId"] != fixture.session || event.Metadata["hostId"] != fixture.host.ID || event.Metadata["commandId"] != "cmd-audit" {
		t.Fatalf("command audit event = %+v", event)
	}
	_, rawMetadata, _, _ := auditRawRow(t, store, auditActionCommandSend)
	if strings.Contains(rawMetadata, "secret prompt text") {
		t.Fatalf("command audit metadata leaked prompt text: %s", rawMetadata)
	}
}
