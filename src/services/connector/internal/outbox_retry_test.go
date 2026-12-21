package internal

import (
	"context"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func outboxTestBatchFrame(sessionID, eventID string) *waystationv2.ConnectorFrame {
	return &waystationv2.ConnectorFrame{Body: &waystationv2.ConnectorFrame_Events{
		Events: &waystationv2.EventBatch{SessionId: sessionID, Events: []*waystationv2.ConversationEvent{
			{EventId: eventID, Type: EventTurnStart, TsUnixMs: 1000},
		}},
	}}
}

func enqueueOutboxFrame(t *testing.T, runtime *Runtime, sessionID, eventID string) *waystationv2.ConnectorFrame {
	t.Helper()
	frame := outboxTestBatchFrame(sessionID, eventID)
	frame.BatchId = eventID + "-batch"
	payload, err := proto.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.index.EnqueueOutbox(OutboxRecord{
		ID: frame.BatchId, Kind: "event_batch", SessionID: sessionID, Payload: payload, CreatedAtMS: nowMS(),
	}); err != nil {
		t.Fatal(err)
	}
	return frame
}

func drainPeerFrames(peer *wsPeer) []*waystationv2.ConnectorFrame {
	var frames []*waystationv2.ConnectorFrame
	for {
		select {
		case frame := <-peer.send:
			frames = append(frames, frame)
		default:
			return frames
		}
	}
}

func TestOutboxRetryableAckRetriesWithBackoffAndKeepsSessionOrder(t *testing.T) {
	originalBase, originalMax := outboxRetryBaseDelay, outboxRetryMaxDelay
	outboxRetryBaseDelay, outboxRetryMaxDelay = 20*time.Millisecond, 80*time.Millisecond
	defer func() { outboxRetryBaseDelay, outboxRetryMaxDelay = originalBase, originalMax }()

	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntime(t, index)
	peer := newV2TestPeer()
	runtime.peer = peer

	first := enqueueOutboxFrame(t, runtime, "session-1", "event-1")
	runtime.flushOutbox(context.Background(), peer)
	if frames := drainPeerFrames(peer); len(frames) != 1 || frames[0].GetBatchId() != first.GetBatchId() {
		t.Fatalf("initial flush frames = %v", frames)
	}

	// Server ingest queue is full: retryable rejection clears the in-flight
	// marker, schedules a retry, and keeps the durable record.
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{
		BatchId: first.GetBatchId(), State: "rejected", ErrorCode: "server_busy", ErrorMessage: "queue full",
	})
	runtime.mu.Lock()
	_, stillInFlight := runtime.outboxPending[first.GetBatchId()]
	_, retryScheduled := runtime.outboxRetries[first.GetBatchId()]
	runtime.mu.Unlock()
	if stillInFlight {
		t.Fatal("retryable rejection must clear the in-flight marker")
	}
	if !retryScheduled {
		t.Fatal("retryable rejection must schedule a retry")
	}
	if pending, _ := index.PendingOutbox(10); len(pending) != 1 {
		t.Fatalf("retryable rejection must keep the durable row, pending=%d", len(pending))
	}

	// A later live frame of the same session is persisted but must not be sent
	// ahead of the retried batch.
	newer := outboxTestBatchFrame("session-1", "event-2")
	newer.BatchId = "event-2-batch"
	if err := runtime.enqueueDurable(peer, "event_batch", "session-1", newer); err != nil {
		t.Fatal(err)
	}
	if frames := drainPeerFrames(peer); len(frames) != 0 {
		t.Fatalf("newer batch overtook a retry-pending head: %v", frames)
	}
	// Another session is unaffected.
	other := outboxTestBatchFrame("session-2", "event-3")
	other.BatchId = "event-3-batch"
	if err := runtime.enqueueDurable(peer, "event_batch", "session-2", other); err != nil {
		t.Fatal(err)
	}
	if frames := drainPeerFrames(peer); len(frames) != 1 || frames[0].GetBatchId() != other.GetBatchId() {
		t.Fatalf("unrelated session was blocked: %v", frames)
	}

	// Before the backoff elapses the retry is not sent.
	runtime.flushOutbox(context.Background(), peer)
	if frames := drainPeerFrames(peer); len(frames) != 0 {
		t.Fatalf("retry sent before backoff elapsed: %v", frames)
	}
	time.Sleep(30 * time.Millisecond)
	runtime.flushOutbox(context.Background(), peer)
	frames := drainPeerFrames(peer)
	if len(frames) != 1 || frames[0].GetBatchId() != first.GetBatchId() {
		t.Fatalf("due retry frames = %v, want only %s", frames, first.GetBatchId())
	}
	// While the retried head is in flight awaiting its ack, later batches of
	// the same session still must not overtake it.
	runtime.flushOutbox(context.Background(), peer)
	if frames := drainPeerFrames(peer); len(frames) != 0 {
		t.Fatalf("later batch overtook a queued retried head: %v", frames)
	}

	// Accepting the retried head unblocks the later batch of that session.
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{BatchId: first.GetBatchId(), State: "accepted"})
	pending, _ := index.PendingOutbox(10)
	kept := map[string]bool{}
	for _, record := range pending {
		kept[record.ID] = true
	}
	if kept[first.GetBatchId()] {
		t.Fatal("accepted retry was not deleted from the outbox")
	}
	if !kept[newer.GetBatchId()] || !kept[other.GetBatchId()] {
		t.Fatalf("accepted retry deleted unrelated rows: %v", kept)
	}
	runtime.flushOutbox(context.Background(), peer)
	frames = drainPeerFrames(peer)
	if len(frames) != 1 || frames[0].GetBatchId() != newer.GetBatchId() {
		t.Fatalf("unblocked frames = %v, want %s", frames, newer.GetBatchId())
	}
}

func TestOutboxRetryRescheduleKeepsLaterBatchBlocked(t *testing.T) {
	originalBase, originalMax := outboxRetryBaseDelay, outboxRetryMaxDelay
	outboxRetryBaseDelay, outboxRetryMaxDelay = 10*time.Millisecond, 20*time.Millisecond
	defer func() { outboxRetryBaseDelay, outboxRetryMaxDelay = originalBase, originalMax }()

	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntime(t, index)
	peer := newV2TestPeer()
	runtime.peer = peer
	first := enqueueOutboxFrame(t, runtime, "session-1", "event-1")
	runtime.flushOutbox(context.Background(), peer)
	drainPeerFrames(peer)
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{
		BatchId: first.GetBatchId(), State: "rejected", ErrorCode: "server_busy",
	})
	newer := outboxTestBatchFrame("session-1", "event-2")
	newer.BatchId = "event-2-batch"
	if err := runtime.enqueueDurable(peer, "event_batch", "session-1", newer); err != nil {
		t.Fatal(err)
	}
	if frames := drainPeerFrames(peer); len(frames) != 0 {
		t.Fatalf("newer batch overtook retry backoff: %v", frames)
	}
	time.Sleep(15 * time.Millisecond)
	runtime.flushOutbox(context.Background(), peer)
	frames := drainPeerFrames(peer)
	if len(frames) != 1 || frames[0].GetBatchId() != first.GetBatchId() {
		t.Fatalf("first retry frames = %v", frames)
	}
	// Reject the retry again: the later batch must stay blocked.
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{
		BatchId: first.GetBatchId(), State: "rejected", ErrorCode: "server_busy",
	})
	time.Sleep(25 * time.Millisecond)
	runtime.flushOutbox(context.Background(), peer)
	frames = drainPeerFrames(peer)
	if len(frames) != 1 || frames[0].GetBatchId() != first.GetBatchId() {
		t.Fatalf("second retry frames = %v", frames)
	}
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{BatchId: first.GetBatchId(), State: "accepted"})
	runtime.flushOutbox(context.Background(), peer)
	frames = drainPeerFrames(peer)
	if len(frames) != 1 || frames[0].GetBatchId() != newer.GetBatchId() {
		t.Fatalf("unblocked frames = %v, want %s", frames, newer.GetBatchId())
	}
}

func TestOutboxStaleRetryEntryPrunedAfterRowRemoval(t *testing.T) {
	originalBase, originalMax := outboxRetryBaseDelay, outboxRetryMaxDelay
	outboxRetryBaseDelay, outboxRetryMaxDelay = time.Hour, time.Hour
	defer func() { outboxRetryBaseDelay, outboxRetryMaxDelay = originalBase, originalMax }()

	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntime(t, index)
	peer := newV2TestPeer()
	runtime.peer = peer
	first := enqueueOutboxFrame(t, runtime, "session-1", "event-1")
	runtime.flushOutbox(context.Background(), peer)
	drainPeerFrames(peer)
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{
		BatchId: first.GetBatchId(), State: "rejected", ErrorCode: "server_busy",
	})
	// Simulate outbox trim evicting the row a retry entry points at.
	if err := index.DeleteOutbox(first.GetBatchId()); err != nil {
		t.Fatal(err)
	}
	newer := outboxTestBatchFrame("session-1", "event-2")
	newer.BatchId = "event-2-batch"
	if err := runtime.enqueueDurable(peer, "event_batch", "session-1", newer); err != nil {
		t.Fatal(err)
	}
	// The enqueue prunes the stale retry entry; the frame waits for flush rather
	// than being dropped forever behind a dead retry.
	if frames := drainPeerFrames(peer); len(frames) != 0 {
		t.Fatalf("newer frame overtook backlog before flush: %v", frames)
	}
	runtime.mu.Lock()
	_, staleRetry := runtime.outboxRetries[first.GetBatchId()]
	runtime.mu.Unlock()
	if staleRetry {
		t.Fatal("stale retry entry survived row eviction")
	}
	runtime.flushOutbox(context.Background(), peer)
	frames := drainPeerFrames(peer)
	if len(frames) != 1 || frames[0].GetBatchId() != newer.GetBatchId() {
		t.Fatalf("drained frames = %v, want %s", frames, newer.GetBatchId())
	}
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{BatchId: newer.GetBatchId(), State: "accepted"})
	runtime.flushOutbox(context.Background(), peer) // clears the drained backlog marker
	// Backlog barrier is released after the drain so later live frames send.
	third := outboxTestBatchFrame("session-1", "event-3")
	third.BatchId = "event-3-batch"
	if err := runtime.enqueueDurable(peer, "event_batch", "session-1", third); err != nil {
		t.Fatal(err)
	}
	if frames := drainPeerFrames(peer); len(frames) != 1 || frames[0].GetBatchId() != third.GetBatchId() {
		t.Fatalf("post-drain live frame = %v", frames)
	}
}

func TestOutboxEmptyAndPermanentAckStatesKeepRecord(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntime(t, index)
	empty := enqueueOutboxFrame(t, runtime, "session-1", "event-empty")
	permanent := enqueueOutboxFrame(t, runtime, "session-1", "event-too-large")
	for _, item := range []struct {
		name  string
		frame *waystationv2.ConnectorFrame
	}{{"empty", empty}, {"permanent", permanent}} {
		payload, _ := proto.Marshal(item.frame)
		if err := index.EnqueueOutbox(OutboxRecord{ID: item.frame.GetBatchId(), Kind: "event_batch", SessionID: "session-1", Payload: payload}); err != nil {
			t.Fatal(err)
		}
	}

	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{BatchId: empty.GetBatchId(), State: ""})
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{
		BatchId: permanent.GetBatchId(), State: "rejected", ErrorCode: "event_too_large",
	})
	pending, _ := index.PendingOutbox(10)
	if len(pending) != 1 {
		t.Fatalf("only the empty-state row may remain active: pending=%d", len(pending))
	}
	var quarantined int
	if err := index.db.QueryRow(`SELECT COUNT(*) FROM outbox WHERE quarantined=1`).Scan(&quarantined); err != nil {
		t.Fatal(err)
	}
	if quarantined != 1 {
		t.Fatalf("permanent rejection must be quarantined, quarantined=%d", quarantined)
	}
	runtime.mu.Lock()
	_, retryEmpty := runtime.outboxRetries[empty.GetBatchId()]
	_, retryPermanent := runtime.outboxRetries[permanent.GetBatchId()]
	runtime.mu.Unlock()
	if retryEmpty || retryPermanent {
		t.Fatal("empty and permanent rejections must not schedule retries")
	}
}

func TestOutboxRetryDelayIsBoundedExponential(t *testing.T) {
	originalBase, originalMax := outboxRetryBaseDelay, outboxRetryMaxDelay
	outboxRetryBaseDelay, outboxRetryMaxDelay = 100*time.Millisecond, 350*time.Millisecond
	defer func() { outboxRetryBaseDelay, outboxRetryMaxDelay = originalBase, originalMax }()
	if got := outboxRetryDelay(1); got != 100*time.Millisecond {
		t.Fatalf("attempt 1 delay = %v", got)
	}
	if got := outboxRetryDelay(2); got != 200*time.Millisecond {
		t.Fatalf("attempt 2 delay = %v", got)
	}
	if got := outboxRetryDelay(3); got != 350*time.Millisecond {
		t.Fatalf("attempt 3 delay = %v", got)
	}
	if got := outboxRetryDelay(50); got != 350*time.Millisecond {
		t.Fatalf("large attempt delay = %v", got)
	}
	if !outboxRetryableAckCode("server_busy") || outboxRetryableAckCode("event_too_large") {
		t.Fatal("retryable code classification is wrong")
	}
}

func TestOutboxChunkedEventHeadBlocksSecondChunkUntilAck(t *testing.T) {
	originalBase, originalMax := outboxRetryBaseDelay, outboxRetryMaxDelay
	outboxRetryBaseDelay, outboxRetryMaxDelay = 10*time.Millisecond, 20*time.Millisecond
	defer func() { outboxRetryBaseDelay, outboxRetryMaxDelay = originalBase, originalMax }()
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntime(t, index)
	peer := newV2TestPeer()
	runtime.peer = peer
	first := outboxTestBatchFrame("session-chunk", "event-1")
	first.BatchId = "chunk-a"
	second := outboxTestBatchFrame("session-chunk", "event-2")
	second.BatchId = "chunk-b"
	if err := runtime.enqueueDurable(peer, "event_batch", "session-chunk", first); err != nil {
		t.Fatal(err)
	}
	if err := runtime.enqueueDurable(peer, "event_batch", "session-chunk", second); err != nil {
		t.Fatal(err)
	}
	frames := drainPeerFrames(peer)
	if len(frames) != 1 || frames[0].GetBatchId() != first.GetBatchId() {
		t.Fatalf("frames before ack = %v, want only chunk-a", frames)
	}
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{
		BatchId: first.GetBatchId(), State: "rejected", ErrorCode: "server_busy",
	})
	time.Sleep(15 * time.Millisecond)
	runtime.flushOutbox(context.Background(), peer)
	frames = drainPeerFrames(peer)
	if len(frames) != 1 || frames[0].GetBatchId() != first.GetBatchId() {
		t.Fatalf("retry pass frames = %v, want only chunk-a", frames)
	}
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{BatchId: first.GetBatchId(), State: "accepted"})
	runtime.flushOutbox(context.Background(), peer)
	frames = drainPeerFrames(peer)
	if len(frames) != 1 || frames[0].GetBatchId() != second.GetBatchId() {
		t.Fatalf("post-ack frames = %v, want chunk-b", frames)
	}
}

func TestOutboxTransientInternalRejectRetries(t *testing.T) {
	originalBase, originalMax := outboxRetryBaseDelay, outboxRetryMaxDelay
	outboxRetryBaseDelay, outboxRetryMaxDelay = 10*time.Millisecond, 20*time.Millisecond
	defer func() { outboxRetryBaseDelay, outboxRetryMaxDelay = originalBase, originalMax }()
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntime(t, index)
	peer := newV2TestPeer()
	runtime.peer = peer
	frame := outboxTestBatchFrame("session-internal", "event-1")
	frame.BatchId = "internal-a"
	if err := runtime.enqueueDurable(peer, "event_batch", "session-internal", frame); err != nil {
		t.Fatal(err)
	}
	drainPeerFrames(peer)
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{
		BatchId: frame.GetBatchId(), State: "rejected", ErrorCode: "internal",
	})
	runtime.mu.Lock()
	_, retried := runtime.outboxRetries[frame.GetBatchId()]
	_, pending := runtime.outboxPending[frame.GetBatchId()]
	runtime.mu.Unlock()
	if !retried || pending {
		t.Fatalf("internal rejection retry=%v pending=%v, want scheduled retry", retried, pending)
	}
	time.Sleep(15 * time.Millisecond)
	runtime.flushOutbox(context.Background(), peer)
	frames := drainPeerFrames(peer)
	if len(frames) != 1 || frames[0].GetBatchId() != frame.GetBatchId() {
		t.Fatalf("retried internal frames = %v", frames)
	}
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{BatchId: frame.GetBatchId(), State: "accepted"})
}

func TestOutboxPermanentRejectQuarantinesHeadAndHoldsLaterEvents(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntime(t, index)
	session := mockParsedSessionForV2Test("session-perm")
	runtime.mu.Lock()
	runtime.scan = ScanResult{
		Sessions: []*ParsedSession{session},
		ByID:     map[string]*ParsedSession{session.SessionID: session},
	}
	runtime.mu.Unlock()
	peer := newV2TestPeer()
	runtime.peer = peer
	bad := outboxTestBatchFrame("session-perm", "event-bad")
	bad.BatchId = "perm-a"
	if err := runtime.enqueueDurable(peer, "event_batch", "session-perm", bad); err != nil {
		t.Fatal(err)
	}
	drainPeerFrames(peer)
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{
		BatchId: bad.GetBatchId(), State: "rejected", ErrorCode: "event_too_large",
	})
	next := outboxTestBatchFrame("session-perm", "event-good")
	next.BatchId = "perm-b"
	if err := runtime.enqueueDurable(peer, "event_batch", "session-perm", next); err != nil {
		t.Fatal(err)
	}
	if frames := drainPeerFrames(peer); len(frames) != 0 {
		t.Fatalf("later batch overtook pending resync: %v", frames)
	}
	pending, err := index.PendingOutbox(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].ID != next.GetBatchId() {
		t.Fatalf("active outbox = %+v, want only held perm-b", pending)
	}
	var quarantined int
	if err := index.db.QueryRow(`SELECT COUNT(*) FROM outbox WHERE id=? AND quarantined=1`, bad.GetBatchId()).Scan(&quarantined); err != nil {
		t.Fatal(err)
	}
	if quarantined != 1 {
		t.Fatal("permanently rejected head was not quarantined")
	}
	activeCount, quarantinedCount, _, err := index.OutboxCounts()
	if err != nil || activeCount != 1 || quarantinedCount != 1 {
		t.Fatalf("outbox counts = active:%d quarantined:%d err=%v", activeCount, quarantinedCount, err)
	}
	markers, err := index.ResyncSessions(10)
	if err != nil || len(markers) != 1 || markers[0] != "session-perm" {
		t.Fatalf("resync markers after quarantine = %v err=%v", markers, err)
	}
	runtime.replayResyncSessions(context.Background(), peer)
	resyncFrame := nextV2Frame(t, peer)
	resyncBatch := resyncFrame.GetEvents()
	if resyncBatch == nil || !resyncBatch.GetMaterialization() || !resyncBatch.GetFinal() {
		t.Fatalf("resync frame = %+v, want materialization final", resyncFrame)
	}
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{BatchId: resyncFrame.GetBatchId(), State: "accepted"})
	runtime.flushOutbox(context.Background(), peer)
	frames := drainPeerFrames(peer)
	if len(frames) != 1 || frames[0].GetBatchId() != next.GetBatchId() {
		t.Fatalf("later batch after resync accepted = %v, want perm-b", frames)
	}
}

func TestOutboxOldPeerCompletionDoesNotPoisonNewConnection(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntime(t, index)
	oldPeer := newV2TestPeer()
	newPeer := newV2TestPeer()
	runtime.mu.Lock()
	runtime.peer = newPeer
	runtime.mu.Unlock()
	frame := &waystationv2.ConnectorFrame{
		BatchId: "old-peer-result",
		Body: &waystationv2.ConnectorFrame_CommandResult{CommandResult: &waystationv2.CommandResultFrame{
			CommandId: "cmd-old-peer", State: "succeeded",
		}},
	}
	if err := runtime.enqueueDurable(oldPeer, "command_result", "session-old-peer", frame); err != nil {
		t.Fatal(err)
	}
	if frames := drainPeerFrames(oldPeer); len(frames) != 0 {
		t.Fatalf("closed old peer received frames: %v", frames)
	}
	runtime.mu.Lock()
	_, pendingMarker := runtime.outboxPending[frame.GetBatchId()]
	runtime.mu.Unlock()
	if pendingMarker {
		t.Fatal("old-peer completion marked the row in-flight on the new connection")
	}
	runtime.mu.Lock()
	backlogged := runtime.outboxBacklog["session-old-peer"]
	runtime.mu.Unlock()
	if !backlogged {
		t.Fatal("old-peer completion did not mark the session backlog")
	}
	pending, err := index.PendingOutbox(10)
	if err != nil || len(pending) != 1 || pending[0].ID != frame.GetBatchId() {
		t.Fatalf("durable rows before new flush = %+v err=%v", pending, err)
	}
	runtime.flushOutbox(context.Background(), newPeer)
	frames := drainPeerFrames(newPeer)
	if len(frames) != 1 || frames[0].GetBatchId() != frame.GetBatchId() {
		t.Fatalf("new connection flush = %v, want %s", frames, frame.GetBatchId())
	}
}

func TestOutboxFastAckAfterEnqueueDoesNotLeaveStaleHead(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntime(t, index)
	peer := newV2TestPeer()
	runtime.peer = peer
	frame := outboxTestBatchFrame("session-fast-ack", "event-1")
	frame.BatchId = "fast-ack-a"
	payload, err := proto.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	if err := index.EnqueueOutbox(OutboxRecord{
		ID: frame.GetBatchId(), Kind: "event_batch", SessionID: "session-fast-ack",
		Payload: payload, CreatedAtMS: nowMS(),
	}); err != nil {
		t.Fatal(err)
	}
	runtime.outboxOnEnqueued = func(batchID string) {
		runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{BatchId: batchID, State: "accepted"})
	}
	runtime.flushOutbox(context.Background(), peer)
	if frames := drainPeerFrames(peer); len(frames) != 1 || frames[0].GetBatchId() != frame.GetBatchId() {
		t.Fatalf("frames = %v, want %s", frames, frame.GetBatchId())
	}
	runtime.mu.Lock()
	_, pending := runtime.outboxPending[frame.GetBatchId()]
	inflight := runtime.outboxInflightEvents["session-fast-ack"]
	runtime.mu.Unlock()
	if pending || inflight != "" {
		t.Fatalf("fast ack left stale markers: pending=%v inflight=%q", pending, inflight)
	}
	pendingRows, err := index.PendingOutbox(10)
	if err != nil || len(pendingRows) != 0 {
		t.Fatalf("pending rows after fast ack = %+v err=%v", pendingRows, err)
	}
	// Later event chunks must not be wedged by a stale head marker.
	next := outboxTestBatchFrame("session-fast-ack", "event-2")
	next.BatchId = "fast-ack-b"
	if err := runtime.enqueueDurable(peer, "event_batch", "session-fast-ack", next); err != nil {
		t.Fatal(err)
	}
	if frames := drainPeerFrames(peer); len(frames) != 1 || frames[0].GetBatchId() != next.GetBatchId() {
		t.Fatalf("later frames = %v, want %s", frames, next.GetBatchId())
	}
}

func TestOutboxPrunesOrphanInflightMarker(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntime(t, index)
	peer := newV2TestPeer()
	runtime.peer = peer
	runtime.mu.Lock()
	runtime.outboxInflightEvents["orphan-session"] = "missing-row"
	runtime.mu.Unlock()
	runtime.flushOutbox(context.Background(), peer)
	runtime.mu.Lock()
	orphan := runtime.outboxInflightEvents["orphan-session"]
	runtime.mu.Unlock()
	if orphan != "" {
		t.Fatalf("orphan inflight marker survived flush: %q", orphan)
	}
	next := outboxTestBatchFrame("orphan-session", "event-1")
	next.BatchId = "orphan-b"
	if err := runtime.enqueueDurable(peer, "event_batch", "orphan-session", next); err != nil {
		t.Fatal(err)
	}
	if frames := drainPeerFrames(peer); len(frames) != 1 || frames[0].GetBatchId() != next.GetBatchId() {
		t.Fatalf("frames after orphan prune = %v", frames)
	}
}

func TestOutboxStaleCurrentPeerNilBacklogsAndFlushes(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntime(t, index)
	oldPeer := newV2TestPeer()
	frame := outboxTestBatchFrame("session-nil-peer", "event-1")
	frame.BatchId = "nil-peer-a"
	if err := runtime.enqueueDurable(oldPeer, "event_batch", "session-nil-peer", frame); err != nil {
		t.Fatal(err)
	}
	if frames := drainPeerFrames(oldPeer); len(frames) != 0 {
		t.Fatalf("old peer received frames while current peer is nil: %v", frames)
	}
	runtime.mu.Lock()
	backlogged := runtime.outboxBacklog["session-nil-peer"]
	runtime.mu.Unlock()
	if !backlogged {
		t.Fatal("stale currentPeer==nil enqueue did not mark session backlog")
	}
	newPeer := newV2TestPeer()
	runtime.peer = newPeer
	runtime.flushOutbox(context.Background(), newPeer)
	frames := drainPeerFrames(newPeer)
	if len(frames) != 1 || frames[0].GetBatchId() != frame.GetBatchId() {
		t.Fatalf("new peer flush = %v, want %s", frames, frame.GetBatchId())
	}
}

func TestOutboxUpsertFailedMetadataRetriesWithoutQuarantine(t *testing.T) {
	originalBase, originalMax := outboxRetryBaseDelay, outboxRetryMaxDelay
	outboxRetryBaseDelay, outboxRetryMaxDelay = 10*time.Millisecond, 20*time.Millisecond
	defer func() { outboxRetryBaseDelay, outboxRetryMaxDelay = originalBase, originalMax }()
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntime(t, index)
	peer := newV2TestPeer()
	runtime.peer = peer
	frame := &waystationv2.ConnectorFrame{
		BatchId: "metadata-upsert",
		Body: &waystationv2.ConnectorFrame_Sessions{Sessions: &waystationv2.SessionSnapshot{
			Complete: true,
			Sessions: []*waystationv2.SessionSummary{{SessionId: "session-meta"}},
		}},
	}
	if err := runtime.enqueueDurable(peer, "sessions", "", frame); err != nil {
		t.Fatal(err)
	}
	if frames := drainPeerFrames(peer); len(frames) != 1 {
		t.Fatalf("metadata frames = %v, want one", frames)
	}
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{
		BatchId: frame.GetBatchId(), State: "rejected", ErrorCode: "upsert_failed",
	})
	runtime.mu.Lock()
	_, retried := runtime.outboxRetries[frame.GetBatchId()]
	runtime.mu.Unlock()
	if !retried {
		t.Fatal("upsert_failed metadata rejection was not scheduled for retry")
	}
	active, quarantined, _, err := index.OutboxCounts()
	if err != nil || active != 1 || quarantined != 0 {
		t.Fatalf("outbox counts after upsert_failed = active:%d quarantined:%d err=%v", active, quarantined, err)
	}
	time.Sleep(15 * time.Millisecond)
	runtime.flushOutbox(context.Background(), peer)
	frames := drainPeerFrames(peer)
	if len(frames) != 1 || frames[0].GetBatchId() != frame.GetBatchId() {
		t.Fatalf("retried metadata frames = %v, want %s", frames, frame.GetBatchId())
	}
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{BatchId: frame.GetBatchId(), State: "accepted"})
	if pending, err := index.PendingOutbox(10); err != nil || len(pending) != 0 {
		t.Fatalf("pending after metadata retry accepted = %+v err=%v", pending, err)
	}
}

func TestOutboxMetadataRetryBlocksNewerSnapshotOrder(t *testing.T) {
	originalBase, originalMax := outboxRetryBaseDelay, outboxRetryMaxDelay
	outboxRetryBaseDelay, outboxRetryMaxDelay = 10*time.Millisecond, 20*time.Millisecond
	defer func() { outboxRetryBaseDelay, outboxRetryMaxDelay = originalBase, originalMax }()
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntime(t, index)
	peer := newV2TestPeer()
	runtime.peer = peer
	metadataFrame := func(batchID, sessionID string) *waystationv2.ConnectorFrame {
		return &waystationv2.ConnectorFrame{
			BatchId: batchID,
			Body: &waystationv2.ConnectorFrame_Sessions{Sessions: &waystationv2.SessionSnapshot{
				Complete: true,
				Sessions: []*waystationv2.SessionSummary{{SessionId: sessionID}},
			}},
		}
	}
	oldFrame := metadataFrame("meta-old", "session-old")
	if err := runtime.enqueueDurable(peer, "sessions", "", oldFrame); err != nil {
		t.Fatal(err)
	}
	if frames := drainPeerFrames(peer); len(frames) != 1 || frames[0].GetBatchId() != oldFrame.GetBatchId() {
		t.Fatalf("old metadata frames = %v", frames)
	}
	newFrame := metadataFrame("meta-new", "session-new")
	if err := runtime.enqueueDurable(peer, "sessions", "", newFrame); err != nil {
		t.Fatal(err)
	}
	if frames := drainPeerFrames(peer); len(frames) != 0 {
		t.Fatalf("newer metadata was sent while older snapshot was unacked: %v", frames)
	}
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{
		BatchId: oldFrame.GetBatchId(), State: "rejected", ErrorCode: "upsert_failed",
	})
	if frames := drainPeerFrames(peer); len(frames) != 0 {
		t.Fatalf("newer metadata was sent while older retry pending: %v", frames)
	}
	time.Sleep(15 * time.Millisecond)
	runtime.flushOutbox(context.Background(), peer)
	frames := drainPeerFrames(peer)
	if len(frames) != 1 || frames[0].GetBatchId() != oldFrame.GetBatchId() {
		t.Fatalf("flush with due metadata retry = %v, want only meta-old", frames)
	}
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{BatchId: oldFrame.GetBatchId(), State: "accepted"})
	runtime.flushOutbox(context.Background(), peer)
	frames = drainPeerFrames(peer)
	if len(frames) != 1 || frames[0].GetBatchId() != newFrame.GetBatchId() {
		t.Fatalf("flush after old metadata accepted = %v, want meta-new", frames)
	}
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{BatchId: newFrame.GetBatchId(), State: "accepted"})
	if pending, err := index.PendingOutbox(10); err != nil || len(pending) != 0 {
		t.Fatalf("pending metadata after ordered retries = %+v err=%v", pending, err)
	}
}
