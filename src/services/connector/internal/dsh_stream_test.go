package internal

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// dshStreamTestSession installs an open DSH turn on the fake DSH Web runtime so
// the live stream can resolve the durable turn/step ids it publishes under.
func dshStreamTestSession(t *testing.T, runtime *Runtime, items ...ParsedItem) *ParsedSession {
	t.Helper()
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	session := runtime.scan.ByID["dsh-session-1"]
	session.NativeTurnOpen = true
	session.Items = items
	return session
}

func dshStreamUserItem(text string) ParsedItem {
	payload, _ := json.Marshal(map[string]any{
		"role":      "user",
		"createdAt": "2026-01-02T03:04:05Z",
		"blocks":    []any{map[string]string{"type": "text", "text": text}},
	})
	return ParsedItem{ItemID: "stream-user-" + text, Kind: "message", Ordinal: 1, PayloadJSON: payload}
}

func dshStreamAssistantTextItem(text string, ordinal int) ParsedItem {
	payload, _ := json.Marshal(map[string]any{
		"role":      "assistant",
		"createdAt": "2026-01-02T03:04:06Z",
		"blocks":    []any{map[string]string{"type": "text", "text": text}},
	})
	return ParsedItem{ItemID: "stream-assistant-" + text, Kind: "message", Ordinal: ordinal, PayloadJSON: payload}
}

func dshStreamReasoningItem(text string, ordinal int) ParsedItem {
	payload, _ := json.Marshal(map[string]any{"text": text, "summary": true, "createdAt": "2026-01-02T03:04:06Z"})
	return ParsedItem{ItemID: "stream-reasoning-" + text, Kind: "reasoning", Ordinal: ordinal, PayloadJSON: payload}
}

func dshStreamToolCallItem(callID string, ordinal int) ParsedItem {
	payload, _ := json.Marshal(map[string]any{"toolName": "bash", "callId": callID, "status": "running", "input": "{}"})
	return ParsedItem{ItemID: "tool:" + callID, Kind: "tool_call", Ordinal: ordinal, PayloadJSON: payload}
}

// nextDSHDeltaEvents drains published frames until want assistant/delta events
// were observed; unrelated frames and batches are skipped.
func nextDSHDeltaEvents(t *testing.T, peer *wsPeer, want int) []*waystationv2.ConversationEvent {
	t.Helper()
	deadline := time.After(5 * time.Second)
	out := make([]*waystationv2.ConversationEvent, 0, want)
	seen := make([]string, 0, 8)
	for len(out) < want {
		select {
		case frame := <-peer.send:
			seen = append(seen, fmt.Sprintf("%T", frame.GetBody()))
			for _, event := range frame.GetEvents().GetEvents() {
				if event.GetType() == EventAssistantDelta {
					out = append(out, event)
				}
			}
		case <-deadline:
			t.Fatalf("observed %d assistant/delta events, want %d (frames=%v)", len(out), want, seen)
		}
	}
	return out
}

// dshDeltaChunkText returns the delta text and whether it is reasoning.
func dshDeltaChunkText(t *testing.T, event *waystationv2.ConversationEvent) (string, bool) {
	t.Helper()
	delta := event.GetBody().GetAssistantDelta()
	if delta == nil || delta.GetChunk() == nil {
		t.Fatalf("delta event has no chunk body: %v", event)
	}
	switch chunk := delta.GetChunk().GetChunk().(type) {
	case *waystationv2.ContentDelta_Text:
		return chunk.Text.GetText(), false
	case *waystationv2.ContentDelta_Reasoning:
		return chunk.Reasoning.GetText(), true
	default:
		t.Fatalf("unexpected delta chunk: %T", chunk)
		return "", false
	}
}

func dshStreamFollowFrame(streamID string, value any) map[string]any {
	return map[string]any{"type": "item", "streamId": streamID, "value": value}
}

func dshAssistantChunkFrame(chunk map[string]any) map[string]any {
	return map[string]any{"type": "assistant-stream", "frame": map[string]any{
		"type": "chunk", "attemptId": "attempt-1", "revision": 2, "index": 1, "time": nowMS(), "chunk": chunk,
	}}
}

// TestDSHAssistantStreamPublishesProvisionalDeltas drives a hermetic DSH Web
// Host over the mux socket and proves that live assistant-stream frames become
// assistant/delta events carrying the durable turn/step ids and the
// `stream:<turnId>:<stepId>` provisional message id.
func TestDSHAssistantStreamPublishesProvisionalDeltas(t *testing.T) {
	fake, cfg := newDSHEventsFake(t)
	runtime := dshWebTestRuntime(t, cfg)
	runtime.dshProbeFn = func(context.Context, Config) dshProbe { return dshProbe{Available: true} }
	peer := newV2TestPeer()
	session := dshStreamTestSession(t, runtime, dshStreamUserItem("stream this"))
	runtime.mu.Lock()
	runtime.peer = peer
	runtime.materialized[session.SessionID] = true
	runtime.mu.Unlock()

	startDSHEventsStream(t, fake, runtime)
	stream := runtime.startDSHWebAssistantStream(context.Background(), session.SessionID, session.NativeSessionID)
	if stream == nil {
		t.Fatal("live assistant stream did not start")
	}
	defer stream.Stop()

	open := fake.waitFollowOpen(t)
	if open["type"] != "open" || open["endpoint"] != dshStreamEndpoint {
		t.Fatalf("follow open frame = %#v", open)
	}
	streamID, _ := open["streamId"].(string)
	if streamID == "" || !strings.HasPrefix(streamID, dshStreamIDPrefix) {
		t.Fatalf("follow stream id = %q", streamID)
	}
	// The gateway descriptor names the single argument `request`; the Host
	// rejects an unwrapped SessionFollowRequest as gateway/arguments-invalid.
	assertJSONEqual(t,
		`{"args":{"request":{"address":{"kind":"session","sessionId":"session-native-1"},`+
			`"activate":true,"assistantStream":true,"maxMessages":1}}}`,
		open["payload"])

	turnID := nativeTurnID("dsh", session.SessionID, "turn:1")
	stepID := nativeStepID("dsh", session.SessionID, "turn:1.step:1")
	wantMessageID := ProvisionalStreamMessagePrefix + turnID + ":" + stepID

	fake.push(t, dshStreamFollowFrame(streamID, map[string]any{
		"type": "snapshot", "cursor": 0, "records": []any{}, "hasMore": false,
		"projections": map[string]any{}, "assistantStream": map[string]any{"revision": 0},
	}))
	fake.push(t, dshStreamFollowFrame(streamID, map[string]any{"type": "assistant-stream", "frame": map[string]any{
		"type": "start", "attemptId": "attempt-1", "revision": 1, "startedAfterSeq": 0, "turn": 1, "step": 1,
	}}))
	fake.push(t, dshStreamFollowFrame(streamID, dshAssistantChunkFrame(map[string]any{
		"type": "reasoning-delta", "index": 0, "text": "thinking ",
	})))
	fake.push(t, dshStreamFollowFrame(streamID, dshAssistantChunkFrame(map[string]any{
		"type": "text-delta", "index": 1, "text": "hello",
	})))
	// A block boundary forces a flush before the 100ms ticker would.
	fake.push(t, dshStreamFollowFrame(streamID, dshAssistantChunkFrame(map[string]any{
		"type": "block-end", "index": 1, "block": map[string]any{"type": "text", "text": "hello"},
	})))

	deltas := nextDSHDeltaEvents(t, peer, 2)
	for _, event := range deltas {
		if event.GetMessageId() != wantMessageID {
			t.Fatalf("delta message id = %q, want %q", event.GetMessageId(), wantMessageID)
		}
		if event.GetTurnId() != turnID || event.GetStepId() != stepID {
			t.Fatalf("delta turn/step = %q/%q, want %q/%q",
				event.GetTurnId(), event.GetStepId(), turnID, stepID)
		}
		if !event.GetIgnorable() {
			t.Fatal("live deltas must be ignorable")
		}
	}
	var reasoning, text string
	for _, event := range deltas {
		chunkText, isReasoning := dshDeltaChunkText(t, event)
		if isReasoning {
			reasoning += chunkText
		} else {
			text += chunkText
		}
	}
	if reasoning != "thinking " {
		t.Fatalf("reasoning deltas = %q", reasoning)
	}
	if text != "hello" {
		t.Fatalf("text deltas = %q", text)
	}

	// Chunks after the terminal frame must not resurrect the provisional
	// message: the durable settlement owns the step from now on.
	fake.push(t, dshStreamFollowFrame(streamID, map[string]any{"type": "assistant-stream", "frame": map[string]any{
		"type": "end", "attemptId": "attempt-1", "revision": 9, "index": 4,
		"outcome": map[string]any{"kind": "committed", "eventType": "assistant/message", "seq": 19},
	}}))
	fake.push(t, dshStreamFollowFrame(streamID, dshAssistantChunkFrame(map[string]any{
		"type": "text-delta", "index": 1, "text": "late",
	})))
	deadline := time.After(300 * time.Millisecond)
	for {
		select {
		case frame := <-peer.send:
			for _, event := range frame.GetEvents().GetEvents() {
				if event.GetType() == EventAssistantDelta {
					t.Fatalf("delta after stream end: %v", event)
				}
			}
		case <-deadline:
			return
		}
	}
}

// TestDSHAssistantStreamCoalescesAndToleratesUnknownChunks covers the local
// coalescing/throttling rules and the tolerance for chunk JSON shapes this
// bridge does not model yet.
func TestDSHAssistantStreamCoalescesAndToleratesUnknownChunks(t *testing.T) {
	_, cfg := newDSHEventsFake(t)
	runtime := dshWebTestRuntime(t, cfg)
	peer := newV2TestPeer()
	runtime.mu.Lock()
	runtime.peer = peer
	runtime.mu.Unlock()
	events := newDSHRemoteEvents(runtime)
	stream := newDSHAssistantStream(events, "dsh-session-1", "session-native-1", "unit-stream")
	stream.turnID, stream.stepID, stream.attemptID = "turn-unit", "step-unit", "attempt-1"

	// Unknown chunk kinds and malformed payloads must be ignored, not crash.
	for _, chunk := range []string{
		`{"type":"future-delta","index":0,"text":"ignored"}`,
		`{"type":"block-start","blockType":"text","index":0}`,
		`{"type":"tool-call-delta","index":1,"id":"call-1","name":"bash","argumentsDelta":"{"}`,
		`{"type":"usage","usage":{"inputTokens":1}}`,
		`{"type":"text-delta","index":0,"text":123}`,
		`not-json`,
	} {
		stream.consumeChunk(dshAssistantStreamFrame{Type: "chunk", Chunk: json.RawMessage(chunk)})
	}
	if len(stream.fragments) != 0 {
		t.Fatalf("unknown chunks accumulated fragments: %#v", stream.fragments)
	}

	// Contiguous deltas of one block coalesce into a single event per kind.
	stream.appendFragment(dshStreamChunk{Type: "text-delta", Index: 0, Text: "hello "})
	stream.appendFragment(dshStreamChunk{Type: "text-delta", Index: 0, Text: "world"})
	stream.appendFragment(dshStreamChunk{Type: "reasoning-delta", Index: 1, Text: "think"})
	stream.flush()

	deltas := nextDSHDeltaEvents(t, peer, 2)
	if text, isReasoning := dshDeltaChunkText(t, deltas[0]); isReasoning || text != "hello world" {
		t.Fatalf("first delta = %q reasoning=%v, want coalesced text", text, isReasoning)
	}
	if text, isReasoning := dshDeltaChunkText(t, deltas[1]); !isReasoning || text != "think" {
		t.Fatalf("second delta = %q reasoning=%v, want reasoning", text, isReasoning)
	}
	for _, event := range deltas {
		if event.GetMessageId() != "stream:turn-unit:step-unit" {
			t.Fatalf("message id = %q", event.GetMessageId())
		}
	}

	// An oversized delta is split into events that each fit the wire budget;
	// the concatenation must stay byte-identical.
	big := strings.Repeat("a", 2*dshStreamMaxFragmentBytes+17)
	stream.appendFragment(dshStreamChunk{Type: "text-delta", Index: 0, Text: big})
	stream.flush()
	// The flush is transient-only inside the 5s checkpoint window; force the
	// durable copy before asserting the round trip.
	stream.checkpointNow()
	var rebuilt strings.Builder
	for rebuilt.Len() < len(big) {
		for _, event := range nextDSHDeltaEvents(t, peer, 1) {
			text, _ := dshDeltaChunkText(t, event)
			rebuilt.WriteString(text)
		}
	}
	if rebuilt.String() != big {
		t.Fatalf("split delta round trip = %d bytes, want %d", rebuilt.Len(), len(big))
	}
}

// TestDSHStreamTargetIDsFollowsConverterSteps locks the contract that keeps the
// provisional id and the durable settlement identical: the target ids are the
// ids the scan converter will assign, which is not the Host's own step number.
func TestDSHStreamTargetIDsFollowsConverterSteps(t *testing.T) {
	const sessionID = "dsh-session-1"
	turnOne := nativeTurnID("dsh", sessionID, "turn:1")
	turnTwo := nativeTurnID("dsh", sessionID, "turn:2")
	stepOneOfTurnOne := nativeStepID("dsh", sessionID, "turn:1.step:1")
	stepTwoOfTurnOne := nativeStepID("dsh", sessionID, "turn:1.step:2")
	stepOneOfTurnTwo := nativeStepID("dsh", sessionID, "turn:2.step:1")

	tests := []struct {
		name       string
		items      []ParsedItem
		wantTurnID string
		wantStepID string
		wantOK     bool
	}{
		{
			name:       "first step of a new turn",
			items:      []ParsedItem{dshStreamUserItem("first")},
			wantTurnID: turnOne,
			wantStepID: stepOneOfTurnOne,
			wantOK:     true,
		},
		{
			name: "tool-result step settled, next model step begins a new converter step",
			items: []ParsedItem{
				dshStreamUserItem("use a tool"),
				dshStreamReasoningItem("plan", 2),
				dshStreamToolCallItem("call-1", 3),
			},
			wantTurnID: turnOne,
			wantStepID: stepTwoOfTurnOne,
			wantOK:     true,
		},
		{
			name: "open step without tools extends itself",
			items: []ParsedItem{
				dshStreamUserItem("just answer"),
				dshStreamAssistantTextItem("first half", 2),
			},
			wantTurnID: turnOne,
			wantStepID: stepOneOfTurnOne,
			wantOK:     true,
		},
		{
			name: "second turn after a settled first turn",
			items: []ParsedItem{
				dshStreamUserItem("first"),
				dshStreamAssistantTextItem("done", 2),
				{ItemID: "stream-user-second", Kind: "message", Ordinal: 3, PayloadJSON: []byte(
					`{"role":"user","createdAt":"2026-01-02T03:04:07Z","blocks":[{"type":"text","text":"second"}]}`)},
			},
			wantTurnID: turnTwo,
			wantStepID: stepOneOfTurnTwo,
			wantOK:     true,
		},
		{
			name:   "no user message means no open turn",
			items:  nil,
			wantOK: false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			session := &ParsedSession{
				SessionID: sessionID, NativeSessionID: "session-native-1", HarnessKind: "dsh",
				NativeTurnOpen: true, UpdatedAtMS: 1760000000000, Items: test.items,
			}
			turnID, stepID, ok := dshStreamTargetIDsForSession(session)
			if ok != test.wantOK {
				t.Fatalf("ok = %v, want %v", ok, test.wantOK)
			}
			if !ok {
				return
			}
			if turnID != test.wantTurnID || stepID != test.wantStepID {
				t.Fatalf("target = %q/%q, want %q/%q", turnID, stepID, test.wantTurnID, test.wantStepID)
			}
			if !strings.HasPrefix(ProvisionalStreamMessagePrefix+turnID+":"+stepID, "stream:"+turnID+":") {
				t.Fatal("provisional message id must start with stream:<turnId>:")
			}
		})
	}
}

// TestDSHAssistantStreamClosedOnGenerationLoss proves a mux reconnect ends the
// live stream instead of leaving its consumer goroutine behind.
func TestDSHAssistantStreamClosedOnGenerationLoss(t *testing.T) {
	fake, cfg := newDSHEventsFake(t)
	runtime := dshWebTestRuntime(t, cfg)
	runtime.dshProbeFn = func(context.Context, Config) dshProbe { return dshProbe{Available: true} }
	session := dshStreamTestSession(t, runtime, dshStreamUserItem("stream this"))
	runtime.mu.Lock()
	runtime.peer = newV2TestPeer()
	runtime.materialized[session.SessionID] = true
	runtime.mu.Unlock()
	startDSHEventsStream(t, fake, runtime)

	stream := runtime.startDSHWebAssistantStream(context.Background(), session.SessionID, session.NativeSessionID)
	if stream == nil {
		t.Fatal("live assistant stream did not start")
	}
	defer stream.Stop()
	fake.waitFollowOpen(t)
	fake.dropConnections()
	select {
	case <-stream.stop:
	case <-time.After(5 * time.Second):
		t.Fatal("live assistant stream was not closed on mux generation loss")
	}
}

// TestDSHAssistantStreamUnavailableKeepsDurablePath covers the gate: no
// materialized session, no mux connection, or the env switch keeps the stream
// off so the durable scan is the only publisher.
func TestDSHAssistantStreamUnavailableKeepsDurablePath(t *testing.T) {
	fake, cfg := newDSHEventsFake(t)
	runtime := dshWebTestRuntime(t, cfg)
	session := dshStreamTestSession(t, runtime, dshStreamUserItem("hello"))

	// Session not mirrored by the AW Server.
	if stream := runtime.startDSHWebAssistantStream(context.Background(), session.SessionID, session.NativeSessionID); stream != nil {
		t.Fatal("an unmaterialized session must not stream")
	}
	// Materialized but the mux is not connected yet.
	runtime.mu.Lock()
	runtime.materialized[session.SessionID] = true
	runtime.mu.Unlock()
	if stream := runtime.startDSHWebAssistantStream(context.Background(), session.SessionID, session.NativeSessionID); stream != nil {
		t.Fatal("a disconnected event mux must not stream")
	}
	// Env switch off wins over an otherwise available stream.
	startDSHEventsStream(t, fake, runtime)
	t.Setenv(dshStreamingEnvVar, "0")
	if stream := runtime.startDSHWebAssistantStream(context.Background(), session.SessionID, session.NativeSessionID); stream != nil {
		t.Fatal("WAYSTATION_DSH_STREAMING=0 must disable live streaming")
	}
	t.Setenv(dshStreamingEnvVar, "1")
	stream := runtime.startDSHWebAssistantStream(context.Background(), session.SessionID, session.NativeSessionID)
	if stream == nil {
		t.Fatal("live streaming must start when enabled and available")
	}
	stream.Stop()
}

func dshStreamTurnStartItem(turn, ordinal int) ParsedItem {
	payload, _ := json.Marshal(map[string]any{"turn": turn, "createdAt": "2026-01-02T03:04:05Z"})
	return ParsedItem{ItemID: fmt.Sprintf("stream-turn-start-%d", turn), Kind: "turn_start", Ordinal: ordinal, PayloadJSON: payload}
}

func TestDSHStreamTargetIDsUseNativeTurnKey(t *testing.T) {
	const sessionID = "dsh-native-turn-session"
	nativeKey := dshNativeTurnKey(18)
	wantTurnID := nativeTurnID("dsh", sessionID, nativeKey)
	wantStep1 := nativeStepID("dsh", sessionID, nativeKey+".step:1")
	wantStep2 := nativeStepID("dsh", sessionID, nativeKey+".step:2")
	turnStart := dshStreamTurnStartItem(18, 1)
	userItem := dshStreamUserItem("native turn prompt")
	userItem.Ordinal = 2
	base := &ParsedSession{
		SessionID: sessionID, NativeSessionID: "native-dsh-18", HarnessKind: "dsh",
		NativeTurnOpen: true, UpdatedAtMS: 1760000000000,
		Items: []ParsedItem{turnStart, userItem},
	}
	turnID, stepID, ok := dshStreamTargetIDsForSession(base)
	if !ok || turnID != wantTurnID || stepID != wantStep1 {
		t.Fatalf("native turn target = %q/%q ok=%v, want %q/%q", turnID, stepID, ok, wantTurnID, wantStep1)
	}
	// Multi-step turn: after a tool call settles step 1, the next model step is
	// predicted as native-turn:18.step:2.
	mid := *base
	mid.Items = append(append([]ParsedItem(nil), base.Items...),
		dshStreamReasoningItem("plan", 3),
		dshStreamToolCallItem("call-1", 4),
	)
	turnID, stepID, ok = dshStreamTargetIDsForSession(&mid)
	if !ok || turnID != wantTurnID || stepID != wantStep2 {
		t.Fatalf("multi-step native target = %q/%q ok=%v, want %q/%q", turnID, stepID, ok, wantTurnID, wantStep2)
	}
	full := *base
	full.Items = append(append([]ParsedItem(nil), mid.Items...), dshStreamAssistantTextItem("final answer", 5))
	drafts, err := dshSessionEvents(&full, converterContext{Running: true, FallbackTS: 1760000000000})
	if err != nil {
		t.Fatal(err)
	}
	var actualStepIDs []string
	var assistantStepID string
	for _, draft := range drafts {
		switch draft.Event.GetType() {
		case EventStepStart:
			actualStepIDs = append(actualStepIDs, draft.Event.GetStepId())
		case EventAssistantMessage:
			if synthEventText(draft.Event) == "final answer" || strings.Contains(draft.Event.GetBody().GetAssistantMessage().String(), "final answer") {
				assistantStepID = draft.Event.GetStepId()
			}
		}
	}
	if len(actualStepIDs) != 2 || actualStepIDs[0] != wantStep1 || actualStepIDs[1] != wantStep2 {
		t.Fatalf("durable step/start ids = %v, want [%q %q]", actualStepIDs, wantStep1, wantStep2)
	}
	if assistantStepID != wantStep2 {
		t.Fatalf("durable final answer step id = %q, want predicted %q", assistantStepID, wantStep2)
	}
	// Existing no-turn_start sessions keep the positional fallback turn key.
	positional := &ParsedSession{
		SessionID: "dsh-positional", HarnessKind: "dsh", NativeTurnOpen: true, UpdatedAtMS: 1000,
		Items: []ParsedItem{dshStreamUserItem("positional")},
	}
	turnID, stepID, ok = dshStreamTargetIDsForSession(positional)
	if !ok || turnID != nativeTurnID("dsh", "dsh-positional", "turn:1") ||
		stepID != nativeStepID("dsh", "dsh-positional", "turn:1.step:1") {
		t.Fatalf("positional fallback target = %q/%q ok=%v", turnID, stepID, ok)
	}
}
