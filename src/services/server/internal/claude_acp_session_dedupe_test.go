package internal

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func TestUpsertSessionsMigratesLegacyACPSessionToCanonicalClaude(t *testing.T) {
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
	legacyID := "acp-legacy"
	if err := store.UpsertSessions(ctx, fx.user.ID, fx.host.ID, harnessByKey, []*waystationv2.SessionSummary{
		{SessionId: legacyID, HarnessId: acpHarnessID, NativeSessionId: nativeID, Title: "Old ACP title", UpdatedAtUnixMs: now, SourceState: "available"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE agent_sessions
		SET latest_seq=5, earliest_seq=5, last_read_seq=3, last_read_at=now(), queue_revision=2,
		    latest_native_msg_id='old-msg', model='deepseek-v4.1-flash', native_updated_at=now()
		WHERE id=$1`, legacyID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `INSERT INTO session_events(session_id,seq,event_id,type,ts,data)
		VALUES($1,5,'evt-old','user/message',now(),'{}'::jsonb)`, legacyID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `INSERT INTO session_event_coverage(session_id,earliest_seq,latest_seq) VALUES($1,5,5)`, legacyID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `INSERT INTO session_turn_index(session_id,turn_id,turn_index,start_seq,end_seq,status)
		VALUES($1,'turn-old',0,5,5,'completed')`, legacyID); err != nil {
		t.Fatal(err)
	}
	queueID := uuid.NewString()
	if _, err := store.pool.Exec(ctx, `INSERT INTO session_queue(id,session_id,user_id,host_id,position,placement,state,content,client_item_id)
		VALUES($1,$2,$3,$4,1,'next-turn','queued','{"text":"queued"}'::jsonb,'client-old')`,
		queueID, legacyID, fx.user.ID, fx.host.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `INSERT INTO session_files(session_id,path) VALUES($1,'/tmp/old.txt')`, legacyID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `INSERT INTO session_view_sync(viewer_device_id,session_id,acked_seq) VALUES($1,$2,4)`, fx.viewer.ID, legacyID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `INSERT INTO session_runtime(session_id,state,reason) VALUES($1,'idle','test')`, legacyID); err != nil {
		t.Fatal(err)
	}

	canonicalID := "claude-canon"
	if err := store.UpsertSessions(ctx, fx.user.ID, fx.host.ID, harnessByKey, []*waystationv2.SessionSummary{
		{SessionId: canonicalID, HarnessId: claudeHarnessID, NativeSessionId: nativeID, Title: "Canonical Claude title", UpdatedAtUnixMs: now, SourceState: "available"},
	}); err != nil {
		t.Fatal(err)
	}

	var latestSeq, earliestSeq, lastReadSeq, queueRevision int64
	var title, model string
	if err := store.pool.QueryRow(ctx, `SELECT latest_seq,earliest_seq,last_read_seq,queue_revision,title,COALESCE(model,'')
		FROM agent_sessions WHERE id=$1`, canonicalID).Scan(&latestSeq, &earliestSeq, &lastReadSeq, &queueRevision, &title, &model); err != nil {
		t.Fatal(err)
	}
	if latestSeq != 0 || earliestSeq != 0 || lastReadSeq != 0 || queueRevision != 2 || title != "Canonical Claude title" || model != "deepseek-v4.1-flash" {
		t.Fatalf("canonical metadata = seq=%d earliest=%d read=%d queueRev=%d title=%q model=%q",
			latestSeq, earliestSeq, lastReadSeq, queueRevision, title, model)
	}
	for table, query := range map[string]string{
		"session_events":         `SELECT COUNT(*) FROM session_events WHERE session_id=$1`,
		"session_turn_index":     `SELECT COUNT(*) FROM session_turn_index WHERE session_id=$1`,
		"session_event_coverage": `SELECT COUNT(*) FROM session_event_coverage WHERE session_id=$1`,
		"session_runtime":        `SELECT COUNT(*) FROM session_runtime WHERE session_id=$1`,
		"session_view_sync":      `SELECT COUNT(*) FROM session_view_sync WHERE session_id=$1`,
	} {
		var canonicalCount, legacyCount int64
		if err := store.pool.QueryRow(ctx, query, canonicalID).Scan(&canonicalCount); err != nil {
			t.Fatal(err)
		}
		if err := store.pool.QueryRow(ctx, query, legacyID).Scan(&legacyCount); err != nil {
			t.Fatal(err)
		}
		if canonicalCount != 0 || legacyCount != 0 {
			t.Fatalf("%s rows after migration = canonical:%d legacy:%d, want 0/0", table, canonicalCount, legacyCount)
		}
	}
	for table, query := range map[string]string{
		"session_queue": `SELECT COUNT(*) FROM session_queue WHERE session_id=$1`,
		"session_files": `SELECT COUNT(*) FROM session_files WHERE session_id=$1`,
	} {
		var canonicalCount, legacyCount int64
		if err := store.pool.QueryRow(ctx, query, canonicalID).Scan(&canonicalCount); err != nil {
			t.Fatal(err)
		}
		if err := store.pool.QueryRow(ctx, query, legacyID).Scan(&legacyCount); err != nil {
			t.Fatal(err)
		}
		if canonicalCount != 1 || legacyCount != 0 {
			t.Fatalf("%s rows after migration = canonical:%d legacy:%d, want 1/0", table, canonicalCount, legacyCount)
		}
	}
	var legacyArchived bool
	if err := store.pool.QueryRow(ctx, `SELECT archived_at IS NOT NULL FROM agent_sessions WHERE id=$1`, legacyID).Scan(&legacyArchived); err != nil {
		t.Fatal(err)
	}
	if !legacyArchived {
		t.Fatal("legacy ACP session row was not archived")
	}
	resolved, err := store.ResolveSessionID(ctx, fx.user.ID, legacyID)
	if err != nil {
		t.Fatal(err)
	}
	if resolved != canonicalID {
		t.Fatalf("alias resolved %q, want %q", resolved, canonicalID)
	}
	session, err := store.GetSession(ctx, fx.user.ID, legacyID)
	if err != nil {
		t.Fatal(err)
	}
	if session.ID != canonicalID {
		t.Fatalf("GetSession(legacy) id = %q, want canonical %q", session.ID, canonicalID)
	}
	if err := store.DisableHarnessesNotIn(ctx, fx.user.ID, fx.host.ID, []string{claudeHarnessID}); err != nil {
		t.Fatal(err)
	}
	var acpEnabled bool
	if err := store.pool.QueryRow(ctx, `SELECT enabled FROM harnesses WHERE id=$1`, acpHarnessID).Scan(&acpEnabled); err != nil {
		t.Fatal(err)
	}
	if acpEnabled {
		t.Fatal("legacy ACP Claude Harness stayed enabled after canonical convergence")
	}
}
