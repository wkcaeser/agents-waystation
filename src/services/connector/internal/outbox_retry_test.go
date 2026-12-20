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
	if len(pending) != 2 {
		t.Fatalf("empty/permanent rejection deleted records: pending=%d", len(pending))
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
