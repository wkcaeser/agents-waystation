package internal

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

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

// TestHistoryPageAllowsClaudeBackedACP covers ACP sessions whose ordered
// transcript is the Claude Code file projection: an older page must be sliced
// from those items even though the ACP adapter owns materialization.
func TestHistoryPageAllowsClaudeBackedACP(t *testing.T) {
	now := time.Now().UnixMilli()
	userPayload, _ := json.Marshal(map[string]any{
		"role":      "user",
		"blocks":    []map[string]any{{"type": "text", "text": "question"}},
		"createdAt": time.UnixMilli(now - 2000).UTC().Format(time.RFC3339Nano),
	})
	assistantPayload, _ := json.Marshal(map[string]any{
		"role":       "assistant",
		"blocks":     []map[string]any{{"type": "text", "text": "answer"}},
		"createdAt":  time.UnixMilli(now - 1000).UTC().Format(time.RFC3339Nano),
		"messageId":  "msg-1",
		"stopReason": "end_turn",
	})
	session := &ParsedSession{
		SessionID: "acp-history", NativeSessionID: "native-1", HarnessKind: "acp",
		EventDialect: "claude", UpdatedAtMS: now,
		Items: []ParsedItem{
			{ItemID: "prelude", Kind: "raw", Ordinal: 0, PayloadJSON: []byte(`{"type":"api-request"}`)},
			{ItemID: "u1", Kind: "message", Ordinal: 1, PayloadJSON: userPayload},
			{ItemID: "a1", Kind: "message", Ordinal: 2, PayloadJSON: assistantPayload},
			{ItemID: "u2", Kind: "message", Ordinal: 3, PayloadJSON: userPayload},
			{ItemID: "a2", Kind: "message", Ordinal: 4, PayloadJSON: assistantPayload},
		},
	}
	runtime := &Runtime{
		logger: faultLogger(),
		scan:   ScanResult{ByID: map[string]*ParsedSession{"acp-history": session}},
	}
	drafts, err := runtime.buildSessionEventDrafts(session, false, false)
	if err != nil {
		t.Fatal(err)
	}
	var secondTurnID string
	for _, draft := range drafts {
		if draft.Event.GetType() == EventTurnStart {
			secondTurnID = draft.Event.GetTurnId()
		}
	}
	if secondTurnID == "" {
		t.Fatal("second turn id missing")
	}
	peer := newV2TestPeer()
	runtime.handleHistoryPage(context.Background(), peer, "req-history", &waystationv2.HistoryPageRequest{
		SessionId: "acp-history", BeforeTurnId: secondTurnID, Turns: 2,
	})
	frame := nextV2Frame(t, peer).GetHistoryPage()
	if frame == nil {
		t.Fatal("history page frame missing")
	}
	if frame.GetErrorCode() != "" {
		t.Fatalf("history page error = %s: %s", frame.GetErrorCode(), frame.GetErrorMessage())
	}
	if len(frame.GetEvents()) == 0 {
		t.Fatal("ACP Claude file projection returned no older events")
	}
	if frame.GetHasMore() || !frame.GetAtNativeStart() {
		t.Fatalf("prelude before first turn must not advertise older history: hasMore=%v atNativeStart=%v", frame.GetHasMore(), frame.GetAtNativeStart())
	}
}

func TestAdapterMaterializerSkipsFileProjectedACP(t *testing.T) {
	runtime := &Runtime{
		scan: ScanResult{ByID: map[string]*ParsedSession{
			"acp-file": {SessionID: "acp-file", HarnessKind: "acp", EventDialect: "claude"},
			"acp-only": {SessionID: "acp-only", HarnessKind: "acp"},
		}},
	}
	if runtime.adapterMaterializer("acp-file") != nil {
		t.Fatal("Claude-projected ACP session must use the file history/backfill path")
	}
	if runtime.adapterMaterializer("acp-only") == nil {
		t.Fatal("adapter-only ACP session still needs adapter materialization")
	}
}
