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
