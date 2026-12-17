package internal

import (
	"testing"

	"google.golang.org/protobuf/proto"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func TestOutboxSurvivesReopenAndDeletesOnlyAfterAck(t *testing.T) {
	stateDir := t.TempDir()
	frame := &waystationv2.ConnectorFrame{
		BatchId: "batch-1",
		Body: &waystationv2.ConnectorFrame_Events{Events: &waystationv2.EventBatch{
			SessionId: "session-1", Final: true,
		}},
	}
	payload, err := proto.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}

	index, err := OpenIndex(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := index.EnqueueOutbox(OutboxRecord{
		ID: frame.GetBatchId(), Kind: "event_batch", SessionID: "session-1", Payload: payload, CreatedAtMS: 42,
	}); err != nil {
		t.Fatal(err)
	}
	// Re-enqueueing the same id is safe and must not create a second row.
	if err := index.EnqueueOutbox(OutboxRecord{
		ID: frame.GetBatchId(), Kind: "event_batch", SessionID: "session-1", Payload: []byte("replacement"), CreatedAtMS: 99,
	}); err != nil {
		t.Fatal(err)
	}
	if err := index.Close(); err != nil {
		t.Fatal(err)
	}

	index, err = OpenIndex(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	pending, err := index.PendingOutbox(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 {
		t.Fatalf("pending outbox rows = %d, want 1", len(pending))
	}
	if pending[0].ID != "batch-1" || pending[0].Kind != "event_batch" || pending[0].SessionID != "session-1" {
		t.Fatalf("unexpected outbox row: %+v", pending[0])
	}
	var decoded waystationv2.ConnectorFrame
	if err := proto.Unmarshal(pending[0].Payload, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.GetBatchId() != "batch-1" || decoded.GetEvents().GetSessionId() != "session-1" {
		t.Fatalf("unexpected decoded frame: %+v", &decoded)
	}

	if err := index.DeleteOutbox("batch-1"); err != nil {
		t.Fatal(err)
	}
	pending, err = index.PendingOutbox(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("pending outbox rows after ack = %d, want 0", len(pending))
	}
}

func TestOutboxReplaysInInsertionOrder(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	for _, id := range []string{"later-id", "earlier-id"} {
		payload, err := proto.Marshal(&waystationv2.ConnectorFrame{
			BatchId: id,
			Body:    &waystationv2.ConnectorFrame_Ping{Ping: &waystationv2.PingFrame{}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := index.EnqueueOutbox(OutboxRecord{ID: id, Kind: "test", Payload: payload, CreatedAtMS: nowMS()}); err != nil {
			t.Fatal(err)
		}
	}
	pending, err := index.PendingOutbox(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 2 || pending[0].ID != "later-id" || pending[1].ID != "earlier-id" {
		t.Fatalf("unexpected replay order: %+v", pending)
	}
}
