package internal

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func postSessionRead(t *testing.T, server *Server, user User, sessionID, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sessions/"+sessionID+"/read", strings.NewReader(body))
	req.SetPathValue("id", sessionID)
	rec := httptest.NewRecorder()
	server.handleSessionRead(rec, req, user)
	payload := map[string]any{}
	if rec.Body.Len() > 0 {
		_ = json.Unmarshal(rec.Body.Bytes(), &payload)
	}
	return rec, payload
}

func TestSessionUnreadUsesStrictlyGreaterCursor(t *testing.T) {
	tests := []struct {
		latest   int64
		lastRead int64
		want     bool
	}{
		{0, 0, false},
		{3, 0, true},
		{3, 2, true},
		{3, 3, false},
		{3, 4, false},
	}
	for _, tt := range tests {
		if got := sessionUnread(tt.latest, tt.lastRead); got != tt.want {
			t.Fatalf("sessionUnread(%d, %d) = %v, want %v", tt.latest, tt.lastRead, got, tt.want)
		}
	}
}

func TestSessionReadRejectsInvalidBodies(t *testing.T) {
	server := &Server{}
	user := User{ID: "user-1"}
	for name, body := range map[string]string{
		"missing seq":   `{}`,
		"negative seq":  `{"seq":-1}`,
		"unknown field": `{"seq":1,"extra":true}`,
		"malformed":     `{`,
		"empty":         ``,
	} {
		rec, _ := postSessionRead(t, server, user, "session-1", body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s status = %d, want 400", name, rec.Code)
		}
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/sessions//read", strings.NewReader(`{"seq":1}`))
	req.SetPathValue("id", "")
	rec := httptest.NewRecorder()
	server.handleSessionRead(rec, req, user)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing path id status = %d, want 400", rec.Code)
	}
}

func TestSessionReadCursorIsOwnerScopedMonotonicAndClamped(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	fixture := setupCommandFixture(t, store)
	server := newCommandTestServer(t, store)
	ctx := context.Background()

	if _, err := store.IngestSessionEvents(ctx, fixture.host.ID, fixture.session, []*waystationv2.ConversationEvent{
		ev2UserMessage("ev-read-1", "turn-read", "rpc-read-1", "question", 1_700_000_000_000),
		ev2AssistantMessage("ev-read-2", "turn-read", "msg-read-1", "answer", 1_700_000_000_001),
	}, "", true); err != nil {
		t.Fatal(err)
	}

	sessions, _, err := store.ListSessions(ctx, fixture.user.ID, "", "", 100, "")
	if err != nil {
		t.Fatal(err)
	}
	target := findSessionView(t, sessions, fixture.session)
	if target.LatestSeq != 2 || target.LastReadSeq != 0 || !target.Unread {
		t.Fatalf("initial session view = %+v, want latest=2 lastRead=0 unread=true", target)
	}

	// Partial read advances the cursor but keeps unread=true.
	rec, payload := postSessionRead(t, server, fixture.user, fixture.session, `{"seq":1}`)
	if rec.Code != http.StatusOK || payload["unread"] != true || payload["lastReadSeq"] != float64(1) || payload["latestSeq"] != float64(2) {
		t.Fatalf("partial read = %d %v", rec.Code, payload)
	}

	// Repeating an older seq is idempotent and must not regress.
	rec, payload = postSessionRead(t, server, fixture.user, fixture.session, `{"seq":1}`)
	if rec.Code != http.StatusOK || payload["lastReadSeq"] != float64(1) || payload["unread"] != true {
		t.Fatalf("replayed read = %d %v", rec.Code, payload)
	}

	// A cursor beyond latest_seq is clamped, never marking future items read.
	rec, payload = postSessionRead(t, server, fixture.user, fixture.session, `{"seq":99}`)
	if rec.Code != http.StatusOK || payload["lastReadSeq"] != float64(2) || payload["unread"] != false {
		t.Fatalf("future read = %d %v", rec.Code, payload)
	}

	// Monotonic at the top end.
	rec, payload = postSessionRead(t, server, fixture.user, fixture.session, `{"seq":0}`)
	if rec.Code != http.StatusOK || payload["lastReadSeq"] != float64(2) || payload["unread"] != false {
		t.Fatalf("regressing read = %d %v", rec.Code, payload)
	}

	sessions, _, err = store.ListSessions(ctx, fixture.user.ID, "", "", 100, "")
	if err != nil {
		t.Fatal(err)
	}
	target = findSessionView(t, sessions, fixture.session)
	if target.LastReadSeq != 2 || target.Unread {
		t.Fatalf("session view after read = %+v, want lastRead=2 unread=false", target)
	}

	// Invalid bodies are rejected without touching the cursor.
	for name, body := range map[string]string{
		"missing seq":   `{}`,
		"negative seq":  `{"seq":-1}`,
		"unknown field": `{"seq":1,"extra":true}`,
		"malformed":     `{`,
	} {
		rec, _ := postSessionRead(t, server, fixture.user, fixture.session, body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s status = %d, want 400", name, rec.Code)
		}
	}

	// Another account cannot read or probe this session.
	other, err := store.CreateUser(ctx, "other-read-"+fixture.user.ID+"@example.com", "hash", "Other")
	if err != nil {
		t.Fatal(err)
	}
	rec, _ = postSessionRead(t, server, other, fixture.session, `{"seq":1}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-owner read status = %d, want 404", rec.Code)
	}
	if latest, lastRead, err := store.MarkSessionRead(ctx, fixture.user.ID, fixture.session, 0); err != nil || latest != 2 || lastRead != 2 {
		t.Fatalf("cursor after attempted cross-owner read = %d/%d, %v", latest, lastRead, err)
	}
}

func findSessionView(t *testing.T, sessions []SessionView, sessionID string) SessionView {
	t.Helper()
	for _, session := range sessions {
		if session.ID == sessionID {
			return session
		}
	}
	t.Fatalf("session %q not found in %+v", sessionID, sessions)
	return SessionView{}
}

func TestSessionReadConcurrentMonotonic(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	fixture := setupCommandFixture(t, store)
	ctx := context.Background()
	events := make([]*waystationv2.ConversationEvent, 0, 20)
	for index := 1; index <= 20; index++ {
		events = append(events, ev2RuntimeState(
			"ev-concurrent-"+string(rune('a'+index-1)), "turn-concurrent", stateIdle, 1_700_000_000_000+int64(index),
		))
	}
	if _, err := store.IngestSessionEvents(ctx, fixture.host.ID, fixture.session, events, "", true); err != nil {
		t.Fatal(err)
	}

	const workers = 24
	errCh := make(chan error, workers)
	for worker := 0; worker < workers; worker++ {
		go func(seq int64) {
			_, _, err := store.MarkSessionRead(ctx, fixture.user.ID, fixture.session, seq)
			errCh <- err
		}(int64((worker*7)%25 + 1))
	}
	for worker := 0; worker < workers; worker++ {
		if err := <-errCh; err != nil {
			t.Fatalf("concurrent read failed: %v", err)
		}
	}
	latest, lastRead, err := store.MarkSessionRead(ctx, fixture.user.ID, fixture.session, 0)
	if err != nil {
		t.Fatal(err)
	}
	if latest != 20 || lastRead != 20 {
		t.Fatalf("concurrent final cursor = %d/%d, want 20/20", latest, lastRead)
	}
}

// TestSessionReadAcceptsSeqAboveInt32 guards the production wire path where
// session seqs start at 1,000,000,000,000. GREATEST($3, 0) without an explicit
// bigint cast inferred $3 as int4, so every read acknowledgement from a new
// session failed to encode and returned 500.
func TestSessionReadAcceptsSeqAboveInt32(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	fixture := setupCommandFixture(t, store)
	server := newCommandTestServer(t, store)
	ctx := context.Background()

	if _, err := store.IngestSessionEvents(ctx, fixture.host.ID, fixture.session, []*waystationv2.ConversationEvent{
		ev2UserMessage("ev-read-large-1", "turn-read-large", "rpc-read-large", "question", 1_700_000_000_000),
		ev2AssistantMessage("ev-read-large-2", "turn-read-large", "msg-read-large", "answer", 1_700_000_000_001),
	}, "", true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.MarkSessionRead(ctx, fixture.user.ID, fixture.session, 1_000_000_000_000); err != nil {
		t.Fatalf("MarkSessionRead with large seq failed: %v", err)
	}
	rec, payload := postSessionRead(t, server, fixture.user, fixture.session, `{"seq":1000000000000}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("large-seq read status = %d body=%s", rec.Code, rec.Body.String())
	}
	if payload["lastReadSeq"] != float64(2) || payload["unread"] != false {
		t.Fatalf("large-seq read payload = %v, want clamped lastReadSeq=2 unread=false", payload)
	}
}

// TestOutOfOrderAckDoesNotRegressMessageIDOrEpoch guards session_view_sync
// ordering: a delayed ACK must not roll back a newer delivery cursor.
func TestOutOfOrderAckDoesNotRegressMessageIDOrEpoch(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	fixture := setupCommandFixture(t, store)
	ctx := context.Background()

	if err := store.UpdateViewSync(ctx, fixture.viewer.ID, fixture.session, 10, "msg-10", "epoch-10"); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateViewSync(ctx, fixture.viewer.ID, fixture.session, 5, "msg-5", "epoch-5"); err != nil {
		t.Fatal(err)
	}
	var seq int64
	var msgID, epoch string
	if err := pool.QueryRow(ctx, `SELECT acked_seq,COALESCE(acked_msg_id,''),cache_epoch FROM session_view_sync WHERE viewer_device_id=$1 AND session_id=$2`, fixture.viewer.ID, fixture.session).Scan(&seq, &msgID, &epoch); err != nil {
		t.Fatal(err)
	}
	if seq != 10 || msgID != "msg-10" || epoch != "epoch-10" {
		t.Fatalf("out-of-order ACK regressed state: seq=%d msg=%q epoch=%q", seq, msgID, epoch)
	}
	if err := store.UpdateViewSync(ctx, fixture.viewer.ID, fixture.session, 12, "msg-12", "epoch-12"); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT acked_seq,COALESCE(acked_msg_id,''),cache_epoch FROM session_view_sync WHERE viewer_device_id=$1 AND session_id=$2`, fixture.viewer.ID, fixture.session).Scan(&seq, &msgID, &epoch); err != nil {
		t.Fatal(err)
	}
	if seq != 12 || msgID != "msg-12" || epoch != "epoch-12" {
		t.Fatalf("newer ACK did not advance state: seq=%d msg=%q epoch=%q", seq, msgID, epoch)
	}
}
