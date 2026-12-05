package internal

import (
	"errors"
	"testing"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func historyDraft(turnID, eventID, eventType string) *EventDraft {
	return &EventDraft{Event: &waystationv2.ConversationEvent{EventId: eventID, TurnId: turnID, Type: eventType}}
}

// TestSelectHistoryPageKeepsCompleteTurnsAndCursor ensures a relayed page never
// starts mid-turn and that the cursor is exclusive.
func TestSelectHistoryPageKeepsCompleteTurnsAndCursor(t *testing.T) {
	drafts := []*EventDraft{}
	for _, turn := range []string{"t1", "t2", "t3", "t4"} {
		drafts = append(drafts,
			historyDraft(turn, turn+"-start", EventTurnStart),
			historyDraft(turn, turn+"-user", EventUserMessage),
			historyDraft(turn, turn+"-assistant", EventAssistantMessage),
			historyDraft(turn, turn+"-end", EventTurnEnd),
		)
	}

	selection, err := selectHistoryPage(drafts, "t4", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(selection.drafts) != 8 || selection.drafts[0].Event.GetTurnId() != "t2" {
		t.Fatalf("page = %d drafts starting %q, want 8 from t2", len(selection.drafts), selection.drafts[0].Event.GetTurnId())
	}
	if !selection.hasMore || selection.atNativeStart {
		t.Fatalf("hasMore=%v atNativeStart=%v, want true/false", selection.hasMore, selection.atNativeStart)
	}
	if selection.drafts[0].Event.GetType() != EventTurnStart {
		t.Fatal("page must start at turn/start")
	}

	selection, err = selectHistoryPage(drafts, "t2", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(selection.drafts) != 4 || selection.drafts[0].Event.GetTurnId() != "t1" {
		t.Fatalf("oldest page = %d drafts starting %q, want 4 from t1", len(selection.drafts), selection.drafts[0].Event.GetTurnId())
	}
	if selection.hasMore || !selection.atNativeStart {
		t.Fatalf("hasMore=%v atNativeStart=%v, want false/true", selection.hasMore, selection.atNativeStart)
	}

	if _, err := selectHistoryPage(drafts, "missing", 2); !errors.Is(err, errHistoryUnavailable) {
		t.Fatalf("unknown cursor error = %v, want errHistoryUnavailable", err)
	}

	// No cursor: the newest complete turns.
	selection, err = selectHistoryPage(drafts, "", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(selection.drafts) != 8 || selection.drafts[0].Event.GetTurnId() != "t3" || !selection.hasMore {
		t.Fatalf("newest page = %d from %q hasMore=%v", len(selection.drafts), selection.drafts[0].Event.GetTurnId(), selection.hasMore)
	}
}
