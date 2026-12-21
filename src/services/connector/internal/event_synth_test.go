package internal

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func synthTextItem(ts int64, ordinal, text string) SynthItem {
	return SynthItem{Kind: SynthAssistantText, TS: ts, Ordinal: ordinal, Blocks: compactBlocks(textBlock(text))}
}

func synthUserItem(ts int64, ordinal, text string) SynthItem {
	return SynthItem{Kind: SynthUser, TS: ts, Ordinal: ordinal, Blocks: compactBlocks(textBlock(text))}
}

func eventTypes(events []*waystationv2.ConversationEvent) []string {
	out := make([]string, 0, len(events))
	for _, event := range events {
		out = append(out, event.GetType())
	}
	return out
}

func draftEvents(drafts []*EventDraft) []*waystationv2.ConversationEvent {
	out := make([]*waystationv2.ConversationEvent, 0, len(drafts))
	for _, draft := range drafts {
		out = append(out, draft.Event)
	}
	return out
}

// TestBuildConversationEventsSequence locks the synthesized event grammar:
// turn/start -> user/message -> step/start -> assistant/tool -> step/end ->
// turn/end, with a tool result only when the call is terminal.
func TestBuildConversationEventsSequence(t *testing.T) {
	items := []SynthItem{
		synthUserItem(1000, stableOrdinal(1), "hello"),
		synthTextItem(1100, stableOrdinal(2), "let me check"),
		{Kind: SynthToolCall, TS: 1200, Ordinal: stableOrdinal(3), ToolCall: SynthToolCallInfo{CallID: "call-1", Name: "bash", Arguments: `{"command":"ls"}`, Status: "running"}},
	}
	drafts := BuildConversationEvents("dsh", "session-1", items, SynthOptions{FallbackTS: 1000})
	got := eventTypes(draftEvents(drafts))
	want := []string{
		EventTurnStart, EventUserMessage, EventStepStart,
		EventAssistantMessage, EventToolCall, EventStepEnd, EventTurnEnd,
	}
	if len(got) != len(want) {
		t.Fatalf("event types = %v, want %v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("event[%d] = %q, want %q (all: %v)", index, got[index], want[index], got)
		}
	}
	// The turn and assistant settlement must share deterministic ids.
	if drafts[0].Event.GetTurnId() == "" {
		t.Fatal("turn start has no turn id")
	}
	for _, draft := range drafts {
		if draft.Event.GetTsUnixMs() <= 0 {
			t.Fatalf("event %s has zero timestamp", draft.Event.GetType())
		}
		if err := ValidateEvent(draft.Event); err != nil {
			t.Fatalf("event %s invalid: %v", draft.Event.GetType(), err)
		}
	}
}

// TestBuildConversationEventsToolResult verifies call/result pairing when the
// native call carries a terminal result.
func TestBuildConversationEventsToolResult(t *testing.T) {
	items := []SynthItem{
		synthUserItem(1000, stableOrdinal(1), "run it"),
		{Kind: SynthToolCall, TS: 1100, Ordinal: stableOrdinal(2), ToolCall: SynthToolCallInfo{
			CallID: "call-9", Name: "bash", Arguments: "{}", Status: "succeeded", Output: "done",
		}},
	}
	drafts := BuildConversationEvents("dsh", "s1", items, SynthOptions{FallbackTS: 1000})
	var call, result *waystationv2.ConversationEvent
	for _, draft := range drafts {
		switch draft.Event.GetType() {
		case EventToolCall:
			call = draft.Event
		case EventToolResult:
			result = draft.Event
		}
	}
	if call == nil || result == nil {
		t.Fatalf("expected tool call and result, got %v", eventTypes(draftEvents(drafts)))
	}
	if call.GetCallId() != result.GetCallId() || call.GetCallId() != "call-9" {
		t.Fatalf("call/result ids do not pair: %q vs %q", call.GetCallId(), result.GetCallId())
	}
	if !result.GetBody().GetToolResult().GetIsError() && result.GetBody().GetToolResult().GetContent()[0].GetText().GetText() != "done" {
		t.Fatalf("unexpected tool result content: %v", result.GetBody().GetToolResult())
	}
}

// TestBuildConversationEventsRunningTail keeps the live turn open.
func TestBuildConversationEventsRunningTail(t *testing.T) {
	items := []SynthItem{
		synthUserItem(1000, stableOrdinal(1), "hello"),
		synthTextItem(1100, stableOrdinal(2), "partial answer"),
	}
	drafts := BuildConversationEvents("dsh", "s1", items, SynthOptions{Running: true, FallbackTS: 1000})
	for _, draft := range drafts {
		if draft.Event.GetType() == EventTurnEnd {
			t.Fatal("running turn must not be closed")
		}
	}
	hasSettlement := false
	for _, draft := range drafts {
		if draft.Event.GetType() == EventAssistantMessage {
			hasSettlement = true
		}
	}
	if !hasSettlement {
		t.Fatal("running turn must still settle its partial assistant content")
	}
}

// TestBuildConversationEventsDeterministic re-runs the same native items and
// expects identical identities and order.
func TestBuildConversationEventsDeterministic(t *testing.T) {
	items := []SynthItem{
		synthUserItem(1000, stableOrdinal(1), "hello"),
		synthTextItem(1100, stableOrdinal(2), "answer"),
		{Kind: SynthToolCall, TS: 1200, Ordinal: stableOrdinal(3), ToolCall: SynthToolCallInfo{CallID: "c1", Name: "bash", Status: "succeeded", Output: "ok"}},
	}
	first := BuildConversationEvents("dsh", "s1", items, SynthOptions{FallbackTS: 1000})
	second := BuildConversationEvents("dsh", "s1", items, SynthOptions{FallbackTS: 1000})
	if len(first) != len(second) {
		t.Fatalf("length mismatch: %d vs %d", len(first), len(second))
	}
	for index := range first {
		if first[index].Event.GetEventId() != second[index].Event.GetEventId() {
			t.Fatalf("event %d id mismatch: %q vs %q", index, first[index].Event.GetEventId(), second[index].Event.GetEventId())
		}
	}
}

// TestValidateEventEnvelope covers the invariant gate before a wire write.
func TestValidateEventEnvelope(t *testing.T) {
	cases := []struct {
		name  string
		event *waystationv2.ConversationEvent
	}{
		{"nil", nil},
		{"missing id", &waystationv2.ConversationEvent{Type: EventTurnStart, TsUnixMs: 1}},
		{"zero ts", &waystationv2.ConversationEvent{EventId: "e", Type: EventTurnStart}},
		{"user no rpc", &waystationv2.ConversationEvent{
			EventId: "e", Type: EventUserMessage, TsUnixMs: 1,
			Body: &waystationv2.EventBody{Event: &waystationv2.EventBody_UserMessage{UserMessage: &waystationv2.UserMessage{
				Content: []*waystationv2.ContentBlock{textBlock("hi")},
			}}},
		}},
		{"tool no call id", &waystationv2.ConversationEvent{
			EventId: "e", Type: EventToolCall, TsUnixMs: 1,
			Body: &waystationv2.EventBody{Event: &waystationv2.EventBody_ToolCall{ToolCall: &waystationv2.ToolCall{Name: "bash"}}},
		}},
		{"unknown not ignorable", &waystationv2.ConversationEvent{
			EventId: "e", Type: "custom/thing", TsUnixMs: 1,
			Body: &waystationv2.EventBody{Event: &waystationv2.EventBody_UnknownNative{UnknownNative: &waystationv2.UnknownNative{NativeType: "x"}}},
		}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if err := ValidateEvent(test.event); err == nil {
				t.Fatalf("expected validation error for %s", test.name)
			}
		})
	}

	valid := NewUserMessageEvent("dsh", "s1", "0001", []*waystationv2.ContentBlock{textBlock("hi")}, "rpc-1", "", 1000)
	if err := ValidateEvent(valid); err != nil {
		t.Fatalf("valid user event rejected: %v", err)
	}
	unknown := NewUnknownNativeEvent("dsh", "s1", "0", "system/message", "{}", stableOrdinal(0), 1000)
	if err := ValidateEvent(unknown); err != nil {
		t.Fatalf("valid unknown native event rejected: %v", err)
	}
}

// TestSettlementSharesStreamedMessageID guarantees that a live delta and the
// later scan settlement resolve to the same message id.
func TestSettlementSharesStreamedMessageID(t *testing.T) {
	items := []SynthItem{
		synthUserItem(1000, stableOrdinal(1), "hello"),
		{Kind: SynthAssistantText, TS: 1100, Ordinal: stableOrdinal(2), MessageKey: "native-msg-1", Blocks: compactBlocks(textBlock("answer"))},
	}
	drafts := BuildConversationEvents("dsh", "s1", items, SynthOptions{FallbackTS: 1000})
	var settlement *waystationv2.ConversationEvent
	for _, draft := range drafts {
		if draft.Event.GetType() == EventAssistantMessage {
			settlement = draft.Event
		}
	}
	if settlement == nil {
		t.Fatal("missing assistant settlement")
	}
	delta := NewAssistantDeltaEvent("dsh", "s1", "native-msg-1", "attempt:native-msg-1", 0,
		&waystationv2.ContentDelta{Chunk: &waystationv2.ContentDelta_Text{Text: &waystationv2.TextDelta{Text: "ans"}}},
		stableOrdinal(2), 1100)
	if settlement.GetMessageId() != delta.GetMessageId() {
		t.Fatalf("settlement message id %q != delta message id %q", settlement.GetMessageId(), delta.GetMessageId())
	}
}

// TestBuildConversationEventsInterrupted closes the trailing turn with
// reason=interrupted after a user stop.
func TestBuildConversationEventsInterrupted(t *testing.T) {
	items := []SynthItem{
		synthUserItem(1000, stableOrdinal(1), "go"),
		synthTextItem(1100, stableOrdinal(2), "partial"),
	}
	drafts := BuildConversationEvents("dsh", "s1", items, SynthOptions{Interrupted: true, FallbackTS: 1000})
	var end *waystationv2.ConversationEvent
	for _, draft := range drafts {
		if draft.Event.GetType() == EventTurnEnd {
			end = draft.Event
		}
	}
	if end == nil || end.GetBody().GetTurnEnd().GetReason() != TurnReasonAborted {
		t.Fatalf("expected interrupted turn end, got %v", end)
	}
}

// TestBuildConversationEventsSeparateAssistantMessages keeps progressive
// assistant items as distinct settled messages.
func TestBuildConversationEventsSeparateAssistantMessages(t *testing.T) {
	items := []SynthItem{
		synthUserItem(1000, stableOrdinal(1), "go"),
		{Kind: SynthAssistantText, TS: 1100, Ordinal: stableOrdinal(2), MessageKey: "m2", SeparateMessage: true, Blocks: compactBlocks(textBlock("first"))},
		{Kind: SynthAssistantText, TS: 1200, Ordinal: stableOrdinal(3), MessageKey: "m3", SeparateMessage: true, Blocks: compactBlocks(textBlock("second"))},
	}
	drafts := BuildConversationEvents("mock", "s1", items, SynthOptions{FallbackTS: 1000})
	settlements := 0
	for _, draft := range drafts {
		if draft.Event.GetType() == EventAssistantMessage {
			settlements++
		}
	}
	if settlements != 2 {
		t.Fatalf("expected 2 separate settlements, got %d", settlements)
	}
}

// TestBuildConversationEventsSplitsOversizedContent keeps every frame under the
// wire budget instead of dropping a giant native item.
func TestBuildConversationEventsSplitsOversizedContent(t *testing.T) {
	huge := strings.Repeat("x", 300*1024)
	items := []SynthItem{
		synthUserItem(1000, stableOrdinal(1), huge),
		synthTextItem(1100, stableOrdinal(2), huge),
		{Kind: SynthToolCall, TS: 1200, Ordinal: stableOrdinal(3), ToolCall: SynthToolCallInfo{
			CallID: "call-big", Name: "bash", Status: "succeeded", Output: huge,
		}},
	}
	drafts := BuildConversationEvents("dsh", "s1", items, SynthOptions{FallbackTS: 1000})
	userEvents, assistantEvents, resultEvents := 0, 0, 0
	for _, draft := range drafts {
		if err := ValidateEvent(draft.Event); err != nil {
			t.Fatalf("event %s invalid after splitting: %v", draft.Event.GetType(), err)
		}
		switch draft.Event.GetType() {
		case EventUserMessage:
			userEvents++
		case EventAssistantMessage:
			assistantEvents++
		case EventToolResult:
			resultEvents++
			if length := len(synthEventText(draft.Event)); length > conversationEventSplitText+64 {
				t.Fatalf("tool result not bounded: %d bytes", length)
			}
		}
	}
	if userEvents < 2 {
		t.Fatalf("oversized user message not split: %d events", userEvents)
	}
	if assistantEvents < 2 {
		t.Fatalf("oversized assistant message not split: %d events", assistantEvents)
	}
	if resultEvents != 1 {
		t.Fatalf("tool result count = %d, want 1", resultEvents)
	}
}

// TestBuildConversationEventsStableNativeKeys inserts an earlier turn with a
// stable TurnKey and shifted ordinals. The later turn's event ids must not
// change, while the positional turn index and source ordinals still advance.
func TestBuildConversationEventsStableNativeKeys(t *testing.T) {
	laterItems := func(base int64) []SynthItem {
		return []SynthItem{
			{
				Kind: SynthUser, TS: base + 1000, Ordinal: stableOrdinal(base),
				TurnKey: "claude_turn:u-b", NativeIdentity: "u-b",
				Blocks: compactBlocks(textBlock("second question")),
			},
			{
				Kind: SynthAssistantReasoning, TS: base + 1100, Ordinal: stableOrdinal(base + 1),
				StepKey: "claude_msg:m-b", MessageKey: "r-b",
				Blocks: compactBlocks(reasoningBlock("thinking", true)),
			},
			{
				Kind: SynthAssistantText, TS: base + 1200, Ordinal: stableOrdinal(base + 2),
				StepKey: "claude_msg:m-b", MessageKey: "t-b",
				Blocks: compactBlocks(textBlock("second answer")),
			},
			{
				Kind: SynthToolCall, TS: base + 1300, Ordinal: stableOrdinal(base + 3),
				StepKey:  "claude_msg:m-b",
				ToolCall: SynthToolCallInfo{CallID: "call-b", Name: "bash", Status: "succeeded", Output: "ok"},
			},
			{
				Kind: SynthUnknown, TS: base + 1400, Ordinal: stableOrdinal(base + 4),
				NativeIdentity: "raw-b", NativeType: "system", RawJSON: `{"kind":"init"}`,
			},
		}
	}
	const sessionID = "stable-session"
	baseDrafts := BuildConversationEvents("claude", sessionID, laterItems(10), SynthOptions{FallbackTS: 1000})
	earlier := []SynthItem{
		{
			Kind: SynthUser, TS: 1000, Ordinal: stableOrdinal(1),
			TurnKey: "claude_turn:u-a", NativeIdentity: "u-a",
			Blocks: compactBlocks(textBlock("first question")),
		},
		{
			Kind: SynthAssistantText, TS: 1100, Ordinal: stableOrdinal(2),
			StepKey: "claude_msg:m-a", MessageKey: "t-a",
			Blocks: compactBlocks(textBlock("first answer")),
		},
	}
	shiftedDrafts := BuildConversationEvents("claude", sessionID, append(earlier, laterItems(30)...), SynthOptions{FallbackTS: 1000})
	if len(shiftedDrafts) <= len(baseDrafts) {
		t.Fatalf("shifted drafts = %d, want more than base %d", len(shiftedDrafts), len(baseDrafts))
	}
	laterDrafts := shiftedDrafts[len(shiftedDrafts)-len(baseDrafts):]
	compareEventIdentity(t, "later turn event", draftEvents(baseDrafts), draftEvents(laterDrafts))

	// Numeric indexes and source ordinals still reflect the extra earlier turn.
	baseTurn := convFindEvent(baseDrafts, EventTurnStart)
	shiftedTurns := draftsOfType(shiftedDrafts, EventTurnStart)
	if len(shiftedTurns) != 2 {
		t.Fatalf("turn starts = %d, want 2", len(shiftedTurns))
	}
	shiftedTurn := shiftedTurns[1]
	if got := baseTurn.GetBody().GetTurnStart().GetTurnIndex(); got != 1 {
		t.Fatalf("base turn index = %d, want 1", got)
	}
	if got := shiftedTurn.GetBody().GetTurnStart().GetTurnIndex(); got != 2 {
		t.Fatalf("shifted later turn index = %d, want 2", got)
	}
	baseUser := convFindEvent(baseDrafts, EventUserMessage)
	shiftedUsers := draftsOfType(shiftedDrafts, EventUserMessage)
	shiftedUser := shiftedUsers[len(shiftedUsers)-1]
	if baseUser.GetSourceOrdinal() == shiftedUser.GetSourceOrdinal() {
		t.Fatalf("source ordinal did not advance: %q", baseUser.GetSourceOrdinal())
	}
}

// TestBuildConversationEventsNativeStepKeyGrouping locks native StepKey
// grouping: one message id shares a step across reasoning/text/tool, while a
// different id closes the step and starts the next one.
func TestBuildConversationEventsNativeStepKeyGrouping(t *testing.T) {
	items := []SynthItem{
		{
			Kind: SynthUser, TS: 1000, Ordinal: stableOrdinal(1),
			TurnKey: "claude_turn:u-1", NativeIdentity: "u-1",
			Blocks: compactBlocks(textBlock("go")),
		},
		{
			Kind: SynthAssistantReasoning, TS: 1100, Ordinal: stableOrdinal(2),
			StepKey: "claude_msg:m1", MessageKey: "r1",
			Blocks: compactBlocks(reasoningBlock("plan", true)),
		},
		{
			Kind: SynthAssistantText, TS: 1200, Ordinal: stableOrdinal(3),
			StepKey: "claude_msg:m1", MessageKey: "t1",
			Blocks: compactBlocks(textBlock("working")),
		},
		{
			Kind: SynthToolCall, TS: 1300, Ordinal: stableOrdinal(4),
			StepKey:  "claude_msg:m1",
			ToolCall: SynthToolCallInfo{CallID: "call-1", Name: "bash", Status: "succeeded", Output: "ok"},
		},
		{
			Kind: SynthAssistantText, TS: 1400, Ordinal: stableOrdinal(5),
			StepKey: "claude_msg:m2", MessageKey: "t2",
			Blocks: compactBlocks(textBlock("done")),
		},
	}
	const (
		harnessKind = "claude"
		sessionID   = "step-session"
	)
	drafts := BuildConversationEvents(harnessKind, sessionID, items, SynthOptions{FallbackTS: 1000})
	gotTypes := eventTypes(draftEvents(drafts))
	wantTypes := []string{
		EventTurnStart, EventUserMessage,
		EventStepStart, EventAssistantMessage, EventToolCall, EventToolResult, EventStepEnd,
		EventStepStart, EventAssistantMessage, EventStepEnd,
		EventTurnEnd,
	}
	if len(gotTypes) != len(wantTypes) {
		t.Fatalf("event types = %v, want %v", gotTypes, wantTypes)
	}
	for index := range wantTypes {
		if gotTypes[index] != wantTypes[index] {
			t.Fatalf("event[%d] = %q, want %q (all: %v)", index, gotTypes[index], wantTypes[index], gotTypes)
		}
	}
	stepStarts := draftsOfType(drafts, EventStepStart)
	if len(stepStarts) != 2 {
		t.Fatalf("step starts = %d, want 2", len(stepStarts))
	}
	firstStepID := nativeStepID(harnessKind, sessionID, "claude_turn:u-1:claude_msg:m1")
	secondStepID := nativeStepID(harnessKind, sessionID, "claude_turn:u-1:claude_msg:m2")
	if stepStarts[0].GetStepId() != firstStepID || stepStarts[1].GetStepId() != secondStepID {
		t.Fatalf("step ids = %q, %q; want %q, %q", stepStarts[0].GetStepId(), stepStarts[1].GetStepId(), firstStepID, secondStepID)
	}
	if stepStarts[0].GetBody().GetStepStart().GetStepIndex() != 1 || stepStarts[1].GetBody().GetStepStart().GetStepIndex() != 2 {
		t.Fatalf("step indexes = %v, %v; want 1, 2",
			stepStarts[0].GetBody().GetStepStart().GetStepIndex(), stepStarts[1].GetBody().GetStepStart().GetStepIndex())
	}
	settlements := draftsOfType(drafts, EventAssistantMessage)
	if len(settlements) != 2 {
		t.Fatalf("assistant settlements = %d, want 2", len(settlements))
	}
	firstBlocks := settlements[0].GetBody().GetAssistantMessage().GetContent()
	if len(firstBlocks) != 2 || firstBlocks[0].GetReasoning() == nil || firstBlocks[1].GetText().GetText() != "working" {
		t.Fatalf("first settlement content = %v, want reasoning + text", firstBlocks)
	}
	if settlements[0].GetStepId() != firstStepID || settlements[1].GetStepId() != secondStepID {
		t.Fatalf("settlement step ids = %q, %q; want %q, %q",
			settlements[0].GetStepId(), settlements[1].GetStepId(), firstStepID, secondStepID)
	}
	call := convFindEvent(drafts, EventToolCall)
	result := convFindEvent(drafts, EventToolResult)
	if call.GetStepId() != firstStepID || result.GetStepId() != firstStepID {
		t.Fatalf("tool step ids = %q / %q, want %q", call.GetStepId(), result.GetStepId(), firstStepID)
	}
	if settlements[0].GetMessageId() != nativeMessageID(harnessKind, sessionID, "t1") {
		t.Fatalf("first settlement message id = %q", settlements[0].GetMessageId())
	}
	if settlements[1].GetMessageId() != nativeMessageID(harnessKind, sessionID, "t2") {
		t.Fatalf("second settlement message id = %q", settlements[1].GetMessageId())
	}

	// A tool->assistant transition inside one native step opens a new step but
	// must not repeat an event id for the already used native step key.
	reopen := BuildConversationEvents(harnessKind, sessionID, []SynthItem{
		{Kind: SynthUser, TS: 1000, Ordinal: stableOrdinal(1), TurnKey: "claude_turn:u-1", NativeIdentity: "u-1", Blocks: compactBlocks(textBlock("go"))},
		{Kind: SynthToolCall, TS: 1100, Ordinal: stableOrdinal(2), StepKey: "claude_msg:m1", ToolCall: SynthToolCallInfo{CallID: "call-1", Name: "bash", Status: "running"}},
		{Kind: SynthAssistantText, TS: 1200, Ordinal: stableOrdinal(3), StepKey: "claude_msg:m1", MessageKey: "t1", Blocks: compactBlocks(textBlock("done"))},
	}, SynthOptions{FallbackTS: 1000})
	seenStepEventIDs := map[string]bool{}
	for _, draft := range reopen {
		if draft.Event.GetType() != EventStepStart && draft.Event.GetType() != EventStepEnd {
			continue
		}
		if seenStepEventIDs[draft.Event.GetEventId()] {
			t.Fatalf("duplicate step event id %q", draft.Event.GetEventId())
		}
		seenStepEventIDs[draft.Event.GetEventId()] = true
	}
}

// TestBuildConversationEventsLegacyPositionalKeys keeps positional ids when no
// native keys are supplied.
func TestBuildConversationEventsLegacyPositionalKeys(t *testing.T) {
	const (
		harnessKind = "dsh"
		sessionID   = "legacy-session"
	)
	items := []SynthItem{
		synthUserItem(1000, stableOrdinal(1), "hello"),
		synthTextItem(1100, stableOrdinal(2), "first"),
		{Kind: SynthToolCall, TS: 1200, Ordinal: stableOrdinal(3), ToolCall: SynthToolCallInfo{CallID: "c1", Name: "bash", Status: "succeeded", Output: "ok"}},
		synthTextItem(1300, stableOrdinal(4), "second"),
	}
	drafts := BuildConversationEvents(harnessKind, sessionID, items, SynthOptions{FallbackTS: 1000})
	user := convFindEvent(drafts, EventUserMessage)
	if got, want := user.GetEventId(), nativeEventID(harnessKind, sessionID, "user:"+stableOrdinal(1)); got != want {
		t.Fatalf("user event id = %q, want %q", got, want)
	}
	if got, want := user.GetMessageId(), nativeMessageID(harnessKind, sessionID, "user:"+stableOrdinal(1)); got != want {
		t.Fatalf("user message id = %q, want %q", got, want)
	}
	turn := convFindEvent(drafts, EventTurnStart)
	if got, want := turn.GetTurnId(), nativeTurnID(harnessKind, sessionID, "turn:1"); got != want {
		t.Fatalf("turn id = %q, want %q", got, want)
	}
	stepStarts := draftsOfType(drafts, EventStepStart)
	if len(stepStarts) != 2 {
		t.Fatalf("step starts = %d, want 2", len(stepStarts))
	}
	for index, stepStart := range stepStarts {
		want := nativeStepID(harnessKind, sessionID, fmt.Sprintf("turn:1.step:%d", index+1))
		if got := stepStart.GetStepId(); got != want {
			t.Fatalf("step[%d] id = %q, want %q", index, got, want)
		}
	}
	settlements := draftsOfType(drafts, EventAssistantMessage)
	if len(settlements) != 2 {
		t.Fatalf("assistant settlements = %d, want 2", len(settlements))
	}
	for index, settlement := range settlements {
		want := nativeMessageID(harnessKind, sessionID, fmt.Sprintf("turn:1.step:%d.assistant", index+1))
		if got := settlement.GetMessageId(); got != want {
			t.Fatalf("settlement[%d] message id = %q, want %q", index, got, want)
		}
	}
}

func draftsOfType(drafts []*EventDraft, eventType string) []*waystationv2.ConversationEvent {
	var out []*waystationv2.ConversationEvent
	for _, draft := range drafts {
		if draft.Event.GetType() == eventType {
			out = append(out, draft.Event)
		}
	}
	return out
}

func compareEventIdentity(t *testing.T, label string, want, got []*waystationv2.ConversationEvent) {
	t.Helper()
	if len(want) != len(got) {
		t.Fatalf("%s count = %d, want %d", label, len(got), len(want))
	}
	for index := range want {
		left, right := want[index], got[index]
		if left.GetEventId() != right.GetEventId() || left.GetType() != right.GetType() ||
			left.GetTurnId() != right.GetTurnId() || left.GetStepId() != right.GetStepId() ||
			left.GetMessageId() != right.GetMessageId() || left.GetCallId() != right.GetCallId() {
			t.Fatalf("%s[%d] identity changed:\nwant type=%s id=%s turn=%s step=%s message=%s call=%s\ngot  type=%s id=%s turn=%s step=%s message=%s call=%s",
				label, index,
				left.GetType(), left.GetEventId(), left.GetTurnId(), left.GetStepId(), left.GetMessageId(), left.GetCallId(),
				right.GetType(), right.GetEventId(), right.GetTurnId(), right.GetStepId(), right.GetMessageId(), right.GetCallId())
		}
	}
}

func synthEventText(event *waystationv2.ConversationEvent) string {
	var builder strings.Builder
	var blocks []*waystationv2.ContentBlock
	switch body := event.GetBody().GetEvent().(type) {
	case *waystationv2.EventBody_UserMessage:
		blocks = body.UserMessage.GetContent()
	case *waystationv2.EventBody_AssistantMessage:
		blocks = body.AssistantMessage.GetContent()
	case *waystationv2.EventBody_ToolResult:
		blocks = body.ToolResult.GetContent()
	}
	for _, block := range blocks {
		if text := block.GetText(); text != nil {
			builder.WriteString(text.GetText())
		}
	}
	return builder.String()
}

// TestACPLongStreamedAssistantIsSuppressedUntilFinalSplit guards the
// unsplit->split identity hazard: while an ACP prompt is active its growing
// assistant text is carried by deltas, and the durable settlement is emitted
// once with stable part ids so part0 is never dropped as an identity conflict.
func TestACPLongStreamedAssistantIsSuppressedUntilFinalSplit(t *testing.T) {
	const sessionID = "split-session"
	longText := strings.Repeat("x", conversationEventSplitText+4*1024)
	userPayload, _ := json.Marshal(map[string]any{
		"role": "user", "blocks": []map[string]any{{"type": "text", "text": "prompt"}},
	})
	assistantPayload, _ := json.Marshal(map[string]any{
		"role": "assistant", "blocks": []map[string]any{{"type": "text", "text": longText}},
	})
	assistantID := "acp:" + sessionID + ":assistant:msg:m"
	session := &ParsedSession{
		SessionID: sessionID, HarnessKind: "acp", UpdatedAtMS: 5000,
		Items: []ParsedItem{
			{ItemID: "acp:" + sessionID + ":user:msg:u", Kind: "message", Ordinal: 1, PayloadJSON: userPayload},
			{ItemID: assistantID, Kind: "message", Ordinal: 2, PayloadJSON: assistantPayload},
		},
	}
	running, err := acpSessionEvents(session, converterContext{
		Running: true, SuppressRunningAssistant: true, FallbackTS: 5000,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, draft := range draftsOfType(running, EventAssistantMessage) {
		t.Fatalf("running ACP turn published a durable assistant settlement before final: %s", draft.GetEventId())
	}
	final, err := acpSessionEvents(session, converterContext{Running: false, FallbackTS: 5000})
	if err != nil {
		t.Fatal(err)
	}
	settlements := draftsOfType(final, EventAssistantMessage)
	if len(settlements) != 2 {
		t.Fatalf("final settlements = %d, want 2 stable parts", len(settlements))
	}
	part0 := nativeEventID("acp", sessionID, "assistant:"+assistantID+":part0")
	part1 := nativeEventID("acp", sessionID, "assistant:"+assistantID+":part1")
	unsplit := nativeEventID("acp", sessionID, "assistant:"+assistantID)
	if settlements[0].GetEventId() != part0 || settlements[1].GetEventId() != part1 {
		t.Fatalf("part ids = %q/%q, want %q/%q", settlements[0].GetEventId(), settlements[1].GetEventId(), part0, part1)
	}
	if settlements[0].GetSourceOrdinal() != stableOrdinal(2)+":030" || settlements[1].GetSourceOrdinal() != stableOrdinal(2)+":031" {
		t.Fatalf("part ordinals = %q/%q", settlements[0].GetSourceOrdinal(), settlements[1].GetSourceOrdinal())
	}
	var joined strings.Builder
	for _, event := range settlements {
		joined.WriteString(synthEventText(event))
	}
	if joined.String() != longText {
		t.Fatalf("split assistant text lost content: got %d bytes, want %d", joined.Len(), len(longText))
	}
	if settlements[0].GetEventId() == unsplit || settlements[1].GetEventId() == unsplit {
		t.Fatalf("unsplit id %q survived split finalization", unsplit)
	}
	// The first split part keeps the unsplit streamed message id so deltas
	// settle into it instead of leaving an extra dangling streaming bubble.
	deltaMessageID := nativeMessageID("acp", sessionID, assistantID)
	if settlements[0].GetMessageId() != deltaMessageID {
		t.Fatalf("part0 message id = %q, want streamed id %q", settlements[0].GetMessageId(), deltaMessageID)
	}
	if settlements[1].GetMessageId() == deltaMessageID {
		t.Fatalf("part1 reused streamed message id %q", deltaMessageID)
	}
}

func TestACPRunningUnlockedAssistantHoldsStepBoundary(t *testing.T) {
	const sessionID = "unlocked-stream"
	userPayload := []byte(`{"role":"user","blocks":[{"type":"text","text":"prompt"}]}`)
	assistantPayload := []byte(`{"role":"assistant","blocks":[{"type":"text","text":"partial"}]}`)
	session := &ParsedSession{
		SessionID: sessionID, HarnessKind: "acp", UpdatedAtMS: 1,
		Items: []ParsedItem{
			{ItemID: "acp:" + sessionID + ":user:msg:u", Kind: "message", Ordinal: 1, PayloadJSON: userPayload},
			{ItemID: "acp:" + sessionID + ":assistant:1", Kind: "message", Ordinal: 2, PayloadJSON: assistantPayload},
		},
	}
	if _, _, _, ok := acpStreamingAssistant(session); ok {
		t.Fatal("an item without a locked native message id must not stream deltas")
	}
	runtime := &Runtime{
		running: map[string]*activeRun{sessionID: {}}, interrupted: map[string]bool{},
		interruptTarget: map[string]int{}, pendingReply: map[string]time.Time{},
	}
	drafts, err := runtime.buildSessionEventDrafts(session, false, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, draft := range drafts {
		switch draft.Event.GetType() {
		case EventAssistantMessage, EventStepStart, EventStepEnd:
			t.Fatalf("running unlocked ACP message published %s", draft.Event.GetType())
		}
	}
}

// TestStepIDsAreTurnScoped keeps two turns that reuse one native messageId from
// colliding on step/start and step/end event ids.
func TestStepIDsAreTurnScoped(t *testing.T) {
	items := []SynthItem{
		{Kind: SynthUser, TS: 1000, Ordinal: stableOrdinal(1), TurnKey: "turn-a", Blocks: compactBlocks(textBlock("one"))},
		{Kind: SynthAssistantText, TS: 1100, Ordinal: stableOrdinal(2), StepKey: "same-msg-id", MessageKey: "a1", Blocks: compactBlocks(textBlock("first"))},
		{Kind: SynthUser, TS: 2000, Ordinal: stableOrdinal(3), TurnKey: "turn-b", Blocks: compactBlocks(textBlock("two"))},
		{Kind: SynthAssistantText, TS: 2100, Ordinal: stableOrdinal(4), StepKey: "same-msg-id", MessageKey: "a2", Blocks: compactBlocks(textBlock("second"))},
	}
	drafts := BuildConversationEvents("acp", "sid", items, SynthOptions{FallbackTS: 1000})
	starts := draftsOfType(drafts, EventStepStart)
	if len(starts) != 2 {
		t.Fatalf("step starts = %d, want 2", len(starts))
	}
	if starts[0].GetEventId() == starts[1].GetEventId() || starts[0].GetStepId() == starts[1].GetStepId() {
		t.Fatalf("cross-turn step collision: ids %q/%q steps %q/%q",
			starts[0].GetEventId(), starts[1].GetEventId(), starts[0].GetStepId(), starts[1].GetStepId())
	}
	if starts[0].GetStepId() != nativeStepID("acp", "sid", "turn-a:same-msg-id") ||
		starts[1].GetStepId() != nativeStepID("acp", "sid", "turn-b:same-msg-id") {
		t.Fatalf("step ids = %q/%q", starts[0].GetStepId(), starts[1].GetStepId())
	}
}

// TestACPRunningUnlockedAssistantWithToolHoldsStepBoundary guards the
// mid-stream messageId-after-tool rekey case: the positional step/start must not
// be published before the assistant identity locks, while live tool events may
// still flow.
func TestToolLastTurnStepEndSortsAfterToolEvents(t *testing.T) {
	items := []SynthItem{
		synthUserItem(1000, stableOrdinal(1), "run it"),
		{Kind: SynthToolCall, TS: 1100, Ordinal: stableOrdinal(2), ToolCall: SynthToolCallInfo{
			CallID: "call-1", Name: "bash", Status: "succeeded", Output: "ok",
		}},
	}
	drafts := BuildConversationEvents("mock", "session-tool-last", items, SynthOptions{FallbackTS: 1000})
	SortEventDrafts(drafts)
	indexOf := func(eventType string) int {
		for index, draft := range drafts {
			if draft.Event.GetType() == eventType {
				return index
			}
		}
		return -1
	}
	toolCall := indexOf(EventToolCall)
	toolResult := indexOf(EventToolResult)
	stepEnd := indexOf(EventStepEnd)
	turnEnd := indexOf(EventTurnEnd)
	if toolCall < 0 || toolResult < 0 || stepEnd < 0 || turnEnd < 0 {
		t.Fatalf("missing events: %v", eventTypes(draftEvents(drafts)))
	}
	if !(toolCall < toolResult && toolResult < stepEnd && stepEnd < turnEnd) {
		t.Fatalf("sorted order toolCall=%d toolResult=%d stepEnd=%d turnEnd=%d types=%v",
			toolCall, toolResult, stepEnd, turnEnd, eventTypes(draftEvents(drafts)))
	}
	if got := drafts[stepEnd].Event.GetSourceOrdinal(); !strings.HasSuffix(got, ":085") ||
		got <= drafts[toolResult].Event.GetSourceOrdinal() {
		t.Fatalf("step/end source ordinal = %q, tool/result = %q", got, drafts[toolResult].Event.GetSourceOrdinal())
	}
}

func TestACPRunningUnlockedAssistantWithToolHoldsStepBoundary(t *testing.T) {
	const sessionID = "unlocked-tool"
	userPayload := []byte(`{"role":"user","blocks":[{"type":"text","text":"prompt"}]}`)
	assistantPayload := []byte(`{"role":"assistant","blocks":[{"type":"text","text":"partial"}]}`)
	toolPayload := []byte(`{"toolName":"shell","callId":"call-1","status":"running","input":{"command":"ls"}}`)
	session := &ParsedSession{
		SessionID: sessionID, HarnessKind: "acp", UpdatedAtMS: 1,
		Items: []ParsedItem{
			{ItemID: "acp:" + sessionID + ":user:msg:u", Kind: "message", Ordinal: 1, PayloadJSON: userPayload},
			{ItemID: "acp:" + sessionID + ":assistant:1", Kind: "message", Ordinal: 2, PayloadJSON: assistantPayload},
			{ItemID: "tool:call-1", Kind: "tool_call", Ordinal: 3, PayloadJSON: toolPayload},
		},
	}
	runtime := &Runtime{
		running: map[string]*activeRun{sessionID: {}}, interrupted: map[string]bool{},
		interruptTarget: map[string]int{}, pendingReply: map[string]time.Time{},
	}
	drafts, err := runtime.buildSessionEventDrafts(session, false, false)
	if err != nil {
		t.Fatal(err)
	}
	sawTool := false
	for _, draft := range drafts {
		switch draft.Event.GetType() {
		case EventStepStart, EventStepEnd:
			t.Fatalf("unlocked assistant step boundary was published: %s", draft.Event.GetType())
		case EventToolCall:
			sawTool = true
		}
	}
	if !sawTool {
		t.Fatal("live tool call was dropped while holding the unlocked assistant step")
	}
}

func TestACPRunningWithholdsAssistantAcrossToolBoundaryAndRekeys(t *testing.T) {
	state := newACPSessionState("native-settlement", "settlement-session", "harness-1", "/tmp", "settlement", 900)
	state.addOptimisticUser("prompt", nil, 900)
	runningCtx := converterContext{Running: true, SuppressRunningAssistant: true, FallbackTS: 1000}
	runDrafts := func(ctx converterContext) []*EventDraft {
		drafts, err := acpSessionEvents(state.snapshot(), ctx)
		if err != nil {
			t.Fatal(err)
		}
		if ctx.SuppressRunningAssistant {
			drafts = dropUnstableAssistantStepBoundaries(drafts, state.snapshot())
			drafts = dropBoundaryOnlySteps(drafts)
		}
		SortEventDrafts(drafts)
		return drafts
	}
	recorded := map[string]string{}
	recordDrafts := func(drafts []*EventDraft) {
		for _, draft := range drafts {
			key := draft.Event.GetType() + "|" + draft.Event.GetSourceOrdinal()
			if previous, exists := recorded[key]; exists && previous != draft.Event.GetEventId() {
				t.Fatalf("conflicting event at %s: event %q vs %q", key, previous, draft.Event.GetEventId())
			}
			recorded[key] = draft.Event.GetEventId()
		}
	}
	applyACPTestUpdate(t, state, acpTestTextChunk("agent_message_chunk", "before "), 1000)
	drafts := runDrafts(runningCtx)
	recordDrafts(drafts)
	for _, draft := range drafts {
		if draft.Event.GetType() == EventAssistantMessage {
			t.Fatal("unlocked ACP partial answer was published while running")
		}
	}
	applyACPTestUpdate(t, state, map[string]any{
		"sessionUpdate": "tool_call", "toolCallId": "call-1", "title": "shell", "kind": "execute", "status": "pending",
	}, 1001)
	drafts = runDrafts(runningCtx)
	recordDrafts(drafts)
	sawTool := false
	for _, draft := range drafts {
		switch draft.Event.GetType() {
		case EventAssistantMessage:
			t.Fatal("tool boundary flushed a partial ACP assistant answer")
		case EventToolCall:
			sawTool = true
		}
	}
	if !sawTool {
		t.Fatal("live ACP tool call was not published while assistant was withheld")
	}
	applyACPTestUpdate(t, state, acpTestTextChunk("agent_message_chunk", "middle "), 1002)
	drafts = runDrafts(runningCtx)
	recordDrafts(drafts)
	for _, draft := range drafts {
		if draft.Event.GetType() == EventAssistantMessage && strings.Contains(synthEventText(draft.Event), "middle") {
			t.Fatal("continued id-less ACP chunks were merged into the pre-tool item")
		}
	}
	applyACPTestUpdate(t, state, acpTestMessageChunkWithID("agent_message_chunk", "m-late", "after"), 1003)
	drafts = runDrafts(runningCtx)
	recordDrafts(drafts)
	for _, draft := range drafts {
		if draft.Event.GetType() == EventAssistantMessage && strings.Contains(synthEventText(draft.Event), "after") {
			t.Fatal("mid-stream messageId rekey flushed a partial ACP answer while running")
		}
	}
	finalDrafts := runDrafts(converterContext{FallbackTS: 1004})
	recordDrafts(finalDrafts)
	preIndex, toolIndex, postIndex := -1, -1, -1
	for index, draft := range finalDrafts {
		switch draft.Event.GetType() {
		case EventAssistantMessage:
			switch synthEventText(draft.Event) {
			case "before ":
				preIndex = index
			case "middle after":
				postIndex = index
			default:
				t.Fatalf("unexpected final ACP assistant text %q", synthEventText(draft.Event))
			}
		case EventToolCall:
			if toolIndex == -1 {
				toolIndex = index
			}
		}
	}
	if preIndex < 0 || toolIndex < 0 || postIndex < 0 {
		t.Fatalf("final ACP draft positions pre=%d tool=%d post=%d", preIndex, toolIndex, postIndex)
	}
	if !(preIndex < toolIndex && toolIndex < postIndex) {
		t.Fatalf("final sorted ACP order pre=%d tool=%d post=%d, want tool between pre/post chunks", preIndex, toolIndex, postIndex)
	}
	if finalDrafts[preIndex].Event.GetSourceOrdinal() >= finalDrafts[toolIndex].Event.GetSourceOrdinal() ||
		finalDrafts[toolIndex].Event.GetSourceOrdinal() >= finalDrafts[postIndex].Event.GetSourceOrdinal() {
		t.Fatalf("final ACP source ordinals not ordered: pre=%q tool=%q post=%q",
			finalDrafts[preIndex].Event.GetSourceOrdinal(), finalDrafts[toolIndex].Event.GetSourceOrdinal(),
			finalDrafts[postIndex].Event.GetSourceOrdinal())
	}
	if len(draftsOfType(finalDrafts, EventToolCall)) == 0 {
		t.Fatal("final ACP snapshot dropped the tool call")
	}
}
