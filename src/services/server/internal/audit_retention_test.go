package internal

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestAnonymousLogoutIsRateLimitedAndSkipsAudit(t *testing.T) {
	store := NewStore(testStorePool(t))
	_, httpServer := newRateLimitTestServer(t, store, func(server *Server) {
		server.rateLimits.Logout = rateLimitRule{Limit: 2, Window: time.Minute}
	})
	client := &http.Client{
		Timeout: 20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	post := func(path string) int {
		t.Helper()
		request, err := http.NewRequest(http.MethodPost, httpServer.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		response.Body.Close()
		return response.StatusCode
	}
	if status := post("/api/v1/auth/logout"); status != http.StatusOK {
		t.Fatalf("first anonymous logout status = %d, want 200", status)
	}
	if status := post("/portal/logout"); status != http.StatusSeeOther {
		t.Fatalf("portal logout status = %d, want 303", status)
	}
	if status := post("/api/v1/auth/logout"); status != http.StatusTooManyRequests {
		t.Fatalf("third logout status = %d, want 429 (shared per-IP scope)", status)
	}
	var auditRows int
	if err := store.Pool().QueryRow(context.Background(),
		`SELECT count(*) FROM audit_events WHERE action=$1`, auditActionLogout).Scan(&auditRows); err != nil {
		t.Fatal(err)
	}
	if auditRows != 0 {
		t.Fatalf("anonymous logout wrote %d audit rows, want 0", auditRows)
	}
}

func TestAuditRetentionDeletesExpiredRows(t *testing.T) {
	store := NewStore(testStorePool(t))
	ctx := context.Background()
	user, err := store.CreateUser(ctx, "audit-retention-"+uuid.NewString()+"@example.com", "hash", "Retention")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for _, event := range []AuditEvent{
		{ID: "ret-old", UserID: user.ID, Action: "test.retention", CreatedAt: now.Add(-48 * time.Hour)},
		{ID: "ret-new", UserID: user.ID, Action: "test.retention", CreatedAt: now.Add(-1 * time.Hour)},
	} {
		if err := store.AppendAuditEvent(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	server := NewServer(Config{
		Secret:         strings.Repeat("s", 32),
		AuditRetention: 24 * time.Hour,
	}, store, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { _ = server.Close() })
	server.runAuditGC(ctx)
	var oldCount, newCount int
	if err := store.Pool().QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE id='ret-old'`).Scan(&oldCount); err != nil {
		t.Fatal(err)
	}
	if err := store.Pool().QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE id='ret-new'`).Scan(&newCount); err != nil {
		t.Fatal(err)
	}
	if oldCount != 0 || newCount != 1 {
		t.Fatalf("audit retention counts old=%d new=%d, want 0/1", oldCount, newCount)
	}
}
