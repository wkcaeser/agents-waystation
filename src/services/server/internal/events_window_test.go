package internal

import (
	"context"
	"testing"
	"time"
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
