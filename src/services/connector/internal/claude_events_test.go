package internal

import (
	"strings"
	"testing"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// TestClaudeSessionEventsSequence covers the Claude parsed-item dialect: user
// and assistant messages, a terminal tool call, and deterministic ids. The
// settlement must reuse the native assistant message identity as message_id.
func TestClaudeSessionEventsSequence(t *testing.T) {
	session := &ParsedSession{
		SessionID: "claude-session-1", HarnessKind: "claude", UpdatedAtMS: 5000,
		Items: []ParsedItem{
			{ItemID: "claude_u-1", Kind: "message", Ordinal: 1, PayloadJSON: []byte(`{
				"role":"user","createdAt":"2026-11-08T10:00:00Z",
				"blocks":[{"type":"text","text":"List the files"}]}`)},
			{ItemID: "claude_a-1_text_0", Kind: "message", Ordinal: 2, PayloadJSON: []byte(`{
				"role":"assistant","createdAt":"2026-11-08T10:00:01Z",
				"blocks":[{"type":"text","text":"Running ls."}]}`)},
			{ItemID: "tool:toolu_1", Kind: "tool_call", Ordinal: 3, PayloadJSON: []byte(`{
				"toolName":"Bash","callId":"toolu_1","status":"completed",
				"input":{"command":"ls -la"},"output":"file.txt","isError":false}`)},
		},
	}
	drafts, err := claudeSessionEvents(session, converterContext{FallbackTS: 5000})
	if err != nil {
		t.Fatalf("claudeSessionEvents: %v", err)
	}
	convRequireEventTypes(t, drafts, []string{
		EventTurnStart, EventUserMessage, EventStepStart, EventAssistantMessage,
		EventToolCall, EventToolResult, EventStepEnd, EventTurnEnd,
	})
	convRequireValid(t, drafts)

	// The native message createdAt must survive as the event timestamp.
	user := convFindEvent(drafts, EventUserMessage)
	if user.GetTsUnixMs() != 1794132000000 {
		t.Fatalf("user message ts = %d, want native createdAt", user.GetTsUnixMs())
	}
	// The settlement must share the native assistant message id so live deltas
	// and scan results fold into one message.
	settlement := convFindEvent(drafts, EventAssistantMessage)
	wantMessageID := nativeMessageID("claude", "claude-session-1", "claude_a-1_text_0")
	if settlement.GetMessageId() != wantMessageID {
		t.Fatalf("assistant message id = %q, want %q", settlement.GetMessageId(), wantMessageID)
	}
	// The call and its result must pair on the native call id and keep the
	// native tool name/arguments.
	call := convFindEvent(drafts, EventToolCall)
	result := convFindEvent(drafts, EventToolResult)
	if call.GetCallId() != "toolu_1" || result.GetCallId() != "toolu_1" {
		t.Fatalf("call/result ids do not pair: %q / %q", call.GetCallId(), result.GetCallId())
	}
	if call.GetBody().GetToolCall().GetName() != "Bash" {
		t.Fatalf("tool name = %q", call.GetBody().GetToolCall().GetName())
	}
	if !strings.Contains(call.GetBody().GetToolCall().GetArgumentsJson(), "ls -la") {
		t.Fatalf("tool arguments = %q", call.GetBody().GetToolCall().GetArgumentsJson())
	}
	if result.GetBody().GetToolResult().GetIsError() {
		t.Fatal("completed tool must not be a tool error")
	}

	// Determinism: re-converting the same native items yields the same ids.
	again, err := claudeSessionEvents(session, converterContext{FallbackTS: 5000})
	if err != nil {
		t.Fatalf("claudeSessionEvents (rescan): %v", err)
	}
	if len(again) != len(drafts) {
		t.Fatalf("rescan length = %d, want %d", len(again), len(drafts))
	}
	for index := range drafts {
		if drafts[index].Event.GetEventId() != again[index].Event.GetEventId() {
			t.Fatalf("event %d id mismatch: %q vs %q", index, drafts[index].Event.GetEventId(), again[index].Event.GetEventId())
		}
	}
}

// TestClaudeSessionEventsFailedTool covers the failed-tool flag patched back
// onto the tool_call item by the Claude parser.
func TestClaudeSessionEventsFailedTool(t *testing.T) {
	for _, test := range []struct {
		name    string
		payload string
	}{
		{name: "status failed", payload: `{"toolName":"Bash","callId":"toolu_9","status":"failed","input":{"command":"false"},"output":"boom","isError":false}`},
		{name: "isError flag", payload: `{"toolName":"Bash","callId":"toolu_9","status":"completed","input":{"command":"false"},"output":"boom","isError":true}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			session := &ParsedSession{
				SessionID: "claude-session-2", HarnessKind: "claude", UpdatedAtMS: 9000,
				Items: []ParsedItem{
					{ItemID: "u", Kind: "message", Ordinal: 1, PayloadJSON: []byte(`{"role":"user","blocks":[{"type":"text","text":"run it"}]}`)},
					{ItemID: "tool:toolu_9", Kind: "tool_call", Ordinal: 2, PayloadJSON: []byte(test.payload)},
				},
			}
			drafts, err := claudeSessionEvents(session, converterContext{FallbackTS: 9000})
			if err != nil {
				t.Fatalf("claudeSessionEvents: %v", err)
			}
			convRequireValid(t, drafts)
			call := convFindEvent(drafts, EventToolCall)
			result := convFindEvent(drafts, EventToolResult)
			if call == nil || result == nil {
				t.Fatalf("expected tool call and result, got %v", eventTypes(draftEvents(drafts)))
			}
			if call.GetCallId() != result.GetCallId() || call.GetCallId() != "toolu_9" {
				t.Fatalf("call/result ids do not pair: %q / %q", call.GetCallId(), result.GetCallId())
			}
			if !result.GetBody().GetToolResult().GetIsError() {
				t.Fatal("failed tool must set is_error")
			}
		})
	}
}

// TestClaudeSessionEventsTimestampFallback keeps ts positive when an item has
// no createdAt: the converter context fallback must be used.
func TestClaudeSessionEventsTimestampFallback(t *testing.T) {
	session := &ParsedSession{
		SessionID: "claude-session-3", HarnessKind: "claude", UpdatedAtMS: 987654,
		Items: []ParsedItem{
			{ItemID: "tool:toolu_3", Kind: "tool_call", Ordinal: 1, PayloadJSON: []byte(`{
				"toolName":"Bash","callId":"toolu_3","status":"running","input":{"command":"pwd"}}`)},
		},
	}
	drafts, err := claudeSessionEvents(session, converterContext{FallbackTS: 987654})
	if err != nil {
		t.Fatalf("claudeSessionEvents: %v", err)
	}
	if len(drafts) == 0 {
		t.Fatal("expected events")
	}
	for _, draft := range drafts {
		if draft.Event.GetTsUnixMs() != 987654 {
			t.Fatalf("event %s ts = %d, want fallback 987654", draft.Event.GetType(), draft.Event.GetTsUnixMs())
		}
	}
	if convFindEvent(drafts, EventToolResult) != nil {
		t.Fatal("running tool call must not emit a result")
	}
}

// TestClaudeSessionEventsRunningTailKeepsTurnOpen guards the live-tail rule.
func TestClaudeSessionEventsRunningTailKeepsTurnOpen(t *testing.T) {
	session := &ParsedSession{
		SessionID: "claude-session-4", HarnessKind: "claude", UpdatedAtMS: 100,
		Items: []ParsedItem{
			{ItemID: "u", Kind: "message", Ordinal: 1, PayloadJSON: []byte(`{"role":"user","createdAt":"2026-11-08T10:00:00Z","blocks":[{"type":"text","text":"hi"}]}`)},
			{ItemID: "a", Kind: "message", Ordinal: 2, PayloadJSON: []byte(`{"role":"assistant","createdAt":"2026-11-08T10:00:01Z","blocks":[{"type":"text","text":"partial"}]}`)},
		},
	}
	drafts, err := claudeSessionEvents(session, converterContext{Running: true, FallbackTS: 100})
	if err != nil {
		t.Fatalf("claudeSessionEvents: %v", err)
	}
	convRequireValid(t, drafts)
	for _, draft := range drafts {
		if draft.Event.GetType() == EventTurnEnd || draft.Event.GetType() == EventStepEnd {
			t.Fatalf("running session must not close its trailing turn: %s", draft.Event.GetType())
		}
	}
	if convFindEvent(drafts, EventAssistantMessage) == nil {
		t.Fatal("running turn must still settle its partial assistant content")
	}
}

// TestClaudeSessionEventsImagesAndUnknowns covers user images (local asset
// registration) plus native raw/unknown items that must not be lost.
func TestClaudeSessionEventsImagesAndUnknowns(t *testing.T) {
	session := &ParsedSession{
		SessionID: "claude-session-5", HarnessKind: "claude", UpdatedAtMS: 5000,
		Items: []ParsedItem{
			{ItemID: "claude_u-1", Kind: "message", Ordinal: 1, PayloadJSON: []byte(`{
				"role":"user","createdAt":"2026-11-08T10:00:00Z",
				"blocks":[
					{"type":"text","text":"look at this"},
					{"type":"image","path":"/tmp/claude-assets/shot.png","name":"shot.png","mime":"image/png"}
				]}`)},
			{ItemID: "claude_a-1", Kind: "message", Ordinal: 2, PayloadJSON: []byte(`{
				"role":"assistant","createdAt":"2026-11-08T10:00:01Z",
				"blocks":[{"type":"text","text":"I see it"}]}`)},
			{ItemID: "claude_raw-1", Kind: "raw", Ordinal: 3, PayloadJSON: []byte(`{
				"type":"system","subtype":"init","raw":{"cwd":"/tmp/claude-project"}}`)},
			{ItemID: "claude_plan-1", Kind: "plan", Ordinal: 4, PayloadJSON: []byte(`{"steps":["a","b"]}`)},
		},
	}
	drafts, err := claudeSessionEvents(session, converterContext{FallbackTS: 5000})
	if err != nil {
		t.Fatalf("claudeSessionEvents: %v", err)
	}
	convRequireValid(t, drafts)

	// The user image must register its local path for upload.
	assetDraft := convFindDraftWithAssets(drafts)
	if assetDraft == nil || assetDraft.Event.GetType() != EventUserMessage {
		t.Fatalf("user image local asset not registered: %#v", assetDraft)
	}
	if path := assetDraft.LocalAssets[1]; path != "/tmp/claude-assets/shot.png" {
		t.Fatalf("image local asset path = %q", path)
	}

	// Native raw/unknown items must survive as ignorable unknowns.
	nativeTypes := map[string]bool{}
	for _, draft := range drafts {
		if draft.Event.GetType() != EventUnknownNative {
			continue
		}
		if !draft.Event.GetIgnorable() {
			t.Fatal("unknown_native event must be ignorable")
		}
		nativeTypes[draft.Event.GetBody().GetUnknownNative().GetNativeType()] = true
	}
	for _, want := range []string{"system", "plan"} {
		if !nativeTypes[want] {
			t.Fatalf("unknown native type %q lost (got %v)", want, nativeTypes)
		}
	}
}

// TestClaudeSessionEventsStableIDsAcrossEarlierTurn inserts an earlier
// user+assistant turn and shifts the later item ordinals. Every later event
// id must stay identical while the turn index and ordinals still advance.
func TestClaudeSessionEventsStableIDsAcrossEarlierTurn(t *testing.T) {
	const (
		sessionID = "claude-session-stable"
		harness   = "claude"
	)
	laterItems := func(base int) []ParsedItem {
		return []ParsedItem{
			{ItemID: "claude_u-late", Kind: "message", Ordinal: base, PayloadJSON: []byte(`{
				"role":"user","createdAt":"2026-11-08T10:01:00Z","messageId":"msg-user-late",
				"blocks":[{"type":"text","text":"second question"}]}`)},
			{ItemID: "claude_r-late", Kind: "reasoning", Ordinal: base + 1, PayloadJSON: []byte(`{
				"text":"thinking","summary":true,"createdAt":"2026-11-08T10:01:01Z","messageId":"msg-late"}`)},
			{ItemID: "claude_a-late_text_0", Kind: "message", Ordinal: base + 2, PayloadJSON: []byte(`{
				"role":"assistant","createdAt":"2026-11-08T10:01:02Z","messageId":"msg-late",
				"blocks":[{"type":"text","text":"second answer"}]}`)},
			{ItemID: "tool:toolu_late", Kind: "tool_call", Ordinal: base + 3, PayloadJSON: []byte(`{
				"toolName":"Bash","callId":"toolu_late","status":"completed","messageId":"msg-late",
				"input":{"command":"ls"},"output":"ok","isError":false}`)},
			{ItemID: "claude_raw-late", Kind: "raw", Ordinal: base + 4, PayloadJSON: []byte(`{
				"type":"system","subtype":"late","raw":{"cwd":"/tmp/late"}}`)},
		}
	}
	baseSession := &ParsedSession{
		SessionID: sessionID, HarnessKind: harness, UpdatedAtMS: 5000,
		Items: laterItems(10),
	}
	shifted := []ParsedItem{
		{ItemID: "claude_u-early", Kind: "message", Ordinal: 1, PayloadJSON: []byte(`{
			"role":"user","createdAt":"2026-11-08T10:00:00Z",
			"blocks":[{"type":"text","text":"first question"}]}`)},
		{ItemID: "claude_a-early_text_0", Kind: "message", Ordinal: 2, PayloadJSON: []byte(`{
			"role":"assistant","createdAt":"2026-11-08T10:00:01Z","messageId":"msg-early",
			"blocks":[{"type":"text","text":"first answer"}]}`)},
	}
	shiftedSession := &ParsedSession{
		SessionID: sessionID, HarnessKind: harness, UpdatedAtMS: 5000,
		Items: append(shifted, laterItems(30)...),
	}
	baseDrafts, err := claudeSessionEvents(baseSession, converterContext{FallbackTS: 5000})
	if err != nil {
		t.Fatalf("claudeSessionEvents(base): %v", err)
	}
	shiftedDrafts, err := claudeSessionEvents(shiftedSession, converterContext{FallbackTS: 5000})
	if err != nil {
		t.Fatalf("claudeSessionEvents(shifted): %v", err)
	}
	convRequireValid(t, baseDrafts)
	convRequireValid(t, shiftedDrafts)
	if len(shiftedDrafts) <= len(baseDrafts) {
		t.Fatalf("shifted drafts = %d, want more than base %d", len(shiftedDrafts), len(baseDrafts))
	}
	compareEventIdentity(t, "claude later turn", draftEvents(baseDrafts), draftEvents(shiftedDrafts[len(shiftedDrafts)-len(baseDrafts):]))

	// The later turn's native keys anchor the ids explicitly.
	user := convFindEvent(baseDrafts, EventUserMessage)
	if got, want := user.GetEventId(), nativeEventID(harness, sessionID, "user:claude_u-late"); got != want {
		t.Fatalf("user event id = %q, want %q", got, want)
	}
	turn := convFindEvent(baseDrafts, EventTurnStart)
	if got, want := turn.GetTurnId(), nativeTurnID(harness, sessionID, "claude_turn:claude_u-late"); got != want {
		t.Fatalf("turn id = %q, want %q", got, want)
	}
	stepStart := convFindEvent(baseDrafts, EventStepStart)
	if got, want := stepStart.GetStepId(), nativeStepID(harness, sessionID, "claude_turn:claude_u-late:claude_msg:msg-late"); got != want {
		t.Fatalf("step id = %q, want %q", got, want)
	}
	var unknown *waystationv2.ConversationEvent
	for _, draft := range baseDrafts {
		if draft.Event.GetType() == EventUnknownNative {
			unknown = draft.Event
		}
	}
	if unknown == nil {
		t.Fatal("raw item did not become an unknown_native event")
	}
	if got, want := unknown.GetEventId(), nativeEventID(harness, sessionID, "unknown:claude_raw-late"); got != want {
		t.Fatalf("raw unknown event id = %q, want %q", got, want)
	}

	// Turn index and source ordinals still advance with the inserted turn.
	if got := turn.GetBody().GetTurnStart().GetTurnIndex(); got != 1 {
		t.Fatalf("base turn index = %d, want 1", got)
	}
	shiftedTurns := draftsOfType(shiftedDrafts, EventTurnStart)
	if len(shiftedTurns) != 2 {
		t.Fatalf("shifted turn starts = %d, want 2", len(shiftedTurns))
	}
	if got := shiftedTurns[1].GetBody().GetTurnStart().GetTurnIndex(); got != 2 {
		t.Fatalf("shifted later turn index = %d, want 2", got)
	}
	shiftedUsers := draftsOfType(shiftedDrafts, EventUserMessage)
	if baseUser, shiftedUser := user.GetSourceOrdinal(), shiftedUsers[len(shiftedUsers)-1].GetSourceOrdinal(); baseUser == shiftedUser {
		t.Fatalf("source ordinal did not advance: %q", baseUser)
	}
}

// TestClaudeSessionEventsMessageStepKeyGrouping keeps reasoning, text and tool
// rows of one message.id in a single step; a new message.id starts a new step.
func TestClaudeSessionEventsMessageStepKeyGrouping(t *testing.T) {
	const (
		sessionID = "claude-session-steps"
		harness   = "claude"
	)
	session := &ParsedSession{
		SessionID: sessionID, HarnessKind: harness, UpdatedAtMS: 5000,
		Items: []ParsedItem{
			{ItemID: "claude_u-1", Kind: "message", Ordinal: 1, PayloadJSON: []byte(`{
				"role":"user","createdAt":"2026-11-08T10:00:00Z","messageId":"msg-user",
				"blocks":[{"type":"text","text":"go"}]}`)},
			{ItemID: "claude_r-1_thinking_0", Kind: "reasoning", Ordinal: 2, PayloadJSON: []byte(`{
				"text":"plan","summary":true,"createdAt":"2026-11-08T10:00:01Z","messageId":"msg-1"}`)},
			{ItemID: "claude_a-1_text_0", Kind: "message", Ordinal: 3, PayloadJSON: []byte(`{
				"role":"assistant","createdAt":"2026-11-08T10:00:02Z","messageId":"msg-1",
				"blocks":[{"type":"text","text":"working"}]}`)},
			{ItemID: "tool:toolu_1", Kind: "tool_call", Ordinal: 4, PayloadJSON: []byte(`{
				"toolName":"Bash","callId":"toolu_1","status":"completed","messageId":"msg-1",
				"input":{"command":"ls"},"output":"ok","isError":false}`)},
			{ItemID: "claude_a-2_text_0", Kind: "message", Ordinal: 5, PayloadJSON: []byte(`{
				"role":"assistant","createdAt":"2026-11-08T10:00:03Z","messageId":"msg-2",
				"blocks":[{"type":"text","text":"done"}]}`)},
		},
	}
	drafts, err := claudeSessionEvents(session, converterContext{FallbackTS: 5000})
	if err != nil {
		t.Fatalf("claudeSessionEvents: %v", err)
	}
	convRequireValid(t, drafts)
	got := eventTypes(draftEvents(drafts))
	want := []string{
		EventTurnStart, EventUserMessage,
		EventStepStart, EventAssistantMessage, EventToolCall, EventToolResult, EventStepEnd,
		EventStepStart, EventAssistantMessage, EventStepEnd,
		EventTurnEnd,
	}
	if len(got) != len(want) {
		t.Fatalf("event types = %v, want %v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("event[%d] = %q, want %q (all: %v)", index, got[index], want[index], got)
		}
	}
	stepStarts := draftsOfType(drafts, EventStepStart)
	firstStepID := nativeStepID(harness, sessionID, "claude_turn:claude_u-1:claude_msg:msg-1")
	secondStepID := nativeStepID(harness, sessionID, "claude_turn:claude_u-1:claude_msg:msg-2")
	if len(stepStarts) != 2 || stepStarts[0].GetStepId() != firstStepID || stepStarts[1].GetStepId() != secondStepID {
		t.Fatalf("step starts = %v, want %q then %q", stepStarts, firstStepID, secondStepID)
	}
	settlements := draftsOfType(drafts, EventAssistantMessage)
	if len(settlements) != 2 {
		t.Fatalf("assistant settlements = %d, want 2", len(settlements))
	}
	if settlements[0].GetStepId() != firstStepID || settlements[1].GetStepId() != secondStepID {
		t.Fatalf("settlement step ids = %q, %q; want %q, %q",
			settlements[0].GetStepId(), settlements[1].GetStepId(), firstStepID, secondStepID)
	}
	if blocks := settlements[0].GetBody().GetAssistantMessage().GetContent(); len(blocks) != 2 ||
		blocks[0].GetReasoning() == nil || blocks[1].GetText().GetText() != "working" {
		t.Fatalf("first settlement content = %v, want reasoning + text", blocks)
	}
	call := convFindEvent(drafts, EventToolCall)
	result := convFindEvent(drafts, EventToolResult)
	if call.GetStepId() != firstStepID || result.GetStepId() != firstStepID {
		t.Fatalf("tool step ids = %q / %q, want %q", call.GetStepId(), result.GetStepId(), firstStepID)
	}
}
