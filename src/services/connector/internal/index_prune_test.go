package internal

import (
	"testing"
	"time"
)

func TestIndexPruneAppliesBoundedRetentionAndKeepsOutbox(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	now := nowMS()
	old := now - int64((60 * 24 * time.Hour).Milliseconds())

	for _, row := range []struct {
		id, state string
		updated   int64
	}{
		{"cmd-old-terminal", "succeeded", old},
		{"cmd-old-running", "running", old},
		{"cmd-recent-terminal", "succeeded", now},
	} {
		if _, err := index.db.Exec(`INSERT INTO command_results(command_id,state,result_json,error_code,error_message,updated_at_ms) VALUES(?,?,?,?,?,?)`,
			row.id, row.state, "", "", "", row.updated); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := index.db.Exec(`INSERT INTO notice_revisions(notice_id,revision,updated_at_ms) VALUES('old',2,?),('recent',2,?)`, old, now); err != nil {
		t.Fatal(err)
	}
	if _, err := index.db.Exec(`INSERT INTO attachment_provenance(path,asset_id,name,mime,size,sha256,updated_at_ms) VALUES('old', 'a', 'n', 'image/png', 1, 's', ?),('recent','b','n','image/png',1,'s',?)`, old, now); err != nil {
		t.Fatal(err)
	}
	// One stale missing session with cached items/offsets/coverage/events, and
	// one recently missing session that must be kept.
	stale := &ParsedSession{
		SessionID: "ses-stale", NativeSessionID: "native-stale", HarnessKind: "mock",
		Path: "/tmp/stale.jsonl", SourceState: "missing", UpdatedAtMS: old,
		Items: []ParsedItem{{ItemID: "item-1", Kind: "message", Revision: 1, Ordinal: 1, PayloadJSON: []byte(`{}`)}},
	}
	recent := &ParsedSession{
		SessionID: "ses-recent", NativeSessionID: "native-recent", HarnessKind: "mock",
		Path: "/tmp/recent.jsonl", SourceState: "missing", UpdatedAtMS: now,
		Items: []ParsedItem{{ItemID: "item-2", Kind: "message", Revision: 1, Ordinal: 1, PayloadJSON: []byte(`{}`)}},
	}
	offset := FileOffsetRecord{Path: "/tmp/stale.jsonl", SessionID: "ses-stale", Offset: 10, UpdatedAtMS: old}
	if err := index.SaveSessionSnapshot(stale, offset); err != nil {
		t.Fatal(err)
	}
	if err := index.SaveSessionSnapshot(recent, FileOffsetRecord{Path: "/tmp/recent.jsonl", SessionID: "ses-recent", Offset: 10, UpdatedAtMS: now}); err != nil {
		t.Fatal(err)
	}
	if err := index.MarkPublishedEvents("ses-stale", []PublishedEvent{{EventID: "e-old", SourceOrdinal: "1"}}); err != nil {
		t.Fatal(err)
	}
	if err := index.SaveEventCoverage(EventCoverage{SessionID: "ses-stale", EarliestOrdinal: "1", HighestOrdinal: "1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := index.db.Exec(`UPDATE sessions SET updated_at_ms=? WHERE session_id='ses-stale'`, old); err != nil {
		t.Fatal(err)
	}
	if _, err := index.db.Exec(`UPDATE published_events SET created_at_ms=? WHERE session_id='ses-stale'`, old); err != nil {
		t.Fatal(err)
	}
	// Outbox rows must never be pruned by retention maintenance.
	if err := index.EnqueueOutbox(OutboxRecord{ID: "out-1", Kind: "event_batch", SessionID: "ses-stale", Payload: []byte("x"), CreatedAtMS: old}); err != nil {
		t.Fatal(err)
	}

	stats, err := index.Prune(DefaultRetentionPolicy(now))
	if err != nil {
		t.Fatal(err)
	}
	if stats.CommandResults != 1 || stats.NoticeRevisions != 1 || stats.Attachments != 1 || stats.Sessions != 1 || stats.SessionItems != 1 || stats.PublishedEvents < 1 {
		t.Fatalf("prune stats = %+v", stats)
	}
	var count int
	assertCount := func(query string, want int, message string, args ...any) {
		t.Helper()
		if err := index.db.QueryRow(query, args...).Scan(&count); err != nil || count != want {
			t.Fatalf("%s: count=%d err=%v want=%d", message, count, err, want)
		}
	}
	assertCount(`SELECT COUNT(*) FROM command_results WHERE command_id='cmd-old-terminal'`, 0, "old terminal command result was not pruned")
	assertCount(`SELECT COUNT(*) FROM command_results WHERE command_id IN ('cmd-old-running','cmd-recent-terminal')`, 2, "running/recent command results not kept")
	assertCount(`SELECT COUNT(*) FROM sessions WHERE session_id='ses-stale'`, 0, "stale missing session was not pruned")
	assertCount(`SELECT COUNT(*) FROM sessions WHERE session_id='ses-recent'`, 1, "recent missing session was pruned")
	assertCount(`SELECT COUNT(*) FROM session_items WHERE session_id='ses-stale'`, 0, "stale session items were not pruned")
	assertCount(`SELECT COUNT(*) FROM file_offsets WHERE session_id='ses-stale'`, 0, "stale file offsets were not pruned")
	assertCount(`SELECT COUNT(*) FROM event_coverage WHERE session_id='ses-stale'`, 0, "stale event coverage was not pruned")
	assertCount(`SELECT COUNT(*) FROM session_items WHERE session_id='ses-recent'`, 1, "active/recent session cache was pruned")
	pending, err := index.PendingOutbox(10)
	if err != nil || len(pending) != 1 || pending[0].ID != "out-1" {
		t.Fatalf("outbox after prune = %v err=%v", pending, err)
	}
}

func TestIndexPruneCapsPublishedEventsPerSession(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	events := make([]PublishedEvent, 0, 5)
	for i := 1; i <= 5; i++ {
		events = append(events, PublishedEvent{
			EventID:       "evt-" + stableOrdinal(int64(i)),
			SourceOrdinal: stableOrdinal(int64(i)),
		})
	}
	if err := index.MarkPublishedEvents("session-cap", events); err != nil {
		t.Fatal(err)
	}
	policy := DefaultRetentionPolicy(nowMS())
	policy.PublishedEventsPerSession = 2
	stats, err := index.Prune(policy)
	if err != nil {
		t.Fatal(err)
	}
	if stats.PublishedEvents != 3 {
		t.Fatalf("published events pruned = %d, want 3", stats.PublishedEvents)
	}
	kept, err := index.PublishedEventIDs("session-cap")
	if err != nil {
		t.Fatal(err)
	}
	if len(kept) != 2 {
		t.Fatalf("kept published events = %v, want 2", kept)
	}
	for _, ordinal := range []int64{4, 5} {
		if _, ok := kept["evt-"+stableOrdinal(ordinal)]; !ok {
			t.Fatalf("newest event ordinal %d was not kept: %v", ordinal, kept)
		}
	}
}
