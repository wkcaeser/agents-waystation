package internal

import (
	"encoding/json"
	"testing"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// acpEventTestItem builds one parsed ACP item with an encoded payload.
func acpEventTestItem(t *testing.T, itemID, kind string, ordinal int, payload any) ParsedItem {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal %s payload: %v", itemID, err)
	}
	return ParsedItem{ItemID: itemID, Kind: kind, Ordinal: ordinal, Revision: 1, ContentHash: "hash", PayloadJSON: data}
}

func acpEventTestSession(items ...ParsedItem) *ParsedSession {
	return &ParsedSession{
		SessionID: "session-acp-1", NativeSessionID: "native-acp-1",
		HarnessID: "acp-1", HarnessKind: "acp", Title: "demo", UpdatedAtMS: 5000,
		Items: items,
	}
}

func acpEventsOfType(t *testing.T, drafts []*EventDraft, eventType string) []*waystationv2.ConversationEvent {
	t.Helper()
	var out []*waystationv2.ConversationEvent
	for _, draft := range drafts {
		if draft.Event.GetType() == eventType {
			out = append(out, draft.Event)
		}
	}
	return out
}

func acpEventSingle(t *testing.T, drafts []*EventDraft, eventType string) *waystationv2.ConversationEvent {
	t.Helper()
	events := acpEventsOfType(t, drafts, eventType)
	if len(events) != 1 {
		t.Fatalf("got %d %s events, want exactly 1", len(events), eventType)
	}
	return events[0]
}

func acpRequireValidEvents(t *testing.T, drafts []*EventDraft) {
	t.Helper()
	for _, draft := range drafts {
		if err := ValidateEvent(draft.Event); err != nil {
			t.Fatalf("event %s invalid: %v", draft.Event.GetType(), err)
		}
	}
}

// TestACPSessionEventsSequenceAndDeterminism locks the synthesized event
// grammar for the ACP dialect and verifies that a rescan of the same parsed
// state derives identical event ids. Items are given out of ordinal order on
// purpose: the converter must sort them.
func TestACPSessionEventsSequenceAndDeterminism(t *testing.T) {
	session := acpEventTestSession(
		acpEventTestItem(t, "tool:call-1", "tool_call", 4, map[string]any{
			"toolName": "Run shell", "title": "Run shell", "kind": "execute",
			"status": "completed", "callId": "call-1",
			"input":  map[string]any{"command": []string{"ls"}},
			"output": "file.txt", "isError": false,
			"createdAt": "2026-11-01T10:00:03Z",
		}),
		acpEventTestItem(t, "acp:s:user:1", "message", 1, map[string]any{
			"role": "user", "createdAt": "2026-11-01T10:00:00Z",
			"blocks": []map[string]any{
				{"type": "text", "text": "look at this"},
				{"type": "image", "name": "shot.png", "mime": "image/png", "path": "/tmp/shot.png", "size": 42},
				{"type": "image", "assetId": "asset-remote", "name": "remote.png", "mime": "image/png"},
			},
		}),
		acpEventTestItem(t, "acp:s:reasoning:2", "reasoning", 2, map[string]any{
			"text": "thinking", "summary": true, "createdAt": "2026-11-01T10:00:01Z",
		}),
		acpEventTestItem(t, "acp:s:assistant:3", "message", 3, map[string]any{
			"role": "assistant", "createdAt": "2026-11-01T10:00:02Z",
			"blocks": []map[string]any{{"type": "text", "text": "the answer"}},
		}),
	)

	drafts, err := acpSessionEvents(session, converterContext{FallbackTS: 5000})
	if err != nil {
		t.Fatalf("acpSessionEvents: %v", err)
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
	acpRequireValidEvents(t, drafts)

	// User message: native createdAt wins and the local image path is
	// registered for upload while the remote asset id needs no upload.
	user := acpEventSingle(t, drafts, EventUserMessage)
	if got, want := user.GetTsUnixMs(), int64(1793527200000); got != want {
		t.Fatalf("user message ts = %d, want %d", got, want)
	}
	userDraft := drafts[1]
	if path := userDraft.LocalAssets[1]; path != "/tmp/shot.png" {
		t.Fatalf("local image asset = %#v, want /tmp/shot.png", userDraft.LocalAssets)
	}
	if _, ok := userDraft.LocalAssets[2]; ok {
		t.Fatalf("remote asset must not be registered for upload: %#v", userDraft.LocalAssets)
	}
	blocks := user.GetBody().GetUserMessage().GetContent()
	if len(blocks) != 3 || blocks[1].GetImage().GetAsset().GetName() != "shot.png" ||
		blocks[2].GetImage().GetAsset().GetAssetId() != "asset-remote" {
		t.Fatalf("unexpected user content blocks: %v", blocks)
	}

	// Reasoning and assistant text settle into one assistant message whose
	// identity comes from the assistant item id (MessageKey).
	settlement := acpEventSingle(t, drafts, EventAssistantMessage)
	content := settlement.GetBody().GetAssistantMessage().GetContent()
	if len(content) != 2 || content[0].GetReasoning() == nil || content[1].GetText().GetText() != "the answer" {
		t.Fatalf("settlement content = %v, want reasoning + text", content)
	}
	if got, want := settlement.GetMessageId(), nativeMessageID("acp", session.SessionID, "acp:s:assistant:3"); got != want {
		t.Fatalf("settlement message id = %q, want %q", got, want)
	}

	// Tool call and result pair by call id.
	call := acpEventSingle(t, drafts, EventToolCall)
	result := acpEventSingle(t, drafts, EventToolResult)
	if call.GetCallId() != "call-1" || result.GetCallId() != "call-1" {
		t.Fatalf("call/result ids = %q/%q, want call-1", call.GetCallId(), result.GetCallId())
	}
	if body := call.GetBody().GetToolCall(); body.GetName() != "Run shell" || body.GetTitle() != "Run shell" ||
		body.GetArgumentsJson() != `{"command":["ls"]}` {
		t.Fatalf("unexpected tool call body: %v", body)
	}
	if result.GetBody().GetToolResult().GetIsError() {
		t.Fatal("completed tool result must not be an error")
	}

	// A rescan of unchanged parsed state must derive identical identities.
	again, err := acpSessionEvents(session, converterContext{FallbackTS: 5000})
	if err != nil {
		t.Fatalf("second acpSessionEvents: %v", err)
	}
	if len(again) != len(drafts) {
		t.Fatalf("rescan length = %d, want %d", len(again), len(drafts))
	}
	for index := range drafts {
		if got, want := again[index].Event.GetEventId(), drafts[index].Event.GetEventId(); got != want {
			t.Fatalf("event %d id = %q, want %q", index, got, want)
		}
	}
}

// TestACPSessionEventsToolPairingAndFailure verifies that failed and cancelled
// ACP calls become error results while a still-running call stays pending.
func TestACPSessionEventsToolPairingAndFailure(t *testing.T) {
	session := acpEventTestSession(
		acpEventTestItem(t, "acp:s:user:1", "message", 1, map[string]any{
			"role": "user", "blocks": []map[string]any{{"type": "text", "text": "run it"}},
		}),
		acpEventTestItem(t, "tool:call-fail", "tool_call", 2, map[string]any{
			"toolName": "shell", "status": "failed", "callId": "call-fail",
			"output": "exit status 1", "isError": true,
		}),
		acpEventTestItem(t, "tool:call-cancel", "tool_call", 3, map[string]any{
			"toolName": "shell", "status": "cancelled", "callId": "call-cancel",
		}),
		acpEventTestItem(t, "tool:call-run", "tool_call", 4, map[string]any{
			"toolName": "shell", "status": "in_progress", "callId": "call-run",
		}),
	)
	drafts, err := acpSessionEvents(session, converterContext{FallbackTS: 5000})
	if err != nil {
		t.Fatalf("acpSessionEvents: %v", err)
	}
	acpRequireValidEvents(t, drafts)

	got := eventTypes(draftEvents(drafts))
	want := []string{
		EventTurnStart, EventUserMessage, EventStepStart,
		EventToolCall, EventToolResult, EventToolCall, EventToolResult,
		EventToolCall, EventStepEnd, EventTurnEnd,
	}
	if len(got) != len(want) {
		t.Fatalf("event types = %v, want %v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("event[%d] = %q, want %q (all: %v)", index, got[index], want[index], got)
		}
	}

	results := map[string]*waystationv2.ConversationEvent{}
	for _, event := range acpEventsOfType(t, drafts, EventToolResult) {
		results[event.GetCallId()] = event
	}
	if len(results) != 2 {
		t.Fatalf("tool results = %#v, want calls fail+cancel", results)
	}
	failed := results["call-fail"]
	if failed == nil || !failed.GetBody().GetToolResult().GetIsError() {
		t.Fatalf("failed call result = %v, want is_error", failed)
	}
	content := failed.GetBody().GetToolResult().GetContent()
	if len(content) != 1 || content[0].GetText().GetText() != "exit status 1" {
		t.Fatalf("failed tool content = %v", content)
	}
	if failed.GetBody().GetToolResult().GetError() == nil {
		t.Fatal("failed tool result must carry a tool error")
	}
	cancelled := results["call-cancel"]
	if cancelled == nil {
		t.Fatal("cancelled call must still settle a terminal tool/result")
	}
	if cancelled.GetBody().GetToolResult().GetIsError() {
		t.Fatal("cancelled tool result is not an error under the shared is_error policy")
	}
	if results["call-run"] != nil {
		t.Fatal("running tool must not be settled before its result arrives")
	}
}

// TestACPSessionEventsTimestamps covers payload createdAt mapping, the
// previous-item fallback and the converter fallback. No event may carry ts=0.
func TestACPSessionEventsTimestamps(t *testing.T) {
	t.Run("native createdAt", func(t *testing.T) {
		session := acpEventTestSession(acpEventTestItem(t, "acp:s:user:1", "message", 1, map[string]any{
			"role": "user", "createdAt": "2026-11-01T10:00:00Z",
			"blocks": []map[string]any{{"type": "text", "text": "hello"}},
		}))
		drafts, err := acpSessionEvents(session, converterContext{FallbackTS: 5000})
		if err != nil {
			t.Fatalf("acpSessionEvents: %v", err)
		}
		user := acpEventSingle(t, drafts, EventUserMessage)
		if got, want := user.GetTsUnixMs(), int64(1793527200000); got != want {
			t.Fatalf("user message ts = %d, want %d", got, want)
		}
	})

	t.Run("previous item time", func(t *testing.T) {
		session := acpEventTestSession(
			acpEventTestItem(t, "acp:s:user:1", "message", 1, map[string]any{
				"role": "user", "createdAt": "2026-11-01T10:00:00Z",
				"blocks": []map[string]any{{"type": "text", "text": "hello"}},
			}),
			acpEventTestItem(t, "acp:s:assistant:2", "message", 2, map[string]any{
				"role":   "assistant",
				"blocks": []map[string]any{{"type": "text", "text": "answer"}},
			}),
		)
		drafts, err := acpSessionEvents(session, converterContext{FallbackTS: 5000})
		if err != nil {
			t.Fatalf("acpSessionEvents: %v", err)
		}
		settlement := acpEventSingle(t, drafts, EventAssistantMessage)
		if got, want := settlement.GetTsUnixMs(), int64(1793527200000); got != want {
			t.Fatalf("settlement ts = %d, want previous item time %d", got, want)
		}
	})

	t.Run("converter fallback", func(t *testing.T) {
		session := acpEventTestSession(acpEventTestItem(t, "acp:s:user:1", "message", 1, map[string]any{
			"role": "user", "blocks": []map[string]any{{"type": "text", "text": "hello"}},
		}))
		drafts, err := acpSessionEvents(session, converterContext{FallbackTS: 1234})
		if err != nil {
			t.Fatalf("acpSessionEvents: %v", err)
		}
		user := acpEventSingle(t, drafts, EventUserMessage)
		if got := user.GetTsUnixMs(); got != 1234 {
			t.Fatalf("user message ts = %d, want converter fallback 1234", got)
		}
	})

	t.Run("zero fallback stays positive", func(t *testing.T) {
		session := acpEventTestSession(
			acpEventTestItem(t, "acp:s:user:1", "message", 1, map[string]any{
				"role": "user", "blocks": []map[string]any{{"type": "text", "text": "hello"}},
			}),
			acpEventTestItem(t, "acp:s:assistant:2", "message", 2, map[string]any{
				"role":   "assistant",
				"blocks": []map[string]any{{"type": "text", "text": "answer"}},
			}),
		)
		drafts, err := acpSessionEvents(session, converterContext{FallbackTS: 0})
		if err != nil {
			t.Fatalf("acpSessionEvents: %v", err)
		}
		if len(drafts) == 0 {
			t.Fatal("expected events")
		}
		for _, draft := range drafts {
			if draft.Event.GetTsUnixMs() <= 0 {
				t.Fatalf("event %s has non-positive ts %d", draft.Event.GetType(), draft.Event.GetTsUnixMs())
			}
		}
		acpRequireValidEvents(t, drafts)
	})
}

// TestACPSessionEventsRunningKeepsTurnOpen guards the live-tail rule: a running
// session settles its partial assistant content but must not close the turn.
func TestACPSessionEventsRunningKeepsTurnOpen(t *testing.T) {
	session := acpEventTestSession(
		acpEventTestItem(t, "acp:s:user:1", "message", 1, map[string]any{
			"role": "user", "blocks": []map[string]any{{"type": "text", "text": "hello"}},
		}),
		acpEventTestItem(t, "acp:s:assistant:2", "message", 2, map[string]any{
			"role":   "assistant",
			"blocks": []map[string]any{{"type": "text", "text": "partial"}},
		}),
	)
	drafts, err := acpSessionEvents(session, converterContext{Running: true, FallbackTS: 5000})
	if err != nil {
		t.Fatalf("acpSessionEvents: %v", err)
	}
	acpRequireValidEvents(t, drafts)
	for _, draft := range drafts {
		switch draft.Event.GetType() {
		case EventTurnEnd, EventStepEnd:
			t.Fatalf("running session must not emit %s", draft.Event.GetType())
		}
	}
	if len(acpEventsOfType(t, drafts, EventAssistantMessage)) != 1 {
		t.Fatal("running turn must still settle its partial assistant content")
	}
}

// TestACPSessionEventsPlanAndUnknownKept verifies that plan and unknown native
// items are preserved as ignorable unknown_native events (not dropped and not
// rendered as fabricated assistant text), and that malformed payloads do not
// panic.
func TestACPSessionEventsPlanAndUnknownKept(t *testing.T) {
	session := acpEventTestSession(
		acpEventTestItem(t, "acp:s:user:1", "message", 1, map[string]any{
			"role": "user", "blocks": []map[string]any{{"type": "text", "text": "hello"}},
		}),
		acpEventTestItem(t, "acp:s:plan", "plan", 2, map[string]any{
			"steps": []map[string]any{
				{"content": "step one", "status": "pending"},
				{"content": "step two", "status": "completed"},
			},
			"createdAt": "2026-11-01T10:00:02Z",
		}),
		acpEventTestItem(t, "acp:s:raw:0123456789abcdef0123456789abcdef", "raw", 3, map[string]any{
			"adapterVersion": "acp/1", "nativeType": "session_update:future_update",
			"redacted": map[string]any{"secret": "[redacted]"},
		}),
		acpEventTestItem(t, "acp:s:mystery:4", "mystery", 4, map[string]any{"foo": "bar"}),
	)
	drafts, err := acpSessionEvents(session, converterContext{FallbackTS: 5000})
	if err != nil {
		t.Fatalf("acpSessionEvents: %v", err)
	}
	acpRequireValidEvents(t, drafts)

	got := eventTypes(draftEvents(drafts))
	want := []string{
		EventTurnStart, EventUserMessage,
		EventUnknownNative, EventUnknownNative, EventUnknownNative, EventTurnEnd,
	}
	if len(got) != len(want) {
		t.Fatalf("event types = %v, want %v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("event[%d] = %q, want %q (all: %v)", index, got[index], want[index], got)
		}
	}
	unknowns := acpEventsOfType(t, drafts, EventUnknownNative)
	nativeTypes := make([]string, 0, len(unknowns))
	for _, event := range unknowns {
		nativeTypes = append(nativeTypes, event.GetBody().GetUnknownNative().GetNativeType())
		if !event.GetIgnorable() {
			t.Fatalf("unknown native event %s must be ignorable", event.GetEventId())
		}
		if event.GetBody().GetUnknownNative().GetRawJson() == "" {
			t.Fatalf("unknown native event %s lost its raw payload", event.GetEventId())
		}
	}
	wantTypes := []string{"plan", "session_update:future_update", "mystery"}
	for index := range wantTypes {
		if nativeTypes[index] != wantTypes[index] {
			t.Fatalf("native types = %v, want %v", nativeTypes, wantTypes)
		}
	}
	for _, event := range acpEventsOfType(t, drafts, EventAssistantMessage) {
		t.Fatalf("plan/unknown items must not fabricate assistant content: %v", event)
	}

	// A malformed payload must degrade to an ignorable record, not panic.
	broken := acpEventTestSession(ParsedItem{
		ItemID: "acp:s:broken", Kind: "message", Ordinal: 1, Revision: 1,
		PayloadJSON: []byte("{not json"),
	})
	brokenDrafts, err := acpSessionEvents(broken, converterContext{FallbackTS: 100})
	if err != nil {
		t.Fatalf("malformed payload returned error: %v", err)
	}
	if len(brokenDrafts) != 1 || brokenDrafts[0].Event.GetType() != EventUnknownNative {
		t.Fatalf("malformed payload drafts = %v, want one unknown_native", eventTypes(draftEvents(brokenDrafts)))
	}

	// A nil session is a no-op.
	nilDrafts, err := acpSessionEvents(nil, converterContext{})
	if err != nil || len(nilDrafts) != 0 {
		t.Fatalf("nil session = %v, %v; want nil, nil", nilDrafts, err)
	}
}

// TestACPSessionEventsSameOrdinalOrderedByItemID keeps conversion deterministic
// when coalesced updates share a native ordinal: item id is the tie break.
func TestACPSessionEventsSameOrdinalOrderedByItemID(t *testing.T) {
	session := acpEventTestSession(
		acpEventTestItem(t, "acp:s:user:1", "message", 1, map[string]any{
			"role": "user", "blocks": []map[string]any{{"type": "text", "text": "hello"}},
		}),
		acpEventTestItem(t, "z-tool", "tool_call", 2, map[string]any{
			"toolName": "shell", "status": "completed", "callId": "call-t", "output": "ok",
		}),
		acpEventTestItem(t, "a-raw", "raw", 2, map[string]any{"nativeType": "session_update:future_update"}),
	)
	drafts, err := acpSessionEvents(session, converterContext{FallbackTS: 5000})
	if err != nil {
		t.Fatalf("acpSessionEvents: %v", err)
	}
	want := []string{
		EventTurnStart, EventUserMessage, EventUnknownNative, EventStepStart,
		EventToolCall, EventToolResult, EventStepEnd, EventTurnEnd,
	}
	got := eventTypes(draftEvents(drafts))
	if len(got) != len(want) {
		t.Fatalf("event types = %v, want %v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("event[%d] = %q, want %q (all: %v)", index, got[index], want[index], got)
		}
	}

	// Reversing the input slice must not change the converted order.
	reversed := acpEventTestSession(session.Items[2], session.Items[1], session.Items[0])
	again, err := acpSessionEvents(reversed, converterContext{FallbackTS: 5000})
	if err != nil {
		t.Fatalf("reversed acpSessionEvents: %v", err)
	}
	gotAgain := eventTypes(draftEvents(again))
	for index := range want {
		if gotAgain[index] != want[index] {
			t.Fatalf("reversed event[%d] = %q, want %q (all: %v)", index, gotAgain[index], want[index], gotAgain)
		}
	}
}

// TestACPSessionEventsStableIDsAcrossEarlierTurn inserts an earlier turn and
// shifts the later item ordinals. For native messageId items every later event
// id must stay identical while the turn index and source ordinals advance.
func TestACPSessionEventsStableIDsAcrossEarlierTurn(t *testing.T) {
	const sessionID = "session-acp-1"
	laterItems := func(base int) []ParsedItem {
		return []ParsedItem{
			acpEventTestItem(t, "acp:"+sessionID+":user:msg:u-late", "message", base, map[string]any{
				"role": "user", "messageId": "u-late", "createdAt": "2026-11-01T10:01:00Z",
				"blocks": []map[string]any{{"type": "text", "text": "second question"}},
			}),
			acpEventTestItem(t, "acp:"+sessionID+":reasoning:msg:m-late", "reasoning", base+1, map[string]any{
				"text": "thinking", "summary": true, "messageId": "m-late",
				"createdAt": "2026-11-01T10:01:01Z",
			}),
			acpEventTestItem(t, "acp:"+sessionID+":assistant:msg:m-late", "message", base+2, map[string]any{
				"role": "assistant", "messageId": "m-late", "createdAt": "2026-11-01T10:01:02Z",
				"blocks": []map[string]any{{"type": "text", "text": "second answer"}},
			}),
			acpEventTestItem(t, "tool:call-late", "tool_call", base+3, map[string]any{
				"toolName": "shell", "title": "shell", "status": "completed", "callId": "call-late",
				"messageId": "m-late", "output": "ok", "isError": false,
				"createdAt": "2026-11-01T10:01:03Z",
			}),
			acpEventTestItem(t, "acp:"+sessionID+":raw:0123456789abcdef0123456789abcdef", "raw", base+4, map[string]any{
				"nativeType": "session_update:future_update", "createdAt": "2026-11-01T10:01:04Z",
			}),
		}
	}
	baseSession := acpEventTestSession(laterItems(10)...)
	shiftedItems := []ParsedItem{
		acpEventTestItem(t, "acp:"+sessionID+":user:1", "message", 1, map[string]any{
			"role": "user", "createdAt": "2026-11-01T10:00:00Z",
			"blocks": []map[string]any{{"type": "text", "text": "first question"}},
		}),
		acpEventTestItem(t, "acp:"+sessionID+":assistant:1", "message", 2, map[string]any{
			"role": "assistant", "createdAt": "2026-11-01T10:00:01Z",
			"blocks": []map[string]any{{"type": "text", "text": "first answer"}},
		}),
	}
	shiftedItems = append(shiftedItems, laterItems(30)...)
	shiftedSession := acpEventTestSession(shiftedItems...)
	baseDrafts, err := acpSessionEvents(baseSession, converterContext{FallbackTS: 5000})
	if err != nil {
		t.Fatalf("acpSessionEvents(base): %v", err)
	}
	shiftedDrafts, err := acpSessionEvents(shiftedSession, converterContext{FallbackTS: 5000})
	if err != nil {
		t.Fatalf("acpSessionEvents(shifted): %v", err)
	}
	acpRequireValidEvents(t, baseDrafts)
	acpRequireValidEvents(t, shiftedDrafts)
	if len(shiftedDrafts) <= len(baseDrafts) {
		t.Fatalf("shifted drafts = %d, want more than base %d", len(shiftedDrafts), len(baseDrafts))
	}
	compareEventIdentity(t, "acp later turn", draftEvents(baseDrafts), draftEvents(shiftedDrafts[len(shiftedDrafts)-len(baseDrafts):]))

	userItemID := "acp:" + sessionID + ":user:msg:u-late"
	assistantItemID := "acp:" + sessionID + ":assistant:msg:m-late"
	rawItemID := "acp:" + sessionID + ":raw:0123456789abcdef0123456789abcdef"
	user := acpEventSingle(t, baseDrafts, EventUserMessage)
	if got, want := user.GetEventId(), nativeEventID("acp", sessionID, "user:"+userItemID); got != want {
		t.Fatalf("user event id = %q, want %q", got, want)
	}
	turn := acpEventSingle(t, baseDrafts, EventTurnStart)
	if got, want := turn.GetTurnId(), nativeTurnID("acp", sessionID, "acp_turn:"+userItemID); got != want {
		t.Fatalf("turn id = %q, want %q", got, want)
	}
	stepStart := acpEventSingle(t, baseDrafts, EventStepStart)
	stepID := nativeStepID("acp", sessionID, "acp_turn:"+userItemID+":acp_msg:m-late")
	if got := stepStart.GetStepId(); got != stepID {
		t.Fatalf("step id = %q, want %q", got, stepID)
	}
	settlement := acpEventSingle(t, baseDrafts, EventAssistantMessage)
	if got, want := settlement.GetMessageId(), nativeMessageID("acp", sessionID, assistantItemID); got != want {
		t.Fatalf("assistant message id = %q, want %q", got, want)
	}
	if got := settlement.GetStepId(); got != stepID {
		t.Fatalf("assistant step id = %q, want %q", got, stepID)
	}
	blocks := settlement.GetBody().GetAssistantMessage().GetContent()
	if len(blocks) != 2 || blocks[0].GetReasoning() == nil || blocks[1].GetText().GetText() != "second answer" {
		t.Fatalf("settlement content = %v, want reasoning + text", blocks)
	}
	call := acpEventSingle(t, baseDrafts, EventToolCall)
	result := acpEventSingle(t, baseDrafts, EventToolResult)
	if call.GetCallId() != "call-late" || result.GetCallId() != "call-late" {
		t.Fatalf("tool call/result ids = %q/%q", call.GetCallId(), result.GetCallId())
	}
	if call.GetStepId() != stepID || result.GetStepId() != stepID {
		t.Fatalf("tool step ids = %q/%q, want %q", call.GetStepId(), result.GetStepId(), stepID)
	}
	unknown := acpEventSingle(t, baseDrafts, EventUnknownNative)
	if got, want := unknown.GetEventId(), nativeEventID("acp", sessionID, "unknown:"+rawItemID); got != want {
		t.Fatalf("raw unknown event id = %q, want %q", got, want)
	}

	// Numeric indexes and source ordinals still advance with the inserted turn.
	if got := turn.GetBody().GetTurnStart().GetTurnIndex(); got != 1 {
		t.Fatalf("base turn index = %d, want 1", got)
	}
	shiftedTurns := acpEventsOfType(t, shiftedDrafts, EventTurnStart)
	if len(shiftedTurns) != 2 {
		t.Fatalf("shifted turn starts = %d, want 2", len(shiftedTurns))
	}
	if got := shiftedTurns[1].GetBody().GetTurnStart().GetTurnIndex(); got != 2 {
		t.Fatalf("shifted later turn index = %d, want 2", got)
	}
	shiftedUsers := acpEventsOfType(t, shiftedDrafts, EventUserMessage)
	if baseOrd, shiftedOrd := user.GetSourceOrdinal(), shiftedUsers[len(shiftedUsers)-1].GetSourceOrdinal(); baseOrd == shiftedOrd {
		t.Fatalf("source ordinal did not advance: %q", baseOrd)
	}
}

// TestACPSessionEventsLegacyPositionalIDsWithoutMessageID locks the legacy
// behavior when no native messageId is present: normalized item ids stay
// positional and assistant steps fall back to positional step keys.
func TestACPSessionEventsLegacyPositionalIDsWithoutMessageID(t *testing.T) {
	const sessionID = "session-acp-1"
	session := acpEventTestSession(
		acpEventTestItem(t, "acp:s:user:1", "message", 1, map[string]any{
			"role": "user", "blocks": []map[string]any{{"type": "text", "text": "hello"}},
		}),
		acpEventTestItem(t, "acp:s:reasoning:2", "reasoning", 2, map[string]any{
			"text": "thinking", "summary": true,
		}),
		acpEventTestItem(t, "acp:s:assistant:3", "message", 3, map[string]any{
			"role": "assistant", "blocks": []map[string]any{{"type": "text", "text": "answer"}},
		}),
		acpEventTestItem(t, "tool:call-1", "tool_call", 4, map[string]any{
			"toolName": "shell", "status": "completed", "callId": "call-1", "output": "ok",
		}),
	)
	drafts, err := acpSessionEvents(session, converterContext{FallbackTS: 5000})
	if err != nil {
		t.Fatalf("acpSessionEvents: %v", err)
	}
	acpRequireValidEvents(t, drafts)
	user := acpEventSingle(t, drafts, EventUserMessage)
	if got, want := user.GetEventId(), nativeEventID("acp", sessionID, "user:acp:s:user:1"); got != want {
		t.Fatalf("user event id = %q, want %q", got, want)
	}
	turn := acpEventSingle(t, drafts, EventTurnStart)
	turnID := nativeTurnID("acp", sessionID, "acp_turn:acp:s:user:1")
	if got := turn.GetTurnId(); got != turnID {
		t.Fatalf("turn id = %q, want %q", got, turnID)
	}
	stepID := nativeStepID("acp", sessionID, "acp_turn:acp:s:user:1.step:1")
	stepStart := acpEventSingle(t, drafts, EventStepStart)
	if got := stepStart.GetStepId(); got != stepID {
		t.Fatalf("step id = %q, want %q", got, stepID)
	}
	call := acpEventSingle(t, drafts, EventToolCall)
	if call.GetStepId() != stepID {
		t.Fatalf("tool step id = %q, want %q", call.GetStepId(), stepID)
	}
	settlement := acpEventSingle(t, drafts, EventAssistantMessage)
	if got, want := settlement.GetMessageId(), nativeMessageID("acp", sessionID, "acp:s:assistant:3"); got != want {
		t.Fatalf("assistant message id = %q, want %q", got, want)
	}
	if got := settlement.GetStepId(); got != stepID {
		t.Fatalf("assistant step id = %q, want %q", got, stepID)
	}
}
