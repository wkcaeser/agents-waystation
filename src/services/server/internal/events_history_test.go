package internal

import (
	"context"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func historyTestFrame(t *testing.T, encoded []byte) *waystationv2.ServerToConnectorFrame {
	t.Helper()
	frame := &waystationv2.ServerToConnectorFrame{}
	if err := proto.Unmarshal(encoded, frame); err != nil {
		t.Fatalf("unmarshal connector frame: %v", err)
	}
	return frame
}

// TestHistoryAnchorSeqPrefersRetainedEvents covers the duplicate-relay bug: a
// client whose oldest event is the retained window's first turn must not have
// that turn relayed again, or the same event ids arrive under a second seq
// range and the client fold loses the turn's answer.
func TestHistoryAnchorSeqPrefersRetainedEvents(t *testing.T) {
	hot := []*waystationv2.ConversationEvent{
		nil,
		{Seq: 1000},
		{Seq: 1001},
	}
	if got := historyAnchorSeq(1010, hot); got != 1000 {
		t.Fatalf("historyAnchorSeq = %d, want the oldest retained event 1000", got)
	}
	if got := historyAnchorSeq(1010, nil); got != 1010 {
		t.Fatalf("historyAnchorSeq without retained events = %d, want 1010", got)
	}
	if got := historyAnchorSeq(1010, []*waystationv2.ConversationEvent{{Seq: 0}}); got != 1010 {
		t.Fatalf("historyAnchorSeq with an unbounded page = %d, want 1010", got)
	}
}

// TestFetchRelaysOlderHistoryFromHost covers the window+relay read path: the
// retained window serves the newest page, then an older page is fetched from
// the host and numbered backwards from the client's cursor.
func TestFetchRelaysOlderHistoryFromHost(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	for turn := 1; turn <= 3; turn++ {
		ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(turn, 1_700_000_000_000, true), false)
	}
	store.SetEventRetainTurns(2)
	ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(4, 1_700_000_000_000, true), false)

	server := newCommandTestServer(t, store)
	host := newConnectorConnV2(nil, hostID, userID, hostID)
	host.setCapabilities([]string{"history.relay.v1"})
	server.hubV2.AddConnector(host)
	client := newClientConnV2(nil, userID, "device-1")

	server.handleV2Subscribe(ctx, client, &waystationv2.SubscribeFrame{SessionId: sessionID})
	snapshot := nextServerFrame(t, client).GetSnapshot()
	if snapshot == nil {
		t.Fatal("subscribe did not answer with a snapshot")
	}
	if snapshot.GetFromSeq() != 9 || snapshot.GetToSeq() != 16 {
		t.Fatalf("window = [%d,%d], want [9,16]", snapshot.GetFromSeq(), snapshot.GetToSeq())
	}
	if !snapshot.GetHasOlder() || snapshot.GetHistoryCursor() != "v1:turn-3" {
		t.Fatalf("snapshot history = %q older=%v, want v1:turn-3 true", snapshot.GetHistoryCursor(), snapshot.GetHasOlder())
	}
	// A non-empty window also asks the host for a tail reconcile; drain it so the
	// next frame read is the history page request.
	if reconcile := historyTestFrame(t, <-host.send); reconcile.GetBackfill() == nil {
		t.Fatalf("expected tail reconcile, got %T", reconcile.GetBody())
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		server.handleV2Fetch(ctx, client, &waystationv2.FetchFrame{
			SessionId: sessionID, BeforeSeq: 9, Cursor: snapshot.GetHistoryCursor(), Limit: 10,
		})
	}()
	request := historyTestFrame(t, <-host.send)
	pageRequest := request.GetHistoryPageRequest()
	if pageRequest == nil {
		t.Fatalf("expected history_page_request, got %T", request.GetBody())
	}
	if pageRequest.GetSessionId() != sessionID || pageRequest.GetBeforeTurnId() != "turn-3" {
		t.Fatalf("history request = %+v", pageRequest)
	}

	old := append(ev2TurnEvents(1, 1_700_000_000_000, true), ev2TurnEvents(2, 1_700_000_000_000, true)...)
	server.handleConnectorHistoryPage(
		&waystationv2.ConnectorFrame{RequestId: request.GetRequestId()},
		&waystationv2.HistoryPageFrame{SessionId: sessionID, Events: old, HasMore: false, AtNativeStart: true, Done: true},
	)
	<-done

	result := nextServerFrame(t, client).GetFetchResult()
	if result == nil {
		t.Fatal("fetch did not answer with a fetch_result")
	}
	if len(result.GetEvents()) != 8 {
		t.Fatalf("relayed events = %d, want 8", len(result.GetEvents()))
	}
	for index, event := range result.GetEvents() {
		if want := int64(index + 1); event.GetSeq() != want {
			t.Fatalf("relayed seq[%d] = %d, want %d", index, event.GetSeq(), want)
		}
	}
	if result.GetHasMore() {
		t.Fatal("history page must end at the native start")
	}
}

// TestSubscribeRequestsTailMaterializationWhenWindowEmpty covers the cold-open
// path: the server answers with a pending empty snapshot, asks the host for the
// newest turns, and replaces the snapshot once they land.
func TestSubscribeRequestsTailMaterializationWhenWindowEmpty(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	server := newCommandTestServer(t, store)
	host := newConnectorConnV2(nil, hostID, userID, hostID)
	host.setCapabilities([]string{"history.relay.v1"})
	server.hubV2.AddConnector(host)
	client := newClientConnV2(nil, userID, "device-1")

	server.handleV2Subscribe(ctx, client, &waystationv2.SubscribeFrame{SessionId: sessionID})
	empty := nextServerFrame(t, client).GetSnapshot()
	if empty == nil {
		t.Fatal("subscribe did not answer with a snapshot")
	}
	if !empty.GetPending() || empty.GetFromSeq() != 0 || empty.GetToSeq() != 0 {
		t.Fatalf("empty snapshot = from %d to %d pending %v, want 0/0/true", empty.GetFromSeq(), empty.GetToSeq(), empty.GetPending())
	}

	request := historyTestFrame(t, <-host.send)
	backfill := request.GetBackfill()
	if backfill == nil || !backfill.GetMaterialization() || backfill.GetTargetTurns() != 2 {
		t.Fatalf("materialization request = %+v", backfill)
	}

	events := append(ev2TurnEvents(1, 1_700_000_000_000, true), ev2TurnEvents(2, 1_700_000_000_000, true)...)
	batch := &waystationv2.EventBatch{
		SessionId: sessionID, Events: events, Materialization: true, AtNativeStart: true, Final: true,
	}
	server.handleConnectorEventsV2(ctx, host, &waystationv2.ConnectorFrame{BatchId: "materialize-1",
		Body: &waystationv2.ConnectorFrame_Events{Events: batch}}, batch)

	materialized := nextServerFrame(t, client).GetSnapshot()
	if materialized == nil {
		t.Fatal("materialization did not push a snapshot")
	}
	if materialized.GetPending() || len(materialized.GetEvents()) != 8 || materialized.GetFromSeq() != 1 {
		t.Fatalf("materialized snapshot = from %d events %d pending %v", materialized.GetFromSeq(), len(materialized.GetEvents()), materialized.GetPending())
	}
	var eventsInDB int64
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM session_events WHERE session_id=$1`, sessionID).Scan(&eventsInDB); err != nil {
		t.Fatal(err)
	}
	if eventsInDB != 8 {
		t.Fatalf("materialized events = %d, want 8", eventsInDB)
	}
	ack := nextConnectorFrame(t, host).GetAck()
	if ack == nil || ack.GetState() != "accepted" {
		t.Fatalf("materialization ack = %+v", ack)
	}
}

// TestIdleGCLeavesPendingWindowForHost ensures a dropped session answers with an
// empty snapshot and re-materializes on the next open, continuing above the old
// head so seq stays monotonic.
func TestIdleGCLeavesPendingWindowForHost(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(1, 1_700_000_000_000, true), true)
	idle := time.Now().UTC().Add(-100 * time.Hour)
	if _, err := store.pool.Exec(ctx, `UPDATE agent_sessions SET last_event_at=$2, native_updated_at=$2 WHERE id=$1`, sessionID, idle); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.DropSessionDetails(ctx, sessionID, time.Now().UTC().Add(-72*time.Hour)); err != nil || !ok {
		t.Fatalf("drop idle session = %v, %v", ok, err)
	}

	server := newCommandTestServer(t, store)
	host := newConnectorConnV2(nil, hostID, userID, hostID)
	host.setCapabilities([]string{"history.relay.v1"})
	server.hubV2.AddConnector(host)
	client := newClientConnV2(nil, userID, "device-1")
	server.handleV2Subscribe(ctx, client, &waystationv2.SubscribeFrame{SessionId: sessionID})
	empty := nextServerFrame(t, client).GetSnapshot()
	if empty == nil || !empty.GetPending() || empty.GetToSeq() != 0 {
		t.Fatalf("dropped-window snapshot = %+v", empty)
	}
	request := historyTestFrame(t, <-host.send)
	if request.GetBackfill() == nil || !request.GetBackfill().GetMaterialization() {
		t.Fatalf("expected a materialization request, got %T", request.GetBody())
	}
	var latest int64
	if err := store.pool.QueryRow(ctx, `SELECT latest_seq FROM agent_sessions WHERE id=$1`, sessionID).Scan(&latest); err != nil {
		t.Fatal(err)
	}
	events := ev2TurnEvents(7, 1_700_000_000_000, true)
	batch := &waystationv2.EventBatch{SessionId: sessionID, Events: events, Materialization: true, Final: true}
	server.handleConnectorEventsV2(ctx, host, &waystationv2.ConnectorFrame{BatchId: "rematerialize-1",
		Body: &waystationv2.ConnectorFrame_Events{Events: batch}}, batch)
	seqs, err := store.SessionEventSeqs(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(seqs) != 4 || seqs[0] != latest+1 {
		t.Fatalf("re-materialized seqs = %v, want %d..%d", seqs, latest+1, latest+4)
	}
}

// TestTransientDeltaIsBroadcastButNotPersisted covers the 100 ms live path: the
// frame reaches subscribers without a seq and without touching session_events.
func TestTransientDeltaIsBroadcastButNotPersisted(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	server := newCommandTestServer(t, store)
	host := newConnectorConnV2(nil, hostID, userID, hostID)
	server.hubV2.AddConnector(host)
	client := newClientConnV2(nil, userID, "device-1")
	server.hubV2.AddClient(client)
	subscription := server.hubV2.Subscribe(client, sessionID)
	subscription.finish(0)

	delta := &waystationv2.ConversationEvent{
		EventId: "ev-transient-1", Type: eventAssistantDelta, TsUnixMs: 1_700_000_000_000,
		TurnId: "turn-1", MessageId: "msg-1",
		Body: &waystationv2.EventBody{Event: &waystationv2.EventBody_AssistantDelta{AssistantDelta: &waystationv2.AssistantDelta{
			Chunk: &waystationv2.ContentDelta{Chunk: &waystationv2.ContentDelta_Text{Text: &waystationv2.TextDelta{Text: "hi"}}},
		}}},
	}
	server.handleConnectorTransientDelta(ctx, host, &waystationv2.EventBatch{SessionId: sessionID, Events: []*waystationv2.ConversationEvent{delta}})

	frame := nextServerFrame(t, client).GetTransientDelta()
	if frame == nil || len(frame.GetEvents()) != 1 || frame.GetEvents()[0].GetBody().GetAssistantDelta().GetChunk().GetText().GetText() != "hi" {
		t.Fatalf("transient frame = %+v", frame)
	}
	if count, _ := store.SessionEventsCount(ctx, sessionID); count != 0 {
		t.Fatalf("transient delta was persisted (%d rows)", count)
	}
}

// TestFetchWithoutCursorUsesTurnBoundary covers older client bundles that do not
// send the opaque cursor: the page must be anchored on the turn at before_seq,
// not on the coverage floor, or it would skip retained turns and leave a gap.
func TestFetchWithoutCursorUsesTurnBoundary(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	for turn := 1; turn <= 3; turn++ {
		ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(turn, 1_700_000_000_000, true), false)
	}
	store.SetEventRetainTurns(2)
	ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(4, 1_700_000_000_000, true), false)

	server := newCommandTestServer(t, store)
	host := newConnectorConnV2(nil, hostID, userID, hostID)
	host.setCapabilities([]string{"history.relay.v1"})
	server.hubV2.AddConnector(host)
	client := newClientConnV2(nil, userID, "device-1")

	done := make(chan struct{})
	go func() {
		defer close(done)
		server.handleV2Fetch(ctx, client, &waystationv2.FetchFrame{SessionId: sessionID, BeforeSeq: 9, Limit: 10})
	}()
	request := historyTestFrame(t, <-host.send)
	pageRequest := request.GetHistoryPageRequest()
	if pageRequest == nil || pageRequest.GetBeforeTurnId() != "turn-3" {
		t.Fatalf("history request = %+v, want boundary turn-3", pageRequest)
	}
	old := append(ev2TurnEvents(1, 1_700_000_000_000, true), ev2TurnEvents(2, 1_700_000_000_000, true)...)
	server.handleConnectorHistoryPage(
		&waystationv2.ConnectorFrame{RequestId: request.GetRequestId()},
		&waystationv2.HistoryPageFrame{SessionId: sessionID, Events: old, HasMore: false, AtNativeStart: true, Done: true},
	)
	<-done
	result := nextServerFrame(t, client).GetFetchResult()
	if result == nil || len(result.GetEvents()) != 8 {
		t.Fatalf("fetch result = %+v, want 8 relayed events", result)
	}
	if result.GetEvents()[0].GetSeq() != 1 || result.GetEvents()[7].GetSeq() != 8 {
		t.Fatalf("relayed seqs = %d..%d, want 1..8", result.GetEvents()[0].GetSeq(), result.GetEvents()[7].GetSeq())
	}
}
