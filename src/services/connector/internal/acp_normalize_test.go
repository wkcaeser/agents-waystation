package internal

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func newACPTestState(t *testing.T, sessionID string) *acpSessionState {
	t.Helper()
	return newACPSessionState("native-"+sessionID, sessionID, "harness-1", "/tmp", "demo", 1000)
}

func applyACPTestUpdate(t *testing.T, state *acpSessionState, update map[string]any, nowMS int64) (string, []ParsedItem) {
	t.Helper()
	raw, err := json.Marshal(update)
	if err != nil {
		t.Fatalf("marshal ACP update: %v", err)
	}
	return state.applyUpdate(raw, nowMS)
}

func acpTestTextChunk(sessionUpdate, text string) map[string]any {
	return map[string]any{
		"sessionUpdate": sessionUpdate,
		"content":       map[string]any{"type": "text", "text": text},
	}
}

func acpTestMessageChunkWithID(sessionUpdate, messageID, text string) map[string]any {
	update := acpTestTextChunk(sessionUpdate, text)
	update["messageId"] = messageID
	return update
}

func acpTestPayloadMap(t *testing.T, item ParsedItem) map[string]any {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal(item.PayloadJSON, &payload); err != nil {
		t.Fatalf("unmarshal item %q payload: %v", item.ItemID, err)
	}
	return payload
}

func acpTestMessageText(t *testing.T, item ParsedItem) string {
	t.Helper()
	_, text := acpTestMessage(t, item)
	return text
}

// TestACPNormalizeMessageIDStableItemIDs checks that a native messageId yields
// stable item ids independent of inserted earlier updates and positional
// shifts, while ordinals still follow insertion order.
func TestACPNormalizeMessageIDStableItemIDs(t *testing.T) {
	const sessionID = "norm-session"
	later := []map[string]any{
		acpTestMessageChunkWithID("user_message_chunk", "u-late", "second question"),
		acpTestMessageChunkWithID("agent_thought_chunk", "a-late", "thinking"),
		acpTestMessageChunkWithID("agent_message_chunk", "a-late", "second answer"),
	}
	stateA := newACPTestState(t, sessionID)
	var idsA []string
	var ordinalsA []int
	for index, update := range later {
		_, items := applyACPTestUpdate(t, stateA, update, int64(1000+index))
		for _, item := range items {
			idsA = append(idsA, item.ItemID)
			ordinalsA = append(ordinalsA, item.Ordinal)
		}
	}
	wantIDs := []string{
		fmt.Sprintf("acp:%s:user:msg:u-late", sessionID),
		fmt.Sprintf("acp:%s:reasoning:msg:a-late", sessionID),
		fmt.Sprintf("acp:%s:assistant:msg:a-late", sessionID),
	}
	if len(idsA) != len(wantIDs) {
		t.Fatalf("emitted ids = %v, want %v", idsA, wantIDs)
	}
	for index := range wantIDs {
		if idsA[index] != wantIDs[index] {
			t.Fatalf("emitted id[%d] = %q, want %q", index, idsA[index], wantIDs[index])
		}
	}
	for index, want := range []int{1, 2, 3} {
		if ordinalsA[index] != want {
			t.Fatalf("ordinal[%d] = %d, want %d", index, ordinalsA[index], want)
		}
	}

	stateB := newACPTestState(t, sessionID)
	for index, update := range []map[string]any{
		acpTestTextChunk("user_message_chunk", "first question"),
		acpTestTextChunk("agent_message_chunk", "first answer"),
	} {
		applyACPTestUpdate(t, stateB, update, int64(2000+index))
	}
	var idsB []string
	var ordinalsB []int
	for index, update := range later {
		_, items := applyACPTestUpdate(t, stateB, update, int64(3000+index))
		for _, item := range items {
			idsB = append(idsB, item.ItemID)
			ordinalsB = append(ordinalsB, item.Ordinal)
		}
	}
	if len(idsB) != len(idsA) {
		t.Fatalf("shifted emitted ids = %v, want %v", idsB, idsA)
	}
	for index := range idsA {
		if idsB[index] != idsA[index] {
			t.Fatalf("shifted id[%d] = %q, want stable %q", index, idsB[index], idsA[index])
		}
	}
	for index, want := range []int{3, 4, 5} {
		if ordinalsB[index] != want {
			t.Fatalf("shifted ordinal[%d] = %d, want %d", index, ordinalsB[index], want)
		}
	}
	// Stored payloads carry the native message id for the converter's StepKey.
	messageByID := map[string]ParsedItem{}
	for _, item := range stateB.items {
		messageByID[item.ItemID] = item
	}
	user := messageByID[wantIDs[0]]
	if got := acpTestPayloadMap(t, user)["messageId"]; got != "u-late" {
		t.Fatalf("user payload messageId = %v, want u-late", got)
	}
	reasoning := messageByID[wantIDs[1]]
	if got := acpTestPayloadMap(t, reasoning)["messageId"]; got != "a-late" {
		t.Fatalf("reasoning payload messageId = %v, want a-late", got)
	}
	if got := acpTestPayloadMap(t, reasoning)["text"]; got != "thinking" {
		t.Fatalf("reasoning payload text = %v", got)
	}
	assistant := messageByID[wantIDs[2]]
	if got := acpTestPayloadMap(t, assistant)["messageId"]; got != "a-late" {
		t.Fatalf("assistant payload messageId = %v, want a-late", got)
	}
	if got := acpTestMessageText(t, assistant); got != "second answer" {
		t.Fatalf("assistant text = %q", got)
	}
	// Ordinal order is insertion order: earlier turn then the later turn.
	wantOrder := []int{1, 2, 3, 4, 5}
	if len(stateB.items) != len(wantOrder) {
		t.Fatalf("items = %d, want %d", len(stateB.items), len(wantOrder))
	}
	for index, want := range wantOrder {
		if stateB.items[index].Ordinal != want {
			t.Fatalf("item[%d] ordinal = %d, want %d", index, stateB.items[index].Ordinal, want)
		}
	}

	// Streaming accumulation with a messageId keeps one item id and bumps the
	// revision in place; snake_case message_id is accepted the same way.
	_, beforeItems := applyACPTestUpdate(t, stateB, acpTestMessageChunkWithID("agent_message_chunk", "a-late", " +more"), 4000)
	if len(beforeItems) != 1 || beforeItems[0].ItemID != wantIDs[2] || beforeItems[0].Ordinal != 5 {
		t.Fatalf("streamed message update item = %+v, want stable %q", beforeItems, wantIDs[2])
	}
	if got := acpTestMessageText(t, beforeItems[0]); got != "second answer +more" {
		t.Fatalf("streamed assistant text = %q", got)
	}
	snakeUpdate := acpTestTextChunk("agent_message_chunk", " +snake")
	snakeUpdate["message_id"] = "a-late"
	_, snakeItems := applyACPTestUpdate(t, stateB, snakeUpdate, 4001)
	if len(snakeItems) != 1 || snakeItems[0].ItemID != wantIDs[2] {
		t.Fatalf("snake_case message_id item = %+v, want stable %q", snakeItems, wantIDs[2])
	}
	if got := acpTestMessageText(t, snakeItems[0]); got != "second answer +more +snake" {
		t.Fatalf("snake_case accumulated text = %q", got)
	}

	// User and assistant messages sharing one messageId stay distinct.
	stateC := newACPTestState(t, "role-separation")
	_, userItems := applyACPTestUpdate(t, stateC, acpTestMessageChunkWithID("user_message_chunk", "shared", "hello"), 5000)
	_, assistantItems := applyACPTestUpdate(t, stateC, acpTestMessageChunkWithID("agent_message_chunk", "shared", "hi"), 5001)
	if len(userItems) != 1 || len(assistantItems) != 1 {
		t.Fatalf("role-separated emitted = %v / %v", userItems, assistantItems)
	}
	if userItems[0].ItemID == assistantItems[0].ItemID {
		t.Fatalf("user/assistant messageId collision: %q", userItems[0].ItemID)
	}
	if got, want := userItems[0].ItemID, fmt.Sprintf("acp:%s:user:msg:shared", "role-separation"); got != want {
		t.Fatalf("user message id = %q, want %q", got, want)
	}
	if got, want := assistantItems[0].ItemID, fmt.Sprintf("acp:%s:assistant:msg:shared", "role-separation"); got != want {
		t.Fatalf("assistant message id = %q, want %q", got, want)
	}
}

// TestACPNormalizeLegacyPositionalIDsWithoutMessageID locks the legacy
// acp:<session>:<role>:<n> item ids and streaming/segment semantics exactly
// when no messageId is present.
func TestACPNormalizeLegacyPositionalIDsWithoutMessageID(t *testing.T) {
	const sessionID = "legacy-session"
	state := newACPTestState(t, sessionID)
	var emitted []ParsedItem
	apply := func(update map[string]any, now int64) {
		t.Helper()
		_, items := applyACPTestUpdate(t, state, update, now)
		emitted = append(emitted, items...)
	}
	apply(acpTestTextChunk("user_message_chunk", "hello"), 1000)
	apply(acpTestTextChunk("user_message_chunk", " world"), 1001)
	apply(acpTestTextChunk("agent_message_chunk", "answer"), 1002)
	apply(acpTestTextChunk("agent_thought_chunk", "thinking"), 1003)
	apply(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "call-1", "status": "pending", "title": "shell"}, 1004)
	apply(acpTestTextChunk("agent_message_chunk", "again"), 1005)
	apply(acpTestTextChunk("user_message_chunk", "next"), 1006)

	prefix := "acp:" + sessionID + ":"
	if len(emitted) != 7 {
		t.Fatalf("emitted = %d items, want 7: %+v", len(emitted), emitted)
	}
	want := []string{
		prefix + "user:1",
		prefix + "user:1",
		prefix + "assistant:1",
		prefix + "reasoning:1",
		"tool:call-1",
		prefix + "assistant:2",
		prefix + "user:2",
	}
	for index, item := range emitted {
		if item.ItemID != want[index] {
			t.Fatalf("emitted[%d] id = %q, want %q", index, item.ItemID, want[index])
		}
	}
	if got := acpTestMessageText(t, emitted[1]); got != "hello world" {
		t.Fatalf("accumulated user text = %q, want hello world", got)
	}
	for _, index := range []int{0, 1, 2, 3, 5, 6} {
		if _, ok := acpTestPayloadMap(t, emitted[index])["messageId"]; ok {
			t.Fatalf("message item %q unexpectedly carries messageId", emitted[index].ItemID)
		}
	}
	wantOrder := []string{
		want[0], want[2], want[3], want[4], want[5], want[6],
	}
	if len(state.items) != len(wantOrder) {
		t.Fatalf("stored items = %d, want %d", len(state.items), len(wantOrder))
	}
	for index, item := range state.items {
		if item.ItemID != wantOrder[index] {
			t.Fatalf("stored[%d] id = %q, want %q", index, item.ItemID, wantOrder[index])
		}
		if item.Ordinal != index+1 {
			t.Fatalf("stored[%d] ordinal = %d, want %d", index, item.Ordinal, index+1)
		}
	}
}

// TestACPNormalizeMessageIDStartsFreshPositionalSegment verifies that switching
// between messageId and positional chunks resets the positional segment.
func TestACPNormalizeMessageIDStartsFreshPositionalSegment(t *testing.T) {
	const sessionID = "segment-session"
	state := newACPTestState(t, sessionID)
	apply := func(update map[string]any, now int64) []ParsedItem {
		t.Helper()
		_, items := applyACPTestUpdate(t, state, update, now)
		return items
	}
	first := apply(acpTestMessageChunkWithID("agent_message_chunk", "m-1", "one"), 1000)
	second := apply(acpTestTextChunk("agent_message_chunk", "two"), 1001)
	third := apply(acpTestTextChunk("agent_message_chunk", "three"), 1002)
	fourth := apply(acpTestMessageChunkWithID("agent_message_chunk", "m-2", "four"), 1003)
	fifth := apply(acpTestTextChunk("agent_message_chunk", "five"), 1004)
	if len(first) != 1 || len(second) != 1 || len(third) != 1 || len(fourth) != 1 || len(fifth) != 1 {
		t.Fatalf("emissions = %v %v %v %v %v", first, second, third, fourth, fifth)
	}
	wantIDs := []string{
		fmt.Sprintf("acp:%s:assistant:msg:m-1", sessionID),
		fmt.Sprintf("acp:%s:assistant:1", sessionID),
		fmt.Sprintf("acp:%s:assistant:1", sessionID),
		fmt.Sprintf("acp:%s:assistant:msg:m-2", sessionID),
		fmt.Sprintf("acp:%s:assistant:2", sessionID),
	}
	for index, item := range []ParsedItem{first[0], second[0], third[0], fourth[0], fifth[0]} {
		if item.ItemID != wantIDs[index] {
			t.Fatalf("step[%d] id = %q, want %q", index, item.ItemID, wantIDs[index])
		}
	}
	if got := acpTestMessageText(t, third[0]); got != "twothree" {
		t.Fatalf("positional segment text = %q, want twothree", got)
	}
	if got := acpTestMessageText(t, fifth[0]); got != "five" {
		t.Fatalf("fresh positional segment text = %q, want five", got)
	}
}

// TestACPNormalizeRawItemIDsAreContentStable checks that raw item ids derive
// from native type + redacted payload rather than positional ordinals, while
// dedupe, redaction, plan identity and ordinal order stay unchanged.
func TestACPNormalizeRawItemIDsAreContentStable(t *testing.T) {
	const sessionID = "raw-session"
	unknown := map[string]any{
		"sessionUpdate": "future_update", "secret": "keep", "data": "BASE64_SECRET",
	}
	stateA := newACPTestState(t, sessionID)
	_, itemsA := applyACPTestUpdate(t, stateA, unknown, 1000)
	if len(itemsA) != 1 {
		t.Fatalf("unknown update emitted %d items, want 1", len(itemsA))
	}
	rawA := itemsA[0]
	if rawA.Kind != "raw" || rawA.Ordinal != 1 {
		t.Fatalf("raw item = %+v", rawA)
	}
	prefix := fmt.Sprintf("acp:%s:raw:", sessionID)
	if !strings.HasPrefix(rawA.ItemID, prefix) {
		t.Fatalf("raw item id = %q, want prefix %q", rawA.ItemID, prefix)
	}
	suffix := strings.TrimPrefix(rawA.ItemID, prefix)
	if len(suffix) != 32 || !acpLowerHex(suffix) {
		t.Fatalf("raw id suffix = %q, want 32 lowercase hex chars", suffix)
	}
	if strings.Contains(string(rawA.PayloadJSON), "BASE64_SECRET") {
		t.Fatalf("raw payload leaked base64 data: %s", rawA.PayloadJSON)
	}
	if !strings.Contains(string(rawA.PayloadJSON), "[redacted") {
		t.Fatalf("raw payload did not redact data: %s", rawA.PayloadJSON)
	}

	stateB := newACPTestState(t, sessionID)
	applyACPTestUpdate(t, stateB, acpTestTextChunk("user_message_chunk", "first"), 2000)
	applyACPTestUpdate(t, stateB, acpTestTextChunk("agent_message_chunk", "answer"), 2001)
	_, itemsB := applyACPTestUpdate(t, stateB, unknown, 2002)
	if len(itemsB) != 1 || itemsB[0].ItemID != rawA.ItemID {
		t.Fatalf("shifted raw item = %+v, want stable id %q", itemsB, rawA.ItemID)
	}
	if itemsB[0].Ordinal != 3 {
		t.Fatalf("shifted raw ordinal = %d, want 3", itemsB[0].Ordinal)
	}
	// Repeating the same native update is deduped, not appended.
	_, repeat := applyACPTestUpdate(t, stateB, unknown, 2003)
	if len(repeat) != 0 {
		t.Fatalf("repeated raw update emitted %+v, want dedupe", repeat)
	}
	if len(stateB.items) != 3 {
		t.Fatalf("items after repeated raw = %d, want 3", len(stateB.items))
	}
	// Different content yields a different content-addressed id.
	_, itemsC := applyACPTestUpdate(t, stateB, map[string]any{
		"sessionUpdate": "future_update", "secret": "different",
	}, 2004)
	if len(itemsC) != 1 || itemsC[0].ItemID == rawA.ItemID {
		t.Fatalf("changed raw item = %+v, want a different id than %q", itemsC, rawA.ItemID)
	}

	// The plan item id stays session-scoped and stable across earlier updates.
	plan := map[string]any{"sessionUpdate": "plan", "entries": []map[string]any{{"content": "step", "status": "pending"}}}
	_, planA := applyACPTestUpdate(t, stateA, plan, 3000)
	_, planB := applyACPTestUpdate(t, stateB, plan, 3000)
	wantPlanID := fmt.Sprintf("acp:%s:plan", sessionID)
	if len(planA) != 1 || planA[0].ItemID != wantPlanID {
		t.Fatalf("plan item = %+v, want id %q", planA, wantPlanID)
	}
	if len(planB) != 1 || planB[0].ItemID != wantPlanID {
		t.Fatalf("shifted plan item = %+v, want id %q", planB, wantPlanID)
	}
}

func acpLowerHex(value string) bool {
	for _, char := range value {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}

func TestACPStreamingMessageIDAppearsMidStreamDoesNotSplit(t *testing.T) {
	state := newACPTestState(t, "midstream")
	_, first := applyACPTestUpdate(t, state, acpTestTextChunk("agent_message_chunk", "hello "), 1000)
	if len(first) != 1 || first[0].ItemID != "acp:midstream:assistant:1" {
		t.Fatalf("first chunk = %+v", first)
	}
	_, second := applyACPTestUpdate(t, state, acpTestMessageChunkWithID("agent_message_chunk", "m-late", "world"), 1001)
	if len(second) != 1 {
		t.Fatalf("second chunk emitted %d items, want 1 rekeyed item", len(second))
	}
	if second[0].ItemID != "acp:midstream:assistant:msg:m-late" || second[0].Ordinal != 1 {
		t.Fatalf("rekeyed item = %+v", second[0])
	}
	if got := acpTestMessageText(t, second[0]); got != "hello world" {
		t.Fatalf("accumulated text = %q", got)
	}
	if len(state.items) != 1 {
		t.Fatalf("items = %d, want one logical message", len(state.items))
	}
	if _, _, _, ok := acpStreamingAssistant(state.snapshot()); !ok {
		t.Fatal("a message locked by a later messageId (with no prior durable publication) should stream")
	}
	locked := newACPTestState(t, "locked-stream")
	_, emitted := applyACPTestUpdate(t, locked, acpTestMessageChunkWithID("agent_message_chunk", "m-1", "hello"), 1000)
	if len(emitted) != 1 {
		t.Fatalf("locked chunk emitted %d items", len(emitted))
	}
	if _, _, _, ok := acpStreamingAssistant(locked.snapshot()); !ok {
		t.Fatal("a message with a native id from its first chunk must be streamable")
	}
}

func TestACPMessageIDAfterToolSegmentAdoptsPositionalSegment(t *testing.T) {
	state := newACPTestState(t, "after-tool")
	applyACPTestUpdate(t, state, acpTestTextChunk("agent_message_chunk", "before "), 1000)
	if _, _, _, ok := acpStreamingAssistant(state.snapshot()); ok {
		t.Fatal("a positional message without messageId must not stream")
	}
	applyACPTestUpdate(t, state, map[string]any{
		"sessionUpdate": "tool_call", "toolCallId": "call-1", "title": "shell", "status": "pending",
	}, 1001)
	_, adopted := applyACPTestUpdate(t, state, acpTestMessageChunkWithID("agent_message_chunk", "m-after-tool", "after"), 1002)
	if len(adopted) != 1 || adopted[0].ItemID != "acp:after-tool:assistant:msg:m-after-tool" {
		t.Fatalf("adopted item = %+v", adopted)
	}
	if got := acpTestMessageText(t, adopted[0]); got != "before after" {
		t.Fatalf("adopted text = %q, want before after", got)
	}
	assistantItems := 0
	for _, item := range state.items {
		if item.Kind == "message" && acpTestPayloadMap(t, item)["role"] == "assistant" {
			assistantItems++
		}
	}
	if assistantItems != 1 {
		t.Fatalf("assistant message items = %d, want one merged item", assistantItems)
	}
	if _, _, _, ok := acpStreamingAssistant(state.snapshot()); !ok {
		t.Fatal("message locked after tool segment should stream")
	}
}

func TestACPOptimisticUserEchoAdoptsNativeMessageID(t *testing.T) {
	const sessionID = "echo-native-id"
	live := newACPSessionState("native-echo", sessionID, "harness-1", "/tmp", "demo", 1000)
	optimisticID := live.addOptimisticUser("hello", nil, 1000)
	adapter := &ACPAdapter{activePrompts: map[string]*acpActivePrompt{
		"native-echo": {text: "hello", userItemID: optimisticID},
	}}
	raw := json.RawMessage(`{"sessionUpdate":"user_message_chunk","messageId":"u-1","content":{"type":"text","text":"hello"}}`)
	if !adapter.consumeUserEchoLocked(live, raw) {
		t.Fatal("matching native echo was not suppressed")
	}
	wantID := "acp:" + sessionID + ":user:msg:u-1"
	if _, ok := live.itemIndex[optimisticID]; ok {
		t.Fatalf("positional optimistic item %q survived native identity adoption", optimisticID)
	}
	if _, ok := live.itemIndex[wantID]; !ok {
		t.Fatalf("live item ids = %+v, want %q", live.itemIndex, wantID)
	}
	if got := acpTestPayloadMap(t, live.items[live.itemIndex[wantID]])["messageId"]; got != "u-1" {
		t.Fatalf("adopted messageId = %v", got)
	}
	replay := newACPSessionState("native-echo", sessionID, "harness-1", "/tmp", "demo", 2000)
	replay.applyUpdate(raw, 2000)
	liveDrafts, err := acpSessionEvents(live.snapshot(), converterContext{FallbackTS: 1000})
	if err != nil {
		t.Fatal(err)
	}
	replayDrafts, err := acpSessionEvents(replay.snapshot(), converterContext{FallbackTS: 2000})
	if err != nil {
		t.Fatal(err)
	}
	liveUser, liveTurn := acpDraftByType(liveDrafts, EventUserMessage), acpDraftByType(liveDrafts, EventTurnStart)
	replayUser, replayTurn := acpDraftByType(replayDrafts, EventUserMessage), acpDraftByType(replayDrafts, EventTurnStart)
	if liveUser == nil || replayUser == nil || liveTurn == nil || replayTurn == nil {
		t.Fatalf("missing user/turn drafts: live=%v replay=%v", liveDrafts, replayDrafts)
	}
	if liveUser.GetEventId() != replayUser.GetEventId() || liveTurn.GetTurnId() != replayTurn.GetTurnId() {
		t.Fatalf("live/replay identity differs: user %q/%q turn %q/%q",
			liveUser.GetEventId(), replayUser.GetEventId(), liveTurn.GetTurnId(), replayTurn.GetTurnId())
	}
}

func acpDraftByType(drafts []*EventDraft, eventType string) *waystationv2.ConversationEvent {
	for _, draft := range drafts {
		if draft != nil && draft.Event != nil && draft.Event.GetType() == eventType {
			return draft.Event
		}
	}
	return nil
}
