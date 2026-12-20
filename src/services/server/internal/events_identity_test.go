package internal

import (
	"context"
	"testing"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// TestIngestSkipsReplayedNativePositionWithNewEventID models a connector
// identity-scheme upgrade: the same native turn/step/message positions are
// regenerated with stable ids while the retained row still carries the old
// positional id. The existing row must stay authoritative and the replay must
// not append duplicate boundaries or user/assistant messages at those native
// positions. Genuinely new native positions in the same batch still append.
func TestIngestSkipsReplayedNativePositionWithNewEventID(t *testing.T) {
	store, _, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()

	oldTurn := ev2TurnEvents(1, 1_700_000_000_000, true)
	ordinals := []string{"10:10", "10:40", "10:30", "10:90"}
	for index := range oldTurn {
		oldTurn[index].SourceOrdinal = ordinals[index]
	}
	first := ev2Ingest(t, store, hostID, sessionID, oldTurn, false)
	if len(first.Written) != 4 || first.HighestSeq != 4 {
		t.Fatalf("initial ingest = %d written, highest %d; want 4/4", len(first.Written), first.HighestSeq)
	}

	// Same native positions, new stable ids (as after a connector upgrade).
	replayed := ev2TurnEvents(1, 1_700_000_000_000, true)
	for index := range replayed {
		replayed[index].EventId = "stable-" + replayed[index].EventId
		replayed[index].SourceOrdinal = ordinals[index]
	}
	// A genuinely new turn follows in the same batch.
	next := ev2TurnEvents(2, 1_700_000_000_000, true)
	nextOrdinals := []string{"20:10", "20:40", "20:30", "20:90"}
	for index := range next {
		next[index].SourceOrdinal = nextOrdinals[index]
	}
	batch := append(replayed, next...)

	result := ev2Ingest(t, store, hostID, sessionID, batch, false)
	if result.IdentityConflicts != 4 {
		t.Fatalf("identity conflicts = %d, want 4 (turn/start, user, assistant, turn/end)", result.IdentityConflicts)
	}
	if len(result.Written) != len(next) {
		t.Fatalf("written = %d, want only the %d events of the new turn", len(result.Written), len(next))
	}
	for index, event := range result.Written {
		if event.GetSeq() != int64(5+index) {
			t.Fatalf("new turn event %d seq = %d, want %d", index, event.GetSeq(), 5+index)
		}
	}
	count, err := store.SessionEventsCount(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if count != 8 {
		t.Fatalf("session event count = %d, want 8 (old turn + new turn, no replay duplicates)", count)
	}
	// A later replay of the new turn is still an ordinary event_id duplicate,
	// not an identity conflict, because the stored id matches.
	again := ev2Ingest(t, store, hostID, sessionID, next, false)
	if len(again.Written) != 0 || again.IdentityConflicts != 0 || again.Duplicates != len(next) {
		t.Fatalf("replay = %d written, %d conflicts, %d duplicates; want 0/0/%d",
			len(again.Written), again.IdentityConflicts, again.Duplicates, len(next))
	}
}

// TestIngestIdentityGuardDoesNotBlockDeltasAtSharedPositions ensures the guard
// is scoped to native-identity event types: state/delta events at an ordinal
// are not suppressed by an existing boundary/message row of a different type.
func TestIngestIdentityGuardDoesNotBlockOtherTypesAtSamePosition(t *testing.T) {
	store, _, hostID, sessionID := ev2TestFixture(t)
	start := ev2TurnStart("ev-start", "turn-1", 0, 1_700_000_000_000)
	start.SourceOrdinal = "10:10"
	if result := ev2Ingest(t, store, hostID, sessionID, []*waystationv2.ConversationEvent{start}, false); len(result.Written) != 1 {
		t.Fatalf("start not written: %+v", result)
	}
	// A different event type at the same source ordinal is evaluated by the
	// normal event-id path, not the identity guard.
	other := ev2RuntimeState("ev-runtime", "turn-1", stateRunning, 1_700_000_000_001)
	other.SourceOrdinal = "10:10"
	result := ev2Ingest(t, store, hostID, sessionID, []*waystationv2.ConversationEvent{other}, false)
	if len(result.Written) != 1 || result.IdentityConflicts != 0 {
		t.Fatalf("different type at same ordinal = %d written, %d conflicts; want 1/0", len(result.Written), result.IdentityConflicts)
	}
}

// TestIngestDropsOrphanEndsWhenMigratedStartsAreRejected reproduces the
// production symptom where a connector identity migration replays an old turn
// with new stable ids: the new turn/start and message are dropped as identity
// conflicts, but a trailing unknown native item shifts the new turn/end to a
// fresh source ordinal. Without dropping the rejected turn's dependants, that
// orphan turn/end was appended and the client rendered a second empty
// "completed" turn below the real answer.
func TestIngestDropsOrphanEndsWhenMigratedStartsAreRejected(t *testing.T) {
	store, _, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	const ts = 1_700_000_000_000

	oldTurn := ev2TurnEvents(1, ts, true)
	oldOrdinals := []string{"10:10", "10:40", "10:30", "10:90"}
	for index := range oldTurn {
		oldTurn[index].SourceOrdinal = oldOrdinals[index]
	}
	if first := ev2Ingest(t, store, hostID, sessionID, oldTurn, false); len(first.Written) != 4 {
		t.Fatalf("initial ingest = %d written, want 4", len(first.Written))
	}

	// The replayed start/message ids change and conflict at their old native
	// positions; the new closing boundary moves to a fresh ordinal because a
	// trailing unknown native item (cost-state/last-prompt style) was added.
	newStart := ev2TurnStart("stable-start", "turn-new", 1, ts)
	newStart.SourceOrdinal = "10:10"
	newMessage := ev2AssistantMessage("stable-assistant", "turn-new", "msg-1", "answer", ts)
	newMessage.SourceOrdinal = "10:30"
	trailing := ev2UnknownNative("unknown-trailing", ts, true)
	trailing.SourceOrdinal = "11:80"
	newEnd := ev2TurnEnd("stable-end", "turn-new", 1, turnReasonCompleted, ts)
	newEnd.SourceOrdinal = "11:90"

	result := ev2Ingest(t, store, hostID, sessionID, []*waystationv2.ConversationEvent{
		newStart, newMessage, trailing, newEnd,
	}, false)
	if result.IdentityConflicts != 3 {
		t.Fatalf("identity conflicts = %d, want 3 (turn/start, assistant, turn/end)", result.IdentityConflicts)
	}
	if len(result.Written) != 1 || result.Written[0].GetEventId() != "unknown-trailing" {
		t.Fatalf("written = %d events, want only the trailing unknown native event", len(result.Written))
	}
	if count, err := store.SessionEventsCount(ctx, sessionID); err != nil || count != 5 {
		t.Fatalf("event count = %d, err=%v; want 5 (old turn + trailing unknown)", count, err)
	}
	var orphanTurns int
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM session_events
		WHERE session_id=$1 AND type=$2 AND turn_id='turn-new'`, sessionID, eventTurnEnd).Scan(&orphanTurns); err != nil {
		t.Fatal(err)
	}
	if orphanTurns != 0 {
		t.Fatalf("orphan turn/end rows = %d, want 0", orphanTurns)
	}

	// A later batch carrying only a stray terminal boundary is also dropped.
	stray := ev2TurnEnd("stray-end", "turn-never-started", 1, turnReasonCompleted, ts)
	stray.SourceOrdinal = "12:90"
	if strayResult := ev2Ingest(t, store, hostID, sessionID, []*waystationv2.ConversationEvent{stray}, false); len(strayResult.Written) != 0 || strayResult.IdentityConflicts != 1 {
		t.Fatalf("stray turn/end = %d written, %d conflicts; want 0/1", len(strayResult.Written), strayResult.IdentityConflicts)
	}
}

// TestIngestRejectsAllPartsOfSplitAssistantConflict covers pre-fix retained
// data: an unsplit assistant/message owns N:030, and a later split form
// ("<id>:part0" at N:030 + "<id>:part1" at N:031) conflicts at part0. The server
// must drop the whole split message (including part1) and request repair instead
// of leaving a truncated unsplit row plus a partial tail.
func TestIngestRejectsAllPartsOfSplitAssistantConflict(t *testing.T) {
	store, _, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	const ts = 1_700_000_000_000
	oldTurn := ev2TurnEvents(1, ts, true)
	oldOrdinals := []string{"10:10", "10:40", "10:30", "10:90"}
	for index := range oldTurn {
		oldTurn[index].SourceOrdinal = oldOrdinals[index]
	}
	if result := ev2Ingest(t, store, hostID, sessionID, oldTurn, true); len(result.Written) != 4 {
		t.Fatalf("initial turn ingest = %d written, want 4", len(result.Written))
	}
	if needs, err := store.SessionWindowNeedsRepair(ctx, sessionID); err != nil || needs {
		t.Fatalf("healthy initial window needs repair = %v, %v; want false", needs, err)
	}
	part0 := ev2AssistantMessage("ev-assistant-unsplit:part0", "turn-1", "msg-1:part0", "first half", ts)
	part0.SourceOrdinal = "10:30"
	part1 := ev2AssistantMessage("ev-assistant-unsplit:part1", "turn-1", "msg-1:part1", "second half", ts)
	part1.SourceOrdinal = "10:31"
	result := ev2Ingest(t, store, hostID, sessionID, []*waystationv2.ConversationEvent{part0, part1}, false)
	if result.IdentityConflicts != 2 || len(result.Written) != 0 {
		t.Fatalf("split replay = %d written, %d conflicts, ids=%v; want none and 2 conflicts",
			len(result.Written), result.IdentityConflicts, eventIDs(result.Written))
	}
	count, err := store.SessionEventsCount(ctx, sessionID)
	if err != nil || count != 4 {
		t.Fatalf("event count = %d, err=%v; want 4 (old turn only)", count, err)
	}
	needs, err := store.SessionWindowNeedsRepair(ctx, sessionID)
	if err != nil || !needs {
		t.Fatalf("SessionWindowNeedsRepair = %v, %v; want true", needs, err)
	}
	candidates, err := store.SessionsNeedingWindowRepair(ctx, hostID)
	if err != nil || len(candidates) != 1 || candidates[0].SessionID != sessionID {
		t.Fatalf("repair candidates = %+v, err=%v; want session %s", candidates, err, sessionID)
	}
	if err := store.ResetSessionWindow(ctx, sessionID); err != nil {
		t.Fatal(err)
	}
	if needs, err := store.SessionWindowNeedsRepair(ctx, sessionID); err != nil || needs {
		t.Fatalf("SessionWindowNeedsRepair after reset = %v, %v; want false", needs, err)
	}
}

// TestIngestRejectsLaterSplitPartWhileRepairPending covers chunked delivery:
// part0 conflicts in one batch and part1 arrives in a later batch while the
// repair flag is set. The later part must still be rejected so the truncated
// unsplit row does not gain a partial tail.
func TestIngestRejectsLaterSplitPartWhileRepairPending(t *testing.T) {
	store, _, hostID, sessionID := ev2TestFixture(t)
	const ts = 1_700_000_000_000
	oldTurn := ev2TurnEvents(1, ts, true)
	oldOrdinals := []string{"10:10", "10:40", "10:30", "10:90"}
	for index := range oldTurn {
		oldTurn[index].SourceOrdinal = oldOrdinals[index]
	}
	if result := ev2Ingest(t, store, hostID, sessionID, oldTurn, true); len(result.Written) != 4 {
		t.Fatalf("initial turn ingest = %d written, want 4", len(result.Written))
	}
	part0 := ev2AssistantMessage("ev-assistant-unsplit:part0", "turn-1", "msg-1:part0", "first half", ts)
	part0.SourceOrdinal = "10:30"
	if result := ev2Ingest(t, store, hostID, sessionID, []*waystationv2.ConversationEvent{part0}, false); len(result.Written) != 0 || result.IdentityConflicts != 1 {
		t.Fatalf("part0 = %d written, %d conflicts; want 0/1", len(result.Written), result.IdentityConflicts)
	}
	part1 := ev2AssistantMessage("ev-assistant-unsplit:part1", "turn-1", "msg-1:part1", "second half", ts)
	part1.SourceOrdinal = "10:31"
	if result := ev2Ingest(t, store, hostID, sessionID, []*waystationv2.ConversationEvent{part1}, false); len(result.Written) != 0 || result.IdentityConflicts != 1 {
		t.Fatalf("later part1 = %d written, %d conflicts; want 0/1", len(result.Written), result.IdentityConflicts)
	}
	if count, err := store.SessionEventsCount(context.Background(), sessionID); err != nil || count != 4 {
		t.Fatalf("event count = %d, err=%v; want 4", count, err)
	}
}

// TestIngestDetectsShiftedStableIdentityReplayAndRequestsRepair covers a replay
// whose stable turn/message ids are known but whose source ordinals shifted.
// Appending it would duplicate the retained newest turn; the server drops the
// replay and marks the window for reset/re-materialization instead.
func TestIngestDetectsShiftedStableIdentityReplayAndRequestsRepair(t *testing.T) {
	store, _, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	const ts = 1_700_000_000_000
	oldTurn := ev2TurnEvents(1, ts, true)
	oldOrdinals := []string{"10:10", "10:40", "10:30", "10:90"}
	for index := range oldTurn {
		oldTurn[index].SourceOrdinal = oldOrdinals[index]
	}
	if result := ev2Ingest(t, store, hostID, sessionID, oldTurn, true); len(result.Written) != 4 {
		t.Fatalf("initial ingest = %d written, want 4", len(result.Written))
	}
	replayed := ev2TurnEvents(1, ts, true)
	shiftedOrdinals := []string{"11:10", "11:40", "11:30", "11:90"}
	for index := range replayed {
		replayed[index].EventId = "shifted-" + replayed[index].GetEventId()
		replayed[index].SourceOrdinal = shiftedOrdinals[index]
	}
	result := ev2Ingest(t, store, hostID, sessionID, replayed, false)
	if len(result.Written) != 0 || result.IdentityConflicts == 0 {
		t.Fatalf("shifted replay = %d written, %d conflicts; want 0 written and conflicts", len(result.Written), result.IdentityConflicts)
	}
	if count, err := store.SessionEventsCount(ctx, sessionID); err != nil || count != 4 {
		t.Fatalf("event count after shifted replay = %d, err=%v; want 4", count, err)
	}
	if needs, err := store.SessionWindowNeedsRepair(ctx, sessionID); err != nil || !needs {
		t.Fatalf("SessionWindowNeedsRepair after shifted replay = %v, %v; want true", needs, err)
	}
	if candidates, err := store.SessionsNeedingWindowRepair(ctx, hostID); err != nil || len(candidates) != 1 {
		t.Fatalf("repair candidates = %+v, err=%v; want one", candidates, err)
	}
	if err := store.ResetSessionWindow(ctx, sessionID); err != nil {
		t.Fatal(err)
	}
	if needs, err := store.SessionWindowNeedsRepair(ctx, sessionID); err != nil || needs {
		t.Fatalf("SessionWindowNeedsRepair after reset = %v, %v; want false", needs, err)
	}
}

// TestIngestDetectsSameIndexNewTurnIdentityReplay covers a re-numbered
// turn/start that reuses the retained newest turn index under a new turn id.
func TestIngestDetectsSameIndexNewTurnIdentityReplay(t *testing.T) {
	store, _, hostID, sessionID := ev2TestFixture(t)
	const ts = 1_700_000_000_000
	oldTurn := ev2TurnEvents(1, ts, true)
	oldTurn[0].SourceOrdinal = "10:10"
	oldTurn[1].SourceOrdinal = "10:40"
	oldTurn[2].SourceOrdinal = "10:30"
	oldTurn[3].SourceOrdinal = "10:90"
	if result := ev2Ingest(t, store, hostID, sessionID, oldTurn, true); len(result.Written) != 4 {
		t.Fatalf("initial ingest = %d written, want 4", len(result.Written))
	}
	newStart := ev2TurnStart("new-turn-start", "turn-new-identity", 0, ts)
	newStart.SourceOrdinal = "20:10"
	result := ev2Ingest(t, store, hostID, sessionID, []*waystationv2.ConversationEvent{newStart}, false)
	if len(result.Written) != 0 || result.IdentityConflicts == 0 {
		t.Fatalf("same-index turn/start = %d written, %d conflicts; want 0 written and conflicts", len(result.Written), result.IdentityConflicts)
	}
	if needs, err := store.SessionWindowNeedsRepair(context.Background(), sessionID); err != nil || !needs {
		t.Fatalf("SessionWindowNeedsRepair after same-index replay = %v, %v; want true", needs, err)
	}
}

func eventIDs(events []*waystationv2.ConversationEvent) []string {
	ids := make([]string, 0, len(events))
	for _, event := range events {
		ids = append(ids, event.GetEventId())
	}
	return ids
}
