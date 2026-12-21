package internal

import (
	"strings"
	"testing"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// convRequireEventTypes asserts the exact canonical event type sequence.
func convRequireEventTypes(t *testing.T, drafts []*EventDraft, want []string) {
	t.Helper()
	got := eventTypes(draftEvents(drafts))
	if len(got) != len(want) {
		t.Fatalf("event types = %v, want %v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("event[%d] = %q, want %q (all: %v)", index, got[index], want[index], got)
		}
	}
}

// convFindEvent returns the first event of one type.
func convFindEvent(drafts []*EventDraft, eventType string) *waystationv2.ConversationEvent {
	for _, draft := range drafts {
		if draft != nil && draft.Event.GetType() == eventType {
			return draft.Event
		}
	}
	return nil
}

// convRequireValid validates every produced draft before a wire write.
func convRequireValid(t *testing.T, drafts []*EventDraft) {
	t.Helper()
	for _, draft := range drafts {
		if draft == nil || draft.Event == nil {
			t.Fatalf("converter produced a nil draft")
		}
		if err := ValidateEvent(draft.Event); err != nil {
			t.Fatalf("event %s invalid: %v", draft.Event.GetType(), err)
		}
	}
}

// TestCodexSessionEventsSequence covers the Codex parsed-item dialect: user and
// assistant messages, and a terminal tool call must become the canonical event
// grammar, and a rescan must produce identical event ids.
func TestCodexSessionEventsSequence(t *testing.T) {
	session := &ParsedSession{
		SessionID: "codex-session-1", HarnessKind: "codex", UpdatedAtMS: 5000,
		Items: []ParsedItem{
			{ItemID: "codex_u1", Kind: "message", Ordinal: 1, PayloadJSON: []byte(`{
				"role":"user","createdAt":"2026-11-01T10:00:00Z",
				"blocks":[{"type":"text","text":"inspect the build"}]}`)},
			{ItemID: "codex_a1", Kind: "message", Ordinal: 2, PayloadJSON: []byte(`{
				"role":"assistant","createdAt":"2026-11-01T10:00:02Z",
				"blocks":[{"type":"text","text":"running the tests"}]}`)},
			{ItemID: "codex_c1", Kind: "tool_call", Ordinal: 3, PayloadJSON: []byte(`{
				"toolName":"shell","callId":"call-1","status":"completed",
				"input":{"command":["go","test","./..."]},"output":"ok\n","exitCode":0}`)},
		},
	}
	drafts, err := codexSessionEvents(session, converterContext{FallbackTS: 5000})
	if err != nil {
		t.Fatalf("codexSessionEvents: %v", err)
	}
	convRequireEventTypes(t, drafts, []string{
		EventTurnStart, EventUserMessage, EventStepStart, EventAssistantMessage,
		EventToolCall, EventToolResult, EventStepEnd, EventTurnEnd,
	})
	convRequireValid(t, drafts)

	// The native message createdAt must survive as the event timestamp.
	user := convFindEvent(drafts, EventUserMessage)
	if user.GetTsUnixMs() != 1793527200000 {
		t.Fatalf("user message ts = %d, want native createdAt", user.GetTsUnixMs())
	}
	// The call and its result must pair on the native call id.
	call := convFindEvent(drafts, EventToolCall)
	result := convFindEvent(drafts, EventToolResult)
	if call.GetCallId() != "call-1" || result.GetCallId() != "call-1" {
		t.Fatalf("call/result ids do not pair: %q / %q", call.GetCallId(), result.GetCallId())
	}
	if call.GetBody().GetToolCall().GetName() != "shell" {
		t.Fatalf("tool name = %q", call.GetBody().GetToolCall().GetName())
	}
	if !strings.Contains(call.GetBody().GetToolCall().GetArgumentsJson(), `"go"`) {
		t.Fatalf("tool arguments = %q", call.GetBody().GetToolCall().GetArgumentsJson())
	}
	if result.GetBody().GetToolResult().GetIsError() {
		t.Fatal("completed command must not be a tool error")
	}
	if text := result.GetBody().GetToolResult().GetContent()[0].GetText().GetText(); text != "ok\n" {
		t.Fatalf("tool result content = %q", text)
	}

	// Determinism: a rescan of the same native items yields the same ids.
	again, err := codexSessionEvents(session, converterContext{FallbackTS: 5000})
	if err != nil {
		t.Fatalf("codexSessionEvents (rescan): %v", err)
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

func TestCodexSteerKeepsNativeTurnAndAbortedOutcome(t *testing.T) {
	home := t.TempDir()
	const threadID = "01a1b4fe-2111-7ae3-b52f-0a08b5adc4b3"
	path := writeRolloutFile(t, home, "rollout-"+threadID+".jsonl",
		`{"timestamp":"2026-12-18T10:00:00Z","ordinal":0,"type":"session_meta","payload":{"session_id":"`+threadID+`","cwd":"/tmp"}}`,
		`{"timestamp":"2026-12-18T10:00:01Z","ordinal":1,"type":"event_msg","payload":{"type":"task_started","turn_id":"active-turn"}}`,
		`{"timestamp":"2026-12-18T10:00:02Z","ordinal":2,"type":"event_msg","payload":{"type":"item_completed","turn_id":"active-turn","item":{"type":"UserMessage","id":"first-user","content":[{"type":"text","text":"Inspect the build"}]}}}`,
		`{"timestamp":"2026-12-18T10:00:03Z","ordinal":3,"type":"event_msg","payload":{"type":"item_completed","turn_id":"active-turn","item":{"type":"AgentMessage","id":"initial-answer","content":[{"type":"text","text":"Checking the build"}]}}}`,
		`{"timestamp":"2026-12-18T10:00:04Z","ordinal":4,"type":"event_msg","payload":{"type":"item_completed","turn_id":"active-turn","item":{"type":"UserMessage","id":"steer-user","content":[{"type":"text","text":"Focus on the failing test"}]}}}`,
		`{"timestamp":"2026-12-18T10:00:05Z","ordinal":5,"type":"event_msg","payload":{"type":"item_completed","turn_id":"active-turn","item":{"type":"CommandExecution","id":"test-call","command":["go","test"],"status":"completed","aggregatedOutput":"test failed","exitCode":0}}}`,
		`{"timestamp":"2026-12-18T10:00:06Z","ordinal":6,"type":"event_msg","payload":{"type":"turn_aborted","turn_id":"active-turn","reason":"interrupted"}}`,
	)
	session, err := ParseCodexSession("dev-1", home, path)
	if err != nil {
		t.Fatal(err)
	}
	drafts, err := codexSessionEvents(session, converterContext{FallbackTS: session.UpdatedAtMS})
	if err != nil {
		t.Fatal(err)
	}
	convRequireEventTypes(t, drafts, []string{
		EventTurnStart, EventUserMessage, EventStepStart, EventAssistantMessage, EventStepEnd,
		EventUserMessage, EventStepStart, EventToolCall, EventToolResult, EventStepEnd, EventTurnEnd,
	})
	convRequireValid(t, drafts)
	turnID := nativeTurnID("codex", session.SessionID, "active-turn")
	for _, draft := range drafts {
		if got := draft.Event.GetTurnId(); got != turnID {
			t.Fatalf("%s belongs to turn %q, want native turn %q", draft.Event.GetType(), got, turnID)
		}
	}
	if end := convFindEvent(drafts, EventTurnEnd).GetBody().GetTurnEnd(); end.GetReason() != TurnReasonAborted {
		t.Fatalf("turn end = %q, want aborted", end.GetReason())
	}
}

// TestCodexSessionEventsFailedTool covers the failed-command flag: a non-zero
// exit code is a tool error even when the native status word says completed.
func TestCodexSessionEventsFailedTool(t *testing.T) {
	session := &ParsedSession{
		SessionID: "codex-session-2", HarnessKind: "codex", UpdatedAtMS: 9000,
		Items: []ParsedItem{
			{ItemID: "u", Kind: "message", Ordinal: 1, PayloadJSON: []byte(`{"role":"user","blocks":[{"type":"text","text":"run it"}]}`)},
			{ItemID: "c", Kind: "tool_call", Ordinal: 2, PayloadJSON: []byte(`{
				"toolName":"shell","callId":"call-2","status":"completed",
				"input":{"command":["false"]},"output":"boom\n","exitCode":1}`)},
		},
	}
	drafts, err := codexSessionEvents(session, converterContext{FallbackTS: 9000})
	if err != nil {
		t.Fatalf("codexSessionEvents: %v", err)
	}
	convRequireValid(t, drafts)
	call := convFindEvent(drafts, EventToolCall)
	result := convFindEvent(drafts, EventToolResult)
	if result == nil || call == nil {
		t.Fatalf("expected tool call and result, got %v", eventTypes(draftEvents(drafts)))
	}
	if call.GetCallId() != result.GetCallId() {
		t.Fatalf("call/result ids do not pair: %q / %q", call.GetCallId(), result.GetCallId())
	}
	if !result.GetBody().GetToolResult().GetIsError() {
		t.Fatal("non-zero exit code must set is_error")
	}
	if result.GetBody().GetToolResult().GetError() == nil {
		t.Fatal("tool error must carry a typed error")
	}
}

// TestCodexSessionEventsTimestampFallback keeps ts positive when the native
// item carries no createdAt: the converter context fallback must be used.
func TestCodexSessionEventsTimestampFallback(t *testing.T) {
	session := &ParsedSession{
		SessionID: "codex-session-3", HarnessKind: "codex", UpdatedAtMS: 987654,
		Items: []ParsedItem{
			{ItemID: "c", Kind: "tool_call", Ordinal: 1, PayloadJSON: []byte(`{
				"toolName":"shell","callId":"call-3","status":"running","input":{"command":["ls"]}}`)},
		},
	}
	drafts, err := codexSessionEvents(session, converterContext{FallbackTS: 987654})
	if err != nil {
		t.Fatalf("codexSessionEvents: %v", err)
	}
	if len(drafts) == 0 {
		t.Fatal("expected events")
	}
	for _, draft := range drafts {
		if draft.Event.GetTsUnixMs() != 987654 {
			t.Fatalf("event %s ts = %d, want fallback 987654", draft.Event.GetType(), draft.Event.GetTsUnixMs())
		}
	}
	// A running tool call has no result yet.
	if convFindEvent(drafts, EventToolResult) != nil {
		t.Fatal("running tool call must not emit a result")
	}
}

// TestCodexSessionEventsRunningTailKeepsTurnOpen guards the live-tail rule.
func TestCodexSessionEventsRunningTailKeepsTurnOpen(t *testing.T) {
	session := &ParsedSession{
		SessionID: "codex-session-4", HarnessKind: "codex", UpdatedAtMS: 100,
		Items: []ParsedItem{
			{ItemID: "u", Kind: "message", Ordinal: 1, PayloadJSON: []byte(`{"role":"user","createdAt":"2026-11-01T10:00:00Z","blocks":[{"type":"text","text":"hi"}]}`)},
			{ItemID: "a", Kind: "message", Ordinal: 2, PayloadJSON: []byte(`{"role":"assistant","createdAt":"2026-11-01T10:00:01Z","blocks":[{"type":"text","text":"partial"}]}`)},
		},
	}
	drafts, err := codexSessionEvents(session, converterContext{Running: true, FallbackTS: 100})
	if err != nil {
		t.Fatalf("codexSessionEvents: %v", err)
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

// TestCodexSessionEventsDiffAndUnknowns preserves native items with no direct
// canonical shape: a diff becomes readable assistant text, status/plan/raw
// records become ignorable unknown_native events, and images keep their local
// asset path.
func TestCodexSessionEventsDiffAndUnknowns(t *testing.T) {
	session := &ParsedSession{
		SessionID: "codex-session-5", HarnessKind: "codex", UpdatedAtMS: 5000,
		Items: []ParsedItem{
			{ItemID: "u", Kind: "message", Ordinal: 1, PayloadJSON: []byte(`{"role":"user","createdAt":"2026-11-01T10:00:00Z","blocks":[{"type":"text","text":"patch it"}]}`)},
			{ItemID: "d", Kind: "diff", Ordinal: 2, PayloadJSON: []byte(`{
				"toolName":"apply_patch","status":"completed",
				"changes":[{"path":"main.go","kind":{"type":"update"},"diff":"@@ -1 +1 @@\n-old\n+new"}],
				"stdout":"","stderr":""}`)},
			{ItemID: "s", Kind: "status", Ordinal: 3, PayloadJSON: []byte(`{"status":"compacted","text":"Context compacted"}`)},
			{ItemID: "r", Kind: "raw", Ordinal: 4, PayloadJSON: []byte(`{"type":"web_search","raw":{"query":"x"}}`)},
			{ItemID: "g", Kind: "image", Ordinal: 5, PayloadJSON: []byte(`{"path":"/tmp/generated.png","name":"generated.png"}`)},
			{ItemID: "p", Kind: "plan", Ordinal: 6, PayloadJSON: []byte(`{"steps":["a","b"]}`)},
		},
	}
	drafts, err := codexSessionEvents(session, converterContext{FallbackTS: 5000})
	if err != nil {
		t.Fatalf("codexSessionEvents: %v", err)
	}
	convRequireValid(t, drafts)

	// The diff and image must land in the assistant settlement as readable text.
	settlement := convFindEvent(drafts, EventAssistantMessage)
	if settlement == nil {
		t.Fatalf("expected assistant settlement, got %v", eventTypes(draftEvents(drafts)))
	}
	var texts []string
	for _, block := range settlement.GetBody().GetAssistantMessage().GetContent() {
		if text := block.GetText().GetText(); text != "" {
			texts = append(texts, text)
		}
	}
	joined := strings.Join(texts, "\n")
	if !strings.Contains(joined, "```diff") || !strings.Contains(joined, "main.go") {
		t.Fatalf("diff not rendered as readable text: %q", joined)
	}
	if !strings.Contains(joined, "generated.png") {
		t.Fatalf("image placeholder missing: %q", joined)
	}
	assetDraft := convFindDraftWithAssets(drafts)
	if assetDraft == nil {
		t.Fatal("generated image local asset not registered")
	}
	found := false
	for _, path := range assetDraft.LocalAssets {
		if path == "/tmp/generated.png" {
			found = true
		}
	}
	if !found {
		t.Fatalf("image local asset path missing: %#v", assetDraft.LocalAssets)
	}

	// Native items with no canonical shape must survive as ignorable unknowns.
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
	for _, want := range []string{"status", "web_search", "plan"} {
		if !nativeTypes[want] {
			t.Fatalf("unknown native type %q lost (got %v)", want, nativeTypes)
		}
	}
}

// convFindDraftWithAssets returns the first draft that carries local image
// paths for upload.
func convFindDraftWithAssets(drafts []*EventDraft) *EventDraft {
	for _, draft := range drafts {
		if draft != nil && len(draft.LocalAssets) > 0 {
			return draft
		}
	}
	return nil
}
