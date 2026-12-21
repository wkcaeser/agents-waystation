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
	runtime.peer = peer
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
	if len(pending) != 1 {
		t.Fatalf("pending after acks = %d, want only the unknown-state row", len(pending))
	}
	kept := map[string]bool{}
	for _, record := range pending {
		kept[record.ID] = true
	}
	if kept[accepted.GetBatchId()] {
		t.Fatal("accepted batch must be deleted")
	}
	if kept[rejected.GetBatchId()] || !kept[unknown.GetBatchId()] {
		t.Fatalf("permanent reject must be quarantined and unknown kept, got %v", kept)
	}
	runtime.mu.Lock()
	_, rejectedInFlight := runtime.outboxPending[rejected.GetBatchId()]
	_, rejectedRetried := runtime.outboxRetries[rejected.GetBatchId()]
	runtime.mu.Unlock()
	if rejectedInFlight || rejectedRetried {
		t.Fatal("quarantined batch must leave the active queue")
	}
	var quarantined int
	if err := index.db.QueryRow(`SELECT COUNT(*) FROM outbox WHERE id=? AND quarantined=1`, rejected.GetBatchId()).Scan(&quarantined); err != nil {
		t.Fatal(err)
	}
	if quarantined != 1 {
		t.Fatal("permanently rejected batch was not quarantined")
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
	runtime.peer = peer
	runtime.flushOutbox(context.Background(), peer)
	first := nextV2Frame(t, peer)
	if first.GetBatchId() != unknown.GetBatchId() {
		t.Fatalf("replayed batch id = %q, want only %q", first.GetBatchId(), unknown.GetBatchId())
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
	runtime.peer = peer
	runtime.replayResyncSessions(context.Background(), peer)

	resyncFrame := nextV2Frame(t, peer)
	batch := resyncFrame.GetEvents()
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
	if len(left) != 2 {
		t.Fatalf("resync markers before ack = %v, want known and unknown sessions", left)
	}
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{BatchId: resyncFrame.GetBatchId(), State: "accepted"})
	left, err = index.ResyncSessions(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 || left[0] != "session-gone" {
		t.Fatalf("resync markers after ack = %v, want only the unknown session", left)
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
	runtime.peer = peer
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
	runtime.peer = peer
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
	runtime.peer = peer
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
	runtime.peer = peer
	runtime.handleBackfill(context.Background(), peer, &waystationv2.BackfillRequest{
		SessionId: session.SessionID, TargetTurns: 2, Materialization: true,
	})
	var batches []*waystationv2.EventBatch
	for {
		select {
		case frame := <-peer.send:
			batch := frame.GetEvents()
			if batch == nil {
				continue
			}
			batches = append(batches, batch)
			runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{
				BatchId: frame.GetBatchId(), State: "accepted",
			})
			runtime.flushOutbox(context.Background(), peer)
		case <-time.After(150 * time.Millisecond):
			goto materializationDrained
		}
	}
materializationDrained:
	if len(batches) < 2 {
		t.Fatalf("materialization frames = %d, want multiple chunks", len(batches))
	}
	for i, batch := range batches {
		if !batch.GetMaterialization() {
			t.Fatalf("batch %d missing materialization marker", i)
		}
		if len(batch.GetEvents()) == 0 {
			t.Fatalf("batch %d is an unexpected empty marker after chunks were enqueued", i)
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
	runtime.peer = emptyPeer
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

func TestACPBackfillMaterializationUsesMaterializationFinal(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntime(t, index)
	session := &ParsedSession{
		SessionID: "acp-mat-session", NativeSessionID: "native-acp-mat", HarnessKind: "acp",
		HarnessID: "acp-1", UpdatedAtMS: 1000,
		Items: []ParsedItem{
			{ItemID: "acp:acp-mat-session:user:msg:u", Kind: "message", Ordinal: 1,
				PayloadJSON: []byte(`{"role":"user","blocks":[{"type":"text","text":"hi"}]}`)},
			{ItemID: "acp:acp-mat-session:assistant:msg:a", Kind: "message", Ordinal: 2,
				PayloadJSON: []byte(`{"role":"assistant","blocks":[{"type":"text","text":"hello"}],"messageId":"a"}`)},
		},
	}
	runtime.mu.Lock()
	runtime.scan = ScanResult{Sessions: []*ParsedSession{session}, ByID: map[string]*ParsedSession{session.SessionID: session}}
	runtime.mu.Unlock()
	peer := newV2TestPeer()
	runtime.peer = peer
	runtime.handleBackfill(context.Background(), peer, &waystationv2.BackfillRequest{
		SessionId: session.SessionID, TargetTurns: 2, Materialization: true,
	})
	batch := nextV2EventBatch(t, peer)
	if !batch.GetMaterialization() || !batch.GetFinal() {
		t.Fatalf("ACP materialization flags = materialization:%v final:%v", batch.GetMaterialization(), batch.GetFinal())
	}
}

func TestACPEmptyMaterializationSendsFinalMarker(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntime(t, index)
	session := &ParsedSession{
		SessionID: "acp-mat-empty", NativeSessionID: "native-acp-empty", HarnessKind: "acp",
		HarnessID: "acp-1", UpdatedAtMS: 1000,
	}
	runtime.mu.Lock()
	runtime.scan = ScanResult{Sessions: []*ParsedSession{session}, ByID: map[string]*ParsedSession{session.SessionID: session}}
	runtime.mu.Unlock()
	peer := newV2TestPeer()
	runtime.peer = peer
	runtime.handleBackfill(context.Background(), peer, &waystationv2.BackfillRequest{
		SessionId: session.SessionID, TargetTurns: 2, Materialization: true,
	})
	batch := nextV2EventBatch(t, peer)
	if !batch.GetMaterialization() || !batch.GetFinal() || len(batch.GetEvents()) != 0 {
		t.Fatalf("empty ACP materialization frame = %+v", batch)
	}
}

func TestACPUpdatePublishesDurableBatchBeforeDelta(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntime(t, index)
	peer := newV2TestPeer()
	runtime.peer = peer
	const sessionID = "acp-order"
	session := &ParsedSession{
		SessionID: sessionID, NativeSessionID: "native-acp-order", HarnessKind: "acp",
		HarnessID: "acp-1", UpdatedAtMS: 1000,
		Items: []ParsedItem{
			{ItemID: "acp:" + sessionID + ":user:msg:u", Kind: "message", Ordinal: 1,
				PayloadJSON: []byte(`{"role":"user","blocks":[{"type":"text","text":"prompt"}]}`)},
			{ItemID: "acp:" + sessionID + ":assistant:msg:a", Kind: "message", Ordinal: 2,
				PayloadJSON: []byte(`{"role":"assistant","messageId":"a","identityLocked":true,"blocks":[{"type":"text","text":"answer"}]}`)},
		},
	}
	runtime.mu.Lock()
	runtime.materialized[sessionID] = true
	runtime.running[sessionID] = &activeRun{}
	runtime.scan = ScanResult{ByID: map[string]*ParsedSession{}}
	runtime.mu.Unlock()
	runtime.acpSessionUpdated(session)
	first := nextV2Frame(t, peer)
	firstBatch := first.GetEvents()
	if firstBatch == nil {
		t.Fatalf("first frame after ACP update was not a durable event batch: %+v", first)
	}
	hasTurnStart := false
	for _, event := range firstBatch.GetEvents() {
		if event.GetType() == EventTurnStart {
			hasTurnStart = true
		}
		if event.GetType() == EventAssistantDelta {
			t.Fatal("streaming delta was published before the durable turn batch")
		}
	}
	if !hasTurnStart {
		t.Fatalf("first durable batch has no turn/start: %+v", firstBatch.GetEvents())
	}
	deltaBeforeDurable := false
	deltaSeen := false
	for {
		select {
		case frame := <-peer.send:
			batch := frame.GetEvents()
			if batch == nil {
				continue
			}
			for _, event := range batch.GetEvents() {
				if event.GetType() == EventAssistantDelta {
					deltaSeen = true
				}
			}
		case <-time.After(100 * time.Millisecond):
			goto drained
		}
	}
drained:
	if !deltaSeen || deltaBeforeDurable {
		t.Fatalf("delta ordering wrong: deltaSeen=%v deltaBeforeDurable=%v", deltaSeen, deltaBeforeDurable)
	}
}

func TestHelloAdvertisesMaterializationFinalCapability(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntime(t, index)
	peer := newV2TestPeer()
	runtime.sendHello(peer)
	frame := nextV2Frame(t, peer)
	found := false
	for _, capability := range frame.GetHello().GetCapabilities() {
		if capability == "events.materialization.final" {
			found = true
		}
	}
	if !found {
		t.Fatalf("hello capabilities = %v, missing events.materialization.final", frame.GetHello().GetCapabilities())
	}
}

func TestMaterializationFinalMarkerDurableAndUnknownFallback(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntime(t, index)
	session := &ParsedSession{
		SessionID: "acp-empty-durable", NativeSessionID: "native-acp-empty-durable",
		HarnessKind: "acp", HarnessID: "acp-1", UpdatedAtMS: 1000,
	}
	runtime.mu.Lock()
	runtime.scan = ScanResult{Sessions: []*ParsedSession{session}, ByID: map[string]*ParsedSession{session.SessionID: session}}
	runtime.peer = nil
	runtime.mu.Unlock()
	oldPeer := newV2TestPeer()
	runtime.handleBackfill(context.Background(), oldPeer, &waystationv2.BackfillRequest{
		SessionId: session.SessionID, TargetTurns: 2, Materialization: true,
	})
	for _, frame := range drainPeerFrames(oldPeer) {
		if frame.GetEvents() != nil {
			t.Fatalf("stale peer received materialization event batch: %+v", frame.GetEvents())
		}
	}
	pending, err := index.PendingOutbox(10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending materialization rows = %+v err=%v", pending, err)
	}
	newPeer := newV2TestPeer()
	runtime.peer = newPeer
	runtime.flushOutbox(context.Background(), newPeer)
	batch := nextV2EventBatch(t, newPeer)
	if !batch.GetMaterialization() || !batch.GetFinal() || !batch.GetAtNativeStart() || batch.GetSessionId() != session.SessionID {
		t.Fatalf("replayed materialization marker = %+v", batch)
	}
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{BatchId: pending[0].ID, State: "accepted"})
	// Unknown-session materialization fallback also emits the durable final marker.
	runtime.handleBackfill(context.Background(), newPeer, &waystationv2.BackfillRequest{
		SessionId: "unknown-materialization-session", TargetTurns: 2, Materialization: true,
	})
	fallback := nextV2EventBatch(t, newPeer)
	if !fallback.GetMaterialization() || !fallback.GetFinal() || fallback.GetSessionId() != "unknown-materialization-session" {
		t.Fatalf("unknown-session fallback marker = %+v", fallback)
	}
}

func TestQuarantineTriggersImmediateResyncBeforeLaterEvents(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntime(t, index)
	session := mockParsedSessionForV2Test("session-quarantine-resync")
	runtime.mu.Lock()
	runtime.scan = ScanResult{
		Sessions: []*ParsedSession{session},
		ByID:     map[string]*ParsedSession{session.SessionID: session},
	}
	runtime.mu.Unlock()
	peer := newV2TestPeer()
	runtime.peer = peer
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go runtime.outboxLoop(ctx, peer)
	defer runtime.Close()

	first := outboxTestBatchFrame(session.SessionID, "event-before-quarantine")
	first.BatchId = "quarantine-head"
	if err := runtime.enqueueDurable(peer, "event_batch", session.SessionID, first); err != nil {
		t.Fatal(err)
	}
	if frames := drainPeerFrames(peer); len(frames) != 1 || frames[0].GetBatchId() != first.GetBatchId() {
		t.Fatalf("initial frames = %v, want %s", frames, first.GetBatchId())
	}
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{
		BatchId: first.GetBatchId(), State: "rejected", ErrorCode: "event_too_large",
	})
	newer := outboxTestBatchFrame(session.SessionID, "event-after-quarantine")
	newer.BatchId = "newer-event"
	if err := runtime.enqueueDurable(peer, "event_batch", session.SessionID, newer); err != nil {
		t.Fatal(err)
	}
	// The outbox background wake repairs the session immediately without a
	// reconnect; the newer frame must not overtake the full-window resync.
	var resyncFrame *waystationv2.ConnectorFrame
	select {
	case frame := <-peer.send:
		resyncFrame = frame
	case <-time.After(3 * time.Second):
		t.Fatal("immediate resync frame did not arrive without reconnect")
	}
	resyncBatch := resyncFrame.GetEvents()
	if resyncBatch == nil || !resyncBatch.GetMaterialization() || !resyncBatch.GetFinal() {
		select {
		case check := <-peer.send:
			t.Fatalf("first frame after quarantine was %+v then %+v, want resync materialization",
				resyncFrame, check)
		default:
			t.Fatalf("first frame after quarantine was not resync materialization: %+v", resyncFrame)
		}
	}
	for _, event := range resyncBatch.GetEvents() {
		if event.GetEventId() == "event-after-quarantine" {
			t.Fatal("newer event was published as the resync repair")
		}
	}
	select {
	case frame := <-peer.send:
		if batch := frame.GetEvents(); batch != nil {
			for _, event := range batch.GetEvents() {
				if event.GetEventId() == "event-after-quarantine" {
					t.Fatal("newer event was published before the resync batch was accepted")
				}
			}
		}
	case <-time.After(30 * time.Millisecond):
	}
	markers, err := index.ResyncSessions(10)
	if err != nil || len(markers) != 1 || markers[0] != session.SessionID {
		t.Fatalf("resync marker before ack = %v err=%v", markers, err)
	}
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{
		BatchId: resyncFrame.GetBatchId(), State: "accepted",
	})
	afterFrame := nextV2Frame(t, peer)
	if afterFrame.GetBatchId() != newer.GetBatchId() {
		t.Fatalf("frame after resync accepted = %s, want newer event %s", afterFrame.GetBatchId(), newer.GetBatchId())
	}
	markers, err = index.ResyncSessions(10)
	if err != nil || len(markers) != 0 {
		t.Fatalf("resync markers after ack = %v err=%v", markers, err)
	}
}

func TestReplayResyncUsesMaterializationAndKeepsUnreplayableMarkers(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntime(t, index)
	session := mockParsedSessionForV2Test("session-replay-materialize")
	runtime.mu.Lock()
	runtime.scan = ScanResult{
		Sessions: []*ParsedSession{session},
		ByID: map[string]*ParsedSession{
			session.SessionID: session,
		},
	}
	runtime.mu.Unlock()
	peer := newV2TestPeer()
	runtime.peer = peer
	if err := index.MarkOutboxResync(session.SessionID); err != nil {
		t.Fatal(err)
	}
	if err := index.MarkOutboxResync("session-unknown-replay"); err != nil {
		t.Fatal(err)
	}
	runtime.replayResyncSessions(context.Background(), peer)
	frame := nextV2Frame(t, peer)
	batch := frame.GetEvents()
	if batch == nil || !batch.GetMaterialization() || !batch.GetFinal() || !batch.GetAtNativeStart() {
		t.Fatalf("resync batch flags = materialization:%v final:%v start:%v",
			batch.GetMaterialization(), batch.GetFinal(), batch.GetAtNativeStart())
	}
	markers, err := index.ResyncSessions(10)
	if err != nil || len(markers) != 2 {
		t.Fatalf("markers before replay batch ack = %v err=%v", markers, err)
	}
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{BatchId: frame.GetBatchId(), State: "accepted"})
	markers, err = index.ResyncSessions(10)
	if err != nil || len(markers) != 1 || markers[0] != "session-unknown-replay" {
		t.Fatalf("markers after replay batch ack = %v err=%v", markers, err)
	}

	// Empty sessions still emit a durable Materialization+Final final marker.
	empty := &ParsedSession{
		SessionID: "session-empty-replay", NativeSessionID: "native-empty-replay",
		HarnessKind: "acp", HarnessID: "acp-1", UpdatedAtMS: 1000,
	}
	runtime.mu.Lock()
	runtime.scan.ByID[empty.SessionID] = empty
	runtime.mu.Unlock()
	if err := index.MarkOutboxResync(empty.SessionID); err != nil {
		t.Fatal(err)
	}
	runtime.replayResyncSessions(context.Background(), peer)
	emptyFrame := nextV2Frame(t, peer)
	emptyBatch := emptyFrame.GetEvents()
	if emptyBatch == nil || emptyBatch.GetSessionId() != empty.SessionID || !emptyBatch.GetMaterialization() || !emptyBatch.GetFinal() || len(emptyBatch.GetEvents()) != 0 {
		t.Fatalf("empty resync marker batch = %+v", emptyFrame)
	}
	markers, err = index.ResyncSessions(10)
	if err != nil || len(markers) != 2 {
		t.Fatalf("markers before empty marker ack = %v err=%v", markers, err)
	}
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{BatchId: emptyFrame.GetBatchId(), State: "accepted"})
	markers, err = index.ResyncSessions(10)
	if err != nil || len(markers) != 1 || markers[0] != "session-unknown-replay" {
		t.Fatalf("markers after empty replay ack = %v err=%v", markers, err)
	}
}

func TestTrimmedHeldResyncRowReplaysOnSameConnection(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntime(t, index)
	const sessionID = "session-resync-trim"
	session := mockParsedSessionForV2Test(sessionID)
	runtime.mu.Lock()
	runtime.scan = ScanResult{
		Sessions: []*ParsedSession{session},
		ByID:     map[string]*ParsedSession{sessionID: session},
	}
	runtime.mu.Unlock()
	peer := newV2TestPeer()
	runtime.peer = peer
	resyncFrame := &waystationv2.ConnectorFrame{
		BatchId: "held-resync",
		Body: &waystationv2.ConnectorFrame_Events{Events: &waystationv2.EventBatch{
			SessionId: sessionID, Materialization: true, Final: true, AtNativeStart: true,
			Events: []*waystationv2.ConversationEvent{{EventId: "resync-old-event", Type: EventTurnStart, TsUnixMs: 1000}},
		}},
	}
	resyncPayload, err := proto.Marshal(resyncFrame)
	if err != nil {
		t.Fatal(err)
	}
	if err := index.EnqueueOutbox(OutboxRecord{
		ID: "held-resync", Kind: "event_batch", SessionID: sessionID, Payload: resyncPayload, CreatedAtMS: nowMS(),
	}); err != nil {
		t.Fatal(err)
	}
	head := outboxTestBatchFrame(sessionID, "head-event")
	head.BatchId = "head-inflight"
	headPayload, err := proto.Marshal(head)
	if err != nil {
		t.Fatal(err)
	}
	if err := index.EnqueueOutbox(OutboxRecord{
		ID: "head-inflight", Kind: "event_batch", SessionID: sessionID, Payload: headPayload, CreatedAtMS: nowMS(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := index.MarkOutboxResync(sessionID); err != nil {
		t.Fatal(err)
	}
	runtime.mu.Lock()
	runtime.outboxResyncPending[sessionID] = true
	runtime.outboxResyncReplayed[sessionID] = true
	runtime.outboxResyncBatches["held-resync"] = sessionID
	runtime.outboxPending["head-inflight"] = struct{}{}
	runtime.outboxInflightEvents[sessionID] = "head-inflight"
	runtime.outboxBacklog[sessionID] = true
	runtime.mu.Unlock()

	// Trigger trim: with two active rows allowed, inserting the trigger evicts
	// the oldest reconstructible row (the held resync frame) and re-records the
	// durable marker.
	index.SetOutboxLimits(2, 1<<30)
	trigger := outboxTestBatchFrame("session-trigger", "trigger-event")
	trigger.BatchId = "trigger-batch"
	if err := runtime.enqueueDurable(peer, "event_batch", "session-trigger", trigger); err != nil {
		t.Fatal(err)
	}
	drainPeerFrames(peer)
	var heldRows int
	if err := index.db.QueryRow(`SELECT COUNT(*) FROM outbox WHERE id='held-resync'`).Scan(&heldRows); err != nil {
		t.Fatal(err)
	}
	if heldRows != 0 {
		t.Fatal("held resync row was not trimmed")
	}
	markers, err := index.ResyncSessions(10)
	if err != nil || len(markers) != 1 || markers[0] != sessionID {
		t.Fatalf("durable resync marker after trim = %v err=%v", markers, err)
	}
	runtime.mu.Lock()
	replayed := runtime.outboxResyncReplayed[sessionID]
	pendingHold := runtime.outboxResyncPending[sessionID]
	_, staleBatch := runtime.outboxResyncBatches["held-resync"]
	runtime.mu.Unlock()
	if replayed || !pendingHold || staleBatch {
		t.Fatalf("trim did not reset resync hold: replayed=%v pending=%v staleBatch=%v", replayed, pendingHold, staleBatch)
	}
	// Release the in-flight head so the replay can proceed on the same connection.
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{BatchId: "head-inflight", State: "accepted"})
	runtime.drainOutbox(context.Background(), peer)
	replayedFrame := nextV2Frame(t, peer)
	replayedBatch := replayedFrame.GetEvents()
	if replayedBatch == nil || !replayedBatch.GetMaterialization() || !replayedBatch.GetFinal() || replayedBatch.GetSessionId() != sessionID {
		t.Fatalf("replayed resync frame = %+v", replayedFrame)
	}
	markers, err = index.ResyncSessions(10)
	if err != nil || len(markers) != 1 || markers[0] != sessionID {
		t.Fatalf("marker cleared before replay batch ack: %v err=%v", markers, err)
	}
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{BatchId: replayedFrame.GetBatchId(), State: "accepted"})
	markers, err = index.ResyncSessions(10)
	if err != nil || len(markers) != 0 {
		t.Fatalf("marker after replay batch ack = %v err=%v", markers, err)
	}
	newer := outboxTestBatchFrame(sessionID, "event-after-resync")
	newer.BatchId = "after-resync"
	if err := runtime.enqueueDurable(peer, "event_batch", sessionID, newer); err != nil {
		t.Fatal(err)
	}
	runtime.drainOutbox(context.Background(), peer)
	var sentNewer bool
	for {
		select {
		case frame := <-peer.send:
			if frame.GetBatchId() == newer.GetBatchId() {
				sentNewer = true
			}
		default:
			goto doneNewer
		}
	}
doneNewer:
	if !sentNewer {
		t.Fatal("subsequent event did not flow after trimmed resync replay completed")
	}
}

func TestRebuildOutboxResyncStateFromMarkersAndRows(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntime(t, index)
	const sessionID = "session-resync-rebuild"
	session := mockParsedSessionForV2Test(sessionID)
	runtime.mu.Lock()
	runtime.scan = ScanResult{
		Sessions: []*ParsedSession{session},
		ByID:     map[string]*ParsedSession{sessionID: session},
	}
	runtime.mu.Unlock()
	peer := newV2TestPeer()
	runtime.peer = peer
	if err := index.MarkOutboxResync(sessionID); err != nil {
		t.Fatal(err)
	}
	// Simulate stale in-memory Replayed state whose replay row was trimmed.
	runtime.mu.Lock()
	runtime.outboxResyncPending[sessionID] = true
	runtime.outboxResyncReplayed[sessionID] = true
	runtime.outboxResyncBatches["gone-resync-row"] = sessionID
	runtime.mu.Unlock()
	runtime.rebuildOutboxResyncState()
	runtime.mu.Lock()
	replayed := runtime.outboxResyncReplayed[sessionID]
	pendingHold := runtime.outboxResyncPending[sessionID]
	batchCount := len(runtime.outboxResyncBatches)
	runtime.mu.Unlock()
	if replayed || !pendingHold || batchCount != 0 {
		t.Fatalf("rebuild after trimmed row = replayed:%v pending:%v batches:%d", replayed, pendingHold, batchCount)
	}
	runtime.drainOutbox(context.Background(), peer)
	frame := nextV2Frame(t, peer)
	batch := frame.GetEvents()
	if batch == nil || !batch.GetMaterialization() || !batch.GetFinal() {
		t.Fatalf("rebuilt replay frame = %+v", frame)
	}
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{BatchId: frame.GetBatchId(), State: "accepted"})
	if markers, err := index.ResyncSessions(10); err != nil || len(markers) != 0 {
		t.Fatalf("markers after rebuilt replay ack = %v err=%v", markers, err)
	}
}

func TestResyncMarkerSurvivesRestartAndReplaysAheadOfLaterEvents(t *testing.T) {
	stateDir := t.TempDir()
	index, err := OpenIndex(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	const sessionID = "session-resync-restart"
	session := mockParsedSessionForV2Test(sessionID)
	peer := newV2TestPeer()
	newerFrame := outboxTestBatchFrame(sessionID, "later-event")
	newerFrame.BatchId = "later-event-batch"
	newerPayload, err := proto.Marshal(newerFrame)
	if err != nil {
		t.Fatal(err)
	}
	if err := index.EnqueueOutbox(OutboxRecord{
		ID: newerFrame.GetBatchId(), Kind: "event_batch", SessionID: sessionID, Payload: newerPayload, CreatedAtMS: nowMS(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := index.MarkOutboxResync(sessionID); err != nil {
		t.Fatal(err)
	}
	// New Runtime after a simulated restart with no in-memory resync state.
	restarted := newV2TestRuntime(t, index)
	restarted.mu.Lock()
	restarted.scan = ScanResult{
		Sessions: []*ParsedSession{session},
		ByID:     map[string]*ParsedSession{sessionID: session},
	}
	restarted.peer = peer
	restarted.mu.Unlock()
	restarted.rebuildOutboxResyncState()
	// runConnection order: flush durable rows before the replay pass. The newer
	// event must be held because its row is behind a durable resync marker.
	restarted.flushOutbox(context.Background(), peer)
	if frames := drainPeerFrames(peer); len(frames) != 0 {
		t.Fatalf("later event passed resync marker after restart: %v", frames)
	}
	restarted.replayResyncSessions(context.Background(), peer)
	resyncFrame := nextV2Frame(t, peer)
	resyncBatch := resyncFrame.GetEvents()
	if resyncBatch == nil || !resyncBatch.GetMaterialization() || !resyncBatch.GetFinal() || resyncBatch.GetSessionId() != sessionID {
		t.Fatalf("restart resync frame = %+v", resyncFrame)
	}
	if markers, err := index.ResyncSessions(10); err != nil || len(markers) != 1 || markers[0] != sessionID {
		t.Fatalf("marker cleared before restart replay ack: %v err=%v", markers, err)
	}
	restarted.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{BatchId: resyncFrame.GetBatchId(), State: "accepted"})
	if markers, err := index.ResyncSessions(10); err != nil || len(markers) != 0 {
		t.Fatalf("marker after restart replay ack = %v err=%v", markers, err)
	}
	restarted.flushOutbox(context.Background(), peer)
	after := drainPeerFrames(peer)
	if len(after) != 1 || after[0].GetBatchId() != newerFrame.GetBatchId() {
		t.Fatalf("later event after restart resync completed = %v", after)
	}
}

func TestRestartReloadsExistingResyncBatchBeforeLaterEvents(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	const sessionID = "session-resync-restart-row"
	session := mockParsedSessionForV2Test(sessionID)
	peer := newV2TestPeer()
	newerFrame := outboxTestBatchFrame(sessionID, "later-event-row")
	newerFrame.BatchId = "later-event-row-batch"
	newerPayload, err := proto.Marshal(newerFrame)
	if err != nil {
		t.Fatal(err)
	}
	// Insert newer event before the persisted replay materialization row.
	if err := index.EnqueueOutbox(OutboxRecord{
		ID: newerFrame.GetBatchId(), Kind: "event_batch", SessionID: sessionID, Payload: newerPayload, CreatedAtMS: nowMS(),
	}); err != nil {
		t.Fatal(err)
	}
	resyncFrame := &waystationv2.ConnectorFrame{
		BatchId: "persisted-resync-row",
		Body: &waystationv2.ConnectorFrame_Events{Events: &waystationv2.EventBatch{
			SessionId: sessionID, Materialization: true, Final: true, AtNativeStart: true,
			Events: []*waystationv2.ConversationEvent{{EventId: "persisted-resync-event", Type: EventTurnStart, TsUnixMs: 1000}},
		}},
	}
	resyncPayload, err := proto.Marshal(resyncFrame)
	if err != nil {
		t.Fatal(err)
	}
	if err := index.MarkOutboxResync(sessionID); err != nil {
		t.Fatal(err)
	}
	if err := index.BeginOutboxResync(sessionID, resyncFrame.GetBatchId()); err != nil {
		t.Fatal(err)
	}
	if err := index.EnqueueOutbox(OutboxRecord{
		ID: resyncFrame.GetBatchId(), Kind: "event_batch", SessionID: sessionID, Payload: resyncPayload, CreatedAtMS: nowMS(),
		ResyncFinalID: resyncFrame.GetBatchId(),
	}); err != nil {
		t.Fatal(err)
	}
	restarted := newV2TestRuntime(t, index)
	restarted.mu.Lock()
	restarted.scan = ScanResult{
		Sessions: []*ParsedSession{session},
		ByID:     map[string]*ParsedSession{sessionID: session},
	}
	restarted.peer = peer
	restarted.mu.Unlock()
	restarted.rebuildOutboxResyncState()
	restarted.mu.Lock()
	replayed := restarted.outboxResyncReplayed[sessionID]
	tracked := restarted.outboxResyncBatches[resyncFrame.GetBatchId()]
	restarted.mu.Unlock()
	if !replayed || tracked != sessionID {
		t.Fatalf("rebuild did not reload persisted resync batch: replayed=%v tracked=%q", replayed, tracked)
	}
	restarted.flushOutbox(context.Background(), peer)
	frames := drainPeerFrames(peer)
	if len(frames) != 1 || frames[0].GetBatchId() != resyncFrame.GetBatchId() {
		t.Fatalf("restart flush before resync ack = %v, want only persisted resync row", frames)
	}
	restarted.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{BatchId: resyncFrame.GetBatchId(), State: "accepted"})
	restarted.flushOutbox(context.Background(), peer)
	after := drainPeerFrames(peer)
	if len(after) != 1 || after[0].GetBatchId() != newerFrame.GetBatchId() {
		t.Fatalf("later event after persisted resync ack = %v", after)
	}
}

func largeResyncTestSession(sessionID string) *ParsedSession {
	large := strings.Repeat("x", 80*1024)
	items := make([]ParsedItem, 0, 3)
	for index := 1; index <= 3; index++ {
		payload := []byte(fmt.Sprintf(
			`{"role":"user","blocks":[{"type":"text","text":%q}],"createdAt":"2026-01-02T03:04:05Z"}`, large))
		items = append(items, ParsedItem{
			ItemID: fmt.Sprintf("mock-large-%d", index), Kind: "message", Revision: 1,
			Ordinal: index, PayloadJSON: payload, ContentHash: contentHash(payload),
		})
	}
	return &ParsedSession{
		SessionID: sessionID, NativeSessionID: "native-" + sessionID,
		HarnessID: "mock-1", HarnessKind: "mock", Title: "large resync",
		UpdatedAtMS: 1760000000000, Items: items,
	}
}

func TestRestartDiscardsIncompleteResyncAndDoesNotMistakeWindowForRepair(t *testing.T) {
	stateDir := t.TempDir()
	index, err := OpenIndex(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = index.Close() })
	const sessionID = "incomplete-resync-session"
	const oldFinalID = "old-resync-final"
	if err := index.MarkOutboxResync(sessionID); err != nil {
		t.Fatal(err)
	}
	if err := index.BeginOutboxResync(sessionID, oldFinalID); err != nil {
		t.Fatal(err)
	}
	enqueue := func(id, generation string, materialization, final bool) {
		t.Helper()
		frame := outboxTestBatchFrame(sessionID, id+"-event")
		frame.BatchId = id
		frame.GetEvents().Materialization = materialization
		frame.GetEvents().Final = final
		payload, err := proto.Marshal(frame)
		if err != nil {
			t.Fatal(err)
		}
		if err := index.EnqueueOutbox(OutboxRecord{
			ID: id, Kind: "event_batch", SessionID: sessionID, ResyncFinalID: generation, Payload: payload, CreatedAtMS: nowMS(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	enqueue("old-resync-prefix", oldFinalID, true, false) // Crash before persisting Final.
	enqueue("ordinary-window-final", "", true, true)
	enqueue("later-live", "", false, false)
	if err := index.Close(); err != nil {
		t.Fatal(err)
	}
	index, err = OpenIndex(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	restarted := newV2TestRuntime(t, index)
	peer := newV2TestPeer()
	restarted.peer = peer
	restarted.rebuildOutboxResyncState()
	restarted.drainOutbox(context.Background(), peer)
	if frames := drainPeerFrames(peer); len(frames) != 0 {
		t.Fatalf("unscanned session emitted old replay/window/live frames: %v", frames)
	}
	if _, exists, err := index.OutboxSession("old-resync-prefix"); err != nil || exists {
		t.Fatalf("old prefix still queued: exists=%v, err=%v", exists, err)
	}
	ack := func(batchID string) {
		restarted.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{BatchId: batchID, State: "accepted"})
	}
	checkMarkers := func(want int) {
		t.Helper()
		if ids, err := index.ResyncSessions(10); err != nil || len(ids) != want {
			t.Fatalf("repair markers = %v err=%v, want %d", ids, err, want)
		}
	}
	session := largeResyncTestSession(sessionID)
	restarted.scan = ScanResult{Sessions: []*ParsedSession{session}, ByID: map[string]*ParsedSession{sessionID: session}}
	restarted.drainOutbox(context.Background(), peer)
	first := nextV2Frame(t, peer)
	if !first.GetEvents().GetMaterialization() || first.GetEvents().GetFinal() || first.GetBatchId() == "old-resync-prefix" {
		t.Fatalf("first replacement frame is not the new replay prefix: %s", first.GetBatchId())
	}
	ack("old-resync-prefix")
	ack(oldFinalID)
	checkMarkers(1)
	ack(first.GetBatchId())
	checkMarkers(1)
	for {
		restarted.flushOutbox(context.Background(), peer)
		next := nextV2Frame(t, peer)
		if !next.GetEvents().GetMaterialization() || next.GetBatchId() == "ordinary-window-final" {
			t.Fatalf("ordinary frame overtook replacement repair: %s", next.GetBatchId())
		}
		ack(next.GetBatchId())
		if next.GetEvents().GetFinal() {
			break
		}
		checkMarkers(1)
	}
	checkMarkers(0)
	restarted.flushOutbox(context.Background(), peer)
	window := nextV2Frame(t, peer)
	if window.GetBatchId() != "ordinary-window-final" {
		t.Fatalf("ordinary window didn't resume: %s", window.GetBatchId())
	}
	ack(window.GetBatchId())
	restarted.flushOutbox(context.Background(), peer)
	if live := nextV2Frame(t, peer); live.GetBatchId() != "later-live" {
		t.Fatalf("later live frame didn't resume: %s", live.GetBatchId())
	}
}

func TestOutboxResyncUpgradeDropsAmbiguousLegacyChunksOnlyForMarkedSessions(t *testing.T) {
	stateDir := t.TempDir()
	index, err := OpenIndex(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = index.Close() })
	const marked = "marked-legacy-session"
	if err := index.MarkOutboxResync(marked); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id, sessionID string
		window        bool
	}{
		{"legacy-replay-prefix", marked, true},
		{"legacy-live-event", marked, false},
		{"unaffected-window", "unmarked-legacy-session", true},
	} {
		frame := outboxTestBatchFrame(tc.sessionID, tc.id+"-event")
		frame.BatchId = tc.id
		frame.GetEvents().Materialization = tc.window
		payload, err := proto.Marshal(frame)
		if err != nil {
			t.Fatal(err)
		}
		if err := index.EnqueueOutbox(OutboxRecord{
			ID: tc.id, Kind: "event_batch", SessionID: tc.sessionID, Payload: payload, CreatedAtMS: nowMS(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Reproduce the previous schema without touching the retained contents.
	if _, err := index.db.Exec(`ALTER TABLE outbox DROP COLUMN resync_final_id;
		ALTER TABLE outbox_resync DROP COLUMN final_batch_id;
		ALTER TABLE outbox_resync DROP COLUMN start_seq`); err != nil {
		t.Fatal(err)
	}
	if err := index.Close(); err != nil {
		t.Fatal(err)
	}
	index, err = OpenIndex(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if ids, err := index.ResyncSessions(10); err != nil || len(ids) != 1 || ids[0] != marked {
		t.Fatalf("legacy marker did not survive migration: %v, %v", ids, err)
	}
	rows, err := index.PendingOutbox(10)
	if err != nil || len(rows) != 2 || rows[0].ID != "legacy-live-event" || rows[1].ID != "unaffected-window" {
		t.Fatalf("legacy migration retained wrong rows: %v, %v", rows, err)
	}
}

func TestOutboxResyncFinalAckDoesNotClearLaterEventLoss(t *testing.T) {
	for _, mode := range []string{"trim", "reject"} {
		t.Run(mode, func(t *testing.T) {
			index, err := OpenIndex(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer index.Close()
			const sessionID, finalID = "session-later-loss", "resync-final"
			if err := index.MarkOutboxResync(sessionID); err != nil {
				t.Fatal(err)
			}
			if err := index.BeginOutboxResync(sessionID, finalID); err != nil {
				t.Fatal(err)
			}
			persist := func(id, sessionID, generation string) {
				t.Helper()
				frame := outboxTestBatchFrame(sessionID, id+"-event")
				frame.BatchId = id
				if generation != "" {
					frame.GetEvents().Materialization = true
					frame.GetEvents().Final = true
				}
				payload, err := proto.Marshal(frame)
				if err != nil {
					t.Fatal(err)
				}
				if err := index.EnqueueOutbox(OutboxRecord{
					ID: id, Kind: "event_batch", SessionID: sessionID, ResyncFinalID: generation, Payload: payload, CreatedAtMS: nowMS(),
				}); err != nil {
					t.Fatal(err)
				}
			}
			// The new live event arrived after the replay generation acquired its
			// native snapshot boundary but before its final batch was persisted.
			persist("newer-native-events", sessionID, "")
			persist(finalID, sessionID, finalID)
			if mode == "trim" {
				index.SetOutboxLimits(2, 1<<30)
				persist("trigger-eviction", "other-session", "")
			} else if err := index.QuarantineOutbox("newer-native-events"); err != nil {
				t.Fatal(err)
			}
			restarted := newV2TestRuntime(t, index)
			restarted.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{BatchId: finalID, State: "accepted"})
			if markers, err := index.ResyncSessions(10); err != nil || len(markers) != 1 || markers[0] != sessionID {
				t.Fatalf("stale final ACK removed newer repair obligation: %v, %v", markers, err)
			}
		})
	}
}

func TestFastRejectedReplayBatchKeepsDurableMarker(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntime(t, index)
	const sessionID = "session-fast-replay-reject"
	session := mockParsedSessionForV2Test(sessionID)
	runtime.mu.Lock()
	runtime.scan = ScanResult{
		Sessions: []*ParsedSession{session},
		ByID:     map[string]*ParsedSession{sessionID: session},
	}
	runtime.mu.Unlock()
	peer := newV2TestPeer()
	runtime.peer = peer
	if err := index.MarkOutboxResync(sessionID); err != nil {
		t.Fatal(err)
	}
	rejections := 0
	runtime.outboxOnEnqueued = func(batchID string) {
		// Simulate the server permanently rejecting the replay batch before
		// publishSessionEventsResult returns.
		rejections++
		runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{
			BatchId: batchID, State: "rejected", ErrorCode: "event_too_large",
		})
	}
	runtime.replayResyncSessions(context.Background(), peer)
	if rejections != 1 {
		t.Fatalf("fast rejection hooks = %d, want 1", rejections)
	}
	firstFrames := drainPeerFrames(peer)
	if len(firstFrames) != 1 {
		t.Fatalf("first replay frames = %v", firstFrames)
	}
	markers, err := index.ResyncSessions(10)
	if err != nil || len(markers) != 1 || markers[0] != sessionID {
		t.Fatalf("fast rejection cleared durable resync marker: %v err=%v", markers, err)
	}
	runtime.mu.Lock()
	pendingHold := runtime.outboxResyncPending[sessionID]
	replayed := runtime.outboxResyncReplayed[sessionID]
	publishing := runtime.outboxResyncPublishing[sessionID]
	aborted := runtime.outboxResyncAborted[sessionID]
	_, tracked := runtime.outboxResyncBatches[firstFrames[0].GetBatchId()]
	runtime.mu.Unlock()
	if !pendingHold || replayed || publishing || aborted || tracked {
		t.Fatalf("fast rejection state pending=%v replayed=%v publishing=%v aborted=%v tracked=%v",
			pendingHold, replayed, publishing, aborted, tracked)
	}
	// Next drain replays a fresh materialization; marker persists until accepted.
	runtime.outboxOnEnqueued = nil
	runtime.drainOutbox(context.Background(), peer)
	replayedFrame := nextV2Frame(t, peer)
	replayedBatch := replayedFrame.GetEvents()
	if replayedBatch == nil || !replayedBatch.GetMaterialization() || !replayedBatch.GetFinal() {
		t.Fatalf("retry replay frame = %+v", replayedFrame)
	}
	if markers, err := index.ResyncSessions(10); err != nil || len(markers) != 1 || markers[0] != sessionID {
		t.Fatalf("marker cleared before retry replay ack: %v err=%v", markers, err)
	}
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{BatchId: replayedFrame.GetBatchId(), State: "accepted"})
	if markers, err := index.ResyncSessions(10); err != nil || len(markers) != 0 {
		t.Fatalf("marker after retry replay ack = %v err=%v", markers, err)
	}
}

func TestMultiChunkReplayOneRejectedOneAcceptedKeepsMarker(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntime(t, index)
	const sessionID = "session-fast-replay-multi"
	session := largeResyncTestSession(sessionID)
	runtime.mu.Lock()
	runtime.scan = ScanResult{
		Sessions: []*ParsedSession{session},
		ByID:     map[string]*ParsedSession{sessionID: session},
	}
	runtime.mu.Unlock()
	peer := newV2TestPeer()
	runtime.peer = peer
	if err := index.MarkOutboxResync(sessionID); err != nil {
		t.Fatal(err)
	}
	calls := 0
	var rejectedBatchID string
	runtime.outboxOnEnqueued = func(batchID string) {
		calls++
		if calls == 1 {
			// First chunk accepted fast while the replay pass is still running.
			runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{BatchId: batchID, State: "accepted"})
			return
		}
		if calls == 2 {
			rejectedBatchID = batchID
			runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{
				BatchId: batchID, State: "rejected", ErrorCode: "event_too_large",
			})
			return
		}
		runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{BatchId: batchID, State: "accepted"})
	}
	runtime.replayResyncSessions(context.Background(), peer)
	if calls < 2 || rejectedBatchID == "" {
		t.Fatalf("multi-chunk replay hook calls = %d rejected=%q, want at least 2 chunks with one rejected", calls, rejectedBatchID)
	}
	firstFrames := drainPeerFrames(peer)
	if len(firstFrames) < 2 {
		t.Fatalf("multi-chunk replay frames = %d, want at least 2", len(firstFrames))
	}
	markers, err := index.ResyncSessions(10)
	if err != nil || len(markers) != 1 || markers[0] != sessionID {
		t.Fatalf("one rejected chunk cleared durable marker: %v err=%v", markers, err)
	}
	runtime.mu.Lock()
	pendingHold := runtime.outboxResyncPending[sessionID]
	replayed := runtime.outboxResyncReplayed[sessionID]
	publishing := runtime.outboxResyncPublishing[sessionID]
	aborted := runtime.outboxResyncAborted[sessionID]
	trackedCount := 0
	for _, trackedSession := range runtime.outboxResyncBatches {
		if trackedSession == sessionID {
			trackedCount++
		}
	}
	runtime.mu.Unlock()
	if !pendingHold || replayed || publishing || aborted || trackedCount != 0 {
		t.Fatalf("multi-chunk rejected state pending=%v replayed=%v publishing=%v aborted=%v tracked=%d",
			pendingHold, replayed, publishing, aborted, trackedCount)
	}
	// Fresh replay with fast accepted acks for every chunk clears the marker
	// only after the replay pass has completed.
	runtime.outboxOnEnqueued = func(batchID string) {
		runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{BatchId: batchID, State: "accepted"})
	}
	runtime.replayResyncSessions(context.Background(), peer)
	if markers, err := index.ResyncSessions(10); err != nil || len(markers) != 0 {
		t.Fatalf("marker after accepted multi-chunk replay = %v err=%v", markers, err)
	}
	runtime.mu.Lock()
	pendingHold = runtime.outboxResyncPending[sessionID]
	replayed = runtime.outboxResyncReplayed[sessionID]
	publishing = runtime.outboxResyncPublishing[sessionID]
	runtime.mu.Unlock()
	if pendingHold || replayed || publishing {
		t.Fatalf("state after accepted multi-chunk replay pending=%v replayed=%v publishing=%v",
			pendingHold, replayed, publishing)
	}
}
