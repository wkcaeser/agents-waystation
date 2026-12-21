package internal

import (
	"context"
	"fmt"
	"testing"
	"time"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// TestEvictRetainedTurnsKeepsNewestCompleteTurns covers gate A: after a
// turn/end makes a third complete turn visible, everything older than the
// window is deleted in the same transaction and the coverage floor advances.
func TestEvictRetainedTurnsKeepsNewestCompleteTurns(t *testing.T) {
	store, _, hostID, sessionID := ev2TestFixture(t)
	store.SetEventRetainTurns(2)
	ctx := context.Background()

	for turn := 1; turn <= 2; turn++ {
		ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(turn, 1_700_000_000_000, true), turn == 1)
	}
	if events, _ := store.SessionEventsCount(ctx, sessionID); events != 8 {
		t.Fatalf("two turns = %d events, want 8", events)
	}

	ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(3, 1_700_000_000_000, true), false)

	events, err := store.SessionEventsCount(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if events != 8 {
		t.Fatalf("window = %d events, want 8 (two complete turns)", events)
	}
	seqs, err := store.SessionEventSeqs(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(seqs) != 8 || seqs[0] != 5 {
		t.Fatalf("retained seqs = %v, want 5..12", seqs)
	}
	coverage, err := store.SessionCoverageFor(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if coverage.EarliestSeq != 5 || coverage.LatestSeq != 12 {
		t.Fatalf("coverage = %+v, want [5,12]", coverage)
	}
	if coverage.HistoryKnownToStart || coverage.BackfillComplete {
		t.Fatalf("evicted log must expose older native history: known=%v complete=%v", coverage.HistoryKnownToStart, coverage.BackfillComplete)
	}
	var floorTurn string
	if err := store.pool.QueryRow(ctx, `SELECT history_floor_turn_id FROM session_event_coverage WHERE session_id=$1`, sessionID).Scan(&floorTurn); err != nil {
		t.Fatal(err)
	}
	if floorTurn != "turn-2" {
		t.Fatalf("window floor turn = %q, want turn-2", floorTurn)
	}
	var turns int
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM session_turn_index WHERE session_id=$1`, sessionID).Scan(&turns); err != nil {
		t.Fatal(err)
	}
	if turns != 2 {
		t.Fatalf("turn index rows = %d, want 2", turns)
	}
}

// TestEvictRetainedTurnsKeepsOpenTurn covers the "open turn is not counted and
// never evicted" rule.
func TestEvictRetainedTurnsKeepsOpenTurn(t *testing.T) {
	store, _, hostID, sessionID := ev2TestFixture(t)
	store.SetEventRetainTurns(2)
	ctx := context.Background()

	for turn := 1; turn <= 3; turn++ {
		ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(turn, 1_700_000_000_000, true), false)
	}
	// Turn 4 is open: no turn/end yet.
	open := ev2TurnEvents(4, 1_700_000_000_000, false)
	ev2Ingest(t, store, hostID, sessionID, open, false)

	seqs, err := store.SessionEventSeqs(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(seqs) != 11 {
		t.Fatalf("retained seqs = %v, want 8 (turns 2..3) + 3 open = 11", seqs)
	}
	if seqs[0] != 5 {
		t.Fatalf("window floor = %d, want 5 (turn 2 start)", seqs[0])
	}
}

// TestIngestSessionEventsDropsOlderTurnReplays covers a connector outbox
// resync/full-snapshot replay arriving after retention already evicted those
// old turns. Re-appending old turns at the tail would make retention evict the
// actually newest turns and hide recent user messages.
func TestIngestSessionEventsDropsOlderTurnReplays(t *testing.T) {
	store, _, hostID, sessionID := ev2TestFixture(t)
	store.SetEventRetainTurns(2)
	ctx := context.Background()
	for turn := 1; turn <= 3; turn++ {
		ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(turn, 1_700_000_000_000, true), turn == 1)
	}
	before, err := store.SessionEventSeqs(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(before) != 8 || before[0] != 5 {
		t.Fatalf("retained seqs before replay = %v, want 5..12", before)
	}
	// The connector republishes the whole native snapshot; turn 1 is older than
	// every retained turn and must not be appended above the live window.
	result := ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(1, 1_700_000_000_000, true), false)
	if len(result.Written) != 0 {
		t.Fatalf("older replay wrote %d events, want 0", len(result.Written))
	}
	if result.HistoryFiltered == 0 {
		t.Fatal("older replay did not report HistoryFiltered")
	}
	after, err := store.SessionEventSeqs(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) || after[0] != before[0] || after[len(after)-1] != before[len(before)-1] {
		t.Fatalf("retained seqs after older replay = %v, want unchanged %v", after, before)
	}
	// A genuinely newer turn is still accepted and the window advances.
	ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(4, 1_700_000_000_000, true), false)
	final, err := store.SessionEventSeqs(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(final) != 8 || final[0] != 9 {
		t.Fatalf("retained seqs after turn 4 = %v, want 9..16 (turns 3 and 4)", final)
	}
}

func TestIngestSessionEventsDropsOlderOrphanHistoryChunk(t *testing.T) {
	store, _, hostID, sessionID := ev2TestFixture(t)
	store.SetEventRetainTurns(2)
	for turn := 1; turn <= 3; turn++ {
		events := ev2TurnEvents(turn, 1_700_000_000_000, true)
		for index, event := range events {
			event.SourceOrdinal = fmt.Sprintf("%020d:%03d", turn*100, 10+index*10)
		}
		ev2Ingest(t, store, hostID, sessionID, events, turn == 1)
	}
	before, err := store.SessionEventSeqs(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	// A chunked full-snapshot replay can deliver only assistant/tool events
	// from an evicted turn, without its turn/start, so the turn-index lookup
	// cannot classify it. The native source ordinal still precedes the retained
	// window floor.
	orphan := ev2AssistantMessage("ev-old-orphan", "turn-1", "msg-old-orphan", "old answer", 1_700_000_000_000)
	orphan.SourceOrdinal = "00000000000000000150:030"
	result := ev2Ingest(t, store, hostID, sessionID, []*waystationv2.ConversationEvent{orphan}, false)
	if len(result.Written) != 0 {
		t.Fatalf("older orphan history wrote %d events, want 0", len(result.Written))
	}
	after, err := store.SessionEventSeqs(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) || after[0] != before[0] || after[len(after)-1] != before[len(before)-1] {
		t.Fatalf("retained seqs after orphan replay = %v, want unchanged %v", after, before)
	}
}

func TestSessionWindowNeedsRepairDetectsOrphanTurnEvents(t *testing.T) {
	store, _, hostID, sessionID := ev2TestFixture(t)
	store.SetEventRetainTurns(2)
	ctx := context.Background()
	for turn := 1; turn <= 2; turn++ {
		events := ev2TurnEvents(turn, 1_700_000_000_000, true)
		for index, event := range events {
			event.SourceOrdinal = fmt.Sprintf("%020d:%03d", turn*100, 10+index*10)
		}
		ev2Ingest(t, store, hostID, sessionID, events, turn == 1)
	}
	orphan := ev2AssistantMessage("ev-orphan", "turn-missing", "msg-orphan", "orphan", 1_700_000_000_000)
	ev2Ingest(t, store, hostID, sessionID, []*waystationv2.ConversationEvent{orphan}, false)
	needs, err := store.SessionWindowNeedsRepair(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if !needs {
		t.Fatal("a window containing events for a turn outside the retained index needs repair")
	}
	if err := store.ResetSessionWindow(ctx, sessionID); err != nil {
		t.Fatal(err)
	}
}

// TestSessionWindowNeedsRepairDetectsEventsAfterClosedTurnEnd covers a
// Connector that folded a synthetic continuation turn into the previous closed
// turn: the client stops rendering at turn/end, so the late events are hidden
// until the window is rebuilt with proper turn boundaries.
func TestSessionWindowNeedsRepairDetectsEventsAfterClosedTurnEnd(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	store.SetEventRetainTurns(2)
	ctx := context.Background()
	for turn := 1; turn <= 2; turn++ {
		events := ev2TurnEvents(turn, 1_700_000_000_000, true)
		for index, event := range events {
			event.SourceOrdinal = fmt.Sprintf("%020d:%03d", turn*100, 10+index*10)
		}
		ev2Ingest(t, store, hostID, sessionID, events, turn == 1)
	}
	late := ev2AssistantMessage("ev-late", "turn-2", "msg-late", "continuation", 1_700_000_000_000)
	late.SourceOrdinal = fmt.Sprintf("%020d:%03d", 300, 10)
	ev2Ingest(t, store, hostID, sessionID, []*waystationv2.ConversationEvent{late}, false)
	needs, err := store.SessionWindowNeedsRepair(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if !needs {
		t.Fatal("events after a closed turn's turn/end must mark the window damaged")
	}
	candidates, err := store.SessionsNeedingWindowRepair(ctx, hostID)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 1 || candidates[0].SessionID != sessionID || candidates[0].UserID != userID {
		t.Fatalf("repair candidates = %+v, want session %s for user %s", candidates, sessionID, userID)
	}
}

// TestSessionWindowNeedsRepairDetectsOrphanEndBoundaries covers a legacy
// window damaged by an identity-migration replay: a step/end or turn/end with
// no matching start renders as an empty completed turn until it is rebuilt.
func TestSessionWindowNeedsRepairDetectsOrphanEndBoundaries(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	store.SetEventRetainTurns(2)
	ctx := context.Background()
	for turn := 1; turn <= 2; turn++ {
		events := ev2TurnEvents(turn, 1_700_000_000_000, true)
		for index, event := range events {
			event.SourceOrdinal = fmt.Sprintf("%020d:%03d", turn*100, 10+index*10)
		}
		ev2Ingest(t, store, hostID, sessionID, events, turn == 1)
	}
	var latest int64
	if err := store.pool.QueryRow(ctx, `SELECT latest_seq FROM agent_sessions WHERE id=$1`, sessionID).Scan(&latest); err != nil {
		t.Fatal(err)
	}
	_, err := store.pool.Exec(ctx, `INSERT INTO session_events
		(session_id,seq,event_id,type,ts,turn_id,step_id,data,ignorable,source_ordinal)
		VALUES ($1,$2,'ev-orphan-end',$3,now(),'turn-orphan','',$4::jsonb,false,'')`,
		sessionID, latest+1, eventTurnEnd, `{"type":"turn/end","body":{"turnEnd":{"reason":"completed","turnIndex":1}}}`)
	if err != nil {
		t.Fatal(err)
	}
	needs, err := store.SessionWindowNeedsRepair(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if !needs {
		t.Fatal("a turn/end without its turn/start must mark the window damaged")
	}
	candidates, err := store.SessionsNeedingWindowRepair(ctx, hostID)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 1 || candidates[0].SessionID != sessionID || candidates[0].UserID != userID {
		t.Fatalf("repair candidates = %+v, want session %s for user %s", candidates, sessionID, userID)
	}
}

func TestSessionWindowRepairRestoresMissingCompleteTurn(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	store.SetEventRetainTurns(2)
	ctx := context.Background()
	for turn := 1; turn <= 3; turn++ {
		ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(turn, 1_700_000_000_000, true), turn == 1)
	}
	ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(4, 1_700_000_000_000, false), false)
	needs, err := store.SessionWindowNeedsRepair(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if needs {
		t.Fatal("a contiguous retained window must not be marked for repair")
	}
	// Simulate the eviction caused by a late older-turn replay: the newest
	// complete turn before the open turn is gone.
	if _, err := store.pool.Exec(ctx, `DELETE FROM session_turn_index WHERE session_id=$1 AND turn_index=2`, sessionID); err != nil {
		t.Fatal(err)
	}
	needs, err = store.SessionWindowNeedsRepair(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if !needs {
		t.Fatal("a window missing the complete turn before the open turn needs repair")
	}
	candidates, err := store.SessionsNeedingWindowRepair(ctx, hostID)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 1 || candidates[0].SessionID != sessionID || candidates[0].UserID != userID {
		t.Fatalf("repair candidates = %+v, want session %s for user %s", candidates, sessionID, userID)
	}
	var latest int64
	if err := store.pool.QueryRow(ctx, `SELECT latest_seq FROM agent_sessions WHERE id=$1`, sessionID).Scan(&latest); err != nil {
		t.Fatal(err)
	}
	if err := store.ResetSessionWindow(ctx, sessionID); err != nil {
		t.Fatal(err)
	}
	if events, _ := store.SessionEventsCount(ctx, sessionID); events != 0 {
		t.Fatalf("events after reset = %d, want 0", events)
	}
	coverage, err := store.SessionCoverageFor(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if coverage.LatestSeq != latest || coverage.EarliestSeq != latest+1 || coverage.HotFromSeq != latest+1 {
		t.Fatalf("coverage after reset = %+v, want latest=%d earliest/hot=%d", coverage, latest, latest+1)
	}
	// Re-materialization starts above the preserved head and restores the
	// complete turn plus the open turn.
	ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(3, 1_700_000_000_000, true), false)
	ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(4, 1_700_000_000_000, false), false)
	needs, err = store.SessionWindowNeedsRepair(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if needs {
		t.Fatal("re-materialized window still reported damaged")
	}
	seqs, err := store.SessionEventSeqs(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(seqs) == 0 || seqs[0] != latest+1 {
		t.Fatalf("re-materialized seqs = %v, want starting at %d", seqs, latest+1)
	}
}

// TestDropSessionDetailsResetsWindowButKeepsSeq covers gate B: an idle session
// loses its log, keeps its catalog row, and continues above the old head when
// it is materialized again.
func TestDropSessionDetailsResetsWindowButKeepsSeq(t *testing.T) {
	store, _, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(1, 1_700_000_000_000, true), true)
	ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(2, 1_700_000_000_000, true), false)

	var latest int64
	if err := store.pool.QueryRow(ctx, `SELECT latest_seq FROM agent_sessions WHERE id=$1`, sessionID).Scan(&latest); err != nil {
		t.Fatal(err)
	}
	idle := time.Now().UTC().Add(-4 * 24 * time.Hour)
	if _, err := store.pool.Exec(ctx, `UPDATE agent_sessions
		SET last_event_at=$2, native_updated_at=$2 WHERE id=$1`, sessionID, idle); err != nil {
		t.Fatal(err)
	}

	candidates, err := store.EventGCCandidates(ctx, time.Now().UTC().Add(-72*time.Hour), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 1 || candidates[0] != sessionID {
		t.Fatalf("candidates = %v, want [%s]", candidates, sessionID)
	}

	dropped, err := store.DropSessionDetails(ctx, sessionID, time.Now().UTC().Add(-72*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if !dropped {
		t.Fatal("idle session should be dropped")
	}
	if events, _ := store.SessionEventsCount(ctx, sessionID); events != 0 {
		t.Fatalf("events after drop = %d, want 0", events)
	}
	coverage, err := store.SessionCoverageFor(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if coverage.LatestSeq != latest || coverage.EarliestSeq != latest+1 {
		t.Fatalf("coverage after drop = %+v, want latest=%d earliest=%d", coverage, latest, latest+1)
	}
	if coverage.HistoryKnownToStart || coverage.BackfillComplete || coverage.HistoryFloorTurnID != "" {
		t.Fatalf("coverage after drop still claims the discarded native start: %+v", coverage)
	}
	// The catalog row survives.
	var catalogRows int
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM agent_sessions WHERE id=$1`, sessionID).Scan(&catalogRows); err != nil {
		t.Fatal(err)
	}
	if catalogRows != 1 {
		t.Fatalf("catalog rows = %d, want 1", catalogRows)
	}

	// Re-materialization starts above the old head.
	ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(9, 1_700_000_000_000, true), true)
	seqs, err := store.SessionEventSeqs(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(seqs) != 4 || seqs[0] != latest+1 {
		t.Fatalf("re-materialized seqs = %v, want %d..%d", seqs, latest+1, latest+4)
	}
	if err := store.pool.QueryRow(ctx, `SELECT earliest_seq FROM agent_sessions WHERE id=$1`, sessionID).Scan(&latest); err != nil {
		t.Fatal(err)
	}
}

// TestEventGCCandidatesSkipRecentSession ensures a just-written session is not
// eligible, no matter how old its native timestamps are.
func TestEventGCCandidatesSkipRecentSession(t *testing.T) {
	store, _, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(1, 1_700_000_000_000, true), true)
	if _, err := store.pool.Exec(ctx, `UPDATE agent_sessions SET native_updated_at=$2 WHERE id=$1`,
		sessionID, time.Now().UTC().Add(-10*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	candidates, err := store.EventGCCandidates(ctx, time.Now().UTC().Add(-72*time.Hour), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 0 {
		t.Fatalf("recent session must not be a candidate: %v", candidates)
	}
}

func TestSessionWindowRepairDetectsStaleOpenTurnBeforeNewerCompleteTurn(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	const ts = 1_700_000_000_000
	ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(1, ts, true), true)
	// Turn 2 stays open; a later complete turn 3 arrives without closing it.
	ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(2, ts, false), false)
	ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(3, ts, true), false)

	needs, err := store.SessionWindowNeedsRepair(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if !needs {
		t.Fatal("an open turn older than a newer complete turn must need repair")
	}
	candidates, err := store.SessionsNeedingWindowRepair(ctx, hostID)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 1 || candidates[0].SessionID != sessionID || candidates[0].UserID != userID {
		t.Fatalf("repair candidates = %+v, want session %s for user %s", candidates, sessionID, userID)
	}
}
