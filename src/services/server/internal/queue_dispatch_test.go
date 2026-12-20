package internal

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

type queueDispatchFixture struct {
	store     *Store
	server    *Server
	connector *connectorConnV2
	user      User
	host      Device
	viewer    Device
	session   string
}

func setupQueueDispatchFixture(t *testing.T) queueDispatchFixture {
	t.Helper()
	store := NewStore(testStorePool(t))
	fx := setupCommandFixture(t, store)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	server := NewServer(Config{
		Secret: strings.Repeat("s", 32), PublicURL: "http://127.0.0.1",
		AccessTTL: time.Minute, CommandTTL: time.Minute, HostQueue: true, RateLimitDisabled: true,
	}, store, nil, logger)
	t.Cleanup(func() { _ = server.Close() })
	connector := newConnectorConnV2(nil, fx.host.ID, fx.user.ID, fx.host.ID)
	connector.capabilities = []string{"steer"}
	server.hubV2.AddConnector(connector)
	server.setRuntimeStatus(&waystationv2.RuntimeStatusFrame{SessionId: fx.session, State: "idle", Source: "connector"})
	return queueDispatchFixture{
		store: store, server: server, connector: connector,
		user: fx.user, host: fx.host, viewer: fx.viewer, session: fx.session,
	}
}

// nextCommand returns the next command frame, skipping transport frames (acks
// and tail-reconcile backfill requests) that the server may interleave.
func (f queueDispatchFixture) nextCommand(t *testing.T) *waystationv2.ConnectorCommand {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case encoded := <-f.connector.send:
			var frame waystationv2.ServerToConnectorFrame
			if err := proto.Unmarshal(encoded, &frame); err != nil {
				t.Fatal(err)
			}
			if command := frame.GetCommand(); command != nil {
				return command
			}
		case <-deadline:
			t.Fatal("timed out waiting for a connector command")
			return nil
		}
	}
}

func (f queueDispatchFixture) expectNoCommand(t *testing.T) {
	t.Helper()
	deadline := time.After(150 * time.Millisecond)
	for {
		select {
		case encoded := <-f.connector.send:
			var frame waystationv2.ServerToConnectorFrame
			_ = proto.Unmarshal(encoded, &frame)
			if frame.GetCommand() != nil {
				t.Fatalf("unexpected connector command: %+v", &frame)
			}
		case <-deadline:
			return
		}
	}
}

func (f queueDispatchFixture) commandResult(t *testing.T, commandID, state string, errorJSON []byte) {
	t.Helper()
	result := &waystationv2.CommandResultFrame{CommandId: commandID, State: state}
	if len(errorJSON) > 0 {
		var payload struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(errorJSON, &payload)
		result.ErrorCode, result.ErrorMessage = payload.Code, payload.Message
	}
	f.server.handleConnectorFrameV2(context.Background(), f.connector, &waystationv2.ConnectorFrame{
		BatchId: "batch-" + commandID,
		Body:    &waystationv2.ConnectorFrame_CommandResult{CommandResult: result},
	})
}

func queueCommandText(t *testing.T, command *waystationv2.ConnectorCommand) string {
	t.Helper()
	var payload struct {
		Text string `json:"text"`
		Mode string `json:"mode"`
	}
	if err := json.Unmarshal([]byte(command.GetPayloadJson()), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Mode != "" && payload.Mode != "queue" {
		t.Fatalf("dispatch mode = %q", payload.Mode)
	}
	return payload.Text
}

func TestQueueDispatchFIFO(t *testing.T) {
	f := setupQueueDispatchFixture(t)
	ctx := context.Background()
	for index, text := range []string{"first", "second", "third"} {
		if _, err := f.store.QueueAdd(ctx, f.user.ID, f.session, "client-"+string(rune('a'+index)), queueTextContent(t, text), nil, false); err != nil {
			t.Fatal(err)
		}
	}
	f.server.dispatchQueueSession(ctx, f.session)
	first := f.nextCommand(t)
	if text := queueCommandText(t, first); text != "first" {
		t.Fatalf("first dispatch = %q", text)
	}
	f.commandResult(t, first.GetCommandId(), commandRunning, nil)
	f.commandResult(t, first.GetCommandId(), commandSucceeded, []byte(`{"status":"succeeded"}`))
	second := f.nextCommand(t)
	if text := queueCommandText(t, second); text != "second" {
		t.Fatalf("second dispatch = %q", text)
	}
	f.commandResult(t, second.GetCommandId(), commandRunning, nil)
	f.commandResult(t, second.GetCommandId(), commandSucceeded, []byte(`{"status":"succeeded"}`))
	third := f.nextCommand(t)
	if text := queueCommandText(t, third); text != "third" {
		t.Fatalf("third dispatch = %q", text)
	}
	f.commandResult(t, third.GetCommandId(), commandRunning, nil)
	f.commandResult(t, third.GetCommandId(), commandSucceeded, []byte(`{"status":"succeeded"}`))
	f.expectNoCommand(t)
	snapshot, err := f.store.QueueSnapshot(ctx, f.user.ID, f.session)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Items) != 0 {
		t.Fatalf("queue not empty: %+v", snapshot.Items)
	}
}

func TestQueueDispatchWaitsForIdleAndOnline(t *testing.T) {
	f := setupQueueDispatchFixture(t)
	ctx := context.Background()
	if _, err := f.store.QueueAdd(ctx, f.user.ID, f.session, "client-1", queueTextContent(t, "wait"), nil, false); err != nil {
		t.Fatal(err)
	}
	f.server.setRuntimeStatus(&waystationv2.RuntimeStatusFrame{SessionId: f.session, State: "waiting_approval", Source: "connector"})
	f.server.dispatchQueueSession(ctx, f.session)
	f.expectNoCommand(t)
	f.server.setRuntimeStatus(&waystationv2.RuntimeStatusFrame{SessionId: f.session, State: "idle", Source: "connector"})
	f.server.hubV2.RemoveConnector(f.connector)
	f.server.dispatchQueueSession(ctx, f.session)
	f.expectNoCommand(t)
	// RemoveConnector closes the old socket; a reconnect is a fresh connection.
	f.connector = newConnectorConnV2(nil, f.host.ID, f.user.ID, f.host.ID)
	f.server.hubV2.AddConnector(f.connector)
	f.server.dispatchQueueSession(ctx, f.session)
	command := f.nextCommand(t)
	if text := queueCommandText(t, command); text != "wait" {
		t.Fatalf("dispatch = %q", text)
	}
}

func TestQueueDispatchWaitsForOpenDurableTurn(t *testing.T) {
	f := setupQueueDispatchFixture(t)
	ctx := context.Background()
	if _, err := f.store.QueueAdd(ctx, f.user.ID, f.session, "client-open", queueTextContent(t, "wait for open turn"), nil, false); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	ev2Ingest(t, f.store, f.host.ID, f.session, []*waystationv2.ConversationEvent{
		ev2TurnStart("ev-open-start", "turn-open", 0, now),
	}, false)
	// The runtime frame says idle (for example after an interrupted command
	// result), but the durable log still has the native turn open.
	f.server.setRuntimeStatus(&waystationv2.RuntimeStatusFrame{SessionId: f.session, State: "idle", Source: "connector"})
	f.server.dispatchQueueSession(ctx, f.session)
	f.expectNoCommand(t)
	if !f.server.queueRuntimeActive(ctx, f.session) {
		t.Fatal("an open durable turn must keep steering available")
	}
	ev2Ingest(t, f.store, f.host.ID, f.session, []*waystationv2.ConversationEvent{
		ev2TurnEnd("ev-open-end", "turn-open", 0, turnReasonCompleted, now+1),
	}, false)
	f.server.dispatchQueueSession(ctx, f.session)
	command := f.nextCommand(t)
	if text := queueCommandText(t, command); text != "wait for open turn" {
		t.Fatalf("dispatch = %q", text)
	}
}

func TestQueueDispatchFailureContinues(t *testing.T) {
	f := setupQueueDispatchFixture(t)
	ctx := context.Background()
	if _, err := f.store.QueueAdd(ctx, f.user.ID, f.session, "client-1", queueTextContent(t, "fail"), nil, false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.QueueAdd(ctx, f.user.ID, f.session, "client-2", queueTextContent(t, "continue"), nil, false); err != nil {
		t.Fatal(err)
	}
	f.server.dispatchQueueSession(ctx, f.session)
	first := f.nextCommand(t)
	f.commandResult(t, first.GetCommandId(), commandRunning, nil)
	f.commandResult(t, first.GetCommandId(), commandFailed, queueItemErrorJSON("command_failed", "boom"))
	second := f.nextCommand(t)
	if text := queueCommandText(t, second); text != "continue" {
		t.Fatalf("second dispatch = %q", text)
	}
}

func TestQueueSnapshotOnSubscribe(t *testing.T) {
	f := setupQueueDispatchFixture(t)
	ctx := context.Background()
	if _, err := f.store.QueueAdd(ctx, f.user.ID, f.session, "client-1", queueTextContent(t, "subscribed"), nil, false); err != nil {
		t.Fatal(err)
	}
	client := newClientConnV2(nil, f.user.ID, f.viewer.ID)
	f.server.hubV2.AddClient(client)
	f.server.handleV2Subscribe(ctx, client, &waystationv2.SubscribeFrame{SessionId: f.session})
	var snapshot *waystationv2.SnapshotFrame
	for snapshot == nil {
		frame := nextServerFrame(t, client)
		if frame.GetSnapshot() != nil {
			snapshot = frame.GetSnapshot()
		}
	}
	if snapshot.GetQueue() == nil || snapshot.GetQueue().GetRevision() == 0 {
		t.Fatalf("snapshot queue = %+v", snapshot.GetQueue())
	}
	if len(snapshot.GetQueue().GetItems()) != 1 || snapshot.GetQueue().GetItems()[0].GetState() != "queued" {
		t.Fatalf("snapshot queue items = %+v", snapshot.GetQueue().GetItems())
	}
}

func TestQueueSurvivesStoreRestart(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	fx := setupCommandFixture(t, store)
	ctx := context.Background()
	added, err := store.QueueAdd(ctx, fx.user.ID, fx.session, "client-1", queueTextContent(t, "durable"), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	// A new Store over the same pool models a Server restart.
	restarted := NewStore(pool)
	snapshot, err := restarted.QueueSnapshot(ctx, fx.user.ID, fx.session)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Items) != 1 || snapshot.Items[0].ID != added.Item.ID || snapshot.Revision != added.Revision {
		t.Fatalf("restarted snapshot = %+v", snapshot)
	}
}

func TestPendingCommandsSkipsAbandonedQueueDispatch(t *testing.T) {
	f := setupQueueDispatchFixture(t)
	ctx := context.Background()
	if _, err := f.store.QueueAdd(ctx, f.user.ID, f.session, "client-1", queueTextContent(t, "abandoned"), nil, false); err != nil {
		t.Fatal(err)
	}
	item, command, _, err := f.store.ClaimQueueItem(ctx, f.session, time.Minute, func(item QueueItem) ([]byte, error) {
		return queueDispatchPayload(item.Content)
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.RevertQueueDispatch(ctx, f.session, item.ID, command.ID, "host_offline", "offline"); err != nil {
		t.Fatal(err)
	}
	commands, err := f.store.PendingCommands(ctx, f.host.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, pending := range commands {
		if pending.ID == command.ID {
			t.Fatalf("abandoned queue command was redispatched: %+v", pending)
		}
	}
}

func TestPendingCommandsQueriesRunningCommandsOnReconnect(t *testing.T) {
	f := setupQueueDispatchFixture(t)
	ctx := context.Background()
	command, created, err := f.store.CreateCommand(ctx, f.user.ID, f.host.ID, f.session, "session.send",
		[]byte(`{"text":"running"}`), "running-cmd", "client-running", time.Minute)
	if err != nil || !created {
		t.Fatalf("create command = %+v created=%v err=%v", command, created, err)
	}
	if _, err := f.store.MarkCommandDispatched(ctx, command.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.ApplyCommandResult(ctx, command.HostID, command.UserID, command.ID, commandRunning, nil, nil); err != nil {
		t.Fatal(err)
	}
	commands, err := f.store.PendingCommands(ctx, f.host.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, pending := range commands {
		if pending.ID == command.ID {
			found = true
		}
	}
	if !found {
		t.Fatal("running command must be re-queried on reconnect (result_unknown query)")
	}
}
