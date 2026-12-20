package internal

import (
	"context"
	"strconv"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// TestIngestWorkerRespectsPrimingGate covers the ordering contract of the
// per-session worker: a live batch arriving while the window is being
// materialized is queued but not committed until the tail is in place, and the
// window snapshot is published before the queued live events.
func TestIngestWorkerRespectsPrimingGate(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	server := newCommandTestServer(t, store)
	host := newConnectorConnV2(nil, hostID, userID, hostID)
	server.hubV2.AddConnector(host)
	client := newClientConnV2(nil, userID, "device-1")
	server.hubV2.AddClient(client)
	subscription := server.hubV2.Subscribe(client, sessionID)
	subscription.finish(0)

	server.beginPriming(sessionID)
	live := &waystationv2.EventBatch{SessionId: sessionID, Events: ev2TurnEvents(2, 1_700_000_000_000, true), Final: true}
	server.handleConnectorEventsV2(ctx, host, &waystationv2.ConnectorFrame{BatchId: "live-1",
		Body: &waystationv2.ConnectorFrame_Events{Events: live}}, live)
	time.Sleep(150 * time.Millisecond)
	if count, _ := store.SessionEventsCount(ctx, sessionID); count != 0 {
		t.Fatalf("live batch committed while priming: %d events", count)
	}

	tail := &waystationv2.EventBatch{
		SessionId: sessionID, Events: ev2TurnEvents(1, 1_700_000_000_000, true),
		Materialization: true, AtNativeStart: true, Final: true,
	}
	server.handleConnectorEventsV2(ctx, host, &waystationv2.ConnectorFrame{BatchId: "tail-1",
		Body: &waystationv2.ConnectorFrame_Events{Events: tail}}, tail)

	snapshot := nextServerFrame(t, client).GetSnapshot()
	if snapshot == nil || len(snapshot.GetEvents()) != 4 || snapshot.GetFromSeq() != 1 {
		t.Fatalf("priming snapshot = %+v, want the 4 turn-1 events", snapshot)
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		count, err := store.SessionEventsCount(ctx, sessionID)
		if err == nil && count == 8 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker did not commit the queued live batch (count=%d)", count)
		}
		time.Sleep(10 * time.Millisecond)
	}
	seqs, err := store.SessionEventSeqs(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	for index, seq := range seqs {
		if want := int64(index + 1); seq != want {
			t.Fatalf("seq[%d] = %d, want %d", index, seq, want)
		}
	}

	// The window snapshot was delivered before the queued live events frame.
	if frame := nextServerFrame(t, client); frame.GetEvents() == nil {
		t.Fatalf("expected the queued live events after the snapshot, got %T", frame.GetBody())
	}
	for _, batchID := range []string{"tail-1", "live-1"} {
		ack := nextConnectorFrame(t, host).GetAck()
		if ack == nil || ack.GetBatchId() != batchID || ack.GetState() != "accepted" {
			t.Fatalf("ack for %s = %+v", batchID, ack)
		}
	}
}

// TestIngestWorkerCommitsLiveBatchesInOrder covers the plain path: two live
// batches are committed exactly once, in order, and acked.
func TestIngestWorkerCommitsLiveBatchesInOrder(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	server := newCommandTestServer(t, store)
	host := newConnectorConnV2(nil, hostID, userID, hostID)
	server.hubV2.AddConnector(host)

	for turn := 1; turn <= 2; turn++ {
		batch := &waystationv2.EventBatch{SessionId: sessionID, Events: ev2TurnEvents(turn, 1_700_000_000_000, true), Final: true}
		server.handleConnectorEventsV2(ctx, host, &waystationv2.ConnectorFrame{BatchId: "live-" + strconv.Itoa(turn),
			Body: &waystationv2.ConnectorFrame_Events{Events: batch}}, batch)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		count, err := store.SessionEventsCount(ctx, sessionID)
		if err == nil && count == 8 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker did not commit both batches (count=%d)", count)
		}
		time.Sleep(10 * time.Millisecond)
	}
	seqs, err := store.SessionEventSeqs(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	for index, seq := range seqs {
		if want := int64(index + 1); seq != want {
			t.Fatalf("seq[%d] = %d, want %d", index, seq, want)
		}
	}
	for turn := 1; turn <= 2; turn++ {
		ack := nextConnectorFrame(t, host).GetAck()
		// Batches may coalesce into one transaction (highest 8 for both) or be
		// committed separately (4 then 8); both are correct.
		if ack == nil || ack.GetState() != "accepted" || ack.GetHighestSeq() < 4 {
			t.Fatalf("ack %d = %+v", turn, ack)
		}
	}
}

// TestIngestWorkerPreservesNativeStartClaim covers the coverage flag behind
// the "Load earlier" button: a live or non-materialization backfill batch
// carrying AtNativeStart must mark history_known_to_start even though it is
// committed by the asynchronous per-session ingest worker.
func TestIngestWorkerPreservesNativeStartClaim(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	_ = userID
	ctx := context.Background()
	server := newCommandTestServer(t, store)
	host := newConnectorConnV2(nil, hostID, userID, hostID)
	server.hubV2.AddConnector(host)

	batch := &waystationv2.EventBatch{
		SessionId: sessionID, Events: ev2TurnEvents(1, 1_700_000_000_000, true),
		AtNativeStart: true, Final: true,
	}
	server.handleConnectorEventsV2(ctx, host, &waystationv2.ConnectorFrame{
		BatchId: "live-native-start",
		Body:    &waystationv2.ConnectorFrame_Events{Events: batch},
	}, batch)
	deadline := time.Now().Add(3 * time.Second)
	for {
		count, err := store.SessionEventsCount(ctx, sessionID)
		if err == nil && count == 4 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker did not commit native-start batch (count=%d)", count)
		}
		time.Sleep(10 * time.Millisecond)
	}
	coverage, err := store.SessionCoverageFor(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if !coverage.HistoryKnownToStart || !coverage.BackfillComplete {
		t.Fatalf("native-start claim lost in worker: known=%v complete=%v", coverage.HistoryKnownToStart, coverage.BackfillComplete)
	}
}

// TestRetireIngestQueueKeepsWorkerWhenWorkArrived pins the race fix: the
// retirement decision and enqueue share ingestMu, and a queue that received a
// job before retirement is not deleted so the worker keeps processing it.
func TestRetireIngestQueueKeepsWorkerWhenWorkArrived(t *testing.T) {
	queue := &ingestQueue{ch: make(chan ingestJob, 2)}
	server := &Server{ingestQueues: map[string]*ingestQueue{"session-1": queue}}
	queue.ch <- ingestJob{}
	if server.retireIngestQueue("session-1", queue) {
		t.Fatal("queue with a pending job must not retire")
	}
	if server.ingestQueues["session-1"] != queue {
		t.Fatal("pending queue was removed from the registry")
	}
	<-queue.ch
	if !server.retireIngestQueue("session-1", queue) {
		t.Fatal("empty queue did not retire")
	}
	if _, ok := server.ingestQueues["session-1"]; ok {
		t.Fatal("retired queue still registered")
	}
}

// TestIngestWorkerDoesNotLoseJobsAroundIdleRetirement exercises the worker
// starting, going idle and retiring repeatedly while batches keep arriving
// near the idle deadline. Every enqueued batch must be committed and acked.
func TestIngestWorkerDoesNotLoseJobsAroundIdleRetirement(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	server := newCommandTestServer(t, store)
	server.ingestIdle = 12 * time.Millisecond
	host := newConnectorConnV2(nil, hostID, userID, hostID)
	host.send = make(chan []byte, 1024)
	server.hubV2.AddConnector(host)

	const batches = 20
	for index := 0; index < batches; index++ {
		time.Sleep(time.Duration(8+index%5) * time.Millisecond)
		batch := &waystationv2.EventBatch{
			SessionId: sessionID,
			Events: []*waystationv2.ConversationEvent{
				ev2RuntimeState("worker-race-"+strconv.Itoa(index), "turn-race", stateIdle, 1_700_000_000_000+int64(index)),
			},
			Final: true,
		}
		server.handleConnectorEventsV2(ctx, host, &waystationv2.ConnectorFrame{
			BatchId: "worker-race-" + strconv.Itoa(index),
			Body:    &waystationv2.ConnectorFrame_Events{Events: batch},
		}, batch)
	}
	deadline := time.Now().Add(4 * time.Second)
	acked := 0
	for acked < batches {
		select {
		case encoded := <-host.send:
			var frame waystationv2.ServerToConnectorFrame
			if err := proto.Unmarshal(encoded, &frame); err != nil {
				t.Fatal(err)
			}
			if frame.GetAck() == nil {
				continue
			}
			if frame.GetAck().GetState() != "accepted" {
				t.Fatalf("batch rejected: %+v", frame.GetAck())
			}
			acked++
		case <-time.After(time.Until(deadline)):
			t.Fatalf("only %d/%d batches were acked; jobs were lost around worker retirement", acked, batches)
		}
	}
	for {
		count, err := store.SessionEventsCount(ctx, sessionID)
		if err == nil && count == batches {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("committed %d events (%v), want %d", count, err, batches)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
