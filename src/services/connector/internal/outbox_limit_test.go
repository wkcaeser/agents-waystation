package internal

import (
	"testing"
)

func openTestIndex(t *testing.T) *Index {
	t.Helper()
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = index.Close() })
	return index
}

func enqueueTestFrame(t *testing.T, index *Index, id, kind, sessionID string, size int) {
	t.Helper()
	payload := make([]byte, size)
	for i := range payload {
		payload[i] = 'x'
	}
	if err := index.EnqueueOutbox(OutboxRecord{ID: id, Kind: kind, SessionID: sessionID, Payload: payload, CreatedAtMS: nowMS()}); err != nil {
		t.Fatal(err)
	}
}

func pendingCount(t *testing.T, index *Index) (int, int64) {
	t.Helper()
	var rows int
	var bytes int64
	if err := index.db.QueryRow(`SELECT count(*),COALESCE(sum(length(payload)),0) FROM outbox`).Scan(&rows, &bytes); err != nil {
		t.Fatal(err)
	}
	return rows, bytes
}

func TestOutboxRowLimitEvictsOldestTimelineAndRecordsResync(t *testing.T) {
	index := openTestIndex(t)
	index.SetOutboxLimits(2, 1<<30)
	enqueueTestFrame(t, index, "a", "timeline", "s1", 8)
	enqueueTestFrame(t, index, "b", "timeline", "s1", 8)
	enqueueTestFrame(t, index, "c", "timeline", "s1", 8)
	rows, _ := pendingCount(t, index)
	if rows != 2 {
		t.Fatalf("outbox rows = %d, want 2", rows)
	}
	sessions, err := index.ResyncSessions(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0] != "s1" {
		t.Fatalf("resync sessions = %v", sessions)
	}
	if err := index.ClearResyncSessions(sessions); err != nil {
		t.Fatal(err)
	}
	if left, _ := index.ResyncSessions(10); len(left) != 0 {
		t.Fatalf("resync sessions after clear = %v", left)
	}
}

func TestOutboxCompactsMetadataBeforeTimeline(t *testing.T) {
	index := openTestIndex(t)
	index.SetOutboxLimits(3, 1<<30)
	enqueueTestFrame(t, index, "h1", "harnesses", "", 4)
	enqueueTestFrame(t, index, "s1", "sessions", "", 4)
	enqueueTestFrame(t, index, "h2", "harnesses", "", 4)
	enqueueTestFrame(t, index, "t1", "timeline", "session-1", 4)
	rows, _ := pendingCount(t, index)
	if rows != 3 {
		t.Fatalf("outbox rows = %d, want 3 after metadata compaction", rows)
	}
	var harnesses, timelines int
	if err := index.db.QueryRow(`SELECT count(*) FROM outbox WHERE kind='harnesses'`).Scan(&harnesses); err != nil {
		t.Fatal(err)
	}
	if err := index.db.QueryRow(`SELECT count(*) FROM outbox WHERE kind='timeline'`).Scan(&timelines); err != nil {
		t.Fatal(err)
	}
	if harnesses != 1 || timelines != 1 {
		t.Fatalf("harnesses=%d timelines=%d, want 1/1", harnesses, timelines)
	}
}

func TestOutboxByteLimitIsHardBounded(t *testing.T) {
	index := openTestIndex(t)
	index.SetOutboxLimits(100, 64)
	enqueueTestFrame(t, index, "big", "timeline", "s1", 256)
	rows, bytes := pendingCount(t, index)
	if rows != 0 || bytes != 0 {
		t.Fatalf("outbox rows=%d bytes=%d, want 0/0", rows, bytes)
	}
	sessions, _ := index.ResyncSessions(10)
	if len(sessions) != 1 || sessions[0] != "s1" {
		t.Fatalf("resync sessions = %v", sessions)
	}
}

// TestOutboxV2EventBatchEvictionRecordsResync covers FR-C1 for the v2 durable
// outbox: dropping the oldest EventBatch rows must record a resync need for the
// affected session instead of silently losing the batch.
func TestOutboxV2EventBatchEvictionRecordsResync(t *testing.T) {
	index := openTestIndex(t)
	index.SetOutboxLimits(2, 1<<30)
	enqueueTestFrame(t, index, "e1", "event_batch", "session-1", 8)
	enqueueTestFrame(t, index, "e2", "event_batch", "session-1", 8)
	enqueueTestFrame(t, index, "e3", "event_batch", "session-1", 8)
	rows, _ := pendingCount(t, index)
	if rows != 2 {
		t.Fatalf("outbox rows = %d, want 2", rows)
	}
	sessions, err := index.ResyncSessions(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0] != "session-1" {
		t.Fatalf("resync sessions = %v, want [session-1]", sessions)
	}
}
