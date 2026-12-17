package internal

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func TestHarnessMigrationKeepsCanonicalEventsAndMergesQueueConflicts(t *testing.T) {
	store := NewStore(testStorePool(t))
	fx := setupCommandFixture(t, store)
	ctx := context.Background()
	claudeHarnessID, acpHarnessID := uuid.NewString(), uuid.NewString()
	harnessByKey, err := store.UpsertHarnesses(ctx, fx.user.ID, fx.host.ID, []*waystationv2.HarnessDescriptor{
		{HarnessId: claudeHarnessID, Kind: "claude", DisplayName: "Claude Code", Enabled: true, SyncPolicy: "on_open", RootHint: "/home/test/.claude"},
		{HarnessId: acpHarnessID, Kind: "acp", DisplayName: "Claude Code (ACP)", Enabled: true, SyncPolicy: "on_open", RootHint: "acp:claude"},
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	nativeID := uuid.NewString()
	canonicalID := "claude-canonical-with-events"
	legacyID := "acp-legacy-with-events"
	// Canonical row and its canonical-identity event already exist.
	if err := store.UpsertSessions(ctx, fx.user.ID, fx.host.ID, harnessByKey, []*waystationv2.SessionSummary{
		{SessionId: canonicalID, HarnessId: claudeHarnessID, NativeSessionId: nativeID, Title: "Canonical title", UpdatedAtUnixMs: now, SourceState: "available"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE agent_sessions SET latest_seq=7, earliest_seq=1 WHERE id=$1`, canonicalID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `INSERT INTO session_events(session_id,seq,event_id,type,ts,data)
		VALUES($1,7,'evt-canonical','user/message',now(),'{}'::jsonb)`, canonicalID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `INSERT INTO session_event_coverage(session_id,earliest_seq,latest_seq) VALUES($1,1,7)`, canonicalID); err != nil {
		t.Fatal(err)
	}
	canonicalQueueID := uuid.NewString()
	if _, err := store.pool.Exec(ctx, `INSERT INTO session_queue(id,session_id,user_id,host_id,position,placement,state,content,client_item_id)
		VALUES($1,$2,$3,$4,1,'next-turn','queued','{"text":"canonical"}'::jsonb,'shared-client')`,
		canonicalQueueID, canonicalID, fx.user.ID, fx.host.ID); err != nil {
		t.Fatal(err)
	}
	// Legacy ACP row has an incompatible event id and two queue rows: one
	// duplicate client item and one distinct item that must move.
	if err := store.UpsertSessions(ctx, fx.user.ID, fx.host.ID, harnessByKey, []*waystationv2.SessionSummary{
		{SessionId: legacyID, HarnessId: acpHarnessID, NativeSessionId: nativeID, Title: "Legacy ACP", UpdatedAtUnixMs: now, SourceState: "available"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `INSERT INTO session_events(session_id,seq,event_id,type,ts,data)
		VALUES($1,9,'evt-legacy','user/message',now(),'{}'::jsonb)`, legacyID); err != nil {
		t.Fatal(err)
	}
	legacyQueueIDs := []string{uuid.NewString(), uuid.NewString()}
	if _, err := store.pool.Exec(ctx, `INSERT INTO session_queue(id,session_id,user_id,host_id,position,placement,state,content,client_item_id)
		VALUES($1,$2,$3,$4,1,'next-turn','queued','{"text":"dup"}'::jsonb,'shared-client'),
		       ($5,$2,$3,$4,2,'next-turn','queued','{"text":"move"}'::jsonb,'legacy-only')`,
		legacyQueueIDs[0], legacyID, fx.user.ID, fx.host.ID, legacyQueueIDs[1]); err != nil {
		t.Fatal(err)
	}
	// Re-reporting the canonical summary triggers the migration.
	if err := store.UpsertSessions(ctx, fx.user.ID, fx.host.ID, harnessByKey, []*waystationv2.SessionSummary{
		{SessionId: canonicalID, HarnessId: claudeHarnessID, NativeSessionId: nativeID, Title: "Canonical title", UpdatedAtUnixMs: now, SourceState: "available"},
	}); err != nil {
		t.Fatal(err)
	}
	var canonicalLatest int64
	if err := store.pool.QueryRow(ctx, `SELECT latest_seq FROM agent_sessions WHERE id=$1`, canonicalID).Scan(&canonicalLatest); err != nil {
		t.Fatal(err)
	}
	if canonicalLatest != 7 {
		t.Fatalf("canonical latest_seq = %d, want existing 7 preserved", canonicalLatest)
	}
	var canonicalEvents, legacyEvents int64
	if err := store.pool.QueryRow(ctx, `SELECT COUNT(*) FROM session_events WHERE session_id=$1`, canonicalID).Scan(&canonicalEvents); err != nil {
		t.Fatal(err)
	}
	if err := store.pool.QueryRow(ctx, `SELECT COUNT(*) FROM session_events WHERE session_id=$1`, legacyID).Scan(&legacyEvents); err != nil {
		t.Fatal(err)
	}
	if canonicalEvents != 1 || legacyEvents != 0 {
		t.Fatalf("events after migration = canonical:%d legacy:%d, want 1/0", canonicalEvents, legacyEvents)
	}
	var queueIDs []string
	rows, err := store.pool.Query(ctx, `SELECT client_item_id FROM session_queue WHERE session_id=$1 ORDER BY position`, canonicalID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		queueIDs = append(queueIDs, id)
	}
	rows.Close()
	if len(queueIDs) != 2 || queueIDs[0] != "shared-client" || queueIDs[1] != "legacy-only" {
		t.Fatalf("canonical queue client ids = %v, want [shared-client legacy-only]", queueIDs)
	}
	var legacyQueue int64
	if err := store.pool.QueryRow(ctx, `SELECT COUNT(*) FROM session_queue WHERE session_id=$1`, legacyID).Scan(&legacyQueue); err != nil {
		t.Fatal(err)
	}
	if legacyQueue != 0 {
		t.Fatalf("legacy queue rows = %d, want 0", legacyQueue)
	}
	resolved, err := store.ResolveSessionID(ctx, fx.user.ID, legacyID)
	if err != nil {
		t.Fatal(err)
	}
	if resolved != canonicalID {
		t.Fatalf("alias resolved %q, want %q", resolved, canonicalID)
	}
	otherUser, err := store.CreateUser(ctx, "other-"+uuid.NewString()+"@example.com", "hash", "Other")
	if err != nil {
		t.Fatal(err)
	}
	if wrongUser, err := store.ResolveSessionID(ctx, otherUser.ID, legacyID); err != nil || wrongUser != legacyID {
		t.Fatalf("wrong-user alias resolution = %q err=%v, want unchanged legacy id", wrongUser, err)
	}
	// A second canonical snapshot is idempotent.
	if err := store.UpsertSessions(ctx, fx.user.ID, fx.host.ID, harnessByKey, []*waystationv2.SessionSummary{
		{SessionId: canonicalID, HarnessId: claudeHarnessID, NativeSessionId: nativeID, Title: "Canonical title", UpdatedAtUnixMs: now, SourceState: "available"},
	}); err != nil {
		t.Fatal(err)
	}
}

func TestDisableHarnessesNotInEmptyKeepIsNoOp(t *testing.T) {
	store := NewStore(testStorePool(t))
	fx := setupCommandFixture(t, store)
	ctx := context.Background()
	if err := store.DisableHarnessesNotIn(ctx, fx.user.ID, fx.host.ID, nil); err != nil {
		t.Fatal(err)
	}
	var enabled bool
	if err := store.pool.QueryRow(ctx, `SELECT enabled FROM harnesses WHERE id=$1`, fx.harness).Scan(&enabled); err != nil {
		t.Fatal(err)
	}
	if !enabled {
		t.Fatal("empty keep list disabled the host harness")
	}
}
