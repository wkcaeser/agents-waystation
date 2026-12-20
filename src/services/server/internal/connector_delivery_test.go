package internal

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func TestConnectorEnqueueReportsFullBuffer(t *testing.T) {
	connector := newConnectorConnV2(nil, "host-1", "user-1", "host-1")
	connector.send = make(chan []byte) // no writer draining it
	frame := &waystationv2.ServerToConnectorFrame{Body: &waystationv2.ServerToConnectorFrame_Command{
		Command: &waystationv2.ConnectorCommand{CommandId: "cmd-1", Kind: "session.send"},
	}}
	if connector.enqueue(frame) {
		t.Fatal("enqueue on a full connector queue reported success")
	}
	select {
	case <-connector.done:
	default:
		t.Fatal("full connector queue did not close the slow socket")
	}
	if connector.enqueue(frame) {
		t.Fatal("enqueue on a closed connector reported success")
	}
}

func TestSendCommandToConnectorPropagatesEnqueueFailure(t *testing.T) {
	server := &Server{hubV2: newV2Hub()}
	connector := newConnectorConnV2(nil, "host-1", "user-1", "host-1")
	connector.send = make(chan []byte)
	server.hubV2.AddConnector(connector)
	if server.sendCommandToConnector(context.Background(), "host-1", &waystationv2.ConnectorCommand{CommandId: "cmd-1", Kind: "session.send"}) {
		t.Fatal("sendCommandToConnector reported success for a full socket")
	}
	if server.sendCommandToConnector(context.Background(), "offline-host", &waystationv2.ConnectorCommand{CommandId: "cmd-2"}) {
		t.Fatal("sendCommandToConnector reported success for an offline host")
	}
}

func TestClientCommandFullConnectorBufferStaysQueued(t *testing.T) {
	store := NewStore(testStorePool(t))
	fixture := setupCommandFixture(t, store)
	server := newCommandTestServer(t, store)
	ctx := context.Background()
	viewer := newClientConnV2(nil, fixture.user.ID, fixture.viewer.ID)
	server.hubV2.AddClient(viewer)
	connector := newConnectorConnV2(nil, fixture.host.ID, fixture.user.ID, fixture.host.ID)
	connector.send = make(chan []byte) // full: no writer
	server.hubV2.AddConnector(connector)

	frame := sendCommandFrame("cmd-full-buffer", "msg-full-buffer", fixture.session, "hello")
	server.handleClientCommand(ctx, viewer, frame.GetCommand(), frame.GetRequestId())
	result := nextServerFrame(t, viewer).GetCommandResult()
	if result == nil || result.GetState() != commandQueued {
		t.Fatalf("full-buffer command result = %+v, want queued (not falsely dispatched)", result)
	}
	if result.GetErrorCode() != "host_offline" {
		t.Fatalf("full-buffer command error = %q, want host_offline", result.GetErrorCode())
	}
	stored, err := store.GetCommand(ctx, fixture.user.ID, "cmd-full-buffer")
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != commandQueued || stored.Attempts != 0 {
		t.Fatalf("persisted command = state %q attempts %d, want queued/0", stored.State, stored.Attempts)
	}
}

func TestQueueDispatchFullConnectorBufferRevertsToQueued(t *testing.T) {
	f := setupQueueDispatchFixture(t)
	ctx := context.Background()
	f.connector.send = make(chan []byte) // full: no writer
	if _, err := f.store.QueueAdd(ctx, f.user.ID, f.session, "client-full", queueTextContent(t, "blocked"), nil, false); err != nil {
		t.Fatal(err)
	}
	f.server.dispatchQueueSession(ctx, f.session)
	snapshot, err := f.store.QueueSnapshot(ctx, f.user.ID, f.session)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Items) != 1 || snapshot.Items[0].State != queueStateQueued {
		t.Fatalf("queue snapshot after full-buffer dispatch = %+v, want item reverted to queued", snapshot.Items)
	}
	var state string
	var attempts int
	if err := f.store.pool.QueryRow(ctx, `SELECT state,attempts FROM commands WHERE session_id=$1 ORDER BY created_at DESC LIMIT 1`, f.session).Scan(&state, &attempts); err != nil {
		t.Fatal(err)
	}
	if state != commandFailed || attempts != 0 {
		t.Fatalf("queue dispatch command = state %q attempts %d, want failed/0 (never dispatched)", state, attempts)
	}
}

func TestRedispatchFullConnectorBufferDoesNotMarkDispatched(t *testing.T) {
	store := NewStore(testStorePool(t))
	fixture := setupCommandFixture(t, store)
	server := newCommandTestServer(t, store)
	ctx := context.Background()
	command, created, err := store.CreateCommand(ctx, fixture.user.ID, fixture.host.ID, fixture.session, "session.send",
		[]byte(`{"text":"queued"}`), "redispatch-full", "", time.Minute)
	if err != nil || !created {
		t.Fatalf("create command = %+v created=%v err=%v", command, created, err)
	}
	connector := newConnectorConnV2(nil, fixture.host.ID, fixture.user.ID, fixture.host.ID)
	connector.send = make(chan []byte) // full: redispatch cannot hand over the frame
	server.hubV2.AddConnector(connector)
	server.redispatchPendingV2(ctx, connector)
	stored, err := store.GetCommand(ctx, fixture.user.ID, command.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != commandQueued || stored.Attempts != 0 {
		t.Fatalf("redispatch marked undelivered command as state %q attempts %d", stored.State, stored.Attempts)
	}
}

func TestApplyCommandResultRejectsCrossHostAndCrossUser(t *testing.T) {
	store := NewStore(testStorePool(t))
	fixture := setupCommandFixture(t, store)
	ctx := context.Background()
	code, err := store.CreatePairingCode(ctx, fixture.user.ID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	hostB, _, _, err := store.PairConnector(ctx, code, uuid.NewString(), "Host B", "host", "linux", "test", "desktop")
	if err != nil {
		t.Fatal(err)
	}
	otherUser, err := store.CreateUser(ctx, "cross-user-"+uuid.NewString()+"@example.com", "hash", "Other")
	if err != nil {
		t.Fatal(err)
	}
	command, created, err := store.CreateCommand(ctx, fixture.user.ID, fixture.host.ID, fixture.session, "session.send",
		[]byte(`{"text":"hello"}`), "cmd-cross-host", "", time.Minute)
	if err != nil || !created {
		t.Fatalf("create command = %+v created=%v err=%v", command, created, err)
	}
	if _, err := store.ApplyCommandResult(ctx, hostB.ID, fixture.user.ID, command.ID, commandSucceeded, []byte(`{"ok":true}`), nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-host result error = %v, want ErrNotFound", err)
	}
	if _, err := store.ApplyCommandResult(ctx, fixture.host.ID, otherUser.ID, command.ID, commandSucceeded, []byte(`{"ok":true}`), nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-user result error = %v, want ErrNotFound", err)
	}
	stored, err := store.GetCommand(ctx, fixture.user.ID, command.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != commandQueued || len(stored.ResultJSON) != 0 {
		t.Fatalf("unauthorized result mutated command: %+v", stored)
	}
	if updated, err := store.ApplyCommandResult(ctx, fixture.host.ID, fixture.user.ID, command.ID, commandSucceeded, []byte(`{"ok":true}`), nil); err != nil || updated.State != commandSucceeded {
		t.Fatalf("authorized result = %+v, %v", updated, err)
	}
}

func TestHandlerRejectsCrossHostCommandResultWithoutSideEffects(t *testing.T) {
	store := NewStore(testStorePool(t))
	fixture := setupCommandFixture(t, store)
	ctx := context.Background()
	server := newCommandTestServer(t, store)
	viewer := newClientConnV2(nil, fixture.user.ID, fixture.viewer.ID)
	server.hubV2.AddClient(viewer)
	code, err := store.CreatePairingCode(ctx, fixture.user.ID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	hostB, _, _, err := store.PairConnector(ctx, code, uuid.NewString(), "Host B", "host", "linux", "test", "desktop")
	if err != nil {
		t.Fatal(err)
	}
	connectorB := newConnectorConnV2(nil, hostB.ID, fixture.user.ID, hostB.ID)
	server.hubV2.AddConnector(connectorB)

	frame := sendCommandFrame("cmd-host-scope", "msg-host-scope", fixture.session, "hello")
	kind, payload, err := commandToConnector(frame.GetCommand())
	if err != nil {
		t.Fatal(err)
	}
	if _, created, err := store.CreateCommand(ctx, fixture.user.ID, fixture.host.ID, fixture.session, kind, payload, "cmd-host-scope", "msg-host-scope", time.Minute); err != nil || !created {
		t.Fatalf("create command created=%v err=%v", created, err)
	}
	server.handleConnectorFrameV2(ctx, connectorB, &waystationv2.ConnectorFrame{
		BatchId: "cross-host-result",
		Body: &waystationv2.ConnectorFrame_CommandResult{CommandResult: &waystationv2.CommandResultFrame{
			CommandId: "cmd-host-scope", State: commandSucceeded, ResultJson: `{"ok":true}`,
		}},
	})
	ack := nextConnectorFrameV2(t, connectorB).GetAck()
	if ack == nil || ack.GetBatchId() != "cross-host-result" || ack.GetState() != "rejected" {
		t.Fatalf("cross-host result ack = %+v, want rejected", ack)
	}
	assertNoV2Frame(t, viewer)
	stored, err := store.GetCommand(ctx, fixture.user.ID, "cmd-host-scope")
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != commandQueued || len(stored.ResultJSON) != 0 {
		t.Fatalf("cross-host result mutated command: %+v", stored)
	}
}
