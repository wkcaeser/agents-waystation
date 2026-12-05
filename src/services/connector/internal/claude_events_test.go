package internal

import (
	"strings"
	"testing"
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
