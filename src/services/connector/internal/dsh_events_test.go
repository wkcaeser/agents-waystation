package internal

import (
	"testing"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// TestDSHSessionEventsMapsMessagesAndTools covers the DSH parsed-item dialect:
// user messages (with images), assistant text/reasoning, and a tool call with
// its result must become canonical events in native order.
func TestDSHSessionEventsMapsMessagesAndTools(t *testing.T) {
	session := &ParsedSession{
		SessionID: "server-session-1", NativeSessionID: "native-1",
		HarnessKind: "dsh", HarnessID: "dsh-1", Title: "demo",
		UpdatedAtMS: 5000,
		Items: []ParsedItem{
			{ItemID: "dsh_native-1_user_message_1", Kind: "message", Ordinal: 1, PayloadJSON: []byte(`{
				"role":"user","createdAt":"2026-11-01T10:00:00Z",
				"blocks":[
					{"type":"text","text":"look at this"},
					{"type":"image","name":"shot.png","mime":"image/png","path":"/home/u/.dsh/attachments/shot.png","width":100,"height":50}
				]}`)},
			{ItemID: "dsh_native-1_reasoning_2", Kind: "reasoning", Ordinal: 2, PayloadJSON: []byte(`{
				"text":"thinking","summary":true,"createdAt":"2026-11-01T10:00:01Z"}`)},
			{ItemID: "dsh_native-1_message_3", Kind: "message", Ordinal: 3, PayloadJSON: []byte(`{
				"role":"assistant","createdAt":"2026-11-01T10:00:02Z",
				"blocks":[{"type":"text","text":"the answer"}]}`)},
			{ItemID: "tool:call-1", Kind: "tool_call", Ordinal: 4, PayloadJSON: []byte(`{
				"toolName":"bash","callId":"call-1","status":"succeeded","output":"42","isError":false}`)},
			{ItemID: "dsh_native-1_unknown_5", Kind: "raw", Ordinal: 5, PayloadJSON: []byte(`{"raw":"{}","type":"job/registered"}`)},
		},
	}
	drafts, err := dshSessionEvents(session, converterContext{FallbackTS: 5000})
	if err != nil {
		t.Fatalf("dshSessionEvents: %v", err)
	}
	got := eventTypes(draftEvents(drafts))
	want := []string{
		EventTurnStart, EventUserMessage, EventStepStart, EventAssistantMessage,
		EventToolCall, EventToolResult, EventStepEnd, EventTurnEnd,
	}
	if len(got) != len(want) {
		t.Fatalf("event types = %v, want %v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("event[%d] = %q, want %q (all: %v)", index, got[index], want[index], got)
		}
	}
	// The user message image block must register its native path for upload.
	var imageDraft *EventDraft
	for _, draft := range drafts {
		if draft.Event.GetType() == EventUserMessage {
			imageDraft = draft
		}
	}
	if imageDraft == nil || len(imageDraft.LocalAssets) == 0 {
		t.Fatalf("user message image asset not registered: %#v", imageDraft)
	}
	if path := imageDraft.LocalAssets[1]; path != "/home/u/.dsh/attachments/shot.png" {
		t.Fatalf("unexpected local asset path %q", path)
	}
	// The user message timestamp must come from the native createdAt.
	if imageDraft.Event.GetTsUnixMs() != 1793527200000 {
		t.Fatalf("user message ts = %d, want native createdAt", imageDraft.Event.GetTsUnixMs())
	}
	// Reasoning is settlement content, not a separate card.
	var settlement *waystationv2.ConversationEvent
	for _, draft := range drafts {
		if draft.Event.GetType() == EventAssistantMessage {
			settlement = draft.Event
		}
	}
	if settlement == nil || len(settlement.GetBody().GetAssistantMessage().GetContent()) != 2 {
		t.Fatalf("assistant settlement should carry reasoning+text: %v", settlement)
	}
}

// TestDSHSessionEventsRunningTailKeepsTurnOpen guards the live-tail rule.
func TestDSHSessionEventsRunningTailKeepsTurnOpen(t *testing.T) {
	session := &ParsedSession{
		SessionID: "s2", HarnessKind: "dsh", UpdatedAtMS: 100,
		Items: []ParsedItem{
			{ItemID: "u", Kind: "message", Ordinal: 1, PayloadJSON: []byte(`{"role":"user","createdAt":"2026-11-01T10:00:00Z","blocks":[{"type":"text","text":"hi"}]}`)},
			{ItemID: "a", Kind: "message", Ordinal: 2, PayloadJSON: []byte(`{"role":"assistant","createdAt":"2026-11-01T10:00:01Z","blocks":[{"type":"text","text":"partial"}]}`)},
		},
	}
	drafts, err := dshSessionEvents(session, converterContext{Running: true, FallbackTS: 100})
	if err != nil {
		t.Fatalf("dshSessionEvents: %v", err)
	}
	for _, draft := range drafts {
		if draft.Event.GetType() == EventTurnEnd {
			t.Fatal("running session must not close its trailing turn")
		}
	}
}

// TestDSHNativeOpenTurnStaysOpen covers an actively running native turn during
// backfill/live publishing: closing it completed made later steps of the same
// native turn land after turn/end and the client showed an
// incomplete/stale conversation.
func TestDSHNativeOpenTurnStaysOpen(t *testing.T) {
	userPayload := []byte(`{"role":"user","blocks":[{"type":"text","text":"work on it"}],"createdAt":"2026-01-02T03:04:05Z"}`)
	reasoningPayload := []byte(`{"text":"thinking about it","summary":true,"createdAt":"2026-01-02T03:04:06Z"}`)
	session := &ParsedSession{
		SessionID: "dsh-open", NativeSessionID: "native-dsh-open", HarnessKind: "dsh",
		UpdatedAtMS: 1760000000000,
		Items: []ParsedItem{
			{ItemID: "u1", Kind: "message", Revision: 1, PayloadJSON: userPayload, Ordinal: 1},
			{ItemID: "r1", Kind: "reasoning", Revision: 1, PayloadJSON: reasoningPayload, Ordinal: 2},
		},
	}
	turnEnded := func(open bool) bool {
		session.NativeTurnOpen = open
		drafts, err := dshSessionEvents(session, converterContext{})
		if err != nil {
			t.Fatalf("dshSessionEvents: %v", err)
		}
		for _, draft := range drafts {
			if draft.Event.GetType() == EventTurnEnd {
				return true
			}
		}
		return false
	}
	if turnEnded(true) {
		t.Fatal("an open native turn must not be closed by a backfill/live publish")
	}
	if !turnEnded(false) {
		t.Fatal("a closed native turn must still close with turn/end")
	}
}
