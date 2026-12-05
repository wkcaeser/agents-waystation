package internal

import (
	"testing"
)

// TestMockSessionEventsSequence covers the deterministic mock harness dialect:
// user and assistant messages become a settled turn with the native message
// identity used for streaming settlement.
func TestMockSessionEventsSequence(t *testing.T) {
	session := &ParsedSession{
		SessionID: "mock-session", HarnessKind: "mock", UpdatedAtMS: 1000,
		Items: []ParsedItem{
			{ItemID: "mock-user-1", Kind: "message", Ordinal: 1, PayloadJSON: []byte(`{
				"role":"user","createdAt":"2026-11-01T10:00:00Z",
				"blocks":[{"type":"text","text":"hello"}]}`)},
			{ItemID: "mock-assistant-1", Kind: "message", Ordinal: 2, PayloadJSON: []byte(`{
				"role":"assistant","createdAt":"2026-11-01T10:00:01Z",
				"blocks":[{"type":"text","text":"AUTO-OK hello"}]}`)},
		},
	}
	drafts, err := mockSessionEvents(session, converterContext{FallbackTS: 1000})
	if err != nil {
		t.Fatalf("mockSessionEvents: %v", err)
	}
	got := eventTypes(draftEvents(drafts))
	want := []string{EventTurnStart, EventUserMessage, EventStepStart, EventAssistantMessage, EventStepEnd, EventTurnEnd}
	if len(got) != len(want) {
		t.Fatalf("event types = %v, want %v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("event[%d] = %q, want %q (all: %v)", index, got[index], want[index], got)
		}
	}
	var settlement = draftEvents(drafts)[3]
	if settlement.GetMessageId() == "" {
		t.Fatal("assistant settlement missing message id")
	}
	// A second assistant item is a new settled message, not an extension of the
	// first one (the mock harness streams progressive E1 output this way).
	second := append(session.Items, ParsedItem{ItemID: "mock-assistant-2", Kind: "message", Ordinal: 3, PayloadJSON: []byte(`{
		"role":"assistant","createdAt":"2026-11-01T10:00:02Z","blocks":[{"type":"text","text":"Mock run complete."}]}`)})
	session.Items = second
	progressed, err := mockSessionEvents(session, converterContext{FallbackTS: 1000})
	if err != nil {
		t.Fatalf("mockSessionEvents second pass: %v", err)
	}
	settlements := 0
	for _, draft := range progressed {
		if draft.Event.GetType() == EventAssistantMessage {
			settlements++
		}
	}
	if settlements != 2 {
		t.Fatalf("expected two settled assistant messages, got %d", settlements)
	}
	for _, draft := range drafts {
		if err := ValidateEvent(draft.Event); err != nil {
			t.Fatalf("invalid event %s: %v", draft.Event.GetType(), err)
		}
	}
}
