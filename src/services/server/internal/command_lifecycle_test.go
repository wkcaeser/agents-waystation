package internal

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

type commandFixture struct {
	user    User
	viewer  Device
	host    Device
	harness string
	session string
}

func setupCommandFixture(t *testing.T, store *Store) commandFixture {
	t.Helper()
	ctx := context.Background()
	user, err := store.CreateUser(ctx, "cmd-"+strings.ReplaceAll(uuid.NewString(), "-", "")+"@example.com", "hash", "Command Test")
	if err != nil {
		t.Fatal(err)
	}
	viewer, err := store.UpsertViewerDevice(ctx, user.ID, uuid.NewString(), "Viewer", "web")
	if err != nil {
		t.Fatal(err)
	}
	code, err := store.CreatePairingCode(ctx, user.ID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	host, _, _, err := store.PairConnector(ctx, code, uuid.NewString(), "Host", "host", "linux", "test", "desktop")
	if err != nil {
		t.Fatal(err)
	}
	harnessID := uuid.NewString()
	sessionID := uuid.NewString()
	harnessByKey, err := store.UpsertHarnesses(ctx, user.ID, host.ID, []*waystationv2.HarnessDescriptor{{
		HarnessId: harnessID, Kind: "codex", DisplayName: "Codex", Enabled: true, SyncPolicy: "on_open",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertSessions(ctx, user.ID, host.ID, harnessByKey, []*waystationv2.SessionSummary{{
		SessionId: sessionID, HarnessId: harnessID, NativeSessionId: uuid.NewString(), Title: "Session",
		UpdatedAtUnixMs: time.Now().UnixMilli(), SourceState: "available",
	}}); err != nil {
		t.Fatal(err)
	}
	return commandFixture{user: user, viewer: viewer, host: host, harness: harnessID, session: sessionID}
}

func newCommandTestServer(t *testing.T, store *Store) *Server {
	t.Helper()
	return NewServer(Config{
		Secret: strings.Repeat("s", 32), CommandTTL: time.Minute,
	}, store, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func nextServerFrame(t *testing.T, c *clientConnV2) *waystationv2.ServerFrame {
	t.Helper()
	select {
	case encoded := <-c.send:
		var frame waystationv2.ServerFrame
		if err := proto.Unmarshal(encoded, &frame); err != nil {
			t.Fatal(err)
		}
		return &frame
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for client frame")
		return nil
	}
}

func nextConnectorFrame(t *testing.T, c *connectorConnV2) *waystationv2.ServerToConnectorFrame {
	t.Helper()
	select {
	case encoded := <-c.send:
		var frame waystationv2.ServerToConnectorFrame
		if err := proto.Unmarshal(encoded, &frame); err != nil {
			t.Fatal(err)
		}
		return &frame
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for connector frame")
		return nil
	}
}

// assertNoConnectorFrame asserts no command/error reaches the connector. Acks
// and tail-reconcile backfill frames are transport noise from earlier steps and
// are drained instead of failing the assertion.
func assertNoConnectorFrame(t *testing.T, c *connectorConnV2) {
	t.Helper()
	deadline := time.After(150 * time.Millisecond)
	for {
		select {
		case encoded := <-c.send:
			var frame waystationv2.ServerToConnectorFrame
			_ = proto.Unmarshal(encoded, &frame)
			if frame.GetCommand() != nil || frame.GetError() != nil {
				t.Fatalf("unexpected connector frame: %+v", &frame)
			}
		case <-deadline:
			return
		}
	}
}

func sendCommandFrame(id, clientMessageID, sessionID, text string) *waystationv2.ClientFrame {
	return &waystationv2.ClientFrame{
		RequestId: "req-" + id,
		Body: &waystationv2.ClientFrame_Command{Command: &waystationv2.CommandFrame{
			CommandId: id, SessionId: sessionID, ClientMessageId: clientMessageID,
			Command: &waystationv2.CommandFrame_SendMessage{SendMessage: &waystationv2.SendMessage{Text: text}},
		}},
	}
}

func TestDuplicateTerminalCommandReturnsStoredResultWithoutCreatingAnotherCommand(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	fixture := setupCommandFixture(t, store)
	server := newCommandTestServer(t, store)
	ctx := context.Background()
	viewer := newClientConnV2(nil, fixture.user.ID, fixture.viewer.ID)
	server.hubV2.AddClient(viewer)
	host := newConnectorConnV2(nil, fixture.host.ID, fixture.user.ID, fixture.host.ID)
	server.hubV2.AddConnector(host)

	clientFrame := sendCommandFrame("cmd-terminal", "client-msg-1", fixture.session, "hello")
	server.handleClientCommand(ctx, viewer, clientFrame.GetCommand(), clientFrame.GetRequestId())
	first := nextServerFrame(t, viewer)
	if first.GetCommandResult().GetState() != commandDispatched {
		t.Fatalf("initial command state = %+v", first.GetCommandResult())
	}
	route := nextConnectorFrame(t, host)
	connectorCommand := route.GetCommand()
	if connectorCommand.GetCommandId() != "cmd-terminal" || connectorCommand.GetClientMessageId() != "client-msg-1" || !strings.Contains(connectorCommand.GetPayloadJson(), "hello") {
		t.Fatalf("initial route = %+v", connectorCommand)
	}

	resultJSON := `{"status":"ok"}`
	server.handleConnectorFrameV2(ctx, host, &waystationv2.ConnectorFrame{
		BatchId: "outbox-terminal",
		Body: &waystationv2.ConnectorFrame_CommandResult{CommandResult: &waystationv2.CommandResultFrame{
			CommandId: "cmd-terminal", State: commandSucceeded, ResultJson: resultJSON,
		}},
	})
	result := nextServerFrame(t, viewer).GetCommandResult()
	if result.GetState() != commandSucceeded || canonicalJSON([]byte(result.GetResultJson())) != canonicalJSON([]byte(resultJSON)) {
		t.Fatalf("terminal result = %+v", result)
	}
	if ack := nextConnectorFrame(t, host).GetAck(); ack.GetBatchId() != "outbox-terminal" {
		t.Fatalf("ack = %+v", ack)
	}

	server.handleClientCommand(ctx, viewer, clientFrame.GetCommand(), "req-duplicate")
	duplicate := nextServerFrame(t, viewer).GetCommandResult()
	if duplicate.GetCommandId() != "cmd-terminal" || duplicate.GetState() != commandSucceeded || canonicalJSON([]byte(duplicate.GetResultJson())) != canonicalJSON([]byte(resultJSON)) {
		t.Fatalf("duplicate query result = %+v", duplicate)
	}
	assertNoConnectorFrame(t, host)

	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM commands WHERE id='cmd-terminal'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("command rows = %d, want 1", count)
	}

	late, err := store.ApplyCommandResult(ctx, fixture.host.ID, fixture.user.ID, "cmd-terminal", commandFailed, nil, commandErrorJSON("command_failed", "late failure"))
	if err != nil {
		t.Fatal(err)
	}
	if late.State != commandSucceeded || canonicalJSON(late.ResultJSON) != canonicalJSON([]byte(resultJSON)) {
		t.Fatalf("late result overwrote terminal state: %+v", late)
	}
}

func TestExpiredQueuedCommandIsNotDispatchedAndCannotBeOverwritten(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	fixture := setupCommandFixture(t, store)
	server := newCommandTestServer(t, store)
	ctx := context.Background()
	viewer := newClientConnV2(nil, fixture.user.ID, fixture.viewer.ID)
	server.hubV2.AddClient(viewer)
	host := newConnectorConnV2(nil, fixture.host.ID, fixture.user.ID, fixture.host.ID)
	server.hubV2.AddConnector(host)

	clientFrame := sendCommandFrame("cmd-expired", "client-msg-expired", fixture.session, "hello")
	kind, payload, err := commandToConnector(clientFrame.GetCommand())
	if err != nil {
		t.Fatal(err)
	}
	if _, created, err := store.CreateCommand(ctx, fixture.user.ID, fixture.host.ID, fixture.session, kind, payload, "cmd-expired", "client-msg-expired", -time.Minute); err != nil || !created {
		t.Fatalf("create expired command created=%v err=%v", created, err)
	}

	server.handleClientCommand(ctx, viewer, clientFrame.GetCommand(), clientFrame.GetRequestId())
	result := nextServerFrame(t, viewer).GetCommandResult()
	if result.GetState() != commandExpired || result.GetErrorCode() != "command_expired" {
		t.Fatalf("expired result = %+v", result)
	}
	assertNoConnectorFrame(t, host)

	pending, err := store.PendingCommands(ctx, fixture.host.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("expired command remained pending: %+v", pending)
	}
	late, err := store.ApplyCommandResult(ctx, fixture.host.ID, fixture.user.ID, "cmd-expired", commandSucceeded, []byte(`{"ok":true}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if late.State != commandExpired || len(late.ResultJSON) != 0 {
		t.Fatalf("late result overwrote expired command: %+v", late)
	}
}

func TestDispatchedCommandPastTTLBecomesUnknownNotExpired(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	fixture := setupCommandFixture(t, store)
	ctx := context.Background()
	frame := sendCommandFrame("cmd-dispatched-ttl", "client-msg-dispatched", fixture.session, "hello")
	kind, payload, err := commandToConnector(frame.GetCommand())
	if err != nil {
		t.Fatal(err)
	}
	if _, created, err := store.CreateCommand(ctx, fixture.user.ID, fixture.host.ID, fixture.session, kind, payload, "cmd-dispatched-ttl", "client-msg-dispatched", -time.Minute); err != nil || !created {
		t.Fatalf("create command created=%v err=%v", created, err)
	}
	if _, err := store.MarkCommandDispatched(ctx, "cmd-dispatched-ttl"); err != nil {
		t.Fatal(err)
	}
	expired, err := store.ExpireCommand(ctx, fixture.user.ID, "cmd-dispatched-ttl")
	if err != nil {
		t.Fatal(err)
	}
	if expired.State != commandResultUnknown {
		t.Fatalf("dispatched timeout state = %q, want result_unknown", expired.State)
	}
	code, message := commandErrorFields(expired.ErrorJSON)
	if code != "result_unknown" || message == "" {
		t.Fatalf("dispatched timeout error = %s", expired.ErrorJSON)
	}
	pending, err := store.PendingCommands(ctx, fixture.host.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("timed-out dispatched command remained pending: %+v", pending)
	}
}

func TestZeroCommandTTLNeverExpires(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	fixture := setupCommandFixture(t, store)
	ctx := context.Background()
	frame := sendCommandFrame("cmd-no-ttl", "client-msg-no-ttl", fixture.session, "long run")
	kind, payload, err := commandToConnector(frame.GetCommand())
	if err != nil {
		t.Fatal(err)
	}
	created, ok, err := store.CreateCommand(ctx, fixture.user.ID, fixture.host.ID, fixture.session, kind, payload, "cmd-no-ttl", "client-msg-no-ttl", 0)
	if err != nil || !ok {
		t.Fatalf("create command ok=%v err=%v", ok, err)
	}
	if created.State != commandQueued {
		t.Fatalf("initial command state = %q, want queued", created.State)
	}
	if !created.ExpiresAt.After(time.Now().Add(24 * time.Hour)) {
		t.Fatalf("zero-TTL command expires at %s, want no practical expiry", created.ExpiresAt)
	}
	if _, err := store.MarkCommandDispatched(ctx, created.ID); err != nil {
		t.Fatal(err)
	}
	unchanged, err := store.ExpireCommand(ctx, fixture.user.ID, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if unchanged.State != commandDispatched {
		t.Fatalf("expire changed a zero-TTL command to %q", unchanged.State)
	}
	pending, err := store.PendingCommands(ctx, fixture.host.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].ID != created.ID {
		t.Fatalf("zero-TTL command did not remain pending: %+v", pending)
	}
}

func TestResultUnknownQueryRedispatchesSameCommandAndAcceptsLateTerminalResult(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	fixture := setupCommandFixture(t, store)
	server := newCommandTestServer(t, store)
	ctx := context.Background()
	viewer := newClientConnV2(nil, fixture.user.ID, fixture.viewer.ID)
	server.hubV2.AddClient(viewer)
	host := newConnectorConnV2(nil, fixture.host.ID, fixture.user.ID, fixture.host.ID)
	server.hubV2.AddConnector(host)

	clientFrame := sendCommandFrame("cmd-unknown", "client-msg-unknown", fixture.session, "hello")
	kind, payload, err := commandToConnector(clientFrame.GetCommand())
	if err != nil {
		t.Fatal(err)
	}
	if _, created, err := store.CreateCommand(ctx, fixture.user.ID, fixture.host.ID, fixture.session, kind, payload, "cmd-unknown", "client-msg-unknown", time.Minute); err != nil || !created {
		t.Fatalf("create command created=%v err=%v", created, err)
	}
	if _, err := store.MarkCommandDispatched(ctx, "cmd-unknown"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyCommandResult(ctx, fixture.host.ID, fixture.user.ID, "cmd-unknown", commandRunning, nil, nil); err != nil {
		t.Fatal(err)
	}
	unknownError := commandErrorJSON("result_unknown", "connector restarted during execution")
	if _, err := store.ApplyCommandResult(ctx, fixture.host.ID, fixture.user.ID, "cmd-unknown", commandResultUnknown, nil, unknownError); err != nil {
		t.Fatal(err)
	}

	server.handleClientCommand(ctx, viewer, clientFrame.GetCommand(), "req-query")
	queryResult := nextServerFrame(t, viewer).GetCommandResult()
	if queryResult.GetState() != commandResultUnknown || queryResult.GetErrorCode() != "result_unknown" {
		t.Fatalf("query result = %+v", queryResult)
	}
	route := nextConnectorFrame(t, host).GetCommand()
	if route.GetCommandId() != "cmd-unknown" || route.GetClientMessageId() != "client-msg-unknown" {
		t.Fatalf("query route = %+v", route)
	}

	successJSON := `{"status":"recovered"}`
	server.handleConnectorFrameV2(ctx, host, &waystationv2.ConnectorFrame{
		BatchId: "outbox-recovered",
		Body: &waystationv2.ConnectorFrame_CommandResult{CommandResult: &waystationv2.CommandResultFrame{
			CommandId: "cmd-unknown", State: commandSucceeded, ResultJson: successJSON,
		}},
	})
	recovered := nextServerFrame(t, viewer).GetCommandResult()
	if recovered.GetState() != commandSucceeded || canonicalJSON([]byte(recovered.GetResultJson())) != canonicalJSON([]byte(successJSON)) {
		t.Fatalf("recovered result = %+v", recovered)
	}
	_ = nextConnectorFrame(t, host)
}

func TestCommandIDConflictRejectsDifferentRequestWithoutRouting(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	fixture := setupCommandFixture(t, store)
	server := newCommandTestServer(t, store)
	ctx := context.Background()
	viewer := newClientConnV2(nil, fixture.user.ID, fixture.viewer.ID)
	host := newConnectorConnV2(nil, fixture.host.ID, fixture.user.ID, fixture.host.ID)
	server.hubV2.AddConnector(host)

	original := sendCommandFrame("cmd-conflict", "client-msg-conflict", fixture.session, "original text")
	kind, payload, err := commandToConnector(original.GetCommand())
	if err != nil {
		t.Fatal(err)
	}
	if _, created, err := store.CreateCommand(ctx, fixture.user.ID, fixture.host.ID, fixture.session, kind, payload, "cmd-conflict", "client-msg-conflict", time.Minute); err != nil || !created {
		t.Fatalf("create command created=%v err=%v", created, err)
	}

	different := sendCommandFrame("cmd-conflict", "client-msg-conflict", fixture.session, "different text")
	server.handleClientCommand(ctx, viewer, different.GetCommand(), "req-conflict")
	errorResult := nextServerFrame(t, viewer).GetError()
	if errorResult.GetCode() != "command_id_conflict" || errorResult.GetRetryable() {
		t.Fatalf("conflict error = %+v", errorResult)
	}
	assertNoConnectorFrame(t, host)

	stored, err := store.GetCommand(ctx, fixture.user.ID, "cmd-conflict")
	if err != nil {
		t.Fatal(err)
	}
	var storedPayload map[string]any
	if err := json.Unmarshal(stored.PayloadJSON, &storedPayload); err != nil {
		t.Fatal(err)
	}
	if storedPayload["text"] != "original text" {
		t.Fatalf("stored payload was overwritten: %s", stored.PayloadJSON)
	}
}

func TestRedispatchExpiresOldCommandsAndPreservesClientMessageID(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	fixture := setupCommandFixture(t, store)
	server := newCommandTestServer(t, store)
	ctx := context.Background()
	viewer := newClientConnV2(nil, fixture.user.ID, fixture.viewer.ID)
	server.hubV2.AddClient(viewer)
	host := newConnectorConnV2(nil, fixture.host.ID, fixture.user.ID, fixture.host.ID)
	server.hubV2.AddConnector(host)

	activeFrame := sendCommandFrame("cmd-active", "client-msg-active", fixture.session, "active")
	activeKind, activePayload, _ := commandToConnector(activeFrame.GetCommand())
	if _, created, err := store.CreateCommand(ctx, fixture.user.ID, fixture.host.ID, fixture.session, activeKind, activePayload, "cmd-active", "client-msg-active", time.Minute); err != nil || !created {
		t.Fatalf("create active command created=%v err=%v", created, err)
	}
	expiredFrame := sendCommandFrame("cmd-old", "client-msg-old", fixture.session, "old")
	expiredKind, expiredPayload, _ := commandToConnector(expiredFrame.GetCommand())
	if _, created, err := store.CreateCommand(ctx, fixture.user.ID, fixture.host.ID, fixture.session, expiredKind, expiredPayload, "cmd-old", "client-msg-old", -time.Minute); err != nil || !created {
		t.Fatalf("create expired command created=%v err=%v", created, err)
	}

	server.redispatchPendingV2(ctx, host)
	expiredResult := nextServerFrame(t, viewer).GetCommandResult()
	if expiredResult.GetCommandId() != "cmd-old" || expiredResult.GetState() != commandExpired {
		t.Fatalf("expired broadcast = %+v", expiredResult)
	}
	route := nextConnectorFrame(t, host).GetCommand()
	if route.GetCommandId() != "cmd-active" || route.GetClientMessageId() != "client-msg-active" {
		t.Fatalf("redispatched command = %+v", route)
	}
	assertNoConnectorFrame(t, host)
	active, err := store.GetCommand(ctx, fixture.user.ID, "cmd-active")
	if err != nil {
		t.Fatal(err)
	}
	if active.State != commandDispatched || active.Attempts != 1 {
		t.Fatalf("active command after redispatch = %+v", active)
	}
}

func TestClientMessageIDDedupesAcrossCommandIDs(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	fixture := setupCommandFixture(t, store)
	ctx := context.Background()
	payload := []byte(`{"text":"hello"}`)
	first, created, err := store.CreateCommand(ctx, fixture.user.ID, fixture.host.ID, fixture.session, "session.send", payload, "cmd-client-1", "client-msg-1", time.Minute)
	if err != nil || !created {
		t.Fatalf("first command = %+v created=%v err=%v", first, created, err)
	}
	second, created, err := store.CreateCommand(ctx, fixture.user.ID, fixture.host.ID, fixture.session, "session.send", payload, "cmd-client-2", "client-msg-1", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if created {
		t.Fatal("second command with the same clientMessageId was created")
	}
	if second.ID != first.ID {
		t.Fatalf("deduped command id = %q, want %q", second.ID, first.ID)
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM commands WHERE user_id=$1 AND session_id=$2 AND client_message_id=$3`, fixture.user.ID, fixture.session, "client-msg-1").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("command rows = %d, want 1", count)
	}
}

func TestSameClientMessageIDWithNewCommandIDReturnsOriginalTerminalResult(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	fixture := setupCommandFixture(t, store)
	server := newCommandTestServer(t, store)
	ctx := context.Background()
	viewer := newClientConnV2(nil, fixture.user.ID, fixture.viewer.ID)
	server.hubV2.AddClient(viewer)
	host := newConnectorConnV2(nil, fixture.host.ID, fixture.user.ID, fixture.host.ID)
	server.hubV2.AddConnector(host)

	firstFrame := sendCommandFrame("cmd-original", "client-shared", fixture.session, "hello")
	server.handleClientCommand(ctx, viewer, firstFrame.GetCommand(), firstFrame.GetRequestId())
	if state := nextServerFrame(t, viewer).GetCommandResult().GetState(); state != commandDispatched {
		t.Fatalf("first state = %q", state)
	}
	if routed := nextConnectorFrame(t, host).GetCommand(); routed.GetCommandId() != "cmd-original" {
		t.Fatalf("first route = %+v", routed)
	}

	server.handleConnectorFrameV2(ctx, host, &waystationv2.ConnectorFrame{
		BatchId: "outbox-original",
		Body: &waystationv2.ConnectorFrame_CommandResult{CommandResult: &waystationv2.CommandResultFrame{
			CommandId: "cmd-original", State: commandSucceeded, ResultJson: `{"status":"ok"}`,
		}},
	})
	terminal := nextServerFrame(t, viewer).GetCommandResult()
	if terminal.GetState() != commandSucceeded || terminal.GetClientMessageId() != "client-shared" {
		t.Fatalf("terminal result = %+v", terminal)
	}
	_ = nextConnectorFrame(t, host)

	retryFrame := sendCommandFrame("cmd-retry", "client-shared", fixture.session, "hello")
	server.handleClientCommand(ctx, viewer, retryFrame.GetCommand(), retryFrame.GetRequestId())
	retried := nextServerFrame(t, viewer).GetCommandResult()
	if retried.GetCommandId() != "cmd-original" || retried.GetState() != commandSucceeded || retried.GetClientMessageId() != "client-shared" {
		t.Fatalf("retry result = %+v", retried)
	}
	assertNoConnectorFrame(t, host)
}

// TestServerRestartRecoversCommandsAndRedispatchV2 covers the reconnect
// contract after a server restart: persisted command states survive and only
// pending commands are redelivered over the v2 connector socket.
func TestServerRestartRecoversCommandsAndRedispatchV2(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	fixture := setupCommandFixture(t, store)
	ctx := context.Background()

	queued, _, err := store.CreateCommand(ctx, fixture.user.ID, fixture.host.ID, fixture.session, "session.send", []byte(`{"text":"queued"}`), "restart-queued", "", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	dispatched, _, err := store.CreateCommand(ctx, fixture.user.ID, fixture.host.ID, fixture.session, "session.send", []byte(`{"text":"dispatched"}`), "restart-dispatched", "", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	dispatched, err = store.MarkCommandDispatched(ctx, dispatched.ID)
	if err != nil {
		t.Fatal(err)
	}
	running, _, err := store.CreateCommand(ctx, fixture.user.ID, fixture.host.ID, fixture.session, "session.send", []byte(`{"text":"running"}`), "restart-running", "", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	running, err = store.ApplyCommandResult(ctx, fixture.host.ID, fixture.user.ID, running.ID, commandRunning, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	unknown, _, err := store.CreateCommand(ctx, fixture.user.ID, fixture.host.ID, fixture.session, "session.send", []byte(`{"text":"unknown"}`), "restart-unknown", "", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	unknown, err = store.ApplyCommandResult(ctx, fixture.host.ID, fixture.user.ID, unknown.ID, commandResultUnknown, nil, commandErrorJSON("result_unknown", "test"))
	if err != nil {
		t.Fatal(err)
	}

	// A new Server over the same store models a restart.
	server := newCommandTestServer(t, store)
	for _, command := range []Command{queued, dispatched, running, unknown} {
		got, err := store.GetCommand(ctx, fixture.user.ID, command.ID)
		if err != nil {
			t.Fatalf("query command %s after restart: %v", command.ID, err)
		}
		if got.State != command.State {
			t.Fatalf("command %s state = %q, want %q", command.ID, got.State, command.State)
		}
	}

	connector := newConnectorConnV2(nil, fixture.host.ID, fixture.user.ID, fixture.host.ID)
	server.hubV2.AddConnector(connector)
	server.redispatchPendingV2(ctx, connector)
	redelivered := map[string]bool{}
	for len(redelivered) < 2 {
		route := nextConnectorFrame(t, connector)
		if command := route.GetCommand(); command != nil {
			redelivered[command.GetCommandId()] = true
		}
	}
	if !redelivered[queued.ID] || !redelivered[dispatched.ID] {
		t.Fatalf("pending commands after restart = %v, want queued and dispatched", redelivered)
	}
	for _, id := range []string{unknown.ID, running.ID} {
		if redelivered[id] {
			t.Fatalf("non-pending command %s was redispatched", id)
		}
	}
	if got, err := store.GetCommand(ctx, fixture.user.ID, queued.ID); err != nil || got.State != commandDispatched {
		t.Fatalf("queued command after redispatch = %+v, %v", got, err)
	}
}
