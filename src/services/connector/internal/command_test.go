package internal

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func newCommandTestRuntime(t *testing.T) (*Runtime, *Index) {
	t.Helper()
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = index.Close() })
	runtime := NewRuntime(Config{}, State{}, index, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return runtime, index
}

func commandTestFrame() *Command {
	return &Command{
		CommandId: "cmd-1", SessionId: "ses-1", Kind: "session.interrupt", PayloadJson: "{}", ClientMessageId: "msg-1",
	}
}

func outboxCommandResults(t *testing.T, index *Index) []*waystationv2.CommandResultFrame {
	t.Helper()
	records, err := index.PendingOutbox(100)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]*waystationv2.CommandResultFrame, 0, len(records))
	for _, record := range records {
		var frame waystationv2.ConnectorFrame
		if err := proto.Unmarshal(record.Payload, &frame); err != nil {
			t.Fatal(err)
		}
		if result := frame.GetCommandResult(); result != nil {
			out = append(out, result)
		}
	}
	return out
}

func TestCommandDedupePersistsRunningBeforeExecutionAndReplaysTerminalResult(t *testing.T) {
	runtime, index := newCommandTestRuntime(t)
	var calls atomic.Int32
	runtime.execute = func(context.Context, *Command) (string, []byte, error) {
		calls.Add(1)
		running, ok := index.CommandResult("cmd-1")
		if !ok || running.State != "running" {
			t.Errorf("connector executed before persisting running state: %+v ok=%v", running, ok)
		}
		return "succeeded", []byte(`{"status":"ok"}`), nil
	}

	cmd := commandTestFrame()
	runtime.handleCommand(context.Background(), nil, cmd)
	if calls.Load() != 1 {
		t.Fatalf("execution calls = %d, want 1", calls.Load())
	}
	stored, ok := index.CommandResult(cmd.GetCommandId())
	if !ok || stored.State != "succeeded" || stored.ResultJSON != `{"status":"ok"}` {
		t.Fatalf("stored result = %+v ok=%v", stored, ok)
	}

	runtime.handleCommand(context.Background(), nil, cmd)
	if calls.Load() != 1 {
		t.Fatalf("duplicate command executed %d times, want 1", calls.Load())
	}
	results := outboxCommandResults(t, index)
	if len(results) < 3 {
		t.Fatalf("outbox command results = %d, want running + terminal + duplicate terminal", len(results))
	}
	if results[0].GetState() != "running" || results[1].GetState() != "succeeded" {
		t.Fatalf("unexpected state order: %q then %q", results[0].GetState(), results[1].GetState())
	}
	last := results[len(results)-1]
	if last.GetState() != "succeeded" || last.GetResultJson() != `{"status":"ok"}` {
		t.Fatalf("duplicate did not replay terminal result: %+v", last)
	}
}

// TestRedeliveredTerminalSendDoesNotQueuePendingClientMessage covers a send
// command the Server redelivers after a reconnect: the idempotency path replays
// the persisted result, so the redelivery must not queue the client_message_id
// again. The stale duplicate used to bind to the next unrelated native user
// message, so the client folded that real message away as an optimistic-echo
// duplicate (the answer appeared without its question).
func TestRedeliveredTerminalSendDoesNotQueuePendingClientMessage(t *testing.T) {
	runtime, index := newCommandTestRuntime(t)
	peer := &wsPeer{send: make(chan *waystationv2.ConnectorFrame, 16), done: make(chan struct{})}
	if err := index.SaveCommandResult("cmd-redelivered", CommandResultRecord{State: "succeeded", ResultJSON: `{"status":"succeeded"}`}); err != nil {
		t.Fatalf("persist terminal result: %v", err)
	}
	var calls atomic.Int32
	runtime.execute = func(context.Context, *Command) (string, []byte, error) {
		calls.Add(1)
		return "succeeded", nil, nil
	}
	cmd := &Command{
		CommandId: "cmd-redelivered", SessionId: "ses-1", Kind: "session.send",
		PayloadJson: `{"text":"hello"}`, ClientMessageId: "msg-redelivered",
	}
	runtime.handleCommand(context.Background(), peer, cmd)

	if calls.Load() != 0 {
		t.Fatalf("redelivered terminal command was executed %d times", calls.Load())
	}
	runtime.mu.Lock()
	pending := append([]pendingClientMessage(nil), runtime.pendingClientMessages["ses-1"]...)
	runtime.mu.Unlock()
	if len(pending) != 0 {
		t.Fatalf("redelivered terminal command queued %d pending client ids: %+v", len(pending), pending)
	}
	results := outboxCommandResults(t, index)
	if len(results) == 0 {
		t.Fatal("redelivery did not replay the terminal result")
	}
	if last := results[len(results)-1]; last.GetState() != "succeeded" {
		t.Fatalf("redelivery replayed %+v, want the persisted terminal result", last)
	}
}

// TestNotePendingClientMessageDedupesSameID covers two deliveries of the same
// command queueing the same client_message_id: the second copy must not be
// appended, or it binds to a later, unrelated native user message.
func TestNotePendingClientMessageDedupesSameID(t *testing.T) {
	runtime, _ := newCommandTestRuntime(t)
	runtime.notePendingClientMessage("ses-1", "msg-1")
	runtime.notePendingClientMessage("ses-1", "msg-1")
	runtime.mu.Lock()
	queued := append([]pendingClientMessage(nil), runtime.pendingClientMessages["ses-1"]...)
	runtime.mu.Unlock()
	if len(queued) != 1 || queued[0].ID != "msg-1" {
		t.Fatalf("same client id queued twice: %+v", queued)
	}
	if queued[0].NotedMS == 0 || queued[0].SinceMS >= queued[0].NotedMS {
		t.Fatalf("queued entry has no note timestamp: %+v", queued[0])
	}

	runtime.notePendingClientMessage("ses-1", "msg-2")
	runtime.notePendingClientMessage("ses-2", "msg-1")
	runtime.notePendingClientMessage("ses-1", " ")
	runtime.notePendingClientMessage("", "msg-3")
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if got := len(runtime.pendingClientMessages["ses-1"]); got != 2 {
		t.Fatalf("ses-1 queue length = %d, want 2 (distinct ids only)", got)
	}
	if got := len(runtime.pendingClientMessages["ses-2"]); got != 1 {
		t.Fatalf("ses-2 queue length = %d, want 1 (ids are per session)", got)
	}
}

func TestCommandDedupeReturnsRunningForConcurrentDuplicateWithoutReexecution(t *testing.T) {
	runtime, index := newCommandTestRuntime(t)
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	var once sync.Once
	runtime.execute = func(context.Context, *Command) (string, []byte, error) {
		calls.Add(1)
		once.Do(func() { close(started) })
		<-release
		return "succeeded", []byte(`{}`), nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.handleCommand(context.Background(), nil, commandTestFrame())
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("command execution did not start")
	}

	runtime.handleCommand(context.Background(), nil, commandTestFrame())
	if calls.Load() != 1 {
		t.Fatalf("concurrent duplicate executed %d times, want 1", calls.Load())
	}
	stored, _ := index.CommandResult("cmd-1")
	if stored.State != "running" {
		t.Fatalf("state while in flight = %q, want running", stored.State)
	}
	close(release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("first command did not finish")
	}
}

func TestInterruptedRunningCommandBecomesResultUnknownWithoutReexecution(t *testing.T) {
	runtime, index := newCommandTestRuntime(t)
	if err := index.SaveCommandResult("cmd-1", CommandResultRecord{State: "running"}); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	runtime.execute = func(context.Context, *Command) (string, []byte, error) {
		calls.Add(1)
		return "succeeded", nil, nil
	}

	runtime.handleCommand(context.Background(), nil, commandTestFrame())
	if calls.Load() != 0 {
		t.Fatalf("interrupted command was re-executed %d times", calls.Load())
	}
	stored, _ := index.CommandResult("cmd-1")
	if stored.State != "result_unknown" || stored.ErrorCode != "result_unknown" {
		t.Fatalf("stored interrupted result = %+v", stored)
	}
	results := outboxCommandResults(t, index)
	if len(results) != 1 || results[0].GetState() != "result_unknown" {
		t.Fatalf("unexpected outbox results: %+v", results)
	}
}

func TestCommandTimeoutBecomesResultUnknown(t *testing.T) {
	runtime, index := newCommandTestRuntime(t)
	runtime.execute = func(context.Context, *Command) (string, []byte, error) {
		return "failed", nil, context.DeadlineExceeded
	}

	runtime.handleCommand(context.Background(), nil, commandTestFrame())
	stored, _ := index.CommandResult("cmd-1")
	if stored.State != "result_unknown" || stored.ErrorCode != "result_unknown" {
		t.Fatalf("timeout result = %+v", stored)
	}
	results := outboxCommandResults(t, index)
	last := results[len(results)-1]
	if last.GetState() != "result_unknown" || last.GetErrorCode() != "result_unknown" {
		t.Fatalf("timeout outbox result = %+v", last)
	}
}

func TestMarkCommandInterruptedDoesNotOverwriteTerminalResult(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	if err := index.SaveCommandResult("cmd-1", CommandResultRecord{State: "running"}); err != nil {
		t.Fatal(err)
	}
	if err := index.SaveCommandResult("cmd-1", CommandResultRecord{State: "succeeded", ResultJSON: `{"ok":true}`}); err != nil {
		t.Fatal(err)
	}
	record, err := index.MarkCommandInterrupted("cmd-1", "interrupted")
	if err != nil {
		t.Fatal(err)
	}
	if record.State != "succeeded" || record.ResultJSON != `{"ok":true}` {
		t.Fatalf("terminal result overwritten: %+v", record)
	}
}

func TestCommandExecutionUncertainClassifiesContextErrors(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if !commandExecutionUncertain(ctx, errors.New("killed")) {
		t.Fatal("canceled context should classify as uncertain")
	}
	if commandExecutionUncertain(context.Background(), errors.New("explicit failure")) {
		t.Fatal("ordinary execution error should not classify as uncertain")
	}
}

func TestSessionSendSurvivesConnectionContextCancel(t *testing.T) {
	runtime, index := newCommandTestRuntime(t)
	started := make(chan struct{})
	release := make(chan struct{})
	runtime.execute = func(ctx context.Context, cmd *Command) (string, []byte, error) {
		close(started)
		<-release
		if ctx.Err() != nil {
			return "failed", nil, &commandError{Code: "canceled", Err: ctx.Err()}
		}
		return "succeeded", []byte(`{"status":"ok"}`), nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := &Command{CommandId: "cmd-long", SessionId: "ses-1", Kind: "session.send", PayloadJson: `{"text":"long task"}`}
	done := make(chan struct{})
	go func() {
		runtime.handleCommand(ctx, nil, cmd)
		close(done)
	}()
	<-started
	// A Server/WebSocket reconnect cancels the connection context. The native
	// turn must keep running and deliver its durable result when it finishes.
	cancel()
	select {
	case <-done:
		t.Fatal("connection cancellation stopped the session.send command")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("session.send did not finish after release")
	}
	stored, ok := index.CommandResult("cmd-long")
	if !ok || stored.State != "succeeded" {
		t.Fatalf("stored command result = %+v ok=%v, want succeeded", stored, ok)
	}
}

func TestCommandResultsEchoClientMessageID(t *testing.T) {
	runtime, index := newCommandTestRuntime(t)
	runtime.execute = func(context.Context, *Command) (string, []byte, error) {
		return "succeeded", []byte(`{"status":"ok"}`), nil
	}
	runtime.handleCommand(context.Background(), nil, commandTestFrame())
	results := outboxCommandResults(t, index)
	if len(results) == 0 {
		t.Fatal("no command results recorded")
	}
	for _, result := range results {
		if result.GetClientMessageId() != "msg-1" {
			t.Fatalf("clientMessageId = %q in %+v", result.GetClientMessageId(), result)
		}
	}
}

func TestInterruptCancelsActiveRunAndIsIdempotent(t *testing.T) {
	runtime, _ := newCommandTestRuntime(t)
	ctx, cancel := context.WithCancel(context.Background())
	run := &activeRun{cancel: cancel}
	runtime.running["ses-1"] = run
	state, result, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-stop", SessionId: "ses-1", Kind: "session.interrupt", PayloadJson: "{}",
	})
	if err != nil || state != "succeeded" || string(result) != `{"status":"interrupted"}` {
		t.Fatalf("interrupt = state %q result %s err %v", state, result, err)
	}
	if !run.interrupted {
		t.Fatal("active run was not marked interrupted")
	}
	if ctx.Err() == nil {
		t.Fatal("active run context was not canceled")
	}
	delete(runtime.running, "ses-1")
	state, result, err = runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-stop-2", SessionId: "ses-1", Kind: "session.interrupt", PayloadJson: "{}",
	})
	if err != nil || state != "succeeded" || string(result) != `{"status":"already_stopped"}` {
		t.Fatalf("second interrupt = state %q result %s err %v", state, result, err)
	}
}

// TestStopBeforeSendCancelsThePendingCommand covers the stop-overtakes-send
// race: when the interrupt arrives before the adapter run is registered, the
// pending create/send command must observe cancellation instead of running to a
// normal "completed" result.
func TestStopBeforeSendCancelsThePendingCommand(t *testing.T) {
	runtime, index := newCommandTestRuntime(t)
	observedCancel := make(chan struct{}, 1)
	runtime.execute = func(ctx context.Context, cmd *Command) (string, []byte, error) {
		if ctx.Err() != nil {
			observedCancel <- struct{}{}
			return "succeeded", []byte(`{"status":"interrupted"}`), nil
		}
		return "succeeded", []byte(`{"status":"succeeded"}`), nil
	}
	runtime.mu.Lock()
	runtime.stopRequested["ses-stop-race"] = stopRequest{At: time.Now(), Sequence: 2}
	runtime.mu.Unlock()
	cmd := &Command{CommandId: "cmd-stop-race", SessionId: "ses-stop-race", Kind: "session.send", PayloadJson: `{"text":"[slow] hi"}`}
	runtime.handleCommandSeq(context.Background(), nil, cmd, 1)
	select {
	case <-observedCancel:
	default:
		t.Fatal("the pending send did not observe the earlier stop cancellation")
	}
	stored, ok := index.CommandResult(cmd.GetCommandId())
	if !ok || stored.State != "succeeded" {
		t.Fatalf("stored result = %+v ok=%v", stored, ok)
	}
}

func TestStopBeforeSendCancelsOnlyEarlierSend(t *testing.T) {
	runtime, _ := newCommandTestRuntime(t)
	runtime.mu.Lock()
	runtime.stopRequested["ses-later"] = stopRequest{At: time.Now(), Sequence: 2}
	runtime.mu.Unlock()
	observed := make(chan error, 1)
	runtime.execute = func(ctx context.Context, _ *Command) (string, []byte, error) {
		observed <- ctx.Err()
		return "succeeded", []byte(`{"status":"sent"}`), nil
	}
	cmd := &Command{CommandId: "cmd-later-send", SessionId: "ses-later", Kind: "session.send", PayloadJson: `{"text":"later"}`}
	runtime.handleCommandSeq(context.Background(), nil, cmd, 3)
	if err := <-observed; err != nil {
		t.Fatalf("a send received after the stop was pre-cancelled: %v", err)
	}
	runtime.mu.Lock()
	_, stale := runtime.stopRequested["ses-later"]
	runtime.mu.Unlock()
	if stale {
		t.Fatal("stale stop marker survived a later send")
	}
}

func TestInterruptThenIndependentSendNotPreCancelled(t *testing.T) {
	runtime, _ := newCommandTestRuntime(t)
	// A real idle Stop records ordering sequence 2.
	stop := &Command{CommandId: "cmd-idle-stop", SessionId: "ses-idle", Kind: "session.interrupt", PayloadJson: "{}"}
	runtime.handleCommandSeq(context.Background(), nil, stop, 2)
	observed := make(chan error, 1)
	runtime.execute = func(ctx context.Context, _ *Command) (string, []byte, error) {
		observed <- ctx.Err()
		return "succeeded", []byte(`{"status":"sent"}`), nil
	}
	send := &Command{CommandId: "cmd-independent-send", SessionId: "ses-idle", Kind: "session.send", PayloadJson: `{"text":"hello"}`}
	runtime.handleCommandSeq(context.Background(), nil, send, 3)
	if err := <-observed; err != nil {
		t.Fatalf("independent send after interrupt was pre-cancelled: %v", err)
	}
}

// TestCreateTailTargetsCreatedSessionID guards the create command's empty
// requested session id: the real id comes back in the adapter result, and the
// connector must materialize / arm pendingReply / publish for that id instead of
// the empty request id. Otherwise the first answer is later published by a
// reconcile pass that closes the empty turn as completed.
func TestCreateTailTargetsCreatedSessionID(t *testing.T) {
	runtime, _ := newCommandTestRuntime(t)
	runtime.execute = func(ctx context.Context, cmd *Command) (string, []byte, error) {
		return "succeeded", []byte(`{"status":"created","sessionId":"ses-created-real"}`), nil
	}
	cmd := &Command{CommandId: "cmd-create-real", SessionId: "", Kind: "session.create", PayloadJson: `{"harnessId":"x","cwd":"/tmp","initialText":"hi"}`}
	runtime.handleCommand(context.Background(), nil, cmd)

	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if !runtime.materialized["ses-created-real"] {
		t.Fatal("created session must be materialized under its real id")
	}
	if _, ok := runtime.pendingReply["ses-created-real"]; !ok {
		t.Fatal("created session must be marked pendingReply until the settlement arrives")
	}
	if _, ok := runtime.pendingReply[""]; ok {
		t.Fatal("pendingReply must not be keyed by the empty requested session id")
	}
}
