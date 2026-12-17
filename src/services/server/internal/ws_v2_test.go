package internal

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// Handler-level v2 sync tests: they exercise the real subscribe/replay/live
// ordering machinery through the hub without a socket, so the seq contract can
// be asserted deterministically.

func newV2TestServer(t *testing.T, store *Store) *Server {
	t.Helper()
	server := NewServer(Config{
		Secret: strings.Repeat("s", 32), CommandTTL: time.Minute,
		MaxFrameBytes: 256 * 1024, RateLimitDisabled: true,
	}, store, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { _ = server.Close() })
	return server
}

func nextV2Frame(t *testing.T, c *clientConnV2) *waystationv2.ServerFrame {
	t.Helper()
	select {
	case encoded := <-c.send:
		var frame waystationv2.ServerFrame
		if err := proto.Unmarshal(encoded, &frame); err != nil {
			t.Fatal(err)
		}
		return &frame
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for v2 client frame")
		return nil
	}
}

func assertNoV2Frame(t *testing.T, c *clientConnV2) {
	t.Helper()
	select {
	case encoded := <-c.send:
		var frame waystationv2.ServerFrame
		_ = proto.Unmarshal(encoded, &frame)
		t.Fatalf("unexpected v2 server frame: %+v", &frame)
	default:
	}
}

func TestV2ServerCapabilitiesGateHostQueue(t *testing.T) {
	enabled := (&Server{cfg: Config{HostQueue: true}}).v2ServerCapabilities()
	if !containsValue(enabled, "queue.v2") || !containsValue(enabled, "steer") {
		t.Fatalf("enabled capabilities = %v", enabled)
	}
	disabled := (&Server{cfg: Config{HostQueue: false}}).v2ServerCapabilities()
	for _, capability := range disabled {
		if capability == "queue.v2" || capability == "steer" {
			t.Fatalf("disabled capabilities must not advertise %q: %v", capability, disabled)
		}
	}
}

func containsValue(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func TestV2SubscribeSnapshotThenLiveEvents(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	viewer, err := store.UpsertViewerDevice(ctx, userID, uuid.NewString(), "Viewer", "web")
	if err != nil {
		t.Fatal(err)
	}
	server := newV2TestServer(t, store)
	events := ev2TurnEvents(1, 1_700_000_000_000, true)
	ev2Ingest(t, store, hostID, sessionID, events, false)

	client := newClientConnV2(nil, userID, viewer.ID)
	server.hubV2.AddClient(client)
	server.handleV2Subscribe(ctx, client, &waystationv2.SubscribeFrame{SessionId: sessionID, AfterSeq: 0})

	snapshot := nextV2Frame(t, client).GetSnapshot()
	if snapshot == nil {
		t.Fatal("cold subscribe must return a snapshot")
	}
	if snapshot.GetFromSeq() != 1 || snapshot.GetToSeq() != 4 {
		t.Fatalf("snapshot range = [%d,%d], want [1,4]", snapshot.GetFromSeq(), snapshot.GetToSeq())
	}
	if len(snapshot.GetEvents()) != 4 || snapshot.GetCoverage().GetLatestSeq() != 4 {
		t.Fatalf("snapshot = %d events, coverage %+v", len(snapshot.GetEvents()), snapshot.GetCoverage())
	}

	// A live append after subscribe is delivered as an EventsFrame with the next
	// seq, strictly after the snapshot.
	next := ev2RuntimeState("ev-live", "turn-1", stateIdle, 1_700_000_001_000)
	lock := store.SessionWriteMu(sessionID)
	lock.Lock()
	live, err := store.IngestEvents(ctx, hostID, sessionID, []*waystationv2.ConversationEvent{next}, "", false)
	lock.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	server.hubV2.BroadcastSessionEvents(sessionID, live.Written)
	frame := nextV2Frame(t, client)
	if frame.GetEvents() == nil || len(frame.GetEvents().GetEvents()) != 1 {
		t.Fatalf("live frame = %+v, want one event", frame)
	}
	if seq := frame.GetEvents().GetEvents()[0].GetSeq(); seq != 5 {
		t.Fatalf("live seq = %d, want 5", seq)
	}
	// The snapshot already covered seq 1..4; a broadcast of those must not be
	// re-sent to this subscriber.
	server.hubV2.BroadcastSessionEvents(sessionID, live.Written)
	assertNoV2Frame(t, client)
}

func TestV2SubscribeReplaysFromCursor(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	viewer, err := store.UpsertViewerDevice(ctx, userID, uuid.NewString(), "Viewer", "web")
	if err != nil {
		t.Fatal(err)
	}
	server := newV2TestServer(t, store)
	for turn := 1; turn <= 2; turn++ {
		ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(turn, 1_700_000_000_000, true), false)
	}
	if err := store.UpsertSessionRuntime(ctx, &waystationv2.RuntimeStatusFrame{
		SessionId: sessionID, State: stateIdle, UpdatedAtUnixMs: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	client := newClientConnV2(nil, userID, viewer.ID)
	server.hubV2.AddClient(client)
	server.handleV2Subscribe(ctx, client, &waystationv2.SubscribeFrame{SessionId: sessionID, AfterSeq: 5})

	frame := nextV2Frame(t, client)
	events := frame.GetEvents()
	if events == nil {
		t.Fatalf("cursor replay returned %+v, want an events frame", frame)
	}
	if len(events.GetEvents()) != 3 || events.GetEvents()[0].GetSeq() != 6 || events.GetEvents()[2].GetSeq() != 8 {
		t.Fatalf("replay = %d events starting at %d", len(events.GetEvents()), events.GetEvents()[0].GetSeq())
	}
	// Replay is followed by the non-timeline state frames.
	runtimeFrame := nextV2Frame(t, client)
	if runtimeFrame.GetRuntime() == nil {
		t.Fatalf("expected a runtime frame after replay, got %+v", runtimeFrame)
	}
}

func TestV2SubscribeUnknownSession(t *testing.T) {
	store, userID, _, _ := ev2TestFixture(t)
	ctx := context.Background()
	viewer, err := store.UpsertViewerDevice(ctx, userID, uuid.NewString(), "Viewer", "web")
	if err != nil {
		t.Fatal(err)
	}
	server := newV2TestServer(t, store)
	client := newClientConnV2(nil, userID, viewer.ID)
	server.hubV2.AddClient(client)
	server.handleV2Subscribe(ctx, client, &waystationv2.SubscribeFrame{SessionId: uuid.NewString()})
	frame := nextV2Frame(t, client)
	if frame.GetError() == nil || frame.GetError().GetCode() != "session_not_found" {
		t.Fatalf("frame = %+v, want session_not_found", frame)
	}
}

func TestV2FetchUsesExplicitHasMore(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	viewer, err := store.UpsertViewerDevice(ctx, userID, uuid.NewString(), "Viewer", "web")
	if err != nil {
		t.Fatal(err)
	}
	server := newV2TestServer(t, store)
	for turn := 1; turn <= 3; turn++ {
		ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(turn, 1_700_000_000_000, true), false)
	}
	client := newClientConnV2(nil, userID, viewer.ID)
	server.hubV2.AddClient(client)
	server.handleV2Fetch(ctx, client, &waystationv2.FetchFrame{SessionId: sessionID, BeforeSeq: 13, Limit: 3})
	frame := nextV2Frame(t, client).GetFetchResult()
	if frame == nil {
		t.Fatal("fetch did not return a fetch_result frame")
	}
	// The page is expanded backwards to the containing turn/start (8b72e12), so
	// the raw seq page 10..12 becomes the complete turn 9..12; has_more is still
	// the explicit terminator from the raw fetch.
	if len(frame.GetEvents()) != 4 || !frame.GetHasMore() {
		t.Fatalf("fetch = %d events, has_more %v; want 4,true", len(frame.GetEvents()), frame.GetHasMore())
	}
	if frame.GetEvents()[0].GetSeq() != 9 {
		t.Fatalf("first fetched seq = %d, want 9", frame.GetEvents()[0].GetSeq())
	}
}

func TestClientWSV2SubprotocolNegotiated(t *testing.T) {
	// The socket layer must select waystation.v2 from the subprotocol list and
	// route to the v2 handler while keeping v1 available.
	server := NewServer(Config{
		Env: "development", Secret: strings.Repeat("s", 32), PublicURL: "http://127.0.0.1",
		MaxFrameBytes: 256 * 1024, RateLimitDisabled: true,
	}, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { _ = server.Close() })
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	target := "ws://" + strings.TrimPrefix(httpServer.URL, "http://") + "/api/v1/realtime"
	conn, _, err := websocket.Dial(ctx, target, &websocket.DialOptions{Subprotocols: []string{"waystation.v2"}})
	if err != nil {
		t.Fatalf("v2 websocket dial failed: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "test")
	if protocol := conn.Subprotocol(); protocol != "waystation.v2" {
		t.Fatalf("negotiated subprotocol = %q, want waystation.v2", protocol)
	}
	// An unauthenticated auth frame is rejected with a v2 error frame, proving
	// the frame was decoded by the v2 handler.
	data, err := proto.Marshal(&waystationv2.ClientFrame{Body: &waystationv2.ClientFrame_Auth{Auth: &waystationv2.AuthFrame{DeviceId: "viewer"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageBinary, data); err != nil {
		t.Fatalf("write auth frame: %v", err)
	}
	_, payload, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read error frame: %v", err)
	}
	var frame waystationv2.ServerFrame
	if err := proto.Unmarshal(payload, &frame); err != nil {
		t.Fatalf("decode server frame: %v", err)
	}
	if frame.GetError() == nil || frame.GetError().GetCode() != "unauthorized" {
		t.Fatalf("frame = %+v, want unauthorized error", &frame)
	}
}

func TestV2CommandRoutesToV2ConnectorAndResultReturns(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	viewer, err := store.UpsertViewerDevice(ctx, userID, uuid.NewString(), "Viewer", "web")
	if err != nil {
		t.Fatal(err)
	}
	server := newV2TestServer(t, store)
	client := newClientConnV2(nil, userID, viewer.ID)
	server.hubV2.AddClient(client)
	connector := newConnectorConnV2(nil, hostID, userID, hostID)
	server.hubV2.AddConnector(connector)

	commandFrame := &waystationv2.CommandFrame{
		CommandId: "cmd-v2-1", SessionId: sessionID, HostId: hostID, ClientMessageId: "cm-v2-1",
		Command: &waystationv2.CommandFrame_SendMessage{SendMessage: &waystationv2.SendMessage{Text: "hello v2"}},
	}
	server.handleV2Command(ctx, client, commandFrame, "req-1")

	// The requesting browser receives the accepted/dispatched state through the
	// v1 command state machine, translated to a v2 CommandResultFrame.
	dispatched := nextV2Frame(t, client).GetCommandResult()
	if dispatched == nil || dispatched.GetCommandId() != "cmd-v2-1" || dispatched.GetState() != commandDispatched {
		t.Fatalf("dispatched result = %+v", dispatched)
	}
	// The command reaches the v2 connector as a v2 ConnectorCommand.
	var routed *waystationv2.ConnectorCommand
	deadline := time.After(2 * time.Second)
	for routed == nil {
		select {
		case encoded := <-connector.send:
			var frame waystationv2.ServerToConnectorFrame
			if err := proto.Unmarshal(encoded, &frame); err != nil {
				t.Fatal(err)
			}
			routed = frame.GetCommand()
		case <-deadline:
			t.Fatal("v2 connector did not receive the command")
		}
	}
	if routed.GetCommandId() != "cmd-v2-1" || !strings.Contains(routed.GetPayloadJson(), "hello v2") {
		t.Fatalf("routed command = %+v", routed)
	}

	// The connector result is applied by the shared state machine and broadcast
	// to v2 clients; the connector also gets a v2 ack carrying the batch id.
	server.handleConnectorFrameV2(ctx, connector, &waystationv2.ConnectorFrame{
		BatchId: "batch-v2-1",
		Body: &waystationv2.ConnectorFrame_CommandResult{CommandResult: &waystationv2.CommandResultFrame{
			CommandId: "cmd-v2-1", State: commandSucceeded, ResultJson: `{"status":"ok"}`,
		}},
	})
	succeeded := nextV2Frame(t, client).GetCommandResult()
	if succeeded == nil || succeeded.GetCommandId() != "cmd-v2-1" || succeeded.GetState() != commandSucceeded {
		t.Fatalf("terminal result = %+v", succeeded)
	}
	// The terminal send also nudges the connector to reconcile the native tail,
	// so the ack may arrive after that request; skip non-ack frames.
	var ack *waystationv2.ConnectorAckFrame
	ackDeadline := time.After(2 * time.Second)
	for ack == nil {
		select {
		case encoded := <-connector.send:
			var frame waystationv2.ServerToConnectorFrame
			if err := proto.Unmarshal(encoded, &frame); err != nil {
				t.Fatal(err)
			}
			if candidate := frame.GetAck(); candidate != nil {
				ack = candidate
			}
		case <-ackDeadline:
			t.Fatal("v2 connector did not receive an ack")
		}
	}
	if ack.GetBatchId() != "batch-v2-1" || ack.GetState() != "accepted" {
		t.Fatalf("connector ack = %+v", ack)
	}
}

func nextConnectorFrameV2(t *testing.T, c *connectorConnV2) *waystationv2.ServerToConnectorFrame {
	t.Helper()
	select {
	case encoded := <-c.send:
		var frame waystationv2.ServerToConnectorFrame
		if err := proto.Unmarshal(encoded, &frame); err != nil {
			t.Fatal(err)
		}
		return &frame
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for v2 connector frame")
		return nil
	}
}

func TestV2EmptySessionSubscribeRequestsTailMaterialization(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	viewer, err := store.UpsertViewerDevice(ctx, userID, uuid.NewString(), "Viewer", "web")
	if err != nil {
		t.Fatal(err)
	}
	server := newV2TestServer(t, store)
	client := newClientConnV2(nil, userID, viewer.ID)
	server.hubV2.AddClient(client)
	connector := newConnectorConnV2(nil, hostID, userID, hostID)
	connector.setCapabilities([]string{"history.relay.v1"})
	server.hubV2.AddConnector(connector)

	// A cold open of a session the server has no events for must ask the host for
	// the newest turns (windowed log), not replay the whole native history.
	server.handleV2Subscribe(ctx, client, &waystationv2.SubscribeFrame{SessionId: sessionID})
	snapshot := nextV2Frame(t, client).GetSnapshot()
	if snapshot == nil || snapshot.GetToSeq() != 0 || len(snapshot.GetEvents()) != 0 || !snapshot.GetPending() {
		t.Fatalf("empty session snapshot = %+v", snapshot)
	}
	request := nextConnectorFrameV2(t, connector).GetBackfill()
	if request == nil || request.GetSessionId() != sessionID || request.GetFull() || !request.GetMaterialization() || request.GetTargetTurns() != 2 {
		t.Fatalf("materialization request = %+v, want tail materialization for %s", request, sessionID)
	}
	// Exactly one request on a cold open; a tail reconcile alongside it used to
	// race the materialization and scramble seq order.
	select {
	case encoded := <-connector.send:
		var extra waystationv2.ServerToConnectorFrame
		if err := proto.Unmarshal(encoded, &extra); err != nil {
			t.Fatal(err)
		}
		t.Fatalf("unexpected extra connector frame on cold open (backfill=%+v)", extra.GetBackfill())
	case <-time.After(200 * time.Millisecond):
	}
}

func TestV2SubscribeFallsBackToSnapshotForPrunedOrFutureCursor(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	viewer, err := store.UpsertViewerDevice(ctx, userID, uuid.NewString(), "Viewer", "web")
	if err != nil {
		t.Fatal(err)
	}
	server := newV2TestServer(t, store)
	ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(1, 1_700_000_000_000, true), false)

	// Simulate a retained-log floor above the client cursor (pruned events).
	if _, err := store.Pool().Exec(ctx, `UPDATE session_event_coverage SET earliest_seq=3 WHERE session_id=$1`, sessionID); err != nil {
		t.Fatal(err)
	}
	pruned := newClientConnV2(nil, userID, viewer.ID)
	server.hubV2.AddClient(pruned)
	server.handleV2Subscribe(ctx, pruned, &waystationv2.SubscribeFrame{SessionId: sessionID, AfterSeq: 1})
	if frame := nextV2Frame(t, pruned); frame.GetSnapshot() == nil {
		t.Fatalf("pruned cursor did not fall back to snapshot: %+v", frame)
	}

	ahead := newClientConnV2(nil, userID, viewer.ID)
	server.hubV2.AddClient(ahead)
	server.handleV2Subscribe(ctx, ahead, &waystationv2.SubscribeFrame{SessionId: sessionID, AfterSeq: 999})
	if frame := nextV2Frame(t, ahead); frame.GetSnapshot() == nil {
		t.Fatalf("future cursor did not fall back to snapshot: %+v", frame)
	}
}

// TestV2AckIsDeviceScoped guards the n×n cursor rule on the v2 wire path: one
// viewer's ack never moves another viewer's cursor.
func TestV2AckIsDeviceScoped(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	viewerA, err := store.UpsertViewerDevice(ctx, userID, uuid.NewString(), "Viewer A", "web")
	if err != nil {
		t.Fatal(err)
	}
	viewerB, err := store.UpsertViewerDevice(ctx, userID, uuid.NewString(), "Viewer B", "web")
	if err != nil {
		t.Fatal(err)
	}
	server := newV2TestServer(t, store)
	ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(1, 1_700_000_000_000, true), false)
	for _, viewer := range []Device{viewerA, viewerB} {
		client := newClientConnV2(nil, userID, viewer.ID)
		server.hubV2.AddClient(client)
		server.handleV2Subscribe(ctx, client, &waystationv2.SubscribeFrame{SessionId: sessionID})
		if frame := nextV2Frame(t, client); frame.GetSnapshot() == nil {
			t.Fatalf("subscribe did not return a snapshot: %+v", frame)
		}
		if viewer.ID == viewerA.ID {
			server.handleV2Ack(ctx, client, &waystationv2.ClientAckFrame{SessionId: sessionID, Seq: 3})
		}
	}
	var seqA int64
	if err := store.Pool().QueryRow(ctx, `SELECT acked_seq FROM session_view_sync WHERE viewer_device_id=$1 AND session_id=$2`, viewerA.ID, sessionID).Scan(&seqA); err != nil {
		t.Fatal(err)
	}
	if seqA != 3 {
		t.Fatalf("viewer A cursor = %d, want 3", seqA)
	}
	var seqB int64
	err = store.Pool().QueryRow(ctx, `SELECT acked_seq FROM session_view_sync WHERE viewer_device_id=$1 AND session_id=$2`, viewerB.ID, sessionID).Scan(&seqB)
	if err == nil && seqB != 0 {
		t.Fatalf("viewer B cursor moved to %d after viewer A ack", seqB)
	}
}

// TestV2SlowConsumerIsClosedWithoutBlockingOthers pins the bounded-queue rule:
// a slow subscriber is disconnected instead of silently accumulating a gap,
// while other subscribers keep receiving frames.
func TestV2SlowConsumerIsClosedWithoutBlockingOthers(t *testing.T) {
	hub := newV2Hub()
	slow := newClientConnV2(nil, "user-1", "slow")
	fast := newClientConnV2(nil, "user-1", "fast")
	fast.send = make(chan []byte, 1024)
	hub.AddClient(slow)
	hub.AddClient(fast)
	slowSub := hub.Subscribe(slow, "session-1")
	slowSub.finish(0)
	fastSub := hub.Subscribe(fast, "session-1")
	fastSub.finish(0)

	frame := &waystationv2.ServerFrame{Body: &waystationv2.ServerFrame_Runtime{Runtime: &waystationv2.RuntimeStatusFrame{
		SessionId: "session-1", State: stateIdle, UpdatedAtUnixMs: 1,
	}}}
	for i := 0; i < 100; i++ {
		hub.BroadcastSessionFrame("session-1", frame)
	}
	select {
	case <-slow.done:
	default:
		t.Fatal("slow consumer was not closed after queue overflow")
	}
	select {
	case <-fast.done:
		t.Fatal("fast consumer was closed by another client's backpressure")
	default:
	}
	if len(fast.send) != 100 {
		t.Fatalf("fast consumer received %d/100 frames", len(fast.send))
	}
}

func TestFitSnapshotToBudgetKeepsTurnPrompt(t *testing.T) {
	bigID := strings.Repeat("x", 120)
	events := []*waystationv2.ConversationEvent{
		{EventId: "t1-start", Seq: 1, Type: eventTurnStart},
		{EventId: "t1-user", Seq: 2, Type: eventUserMessage},
	}
	for index := 0; index < 30; index++ {
		events = append(events, &waystationv2.ConversationEvent{EventId: bigID, Seq: int64(3 + index), Type: eventToolCall})
	}
	kept := fitSnapshotToBudget(events, 400)
	if len(kept) != len(events) || kept[0].GetSeq() != 1 {
		t.Fatalf("a cut inside the newest turn must keep the whole turn, got %d/%d events starting at seq %d", len(kept), len(events), kept[0].GetSeq())
	}

	withNextTurn := append([]*waystationv2.ConversationEvent(nil), events...)
	withNextTurn = append(withNextTurn,
		&waystationv2.ConversationEvent{EventId: "t2-start", Seq: 100, Type: eventTurnStart},
		&waystationv2.ConversationEvent{EventId: "t2-user", Seq: 101, Type: eventUserMessage},
	)
	aligned := fitSnapshotToBudget(withNextTurn, 400)
	if len(aligned) == 0 || aligned[0].GetEventId() != "t2-start" {
		t.Fatalf("trimmed snapshot = %v, want it to start at the next turn/start", eventIDsFromProto(aligned))
	}
}

func eventIDsFromProto(events []*waystationv2.ConversationEvent) []string {
	out := make([]string, 0, len(events))
	for _, event := range events {
		out = append(out, event.GetEventId())
	}
	return out
}
