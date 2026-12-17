package internal

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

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

// TestDSHSessionEventsCarriesUserRpcID keeps the durable user/message
// correlated with the queue row: DSH echoes the prompt requestId as the native
// user message's source.rpcId, and that id must survive into the canonical
// event instead of being replaced by a fabricated evt_ id.
func TestDSHSessionEventsCarriesUserRpcID(t *testing.T) {
	const rpcID = "6f1f5a86-3c6d-4a26-9a31-5c1f9d3b7e42"
	session := &ParsedSession{
		SessionID: "server-session-rpc", NativeSessionID: "native-rpc",
		HarnessKind: "dsh", HarnessID: "dsh-1", Title: "demo", UpdatedAtMS: 5000,
		Items: []ParsedItem{
			{ItemID: "u1", Kind: "message", Ordinal: 1, PayloadJSON: []byte(`{
				"role":"user","rpcId":"` + rpcID + `","createdAt":"2026-11-01T10:00:00Z",
				"blocks":[{"type":"text","text":"hello"}]}`)},
		},
	}
	drafts, err := dshSessionEvents(session, converterContext{FallbackTS: 5000})
	if err != nil {
		t.Fatalf("dshSessionEvents: %v", err)
	}
	for _, draft := range drafts {
		if draft.Event.GetType() != EventUserMessage {
			continue
		}
		if got := draft.Event.GetClientMessageId(); got != rpcID {
			t.Fatalf("clientMessageId = %q, want %q", got, rpcID)
		}
		if got := draft.Event.GetBody().GetUserMessage().GetRpcId(); got != rpcID {
			t.Fatalf("rpcId = %q, want %q", got, rpcID)
		}
		return
	}
	t.Fatal("user/message event missing")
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

// TestDSHTurnBoundariesKeepContinuationAndErrorReason reproduces a DSH turn
// that fails with a provider error and is followed by a synthetic turn with no
// human user message (a background subagent-settled notification). The first
// turn must close with reason=error, and the continuation must start its own
// turn instead of appending steps after the closed turn's turn/end.
func TestDSHTurnBoundariesKeepContinuationAndErrorReason(t *testing.T) {
	userPayload := []byte(`{"role":"user","createdAt":"2026-12-17T13:49:44Z","blocks":[{"type":"text","text":"run the upgrade"}]}`)
	firstAssistant := []byte(`{"role":"assistant","createdAt":"2026-12-17T13:50:00Z","blocks":[{"type":"text","text":"first answer"}]}`)
	secondAssistant := []byte(`{"role":"assistant","createdAt":"2026-12-17T13:58:34Z","blocks":[{"type":"text","text":"continuation work"}]}`)
	session := &ParsedSession{
		SessionID: "dsh-turn-boundary", NativeSessionID: "native-boundary", HarnessKind: "dsh",
		UpdatedAtMS: 1797515900000,
		Items: []ParsedItem{
			{ItemID: "t1-start", Kind: "turn_start", Ordinal: 1, PayloadJSON: []byte(`{"turn":1,"createdAt":"2026-12-17T13:49:44Z"}`)},
			{ItemID: "t1-user", Kind: "message", Ordinal: 2, PayloadJSON: userPayload},
			{ItemID: "t1-assistant", Kind: "message", Ordinal: 3, PayloadJSON: firstAssistant},
			{ItemID: "t1-end", Kind: "turn_end", Ordinal: 4, PayloadJSON: []byte(`{
				"turn":1,"createdAt":"2026-12-17T13:52:13Z",
				"reason":{"kind":"error","error":{"message":"429: RATE_LIMIT","code":"RATE_LIMIT","status":429}}
			}`)},
			{ItemID: "t2-start", Kind: "turn_start", Ordinal: 5, PayloadJSON: []byte(`{"turn":2,"createdAt":"2026-12-17T13:58:29Z"}`)},
			{ItemID: "t2-assistant", Kind: "message", Ordinal: 6, PayloadJSON: secondAssistant},
			{ItemID: "t2-end", Kind: "turn_end", Ordinal: 7, PayloadJSON: []byte(`{"turn":2,"createdAt":"2026-12-17T14:00:00Z","reason":{"kind":"completed"}}`)},
		},
	}
	drafts, err := dshSessionEvents(session, converterContext{FallbackTS: 5000})
	if err != nil {
		t.Fatalf("dshSessionEvents: %v", err)
	}
	got := eventTypes(draftEvents(drafts))
	want := []string{
		EventTurnStart, EventUserMessage, EventStepStart, EventAssistantMessage, EventStepEnd, EventTurnEnd,
		EventTurnStart, EventStepStart, EventAssistantMessage, EventStepEnd, EventTurnEnd,
	}
	if len(got) != len(want) {
		t.Fatalf("event types = %v, want %v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("event[%d] = %q, want %q (all: %v)", index, got[index], want[index], got)
		}
	}
	var ends []*waystationv2.ConversationEvent
	for _, draft := range drafts {
		if draft.Event.GetType() == EventTurnEnd {
			ends = append(ends, draft.Event)
		}
	}
	if len(ends) != 2 {
		t.Fatalf("turn/end count = %d, want 2", len(ends))
	}
	if reason := ends[0].GetBody().GetTurnEnd(); reason.GetReason() != TurnReasonError ||
		!strings.Contains(reason.GetErrorMessage(), "RATE_LIMIT") {
		t.Fatalf("first turn end = %+v, want error RATE_LIMIT", reason)
	}
	if reason := ends[1].GetBody().GetTurnEnd(); reason.GetReason() != TurnReasonCompleted {
		t.Fatalf("continuation turn end = %+v, want completed", reason)
	}
	if ends[0].GetTurnId() == ends[1].GetTurnId() {
		t.Fatalf("continuation reused the closed turn id %q", ends[0].GetTurnId())
	}
	var firstEndIndex, continuationIndex = -1, -1
	for index, draft := range drafts {
		if draft.Event == ends[0] {
			firstEndIndex = index
		}
		if draft.Event.GetType() == EventAssistantMessage &&
			strings.Contains(draft.Event.GetBody().GetAssistantMessage().String(), "continuation work") {
			continuationIndex = index
		}
	}
	if continuationIndex <= firstEndIndex {
		t.Fatalf("continuation assistant index %d must follow first turn end %d", continuationIndex, firstEndIndex)
	}
}

// TestDSHParseEmitsTurnBoundaryItems locks the parser side of the same rule:
// turn/start and turn/end become durable boundary items in parse order.
func TestDSHParseEmitsTurnBoundaryItems(t *testing.T) {
	state := newDSHParseState("dev", t.TempDir(), "/tmp/session.v4.jsonl", dshHeader{ID: "native-boundary"}, time.Unix(0, 0))
	events := []string{
		`{"type":"turn/start","seq":1,"time":1797515909554,"data":{"turn":3}}`,
		`{"type":"turn/end","seq":2,"time":1797516121165,"data":{"turn":3,"reason":{"kind":"error","error":{"message":"429: RATE_LIMIT","code":"RATE_LIMIT","status":429}}}}`,
	}
	for _, raw := range events {
		var env dshEnvelope
		if err := json.Unmarshal([]byte(raw), &env); err != nil {
			t.Fatalf("unmarshal fixture: %v", err)
		}
		seq := *env.Seq
		state.consumeEvent(dshEvent{line: []byte(raw), env: env, seq: seq, hasSeq: true}, true)
	}
	if len(state.items) != 2 {
		t.Fatalf("parsed items = %d, want 2: %+v", len(state.items), state.items)
	}
	if state.items[0].Kind != "turn_start" || state.items[1].Kind != "turn_end" {
		t.Fatalf("item kinds = %q,%q", state.items[0].Kind, state.items[1].Kind)
	}
	var payload struct {
		Turn   int             `json:"turn"`
		Reason json.RawMessage `json:"reason"`
	}
	if err := json.Unmarshal(state.items[1].PayloadJSON, &payload); err != nil {
		t.Fatalf("turn_end payload: %v", err)
	}
	if payload.Turn != 3 || !strings.Contains(string(payload.Reason), "RATE_LIMIT") {
		t.Fatalf("turn_end payload = %s", state.items[1].PayloadJSON)
	}
}

// TestAdjustDSHRevisionsKeepsFreshOrdinals guards full rebuilds after new
// boundary items are introduced: unchanged items keep their old revision but
// must keep the freshly assigned order, or boundary items sort after the events
// they delimit and the canonical stream creates extra assistant-only turns.
func TestAdjustDSHRevisionsKeepsFreshOrdinals(t *testing.T) {
	existing := &ParsedSession{Items: []ParsedItem{{
		ItemID: "u", Kind: "message", Ordinal: 100, Revision: 3, ContentHash: "same", PayloadJSON: []byte(`{}`),
	}}}
	updated := &ParsedSession{Items: []ParsedItem{
		{ItemID: "ts", Kind: "turn_start", Ordinal: 1, Revision: 1, ContentHash: "new", PayloadJSON: []byte(`{}`)},
		{ItemID: "u", Kind: "message", Ordinal: 2, Revision: 1, ContentHash: "same", PayloadJSON: []byte(`{}`)},
	}}
	adjustDSHRevisions(updated, existing)
	if updated.Items[1].Ordinal != 2 || updated.Items[1].Revision != 3 {
		t.Fatalf("unchanged item = %+v, want fresh ordinal 2 with old revision 3", updated.Items[1])
	}
}
