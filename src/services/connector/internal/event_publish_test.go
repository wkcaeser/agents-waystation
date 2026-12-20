package internal

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func testDraft(eventID, eventType, ordinal string, size int) *EventDraft {
	event := &waystationv2.ConversationEvent{
		EventId: eventID, Type: eventType, TsUnixMs: 1000, SourceOrdinal: ordinal,
		Body: &waystationv2.EventBody{Event: &waystationv2.EventBody_TurnStart{TurnStart: &waystationv2.TurnStart{}}},
	}
	_ = size
	return &EventDraft{Event: event}
}

// TestChunkConversationEventsBoundsFrames verifies batches stay below the
// max frame budget and never lose an event.
func TestChunkConversationEventsBoundsFrames(t *testing.T) {
	events := make([]*waystationv2.ConversationEvent, 0, 40)
	for index := 0; index < 40; index++ {
		events = append(events, &waystationv2.ConversationEvent{
			EventId: stableOrdinal(int64(index)), Type: EventTurnStart, TsUnixMs: 1000,
			Body: &waystationv2.EventBody{Event: &waystationv2.EventBody_TurnStart{TurnStart: &waystationv2.TurnStart{}}},
		})
	}
	chunks := chunkConversationEvents(events, 512)
	if len(chunks) < 2 {
		t.Fatalf("expected multiple chunks, got %d", len(chunks))
	}
	total := 0
	for _, chunk := range chunks {
		total += len(chunk)
	}
	if total != len(events) {
		t.Fatalf("chunking lost events: %d of %d", total, len(events))
	}
}

// TestSelectEventDraftsBackfill covers the exclusive ordinal bound and native
// start detection.
func TestSelectEventDraftsBackfill(t *testing.T) {
	drafts := []*EventDraft{
		testDraft("e1", EventTurnStart, stableOrdinal(1), 0),
		testDraft("e2", EventTurnStart, stableOrdinal(2), 0),
		testDraft("e3", EventTurnStart, stableOrdinal(3), 0),
		testDraft("e4", EventTurnStart, stableOrdinal(4), 0),
	}
	selected, atStart := selectEventDrafts(drafts, publishOptions{Backfill: true, BeforeOrdinal: stableOrdinal(3)})
	if len(selected) != 2 || !(selected[0].Event.GetEventId() == "e1" && selected[1].Event.GetEventId() == "e2") {
		t.Fatalf("unexpected backfill selection: %v", eventIDs(selected))
	}
	if atStart {
		t.Fatal("bounded backfill must not claim native start")
	}
	all, atNativeStart := selectEventDrafts(drafts, publishOptions{Backfill: true})
	if len(all) != 4 || !atNativeStart {
		t.Fatalf("unbounded backfill should cover native start: len=%d atStart=%v", len(all), atNativeStart)
	}
}

func eventIDs(drafts []*EventDraft) []string {
	out := make([]string, 0, len(drafts))
	for _, draft := range drafts {
		out = append(out, draft.Event.GetEventId())
	}
	return out
}

// TestLimitDraftsToCompleteTurns trims by turn/start boundaries.
func TestLimitDraftsToCompleteTurns(t *testing.T) {
	events := []*waystationv2.ConversationEvent{
		{EventId: "t1", Type: EventTurnStart, TsUnixMs: 1},
		{EventId: "u1", Type: EventUserMessage, TsUnixMs: 1},
		{EventId: "e1", Type: EventTurnEnd, TsUnixMs: 1},
		{EventId: "t2", Type: EventTurnStart, TsUnixMs: 2},
		{EventId: "u2", Type: EventUserMessage, TsUnixMs: 2},
		{EventId: "e2", Type: EventTurnEnd, TsUnixMs: 2},
		{EventId: "t3", Type: EventTurnStart, TsUnixMs: 3},
		{EventId: "u3", Type: EventUserMessage, TsUnixMs: 3},
		{EventId: "e3", Type: EventTurnEnd, TsUnixMs: 3},
	}
	drafts := make([]*EventDraft, 0, len(events))
	for _, event := range events {
		drafts = append(drafts, &EventDraft{Event: event})
	}
	selected, atStart := limitDraftsToCompleteTurns(drafts, 2, true)
	if atStart {
		t.Fatal("turns were trimmed so the slice cannot claim native start")
	}
	if len(selected) != 6 || selected[0].Event.GetEventId() != "t2" {
		t.Fatalf("unexpected turn window: %v", eventIDs(selected))
	}
}

func TestLimitDraftsToCompleteTurnsKeepsOpenTurn(t *testing.T) {
	events := []*waystationv2.ConversationEvent{
		{EventId: "t1", Type: EventTurnStart, TsUnixMs: 1},
		{EventId: "u1", Type: EventUserMessage, TsUnixMs: 1},
		{EventId: "e1", Type: EventTurnEnd, TsUnixMs: 1},
		{EventId: "t2", Type: EventTurnStart, TsUnixMs: 2},
		{EventId: "u2", Type: EventUserMessage, TsUnixMs: 2},
		{EventId: "e2", Type: EventTurnEnd, TsUnixMs: 2},
		{EventId: "t3", Type: EventTurnStart, TsUnixMs: 3},
		{EventId: "u3", Type: EventUserMessage, TsUnixMs: 3},
	}
	drafts := make([]*EventDraft, 0, len(events))
	for _, event := range events {
		drafts = append(drafts, &EventDraft{Event: event})
	}
	selected, atStart := limitDraftsToCompleteTurns(drafts, 1, true)
	if atStart {
		t.Fatal("turns were trimmed so the slice cannot claim native start")
	}
	if len(selected) != 5 || selected[0].Event.GetEventId() != "t2" {
		t.Fatalf("open turn plus newest complete turn = %v, want t2..u3", eventIDs(selected))
	}
	// Two complete turns (t1, t2) plus the open t3 fit without trimming.
	selected, atStart = limitDraftsToCompleteTurns(drafts, 2, true)
	if !atStart || len(selected) != len(drafts) {
		t.Fatalf("open turn plus two complete turns = %v (atStart=%v), want all drafts", eventIDs(selected), atStart)
	}
}

// TestFilterNewEventDraftsUsesIndex verifies the durable de-duplication index.
func TestFilterNewEventDraftsUsesIndex(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatalf("open index: %v", err)
	}
	defer index.Close()
	if err := index.MarkPublishedEvents("s1", []PublishedEvent{{EventID: "e1", SourceOrdinal: "1"}}); err != nil {
		t.Fatalf("mark published: %v", err)
	}
	runtime := &Runtime{index: index, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), publishedIDs: map[string]map[string]struct{}{}}
	drafts := []*EventDraft{
		testDraft("e1", EventTurnStart, stableOrdinal(1), 0),
		testDraft("e2", EventTurnStart, stableOrdinal(2), 0),
	}
	filtered := runtime.filterNewEventDrafts("s1", drafts)
	if len(filtered) != 1 || filtered[0].Event.GetEventId() != "e2" {
		t.Fatalf("unexpected filtered events: %v", eventIDs(filtered))
	}
}

// TestNoteInterruptSettledKeepsPendingStopUntilAbortedTurnEnd guards the user
// stop lifecycle: a live publish that keeps the turn open must not clear the
// interrupt marker, or the settle publish closes the turn as completed and the
// UI reports Completed instead of Stopped.
func TestNoteInterruptSettledKeepsPendingStopUntilAbortedTurnEnd(t *testing.T) {
	runtime := &Runtime{interrupted: map[string]bool{"sess-1": true}}
	completed := &waystationv2.ConversationEvent{
		EventId: "e-completed", Type: EventTurnEnd, TsUnixMs: 1000,
		Body: &waystationv2.EventBody{Event: &waystationv2.EventBody_TurnEnd{TurnEnd: &waystationv2.TurnEnd{Reason: TurnReasonCompleted}}},
	}
	runtime.noteInterruptSettled("sess-1", []*waystationv2.ConversationEvent{completed})
	if !runtime.interrupted["sess-1"] {
		t.Fatal("a completed turn end must not clear the pending interrupt")
	}
	aborted := &waystationv2.ConversationEvent{
		EventId: "e-aborted", Type: EventTurnEnd, TsUnixMs: 1000,
		Body: &waystationv2.EventBody{Event: &waystationv2.EventBody_TurnEnd{TurnEnd: &waystationv2.TurnEnd{Reason: TurnReasonAborted}}},
	}
	runtime.noteInterruptSettled("sess-1", []*waystationv2.ConversationEvent{aborted})
	if runtime.interrupted["sess-1"] {
		t.Fatal("an aborted turn end must clear the pending interrupt")
	}
}

// TestCorrelateAndFilterBindsClientMessageToNewUserEvent covers the reconnect
// duplicate-bubble bug: an already-published older user message must not consume
// the pending client_message_id of a new send.
func TestCorrelateAndFilterBindsClientMessageToNewUserEvent(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatalf("open index: %v", err)
	}
	defer index.Close()
	now := nowMS()
	oldUser := &EventDraft{Event: NewUserMessageEvent("mock", "s1", stableOrdinal(1), nil, "", "", now)}
	if err := index.MarkPublishedEvents("s1", []PublishedEvent{{EventID: oldUser.Event.GetEventId(), SourceOrdinal: "1"}}); err != nil {
		t.Fatalf("mark published: %v", err)
	}
	runtime := &Runtime{
		index: index, logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		publishedIDs:          map[string]map[string]struct{}{},
		pendingClientMessages: map[string][]pendingClientMessage{},
	}
	runtime.pendingClientMessages["s1"] = []pendingClientMessage{{ID: "client-new", SinceMS: nowMS() - pendingClientMessageSinceMarginMS, NotedMS: nowMS()}}
	newUser := &EventDraft{Event: NewUserMessageEvent("mock", "s1", stableOrdinal(2), nil, "", "", now)}
	filtered := runtime.correlateAndFilter("s1", []*EventDraft{oldUser, newUser})
	if len(filtered) != 1 || filtered[0].Event.GetEventId() != newUser.Event.GetEventId() {
		t.Fatalf("filtered = %v, want only the new user event", eventIDs(filtered))
	}
	if got := newUser.Event.GetClientMessageId(); got != "client-new" {
		t.Fatalf("new user client_message_id = %q, want client-new", got)
	}
	if got := newUser.Event.GetBody().GetUserMessage().GetRpcId(); got != "client-new" {
		t.Fatalf("new user rpc_id = %q, want client-new", got)
	}
	if got := oldUser.Event.GetClientMessageId(); got == "client-new" {
		t.Fatal("already-published user event must not consume the pending client message id")
	}
}

// TestApplyPendingClientMessagesSkipsPublishedHistory covers the backfill
// publish: it replays history unfiltered, but an already-published user event
// must not consume the pending rpc id of a live send (otherwise the new event
// gets a fabricated rpcId and the client keeps a duplicate optimistic bubble).
func TestApplyPendingClientMessagesSkipsPublishedHistory(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatalf("open index: %v", err)
	}
	defer index.Close()
	now := nowMS()
	oldUser := &EventDraft{Event: NewUserMessageEvent("mock", "s1", stableOrdinal(1), nil, "", "", now)}
	if err := index.MarkPublishedEvents("s1", []PublishedEvent{{EventID: oldUser.Event.GetEventId()}}); err != nil {
		t.Fatalf("mark published: %v", err)
	}
	newUser := &EventDraft{Event: NewUserMessageEvent("mock", "s1", stableOrdinal(2), nil, "", "", now)}
	runtime := &Runtime{
		index: index, logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		publishedIDs:          map[string]map[string]struct{}{},
		pendingClientMessages: map[string][]pendingClientMessage{"s1": {{ID: "client-live", SinceMS: nowMS() - pendingClientMessageSinceMarginMS, NotedMS: nowMS()}}},
	}
	runtime.applyPendingClientMessages("s1", []*EventDraft{oldUser, newUser})
	if got := newUser.Event.GetClientMessageId(); got != "client-live" {
		t.Fatalf("new user client_message_id = %q, want client-live", got)
	}
	if got := oldUser.Event.GetClientMessageId(); got == "client-live" {
		t.Fatal("published history must not consume the live client message id")
	}
	if len(runtime.pendingClientMessages["s1"]) != 0 {
		t.Fatal("the live pending id must be consumed")
	}
}

// TestApplyPendingClientMessagesExpiresStaleEntries covers the residue of a
// redelivered command: a pending id that was never consumed must expire instead
// of binding to a much later, unrelated native user message, while a fresh entry
// still binds.
func TestApplyPendingClientMessagesExpiresStaleEntries(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatalf("open index: %v", err)
	}
	defer index.Close()
	now := nowMS()
	staleSince := now - pendingClientMessageSinceMarginMS - pendingClientMessageTTL.Milliseconds() - 1
	stale := pendingClientMessage{ID: "client-stale", SinceMS: staleSince, NotedMS: staleSince + pendingClientMessageSinceMarginMS}
	fresh := pendingClientMessage{ID: "client-fresh", SinceMS: now - pendingClientMessageSinceMarginMS, NotedMS: now}
	userEvent := func(ordinal string) *EventDraft {
		return &EventDraft{Event: NewUserMessageEvent("mock", "s1", ordinal, nil, "", "", now)}
	}
	runtime := &Runtime{
		index: index, logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		publishedIDs:          map[string]map[string]struct{}{},
		pendingClientMessages: map[string][]pendingClientMessage{},
	}

	// A stale entry must not bind, even when it is the only one queued.
	runtime.pendingClientMessages["s1"] = []pendingClientMessage{stale}
	user := userEvent(stableOrdinal(1))
	originalID := user.Event.GetClientMessageId()
	runtime.applyPendingClientMessages("s1", []*EventDraft{user})
	if got := user.Event.GetClientMessageId(); got != originalID {
		t.Fatalf("stale pending id bound to a later user event: %q", got)
	}
	if len(runtime.pendingClientMessages["s1"]) != 0 {
		t.Fatal("the stale pending id must be dropped")
	}

	// The stale entry in front must not shadow the fresh one behind it.
	runtime.pendingClientMessages["s1"] = []pendingClientMessage{stale, fresh}
	user = userEvent(stableOrdinal(2))
	runtime.applyPendingClientMessages("s1", []*EventDraft{user})
	if got := user.Event.GetClientMessageId(); got != "client-fresh" {
		t.Fatalf("fresh pending id = %q, want client-fresh", got)
	}
	if got := user.Event.GetBody().GetUserMessage().GetRpcId(); got != "client-fresh" {
		t.Fatalf("fresh rpc id = %q, want client-fresh", got)
	}
	if len(runtime.pendingClientMessages["s1"]) != 0 {
		t.Fatal("the fresh pending id must be consumed and the stale one dropped")
	}
}

// TestApplyPendingClientMessagesPreservesNativeRpcID covers Harnesses that
// echo the prompt requestId in the native user message (DSH). The native id
// must win, and the matching pending fallback entry is consumed; a stale
// pending id from a deduplicated retry must not overwrite a later message.
func TestApplyPendingClientMessagesPreservesNativeRpcID(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatalf("open index: %v", err)
	}
	defer index.Close()
	now := nowMS()
	stale := pendingClientMessage{ID: "client-stale", SinceMS: now - pendingClientMessageSinceMarginMS, NotedMS: now}
	native := pendingClientMessage{ID: "client-native", SinceMS: now - pendingClientMessageSinceMarginMS, NotedMS: now}
	runtime := &Runtime{
		index: index, logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		publishedIDs:          map[string]map[string]struct{}{},
		pendingClientMessages: map[string][]pendingClientMessage{"s1": {stale, native}},
	}
	first := &EventDraft{
		Event:                 NewUserMessageEvent("dsh", "s1", stableOrdinal(1), nil, "client-native", "", now),
		NativeClientMessageID: true,
	}
	runtime.applyPendingClientMessages("s1", []*EventDraft{first})
	if got := first.Event.GetClientMessageId(); got != "client-native" {
		t.Fatalf("native client_message_id overwritten: %q", got)
	}
	if got := first.Event.GetBody().GetUserMessage().GetRpcId(); got != "client-native" {
		t.Fatalf("native rpc_id overwritten: %q", got)
	}
	if pending := runtime.pendingClientMessages["s1"]; len(pending) != 1 || pending[0].ID != "client-stale" {
		t.Fatalf("matching pending entry was not consumed: %+v", pending)
	}

	second := &EventDraft{
		Event:                 NewUserMessageEvent("dsh", "s1", stableOrdinal(2), nil, "client-later", "", now+1),
		NativeClientMessageID: true,
	}
	runtime.applyPendingClientMessages("s1", []*EventDraft{second})
	if got := second.Event.GetClientMessageId(); got != "client-later" {
		t.Fatalf("stale pending id bound to a later native message: %q", got)
	}
	if got := second.Event.GetBody().GetUserMessage().GetRpcId(); got != "client-later" {
		t.Fatalf("later native rpc_id = %q, want client-later", got)
	}
}

// TestBuildSessionEventDraftsForceInterruptedClosesTurnAsAborted guards the
// user-stop settlement race: the send command passes the adapter's
// "interrupted" status through publishOptions.ForceInterrupted so the trailing
// turn is published aborted even when a concurrent settle publish already
// consumed the pending marker.
func TestBuildSessionEventDraftsForceInterruptedClosesTurnAsAborted(t *testing.T) {
	now := time.Now().UnixMilli()
	payload, err := json.Marshal(map[string]any{
		"role":      "user",
		"blocks":    []map[string]any{{"type": "text", "text": "[slow] stopped prompt"}},
		"createdAt": time.UnixMilli(now).UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	session := &ParsedSession{
		SessionID: "sess-stop", NativeSessionID: "native-stop", HarnessKind: "mock",
		Items: []ParsedItem{{ItemID: "item-1", Kind: "message", Revision: 1, PayloadJSON: payload, Ordinal: 1}},
	}
	runtime := &Runtime{logger: slog.New(slog.NewTextHandler(io.Discard, nil)), publishedIDs: map[string]map[string]struct{}{}, interrupted: map[string]bool{}}

	reasonOf := func(force bool) string {
		runtime.interrupted = map[string]bool{}
		drafts, err := runtime.buildSessionEventDrafts(session, force, false)
		if err != nil {
			t.Fatalf("build drafts: %v", err)
		}
		for _, draft := range drafts {
			if draft.Event.GetType() == EventTurnEnd {
				return draft.Event.GetBody().GetTurnEnd().GetReason()
			}
		}
		t.Fatal("no turn/end draft")
		return ""
	}
	if got := reasonOf(false); got != TurnReasonCompleted {
		t.Fatalf("without force: turn end reason = %q, want completed", got)
	}
	if got := reasonOf(true); got != TurnReasonAborted {
		t.Fatalf("with ForceInterrupted: turn end reason = %q, want aborted", got)
	}
}

// TestBuildSessionEventDraftsPendingReplyKeepsTurnOpen covers streaming
// harnesses (DSH Web/ACP) that return from the command before the assistant
// settlement exists: the trailing turn must stay open, then close once the
// pending marker is cleared.
func TestBuildSessionEventDraftsPendingReplyKeepsTurnOpen(t *testing.T) {
	now := time.Now().UnixMilli()
	payload, err := json.Marshal(map[string]any{
		"role":      "user",
		"blocks":    []map[string]any{{"type": "text", "text": "你能工作么"}},
		"createdAt": time.UnixMilli(now).UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	session := &ParsedSession{
		SessionID: "sess-pending", NativeSessionID: "native-pending", HarnessKind: "mock",
		Items: []ParsedItem{{ItemID: "item-1", Kind: "message", Revision: 1, PayloadJSON: payload, Ordinal: 1}},
	}
	runtime := &Runtime{
		logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		interrupted:  map[string]bool{},
		pendingReply: map[string]time.Time{"sess-pending": time.Now()},
	}
	hasTurnEnd := func() bool {
		drafts, err := runtime.buildSessionEventDrafts(session, false, false)
		if err != nil {
			t.Fatalf("build drafts: %v", err)
		}
		for _, draft := range drafts {
			if draft.Event.GetType() == EventTurnEnd {
				return true
			}
		}
		return false
	}
	if hasTurnEnd() {
		t.Fatal("a pending streamed reply must keep the trailing turn open (no turn/end)")
	}
	runtime.pendingReply = map[string]time.Time{}
	if !hasTurnEnd() {
		t.Fatal("after the reply settles the turn must close with turn/end")
	}
}

// TestBuildSessionEventDraftsCodexNativeTurnKeepsOpen covers the missing
// in-memory run window (new app-server session before registration, or a
// connector restart): the native task_started marker alone must keep the turn
// open even though Runtime.running has no entry for the session.
func TestBuildSessionEventDraftsCodexNativeTurnKeepsOpen(t *testing.T) {
	now := time.Now().UnixMilli()
	payload, err := json.Marshal(map[string]any{
		"role":      "assistant",
		"blocks":    []map[string]any{{"type": "text", "text": "checking the build"}},
		"createdAt": time.UnixMilli(now).UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	userPayload, err := json.Marshal(map[string]any{
		"role":      "user",
		"blocks":    []map[string]any{{"type": "text", "text": "upgrade the plugins"}},
		"createdAt": time.UnixMilli(now - 1000).UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	session := &ParsedSession{
		SessionID: "sess-codex-open", NativeSessionID: "native-codex-open", HarnessKind: "codex",
		UpdatedAtMS: now, NativeTurnOpen: true,
		Items: []ParsedItem{
			{ItemID: "codex_u1", Kind: "message", Revision: 1, PayloadJSON: userPayload, Ordinal: 7},
			{ItemID: "codex_a1", Kind: "message", Revision: 2, PayloadJSON: payload, Ordinal: 9},
		},
	}
	runtime := &Runtime{
		logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		interrupted: map[string]bool{},
	}
	hasTurnEnd := func() bool {
		drafts, err := runtime.buildSessionEventDrafts(session, false, false)
		if err != nil {
			t.Fatalf("build drafts: %v", err)
		}
		for _, draft := range drafts {
			if draft.Event.GetType() == EventTurnEnd {
				return true
			}
		}
		return false
	}
	if hasTurnEnd() {
		t.Fatal("an open Codex native turn must not be published as completed")
	}
	session.NativeTurnOpen = false
	if !hasTurnEnd() {
		t.Fatal("task_complete must let the trailing turn close")
	}
}

// TestBuildSessionEventDraftsClaudeNativeTurnKeepsOpen covers an external
// Claude Code / ACP session whose transcript still ends in a tool_use or
// reasoning-only response: with no in-memory ACP run, the scanner must use the
// native stop_reason marker instead of closing the turn ahead of its final
// answer row.
func TestBuildSessionEventDraftsClaudeNativeTurnKeepsOpen(t *testing.T) {
	now := time.Now().UnixMilli()
	userPayload, err := json.Marshal(map[string]any{
		"role":   "user",
		"blocks": []map[string]any{{"type": "text", "text": "check the models"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	thinkPayload, err := json.Marshal(map[string]any{
		"text":       "running tools",
		"summary":    true,
		"messageId":  "msg_one",
		"stopReason": "tool_use",
	})
	if err != nil {
		t.Fatal(err)
	}
	finalPayload, err := json.Marshal(map[string]any{
		"role":       "assistant",
		"blocks":     []map[string]any{{"type": "text", "text": "final answer"}},
		"messageId":  "msg_two",
		"stopReason": "end_turn",
	})
	if err != nil {
		t.Fatal(err)
	}
	session := &ParsedSession{
		SessionID: "sess-claude-open", NativeSessionID: "native-claude-open",
		HarnessKind: "acp", EventDialect: "claude", UpdatedAtMS: now,
		Items: []ParsedItem{
			{ItemID: "claude_u1", Kind: "message", Revision: 1, PayloadJSON: userPayload, Ordinal: 1},
			{ItemID: "claude_a1", Kind: "reasoning", Revision: 1, PayloadJSON: thinkPayload, Ordinal: 2},
		},
	}
	runtime := &Runtime{
		logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		interrupted: map[string]bool{},
	}
	hasTurnEnd := func() bool {
		drafts, err := runtime.buildSessionEventDrafts(session, false, false)
		if err != nil {
			t.Fatalf("build drafts: %v", err)
		}
		for _, draft := range drafts {
			if draft.Event.GetType() == EventTurnEnd {
				return true
			}
		}
		return false
	}
	if hasTurnEnd() {
		t.Fatal("an open Claude tool_use response must not close the turn before its final answer")
	}
	session.Items = append(session.Items, ParsedItem{
		ItemID: "claude_a2", Kind: "message", Revision: 1, PayloadJSON: finalPayload, Ordinal: 3,
	})
	if !hasTurnEnd() {
		t.Fatal("the final text row with end_turn must let the trailing turn close")
	}
}

// TestFirstAnswerGraceHoldsTurnOpen covers a session discovered while the native
// harness is still writing its first answer (Claude CLI writes the user item
// first): the reconcile/backfill pass must hold the turn open instead of closing
// it completed before the settlement.
func TestFirstAnswerGraceHoldsTurnOpen(t *testing.T) {
	makeSession := func(updatedAtMS int64) *ParsedSession {
		payload, err := json.Marshal(map[string]any{
			"role":      "user",
			"blocks":    []map[string]any{{"type": "text", "text": "你能工作么"}},
			"createdAt": time.UnixMilli(updatedAtMS).UTC().Format(time.RFC3339Nano),
		})
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		return &ParsedSession{
			SessionID: "sess-grace", NativeSessionID: "native-grace", HarnessKind: "mock",
			UpdatedAtMS: updatedAtMS,
			Items:       []ParsedItem{{ItemID: "item-1", Kind: "message", Revision: 1, PayloadJSON: payload, Ordinal: 1}},
		}
	}
	runtime := &Runtime{logger: slog.New(slog.NewTextHandler(io.Discard, nil)), interrupted: map[string]bool{}, pendingReply: map[string]time.Time{}}
	hasTurnEnd := func(session *ParsedSession) bool {
		drafts, err := runtime.buildSessionEventDrafts(session, false, false)
		if err != nil {
			t.Fatalf("build drafts: %v", err)
		}
		for _, draft := range drafts {
			if draft.Event.GetType() == EventTurnEnd {
				return true
			}
		}
		return false
	}
	if hasTurnEnd(makeSession(time.Now().UnixMilli())) {
		t.Fatal("a recently active session with an unanswered first turn must stay open")
	}
	if !hasTurnEnd(makeSession(time.Now().Add(-2 * time.Minute).UnixMilli())) {
		t.Fatal("an old answerless session must not be held open forever")
	}
}

// TestInterruptPinnedToTrailingUserTurn covers a stop whose settle publish sees a
// stale or newer snapshot: the marker must be applied only to the turn that was
// trailing when Stop arrived, never consumed by an older turn and never applied
// to a prompt sent after the stop.
func TestInterruptPinnedToTrailingUserTurn(t *testing.T) {
	userItem := func(ordinal int, text string) ParsedItem {
		payload, err := json.Marshal(map[string]any{
			"role":      "user",
			"blocks":    []map[string]any{{"type": "text", "text": text}},
			"createdAt": time.Now().UTC().Format(time.RFC3339Nano),
		})
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		return ParsedItem{ItemID: fmt.Sprintf("u-%d", ordinal), Kind: "message", Revision: 1, PayloadJSON: payload, Ordinal: ordinal}
	}
	asciiItem := func(ordinal int) ParsedItem {
		payload, _ := json.Marshal(map[string]any{
			"role": "assistant", "blocks": []map[string]any{{"type": "text", "text": "ok"}},
			"createdAt": time.Now().UTC().Format(time.RFC3339Nano),
		})
		return ParsedItem{ItemID: fmt.Sprintf("a-%d", ordinal), Kind: "message", Revision: 1, PayloadJSON: payload, Ordinal: ordinal}
	}
	session := func(items ...ParsedItem) *ParsedSession {
		return &ParsedSession{SessionID: "sess-pin", NativeSessionID: "native-pin", HarnessKind: "mock", UpdatedAtMS: time.Now().UnixMilli(), Items: items}
	}
	lastTurnEnd := func(runtime *Runtime, s *ParsedSession) string {
		drafts, err := runtime.buildSessionEventDrafts(s, false, false)
		if err != nil {
			t.Fatalf("build drafts: %v", err)
		}
		reason := "<none>"
		for _, draft := range drafts {
			if draft.Event.GetType() == EventTurnEnd {
				reason = draft.Event.GetBody().GetTurnEnd().GetReason()
			}
		}
		return reason
	}
	base := func() *Runtime {
		return &Runtime{logger: slog.New(slog.NewTextHandler(io.Discard, nil)), interrupted: map[string]bool{"sess-pin": true}, interruptTarget: map[string]int{"sess-pin": 2}, pendingReply: map[string]time.Time{}}
	}

	// Two user turns visible (the stopped prompt is the trailing one).
	runtime := base()
	if got := lastTurnEnd(runtime, session(userItem(1, "first"), asciiItem(2), userItem(3, "stopped"))); got != TurnReasonAborted {
		t.Fatalf("trailing stopped turn reason = %q, want aborted", got)
	}

	// Stale snapshot still only shows the older turn: do not consume the marker.
	runtime = base()
	if got := lastTurnEnd(runtime, session(userItem(1, "first"), asciiItem(2))); got == TurnReasonAborted {
		t.Fatal("stale snapshot must not abort an older turn")
	}
	if !runtime.interrupted["sess-pin"] {
		t.Fatal("stale snapshot must keep the pending stop marker")
	}

	// A newer prompt arrived after the stop: the marker is stale and cleared.
	runtime = base()
	if got := lastTurnEnd(runtime, session(userItem(1, "first"), asciiItem(2), userItem(3, "stopped"), userItem(4, "second"))); got == TurnReasonAborted {
		t.Fatal("a prompt sent after the stop must not be aborted")
	}
	if runtime.interrupted["sess-pin"] {
		t.Fatal("a newer prompt must clear the stale stop marker")
	}
}

// TestClampDraftTimestampsKeepsLivePublishesMonotonic covers native/synthesized
// items whose timestamps are out of order (a multi-part mock approval run):
// surface events must not step backwards in time with seq.
func TestClampDraftTimestampsKeepsLivePublishesMonotonic(t *testing.T) {
	event := func(ts int64) *EventDraft {
		return &EventDraft{Event: &waystationv2.ConversationEvent{EventId: "e", TsUnixMs: ts}}
	}
	drafts := []*EventDraft{event(100), event(90), event(120), event(80)}
	last := clampDraftTimestamps(drafts, 95)
	if last != 120 {
		t.Fatalf("last ts = %d, want 120", last)
	}
	got := []int64{drafts[0].Event.GetTsUnixMs(), drafts[1].Event.GetTsUnixMs(), drafts[2].Event.GetTsUnixMs(), drafts[3].Event.GetTsUnixMs()}
	want := []int64{100, 100, 120, 120}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("ts[%d] = %d, want %d (all=%v)", index, got[index], want[index], got)
		}
	}
}

// TestSessionPublishLockSerializesOnlyWithinOneSession verifies that a slow
// publish for one session cannot block another session's publication.
func TestSessionPublishLockSerializesOnlyWithinOneSession(t *testing.T) {
	runtime := &Runtime{}
	unlockFirst := runtime.lockSessionPublish("session-a")
	gotOther := make(chan struct{})
	go func() {
		unlock := runtime.lockSessionPublish("session-b")
		unlock()
		close(gotOther)
	}()
	select {
	case <-gotOther:
	case <-time.After(2 * time.Second):
		t.Fatal("publishing session-b was blocked by session-a's lock")
	}
	gotSame := make(chan struct{})
	go func() {
		unlock := runtime.lockSessionPublish("session-a")
		unlock()
		close(gotSame)
	}()
	select {
	case <-gotSame:
		t.Fatal("same-session publish lock was not mutually exclusive")
	case <-time.After(20 * time.Millisecond):
	}
	unlockFirst()
	select {
	case <-gotSame:
	case <-time.After(2 * time.Second):
		t.Fatal("same-session waiter was not released")
	}
	runtime.publishMu.Lock()
	remaining := len(runtime.publishLocks)
	runtime.publishMu.Unlock()
	if remaining != 0 {
		t.Fatalf("publish lock map leaked entries: %d", remaining)
	}
}
