package internal

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestAppServerTurnSteerNotRunning(t *testing.T) {
	turn := &appServerTurn{}
	err := turn.steer(context.Background(), "hello", "client-1")
	var steerErr *steerCommandError
	if !errors.As(err, &steerErr) || steerErr.Code != "session/not-running" {
		t.Fatalf("steer error = %v", err)
	}
}

func TestAppServerTurnSteerMapsUnavailable(t *testing.T) {
	client, fake := pipeAppServer(t)
	turn := &appServerTurn{client: client}
	turn.setThreadID("thread-1")
	turn.setTurnID("turn-1")
	go func() {
		message := fake.read()
		fake.expectMethod(message, "turn/steer")
		fake.write(map[string]any{
			"id":    message["id"],
			"error": map[string]any{"code": -32600, "message": "activeTurnNotSteerable: this turn is a review"},
		})
	}()
	err := turn.steer(context.Background(), "hello", "client-1")
	var steerErr *steerCommandError
	if !errors.As(err, &steerErr) || steerErr.Code != "session/steer-unavailable" {
		t.Fatalf("steer error = %v", err)
	}
	if !strings.Contains(err.Error(), "activeTurnNotSteerable") {
		t.Fatalf("original RPC error lost: %v", err)
	}
}

func TestAppServerTurnSteerMapsStale(t *testing.T) {
	client, fake := pipeAppServer(t)
	turn := &appServerTurn{client: client}
	turn.setThreadID("thread-1")
	turn.setTurnID("turn-1")
	go func() {
		message := fake.read()
		fake.expectMethod(message, "turn/steer")
		fake.write(map[string]any{
			"id":    message["id"],
			"error": map[string]any{"code": -32600, "message": "expectedTurnId does not match the active turn"},
		})
	}()
	err := turn.steer(context.Background(), "hello", "client-1")
	var steerErr *steerCommandError
	if !errors.As(err, &steerErr) || steerErr.Code != "session/steer-stale" {
		t.Fatalf("steer error = %v", err)
	}
}

func steerTestRuntime(sessionID string) *Runtime {
	return &Runtime{
		scan:    ScanResult{ByID: map[string]*ParsedSession{sessionID: {SessionID: sessionID, HarnessKind: "mock"}}},
		running: map[string]*activeRun{},
	}
}

func TestExecuteCommandSteerWithoutActiveRunIsNotRunning(t *testing.T) {
	runtime := steerTestRuntime("session-1")
	_, _, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-1", SessionId: "session-1", Kind: "session.send",
		PayloadJson: `{"text":"hi","mode":"steer"}`,
	})
	var commandErr *commandError
	if !errors.As(err, &commandErr) || commandErr.Code != "session/not-running" {
		t.Fatalf("steer error = %v", err)
	}
}

func TestExecuteCommandSteerUnavailableWithoutSteerFunc(t *testing.T) {
	runtime := steerTestRuntime("session-1")
	runtime.running["session-1"] = &activeRun{cancel: func() {}}
	_, _, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-1", SessionId: "session-1", Kind: "session.send",
		PayloadJson: `{"text":"hi","mode":"steer"}`,
	})
	var commandErr *commandError
	if !errors.As(err, &commandErr) || commandErr.Code != "session/steer-unavailable" {
		t.Fatalf("steer error = %v", err)
	}
}

func TestExecuteCommandSteerPropagatesStaleCode(t *testing.T) {
	runtime := steerTestRuntime("session-1")
	runtime.running["session-1"] = &activeRun{
		cancel: func() {},
		steer: func(context.Context, string, string, string, []attachmentDescriptor) error {
			return &steerCommandError{Code: "session/steer-stale", Err: errors.New("turn moved")}
		},
	}
	_, _, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-1", SessionId: "session-1", Kind: "session.send",
		PayloadJson: `{"text":"hi","mode":"steer"}`,
	})
	var commandErr *commandError
	if !errors.As(err, &commandErr) || commandErr.Code != "session/steer-stale" {
		t.Fatalf("steer error = %v", err)
	}
}

// TestShouldNotePendingClientMessageSkipsSteer covers the steer-correlation fix:
// only queue-mode sends and creates may claim the next native user message, so a
// steer can never steal the running turn's prompt id.
func TestShouldNotePendingClientMessageSkipsSteer(t *testing.T) {
	cases := []struct {
		kind    string
		payload string
		want    bool
	}{
		{"session.send", `{"text":"hi"}`, true},
		{"session.send", `{"text":"hi","mode":"queue"}`, true},
		{"session.send", `{"text":"hi","mode":"steer"}`, false},
		{"session.create", `{"cwd":"/w","initialText":"hi"}`, true},
		{"session.stop", `{}`, false},
		{"session.send", `not-json`, true},
	}
	for _, tc := range cases {
		if got := shouldNotePendingClientMessage(tc.kind, tc.payload); got != tc.want {
			t.Errorf("shouldNotePendingClientMessage(%q, %s) = %v, want %v", tc.kind, tc.payload, got, tc.want)
		}
	}
}

// TestExecuteCommandSteerPassesClientMessageID proves the command's client id
// reaches the harness steer hook so adapters can correlate the native message.
func TestExecuteCommandSteerPassesClientMessageID(t *testing.T) {
	runtime := steerTestRuntime("session-1")
	got := make(chan string, 1)
	runtime.running["session-1"] = &activeRun{
		cancel: func() {},
		steer: func(_ context.Context, _ string, clientMessageID, _ string, _ []attachmentDescriptor) error {
			got <- clientMessageID
			return nil
		},
	}
	state, _, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-1", SessionId: "session-1", Kind: "session.send",
		PayloadJson: `{"text":"steer me","mode":"steer"}`, ClientMessageId: "queue-item-1",
	})
	if err != nil || state != "succeeded" {
		t.Fatalf("steer state=%s err=%v", state, err)
	}
	select {
	case clientMessageID := <-got:
		if clientMessageID != "queue-item-1" {
			t.Fatalf("steer client id = %q", clientMessageID)
		}
	default:
		t.Fatal("steer hook was not called")
	}
}
