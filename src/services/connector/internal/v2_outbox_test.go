package internal

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// newV2TestPeer builds an in-memory v2 peer. Replay only needs the outbound
// channel; no websocket is involved and no writer goroutine is started.
func newV2TestPeer() *wsPeer {
	return newPeer(nil)
}

func newV2TestRuntime(t *testing.T, index *Index) *Runtime {
	t.Helper()
	return newV2TestRuntimeWithConfig(t, index, nil)
}

func newV2TestRuntimeWithConfig(t *testing.T, index *Index, mutate func(*Config)) *Runtime {
	t.Helper()
	cfg := Config{
		CodexHome: t.TempDir(), ClaudeHome: t.TempDir(), DSHHome: t.TempDir(),
		WorkspaceRoots: []string{t.TempDir()},
	}
	if mutate != nil {
		mutate(&cfg)
	}
	return NewRuntime(cfg, State{DeviceID: "dev-1"}, index, faultLogger())
}

// nextV2Frame reads one queued v2 frame or fails the test.
func nextV2Frame(t *testing.T, peer *wsPeer) *waystationv2.ConnectorFrame {
	t.Helper()
	select {
	case frame := <-peer.send:
		return frame
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for a v2 frame")
		return nil
	}
}

// nextV2EventBatch drains frames until the next EventBatch arrives. Runtime and
// metadata frames may legitimately precede it.
func nextV2EventBatch(t *testing.T, peer *wsPeer) *waystationv2.EventBatch {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case frame := <-peer.send:
			if batch := frame.GetEvents(); batch != nil {
				return batch
			}
		case <-deadline:
			t.Fatal("timed out waiting for a v2 event batch")
			return nil
		}
	}
}

// TestFlushOutboxV2ReplaysEveryDurableKindAfterRestart covers the durable
// records the v2 path enqueues: harnesses/sessions snapshots, event batches and
// command results must all replay after a connector restart, in insertion order,
// with their original batch_id idempotency keys.
func TestFlushOutboxV2ReplaysEveryDurableKindAfterRestart(t *testing.T) {
	stateDir := t.TempDir()
	index, err := OpenIndex(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	runtime := newV2TestRuntime(t, index)

	frames := []struct {
		kind      string
		sessionID string
		frame     *waystationv2.ConnectorFrame
	}{
		{"harnesses", "", &waystationv2.ConnectorFrame{Body: &waystationv2.ConnectorFrame_Harnesses{
			Harnesses: &waystationv2.HarnessSnapshot{Harnesses: []*waystationv2.HarnessDescriptor{
				{HarnessId: "harness-1", Kind: "mock", DisplayName: "Mock"},
			}},
		}}},
		{"sessions", "", &waystationv2.ConnectorFrame{Body: &waystationv2.ConnectorFrame_Sessions{
			Sessions: &waystationv2.SessionSnapshot{Complete: true, Sessions: []*waystationv2.SessionSummary{
				{SessionId: "session-1", HarnessId: "harness-1", Title: "durable"},
			}},
		}}},
		{"event_batch", "session-1", &waystationv2.ConnectorFrame{Body: &waystationv2.ConnectorFrame_Events{
			Events: &waystationv2.EventBatch{SessionId: "session-1", Final: true, Events: []*waystationv2.ConversationEvent{
				{EventId: "event-1", Type: EventTurnStart, TsUnixMs: 1000},
			}},
		}}},
		{"command_result", "session-1", &waystationv2.ConnectorFrame{Body: &waystationv2.ConnectorFrame_CommandResult{
			CommandResult: &waystationv2.CommandResultFrame{CommandId: "command-1", State: "succeeded"},
		}}},
	}
	wantIDs := make([]string, 0, len(frames))
	for _, item := range frames {
		if err := runtime.enqueueDurable(nil, item.kind, item.sessionID, item.frame); err != nil {
			t.Fatalf("enqueue %s: %v", item.kind, err)
		}
		if item.frame.GetBatchId() == "" {
			t.Fatalf("%s record has no batch id", item.kind)
		}
		wantIDs = append(wantIDs, item.frame.GetBatchId())
	}
	if err := index.Close(); err != nil {
		t.Fatal(err)
	}

	// Process-style restart: reopen SQLite and replay with a fresh Runtime.
	index, err = OpenIndex(stateDir)
	if err != nil {
		t.Fatalf("reopen index: %v", err)
	}
	defer index.Close()
	runtime = newV2TestRuntime(t, index)
	peer := newV2TestPeer()
	runtime.flushOutbox(context.Background(), peer)

	replayed := make([]*waystationv2.ConnectorFrame, 0, len(frames))
	for range frames {
		replayed = append(replayed, nextV2Frame(t, peer))
	}
	for position, frame := range replayed {
		if frame.GetBatchId() != wantIDs[position] {
			t.Fatalf("replay[%d] batch id = %q, want %q", position, frame.GetBatchId(), wantIDs[position])
		}
		if kind := frameKind(frame); kind != frames[position].kind {
			t.Fatalf("replay[%d] kind = %q, want %q", position, kind, frames[position].kind)
		}
	}
	if got := replayed[0].GetHarnesses().GetHarnesses(); len(got) != 1 || got[0].GetHarnessId() != "harness-1" {
		t.Fatalf("replayed harness snapshot = %+v", got)
	}
	if got := replayed[1].GetSessions().GetSessions(); len(got) != 1 || got[0].GetSessionId() != "session-1" {
		t.Fatalf("replayed session snapshot = %+v", got)
	}
	if got := replayed[2].GetEvents(); got.GetSessionId() != "session-1" || len(got.GetEvents()) != 1 {
		t.Fatalf("replayed event batch = %+v", got)
	}
	if got := replayed[3].GetCommandResult(); got.GetCommandId() != "command-1" || got.GetState() != "succeeded" {
		t.Fatalf("replayed command result = %+v", got)
	}
	pending, err := index.PendingOutbox(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != len(frames) {
		t.Fatalf("pending after replay = %d, want %d (only an ack may delete)", len(pending), len(frames))
	}
}

// TestAcknowledgeOutboxV2DropsAcceptedAndKeepsRejected locks the ack state
// handling: accepted deletes the durable record; rejected has no v2 retry
// semantics, so the record is kept, the rejection surfaced, and the next
// connection replays the same batch_id. Unknown states are kept as well.
func TestAcknowledgeOutboxV2DropsAcceptedAndKeepsRejected(t *testing.T) {
	stateDir := t.TempDir()
	index, err := OpenIndex(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	runtime := newV2TestRuntime(t, index)

	newBatch := func(eventID string) *waystationv2.ConnectorFrame {
		return &waystationv2.ConnectorFrame{Body: &waystationv2.ConnectorFrame_Events{
			Events: &waystationv2.EventBatch{SessionId: "session-1", Events: []*waystationv2.ConversationEvent{
				{EventId: eventID, Type: EventTurnStart, TsUnixMs: 1000},
			}},
		}}
	}
	accepted := newBatch("event-accepted")
	rejected := newBatch("event-rejected")
	unknown := newBatch("event-unknown-state")
	for _, item := range []struct {
		name  string
		frame *waystationv2.ConnectorFrame
	}{
		{"accepted", accepted}, {"rejected", rejected}, {"unknown", unknown},
	} {
		if err := runtime.enqueueDurable(nil, "event_batch", "session-1", item.frame); err != nil {
			t.Fatalf("enqueue %s: %v", item.name, err)
		}
	}

	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{BatchId: accepted.GetBatchId(), State: "accepted", HighestSeq: 9})
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{
		BatchId: rejected.GetBatchId(), State: "rejected",
		ErrorCode: "event_too_large", ErrorMessage: "batch exceeds the read limit",
	})
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{BatchId: unknown.GetBatchId(), State: "processing"})

	pending, err := index.PendingOutbox(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 2 {
		t.Fatalf("pending after acks = %d, want 2 (only accepted may delete)", len(pending))
	}
	kept := map[string]bool{}
	for _, record := range pending {
		kept[record.ID] = true
	}
	if kept[accepted.GetBatchId()] {
		t.Fatal("accepted batch must be deleted")
	}
	if !kept[rejected.GetBatchId()] || !kept[unknown.GetBatchId()] {
		t.Fatalf("rejected/unknown batches must be kept, got %v", kept)
	}
	runtime.mu.Lock()
	_, rejectedInFlight := runtime.outboxPending[rejected.GetBatchId()]
	runtime.mu.Unlock()
	if !rejectedInFlight {
		t.Fatal("rejected batch must stay in flight until the next connection replays it")
	}
	if err := index.Close(); err != nil {
		t.Fatal(err)
	}

	index, err = OpenIndex(stateDir)
	if err != nil {
		t.Fatalf("reopen index: %v", err)
	}
	defer index.Close()
	runtime = newV2TestRuntime(t, index)
	peer := newV2TestPeer()
	runtime.flushOutbox(context.Background(), peer)
	first := nextV2Frame(t, peer)
	second := nextV2Frame(t, peer)
	if first.GetBatchId() != rejected.GetBatchId() || second.GetBatchId() != unknown.GetBatchId() {
		t.Fatalf("replayed batch ids = %q,%q, want %q,%q",
			first.GetBatchId(), second.GetBatchId(), rejected.GetBatchId(), unknown.GetBatchId())
	}
}

// mockParsedSessionForV2Test builds one file-backed-parity mock session so the
// v2 publishers can be driven without a native harness.
func mockParsedSessionForV2Test(sessionID string) *ParsedSession {
	payload := []byte(`{"role":"user","blocks":[{"type":"text","text":"hello backfill"}],"createdAt":"2026-01-02T03:04:05Z"}`)
	return &ParsedSession{
		SessionID: sessionID, NativeSessionID: "native-" + sessionID,
		HarnessID: "mock-1", HarnessKind: "mock", Title: "mock backfill",
		UpdatedAtMS: 1760000000000,
		Items: []ParsedItem{{
			ItemID: "mock-item-1", Kind: "message", Revision: 1, Ordinal: 1, PayloadJSON: payload,
		}},
	}
}

// TestOutboxV2EvictionTriggersResyncSnapshot covers FR-C1 for the v2 outbox:
// evicting durable event batches records the session for resync, and the next
// connection republishes a full native snapshot (at_native_start) and clears
// the marker for sessions this connector can still see while keeping markers
// for unknown sessions.
func TestOutboxV2EvictionTriggersResyncSnapshot(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	index.SetOutboxLimits(1, 1<<30)
	enqueueEventBatchRecord(t, index, "known-1", "session-known")
	enqueueEventBatchRecord(t, index, "known-2", "session-known")
	enqueueEventBatchRecord(t, index, "gone-1", "session-gone")
	enqueueEventBatchRecord(t, index, "known-3", "session-known")
	markers, err := index.ResyncSessions(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(markers) != 2 {
		t.Fatalf("resync markers after v2 eviction = %v, want two sessions", markers)
	}
	// Keep the reproduced outbox rows from evicting the recovery publication.
	index.SetOutboxLimits(defaultOutboxMaxRows, defaultOutboxMaxBytes)

	runtime := newV2TestRuntime(t, index)
	session := mockParsedSessionForV2Test("session-known")
	runtime.mu.Lock()
	runtime.scan = ScanResult{
		Sessions: []*ParsedSession{session},
		ByID:     map[string]*ParsedSession{session.SessionID: session},
	}
	runtime.mu.Unlock()
	peer := newV2TestPeer()
	runtime.replayResyncSessions(context.Background(), peer)

	batch := nextV2EventBatch(t, peer)
	if batch.GetSessionId() != "session-known" {
		t.Fatalf("resync batch session = %q, want session-known", batch.GetSessionId())
	}
	if !batch.GetAtNativeStart() {
		t.Fatal("resync snapshot must claim the native start")
	}
	if !batch.GetFinal() {
		t.Fatal("resync snapshot must be final")
	}
	if len(batch.GetEvents()) == 0 {
		t.Fatal("resync snapshot must carry the recovered events")
	}
	left, err := index.ResyncSessions(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 || left[0] != "session-gone" {
		t.Fatalf("resync markers after replay = %v, want only the unknown session", left)
	}
}

// enqueueEventBatchRecord persists a minimal durable v2 event batch row.
func enqueueEventBatchRecord(t *testing.T, index *Index, batchID, sessionID string) {
	t.Helper()
	frame := &waystationv2.ConnectorFrame{
		BatchId: batchID,
		Body: &waystationv2.ConnectorFrame_Events{Events: &waystationv2.EventBatch{
			SessionId: sessionID,
			Events:    []*waystationv2.ConversationEvent{{EventId: batchID + "-event", Type: EventTurnStart, TsUnixMs: 1000}},
		}},
	}
	payload, err := proto.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	if err := index.EnqueueOutbox(OutboxRecord{
		ID: batchID, Kind: "event_batch", SessionID: sessionID, Payload: payload, CreatedAtMS: nowMS(),
	}); err != nil {
		t.Fatal(err)
	}
}

// TestBackfillV2MaterializesAdapterOwnedHistory covers the ACP parity gap: a v2
// backfill must invoke the adapter Materialize hook (session/load) exactly like
// the v1 Materialize frame, instead of publishing an empty file-backed window.
func TestBackfillV2MaterializesAdapterOwnedHistory(t *testing.T) {
	kind := "v2-materialize-test"
	invoked := make(chan string, 1)
	registerHarnessAdapter(harnessAdapter{
		Kind: kind,
		Materialize: func(_ context.Context, _ *Runtime, _ *wsPeer, sessionID string) {
			invoked <- sessionID
		},
	})
	t.Cleanup(func() { unregisterHarnessAdapter(kind) })

	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntime(t, index)
	sessionID := "acp-historical-1"
	runtime.mu.Lock()
	runtime.scan = ScanResult{
		Sessions: []*ParsedSession{{SessionID: sessionID, NativeSessionID: "native-acp", HarnessKind: kind, HarnessID: "acp-1"}},
		ByID: map[string]*ParsedSession{sessionID: {
			SessionID: sessionID, NativeSessionID: "native-acp", HarnessKind: kind, HarnessID: "acp-1",
		}},
	}
	runtime.mu.Unlock()

	peer := newV2TestPeer()
	runtime.handleBackfill(context.Background(), peer, &waystationv2.BackfillRequest{
		SessionId: sessionID, TargetTurns: 2, Full: true,
	})
	select {
	case got := <-invoked:
		if got != sessionID {
			t.Fatalf("adapter Materialize session = %q, want %q", got, sessionID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("adapter Materialize was not invoked by the v2 backfill path")
	}
	runtime.mu.Lock()
	materialized := runtime.materialized[sessionID]
	runtime.mu.Unlock()
	if !materialized {
		t.Fatal("v2 backfill must mark the session materialized")
	}
	// The adapter owns publishing; the file-backed publisher must not run as
	// well. Only the trailing runtime frame may be queued.
	for len(peer.send) > 0 {
		frame := nextV2Frame(t, peer)
		if frame.GetEvents() != nil {
			t.Fatalf("adapter-owned materialization double-published events: %+v", frame)
		}
	}
}

// TestBackfillV2FallsBackToEventPublishWithoutMaterializer keeps the generic
// backfill working for harnesses whose adapter exposes no Materialize hook.
func TestBackfillV2FallsBackToEventPublishWithoutMaterializer(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntime(t, index)
	session := mockParsedSessionForV2Test("mock-backfill-1")
	runtime.mu.Lock()
	runtime.scan = ScanResult{
		Sessions: []*ParsedSession{session},
		ByID:     map[string]*ParsedSession{session.SessionID: session},
	}
	runtime.mu.Unlock()
	peer := newV2TestPeer()
	runtime.handleBackfill(context.Background(), peer, &waystationv2.BackfillRequest{
		SessionId: session.SessionID, TargetTurns: 2, Full: true,
	})
	batch := nextV2EventBatch(t, peer)
	if batch.GetSessionId() != session.SessionID || len(batch.GetEvents()) == 0 {
		t.Fatalf("fallback backfill batch = %+v", batch)
	}
	if !batch.GetAtNativeStart() {
		t.Fatal("full fallback backfill must claim the native start")
	}
}

// TestFullBackfillReplaysAllNativeTurns guards a materialization after an empty
// server log: Full=true must replay the whole native history, not just the newest
// TargetTurns. A capped full backfill never reaches the native start, leaves
// backfill_complete=false and forces repair appends that reorder old turns.
func TestFullBackfillReplaysAllNativeTurns(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntime(t, index)
	items := make([]ParsedItem, 0, 6)
	ordinal := 1
	for turn := 0; turn < 3; turn += 1 {
		for _, entry := range []struct{ role, text string }{
			{"user", fmt.Sprintf("question %d", turn+1)},
			{"assistant", fmt.Sprintf("answer %d", turn+1)},
		} {
			payload, marshalErr := json.Marshal(map[string]any{
				"role":      entry.role,
				"blocks":    []map[string]any{{"type": "text", "text": entry.text}},
				"createdAt": time.UnixMilli(int64(1760000000000 + ordinal*1000)).UTC().Format(time.RFC3339Nano),
			})
			if marshalErr != nil {
				t.Fatalf("marshal payload: %v", marshalErr)
			}
			items = append(items, ParsedItem{
				ItemID: fmt.Sprintf("item-%d", ordinal), Kind: "message", Revision: 1,
				ContentHash: contentHash(payload), PayloadJSON: payload, Ordinal: ordinal,
			})
			ordinal += 1
		}
	}
	session := &ParsedSession{
		SessionID: "mock-full-backfill", NativeSessionID: "native-mock-full",
		HarnessID: "mock-1", HarnessKind: "mock", Title: "full backfill",
		Cwd: "/tmp", UpdatedAtMS: 1760000000000, Items: items,
	}
	runtime.mu.Lock()
	runtime.scan = ScanResult{
		Sessions: []*ParsedSession{session},
		ByID:     map[string]*ParsedSession{session.SessionID: session},
	}
	runtime.mu.Unlock()
	peer := newV2TestPeer()
	runtime.handleBackfill(context.Background(), peer, &waystationv2.BackfillRequest{
		SessionId: session.SessionID, TargetTurns: 2, Full: true,
	})
	var batches []*waystationv2.EventBatch
	assistants := 0
	for {
		select {
		case frame := <-peer.send:
			batch := frame.GetEvents()
			if batch == nil {
				continue
			}
			batches = append(batches, batch)
			for _, event := range batch.GetEvents() {
				if event.GetType() == EventAssistantMessage {
					assistants += 1
				}
			}
		case <-time.After(300 * time.Millisecond):
			goto drained
		}
	}
drained:
	if len(batches) == 0 {
		t.Fatal("full backfill published no event batches")
	}
	if !batches[0].GetAtNativeStart() {
		t.Fatal("full backfill first batch must claim the native start")
	}
	if assistants != 3 {
		t.Fatalf("full backfill published %d assistant settlements, want all 3 native turns", assistants)
	}
}

// TestBackfillMaterializationMarksOnlyLastChunkFinal guards the server priming
// handshake: every chunk of a window materialization carries the
// Materialization marker, but only the last chunk (and the empty-session frame)
// may carry Final=true so the server ends its pending snapshot once.
func TestBackfillMaterializationMarksOnlyLastChunkFinal(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntime(t, index)
	items := make([]ParsedItem, 0, 5)
	items = append(items, ParsedItem{
		ItemID: "u1", Kind: "message", Ordinal: 1,
		PayloadJSON: []byte(`{"role":"user","blocks":[{"type":"text","text":"go"}]}`),
	})
	for i := 0; i < 5; i++ {
		payload, _ := json.Marshal(map[string]any{
			"role": "assistant", "blocks": []map[string]any{{"type": "text", "text": fmt.Sprintf("%s-%d", strings.Repeat("x", 80*1024), i)}},
		})
		items = append(items, ParsedItem{
			ItemID: fmt.Sprintf("a%d", i), Kind: "message", Ordinal: 2 + i, PayloadJSON: payload,
		})
	}
	session := &ParsedSession{
		SessionID: "mock-materialize-chunks", NativeSessionID: "native-mock-mat",
		HarnessID: "mock-1", HarnessKind: "mock", Title: "mat", Cwd: "/tmp",
		UpdatedAtMS: 1760000000000, Items: items,
	}
	runtime.mu.Lock()
	runtime.scan = ScanResult{
		Sessions: []*ParsedSession{session},
		ByID:     map[string]*ParsedSession{session.SessionID: session},
	}
	runtime.mu.Unlock()
	peer := newV2TestPeer()
	runtime.handleBackfill(context.Background(), peer, &waystationv2.BackfillRequest{
		SessionId: session.SessionID, TargetTurns: 2, Materialization: true,
	})
	var batches []*waystationv2.EventBatch
	for len(peer.send) > 0 {
		frame := <-peer.send
		if batch := frame.GetEvents(); batch != nil {
			batches = append(batches, batch)
		}
	}
	if len(batches) < 2 {
		t.Fatalf("materialization frames = %d, want multiple chunks", len(batches))
	}
	for i, batch := range batches {
		if !batch.GetMaterialization() {
			t.Fatalf("batch %d missing materialization marker", i)
		}
		wantFinal := i == len(batches)-1
		if batch.GetFinal() != wantFinal {
			t.Fatalf("batch %d Final=%v, want %v", i, batch.GetFinal(), wantFinal)
		}
	}

	// An empty native session still sends the terminal materialization marker.
	empty := &ParsedSession{
		SessionID: "mock-materialize-empty", NativeSessionID: "native-mock-empty",
		HarnessID: "mock-1", HarnessKind: "mock", Cwd: "/tmp", UpdatedAtMS: 1760000000000,
	}
	runtime.mu.Lock()
	runtime.scan = ScanResult{
		Sessions: []*ParsedSession{empty},
		ByID:     map[string]*ParsedSession{empty.SessionID: empty},
	}
	runtime.mu.Unlock()
	emptyPeer := newV2TestPeer()
	runtime.handleBackfill(context.Background(), emptyPeer, &waystationv2.BackfillRequest{
		SessionId: empty.SessionID, TargetTurns: 2, Materialization: true,
	})
	var emptyBatch *waystationv2.EventBatch
	for len(emptyPeer.send) > 0 {
		frame := <-emptyPeer.send
		if batch := frame.GetEvents(); batch != nil {
			emptyBatch = batch
		}
	}
	if emptyBatch == nil || !emptyBatch.GetMaterialization() || !emptyBatch.GetFinal() {
		t.Fatalf("empty materialization frame = %+v", emptyBatch)
	}
}
