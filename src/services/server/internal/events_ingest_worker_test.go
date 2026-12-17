package internal

import (
	"context"
	"strconv"
	"testing"
	"time"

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
