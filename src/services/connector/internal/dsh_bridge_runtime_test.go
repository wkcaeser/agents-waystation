package internal

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeRuntimeBridge struct {
	mu           sync.Mutex
	capabilities dshBridgeCapabilities
	stage        func(context.Context, string, []attachmentDescriptor) ([]dshBridgeAttachment, func(), error)
	start        func(context.Context, dshBridgeTurnRequest) (dshBridgeTurnResult, error)
	create       func(context.Context, dshBridgeCreateRequest) (dshBridgeTurnResult, error)
	interrupt    func(context.Context, dshBridgeInterruptRequest) error
	starts       []dshBridgeTurnRequest
	creates      []dshBridgeCreateRequest
	interrupts   []dshBridgeInterruptRequest
}

func (f *fakeRuntimeBridge) Probe(context.Context, bool) dshBridgeCapabilities {
	if f.capabilities.Available || f.capabilities.Reason != "" {
		return f.capabilities
	}
	return dshBridgeCapabilities{Available: true, Send: true, Interrupt: true, Attachments: true}
}

func (f *fakeRuntimeBridge) StageAttachments(ctx context.Context, commandID string, descriptors []attachmentDescriptor) ([]dshBridgeAttachment, func(), error) {
	if f.stage != nil {
		return f.stage(ctx, commandID, descriptors)
	}
	return nil, func() {}, nil
}

func (f *fakeRuntimeBridge) StartTurn(ctx context.Context, request dshBridgeTurnRequest) (dshBridgeTurnResult, error) {
	f.mu.Lock()
	f.starts = append(f.starts, request)
	f.mu.Unlock()
	if f.start != nil {
		return f.start(ctx, request)
	}
	return dshBridgeTurnResult{Accepted: true, PlatformSessionID: request.PlatformSessionID, NativeSessionID: request.NativeSessionID}, nil
}

func (f *fakeRuntimeBridge) CreateAndStart(ctx context.Context, request dshBridgeCreateRequest) (dshBridgeTurnResult, error) {
	f.mu.Lock()
	f.creates = append(f.creates, request)
	f.mu.Unlock()
	if f.create != nil {
		return f.create(ctx, request)
	}
	return dshBridgeTurnResult{Accepted: true, PlatformSessionID: request.PlatformSessionID,
		NativeSessionID: dshBridgeNativeSessionID("waystation:dev-1", request.PlatformSessionID)}, nil
}

func (f *fakeRuntimeBridge) Interrupt(ctx context.Context, request dshBridgeInterruptRequest) error {
	f.mu.Lock()
	f.interrupts = append(f.interrupts, request)
	interrupt := f.interrupt
	f.mu.Unlock()
	if interrupt != nil {
		return interrupt(ctx, request)
	}
	return nil
}

func newDSHBridgeRuntimeForTest(t *testing.T, root string) *Runtime {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return &Runtime{
		cfg: Config{
			WorkspaceRoots: []string{root},
			DSHHome:        filepath.Join(root, ".dsh"),
			CodexHome:      filepath.Join(root, ".codex"),
			ClaudeHome:     filepath.Join(root, ".claude"),
		},
		state: State{DeviceID: "dev-1"}, logger: logger,
		running: map[string]*activeRun{}, dshBridge: nil,
		inflight:              map[string]bool{},
		outboxPending:         map[string]struct{}{},
		outboxRetries:         map[string]outboxRetryEntry{},
		outboxBacklog:         map[string]bool{},
		pendingClientMessages: map[string][]pendingClientMessage{},
		dshProbeFn:            dshTestProbe,
		interrupted:           map[string]bool{},
		interruptTarget:       map[string]int{},
		pendingReply:          map[string]time.Time{},
		stopRequested:         map[string]stopRequest{},
		pendingCommandCancel:  map[string]context.CancelFunc{},
		scan:                  ScanResult{ByID: map[string]*ParsedSession{}},
	}
}

func TestRuntimeDSHBridgeResumeUsesBridgeAndStableIdentity(t *testing.T) {
	root := t.TempDir()
	runtime := newDSHBridgeRuntimeForTest(t, root)
	fake := &fakeRuntimeBridge{}
	runtime.dshBridge = fake
	session := &ParsedSession{SessionID: "sid-1", NativeSessionID: "native-1", HarnessKind: "dsh", Cwd: root, LatestNativeMsgID: "msg-base"}

	result, err := runtime.runDSHBridgeResume(context.Background(), "cmd-1", "req-1", session, "hello", nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != "sent" || result.Runtime != "dsh_bridge" {
		t.Fatalf("result = %+v", result)
	}
	request := fake.starts[0]
	wantPlatform := dshBridgePlatformSessionID("waystation:dev-1", "native-1")
	if request.PlatformSessionID != wantPlatform || request.NativeSessionID != "native-1" || request.ClientMessageID != "req-1" {
		t.Fatalf("start request = %+v", request)
	}
	// The Bridge accepted the turn but exposes no completion/status RPC, so the
	// run stays pending until Stop, the native session settles, or the scoped
	// timeout expires.
	runtime.mu.Lock()
	pending := runtime.running[session.SessionID]
	runtime.mu.Unlock()
	if pending == nil || !pending.bridgePending {
		t.Fatal("accepted bridge turn must stay pending until it settles")
	}
	if !pending.interruptFailClosed || pending.interrupt == nil {
		t.Fatalf("bridge run is not interruptible through interruptSession: %+v", pending)
	}
	if pending.bridgePlatformID != wantPlatform || pending.bridgeNativeID != "native-1" {
		t.Fatalf("bridge identities = %q %q, want %q native-1", pending.bridgePlatformID, pending.bridgeNativeID, wantPlatform)
	}
	// A native snapshot that advanced past the baseline and has no open turn
	// releases the pending run.
	settled := &ParsedSession{
		SessionID: session.SessionID, NativeSessionID: session.NativeSessionID,
		HarnessKind: "dsh", Cwd: root, UpdatedAtMS: 1_700_000_000_000, LatestNativeMsgID: "msg-next",
	}
	runtime.mu.Lock()
	runtime.scan = ScanResult{ByID: map[string]*ParsedSession{session.SessionID: settled}, Sessions: []*ParsedSession{settled}}
	runtime.mu.Unlock()
	runtime.reconcileBridgeRuns(runtime.scan)
	runtime.mu.Lock()
	stillPending := runtime.running[session.SessionID]
	runtime.mu.Unlock()
	if stillPending != nil {
		t.Fatal("settled native turn did not release the pending bridge run")
	}
	runtime.Close()
}

func TestRuntimeDSHBridgeResumeEnforcesOneInFlightTurnPerSession(t *testing.T) {
	root := t.TempDir()
	runtime := newDSHBridgeRuntimeForTest(t, root)
	entered := make(chan struct{})
	release := make(chan struct{})
	fake := &fakeRuntimeBridge{
		start: func(ctx context.Context, request dshBridgeTurnRequest) (dshBridgeTurnResult, error) {
			close(entered)
			select {
			case <-release:
				return dshBridgeTurnResult{Accepted: true, NativeSessionID: request.NativeSessionID}, nil
			case <-ctx.Done():
				return dshBridgeTurnResult{}, ctx.Err()
			}
		},
	}
	runtime.dshBridge = fake
	session := &ParsedSession{SessionID: "sid-1", NativeSessionID: "native-1", HarnessKind: "dsh", Cwd: root}

	done := make(chan error, 1)
	go func() {
		_, err := runtime.runDSHBridgeResume(context.Background(), "cmd-1", "req-1", session, "hello", nil)
		done <- err
	}()
	<-entered
	_, err := runtime.runDSHBridgeResume(context.Background(), "cmd-2", "req-2", session, "second", nil)
	if err == nil || commandFailureCode(err) != "session_busy" {
		t.Fatalf("second turn error = %v, want session_busy", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	runtime.Close()
}

func TestRuntimeDSHBridgeResumeInterruptReleasesAndReportsInterrupted(t *testing.T) {
	root := t.TempDir()
	runtime := newDSHBridgeRuntimeForTest(t, root)
	entered := make(chan struct{})
	fake := &fakeRuntimeBridge{
		start: func(ctx context.Context, request dshBridgeTurnRequest) (dshBridgeTurnResult, error) {
			close(entered)
			<-ctx.Done()
			return dshBridgeTurnResult{}, ctx.Err()
		},
	}
	runtime.dshBridge = fake
	session := &ParsedSession{SessionID: "sid-1", NativeSessionID: "native-1", HarnessKind: "dsh", Cwd: root}
	done := make(chan codexRunResult, 1)
	errCh := make(chan error, 1)
	go func() {
		result, err := runtime.runDSHBridgeResume(context.Background(), "cmd-1", "req-1", session, "hello", nil)
		done <- result
		errCh <- err
	}()
	<-entered
	runtime.mu.Lock()
	run := runtime.running[session.SessionID]
	runtime.mu.Unlock()
	if run == nil {
		t.Fatal("active run missing")
	}
	runtime.mu.Lock()
	run.interrupted = true
	runtime.mu.Unlock()
	run.cancel()
	select {
	case result := <-done:
		if err := <-errCh; err != nil {
			t.Fatalf("interrupt returned error: %v", err)
		}
		if result.Status != "interrupted" {
			t.Fatalf("status = %q, want interrupted", result.Status)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("interrupted bridge turn did not return")
	}
}

func TestRuntimeDSHBridgeResumeCleansStagingOnTransportFailure(t *testing.T) {
	root := t.TempDir()
	runtime := newDSHBridgeRuntimeForTest(t, root)
	cleaned := false
	fake := &fakeRuntimeBridge{
		stage: func(context.Context, string, []attachmentDescriptor) ([]dshBridgeAttachment, func(), error) {
			return []dshBridgeAttachment{{UploadID: strings.Repeat("a", 32), FileID: "file_x"}},
				func() { cleaned = true }, nil
		},
		start: func(context.Context, dshBridgeTurnRequest) (dshBridgeTurnResult, error) {
			return dshBridgeTurnResult{}, &dshBridgeRPCError{Code: "session_not_found", Message: "gone"}
		},
	}
	runtime.dshBridge = fake
	session := &ParsedSession{SessionID: "sid-1", NativeSessionID: "native-1", HarnessKind: "dsh", Cwd: root}
	_, err := runtime.runDSHBridgeResume(context.Background(), "cmd-1", "req-1", session, "hello", []attachmentDescriptor{{ID: "a"}})
	if err == nil || commandFailureCode(err) != "session_not_found" {
		t.Fatalf("error = %v, want session_not_found", err)
	}
	if !cleaned {
		t.Fatal("staging cleanup did not run after a failed turn")
	}
	if runtime.running[session.SessionID] != nil {
		t.Fatal("active run was not released after failure")
	}
}

func TestRuntimeDSHBridgeCreateComputesScannerSessionID(t *testing.T) {
	root := t.TempDir()
	runtime := newDSHBridgeRuntimeForTest(t, root)
	fake := &fakeRuntimeBridge{}
	runtime.dshBridge = fake

	result, err := runtime.runDSHBridgeCreate(context.Background(), "cmd-create", "req-create", root, "start", "", "", "workspace-write", nil)
	if err != nil {
		t.Fatal(err)
	}
	created := fake.creates[0]
	native := dshBridgeNativeSessionID("waystation:dev-1", created.PlatformSessionID)
	wantSession := SessionID("dev-1", HarnessID("dev-1", "dsh", dshSessionRoot(runtime.cfg.DSHHome)), native)
	if result.NativeSessionID != native || result.SessionID != wantSession || result.Status != "created" {
		t.Fatalf("result = %+v, want native %q session %q", result, native, wantSession)
	}
	if created.Content != "start" || created.Cwd != root || created.ClientMessageID != "req-create" {
		t.Fatalf("create request = %+v", created)
	}
	runtime.mu.Lock()
	pending := runtime.running[result.SessionID]
	runtime.mu.Unlock()
	if pending == nil || !pending.bridgePending || !pending.interruptFailClosed || pending.interrupt == nil ||
		pending.bridgePlatformID != created.PlatformSessionID || pending.bridgeNativeID != native {
		t.Fatalf("bridge create did not retain an interruptible pending run: %+v", pending)
	}
	runtime.Close()
}

func TestRuntimeDSHBridgeCreateRejectsUnsupportedSelection(t *testing.T) {
	root := t.TempDir()
	runtime := newDSHBridgeRuntimeForTest(t, root)
	runtime.dshBridge = &fakeRuntimeBridge{}
	_, err := runtime.runDSHBridgeCreate(context.Background(), "cmd", "req", root, "start", "model", "", "", nil)
	if err == nil || commandFailureCode(err) != "unsupported_capability" {
		t.Fatalf("error = %v, want unsupported_capability", err)
	}
	_, err = runtime.runDSHBridgeCreate(context.Background(), "cmd", "req", root, "start", "", "", "not-a-mode", nil)
	if err == nil || commandFailureCode(err) != "invalid_permission_mode" {
		t.Fatalf("error = %v, want invalid_permission_mode", err)
	}
}

func TestRuntimeDSHBridgeRoutingIsOptIn(t *testing.T) {
	root := t.TempDir()
	runtime := newDSHBridgeRuntimeForTest(t, root)
	// With no explicit bridge the headless path still rejects attachments as
	// before; nothing silently switches transports.
	_, err := runtime.runDSHResume(context.Background(), "cmd", "req-cmd", &ParsedSession{SessionID: "s", NativeSessionID: "n", HarnessKind: "dsh"},
		"hello", []attachmentDescriptor{{ID: "a"}})
	if err == nil || commandFailureCode(err) != "unsupported_capability" {
		t.Fatalf("headless attachment error = %v", err)
	}
	if runtime.probeDSHBridge(context.Background()).Available {
		t.Fatal("nil bridge probe advertised availability")
	}
}

func TestRuntimeDSHBridgeCreateRejectsUnexpectedNamespace(t *testing.T) {
	root := t.TempDir()
	runtime := newDSHBridgeRuntimeForTest(t, root)
	runtime.dshBridge = &fakeRuntimeBridge{
		create: func(_ context.Context, request dshBridgeCreateRequest) (dshBridgeTurnResult, error) {
			return dshBridgeTurnResult{Accepted: true, PlatformSessionID: request.PlatformSessionID, NativeSessionID: "aa_0000000000000000_" + request.PlatformSessionID}, nil
		},
	}
	_, err := runtime.runDSHBridgeCreate(context.Background(), "cmd", "req", root, "start", "", "", "", nil)
	if err == nil || commandFailureCode(err) != "dsh_bridge_protocol_error" {
		t.Fatalf("error = %v, want dsh_bridge_protocol_error", err)
	}
}

func TestRuntimeDSHBridgeInterruptStopsPendingTurn(t *testing.T) {
	root := t.TempDir()
	runtime := newDSHBridgeRuntimeForTest(t, root)
	fake := &fakeRuntimeBridge{}
	runtime.dshBridge = fake
	session := &ParsedSession{SessionID: "sid-stop", NativeSessionID: "native-stop", HarnessKind: "dsh", Cwd: root}
	result, err := runtime.runDSHBridgeResume(context.Background(), "cmd-send", "req-send", session, "hello", nil)
	if err != nil || result.Status != "sent" {
		t.Fatalf("resume = %+v err=%v", result, err)
	}
	runtime.mu.Lock()
	run := runtime.running[session.SessionID]
	runtime.pendingReply[session.SessionID] = time.Now()
	runtime.mu.Unlock()
	if run == nil {
		t.Fatal("accepted bridge turn has no active run")
	}
	state, raw, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-stop", SessionId: session.SessionID, Kind: "session.interrupt", PayloadJson: `{}`,
	})
	if state != "succeeded" || err != nil || string(raw) != `{"status":"interrupted"}` {
		t.Fatalf("stop on pending bridge turn = state %q raw=%s err=%v", state, raw, err)
	}
	wantPlatform := dshBridgePlatformSessionID("waystation:dev-1", "native-stop")
	fake.mu.Lock()
	interrupts := append([]dshBridgeInterruptRequest(nil), fake.interrupts...)
	fake.mu.Unlock()
	if len(interrupts) != 1 {
		t.Fatalf("bridge interrupt calls = %+v, want 1", interrupts)
	}
	if interrupts[0].PlatformSessionID != wantPlatform || interrupts[0].NativeSessionID != "native-stop" {
		t.Fatalf("interrupt request = %+v, want platform %q native native-stop", interrupts[0], wantPlatform)
	}
	runtime.mu.Lock()
	pending := runtime.running[session.SessionID]
	interrupted := runtime.interrupted[session.SessionID]
	_, pendingReply := runtime.pendingReply[session.SessionID]
	_, stopRequested := runtime.stopRequested[session.SessionID]
	runtime.mu.Unlock()
	if pending != nil {
		t.Fatalf("successful interrupt left the pending bridge run behind: %+v", pending)
	}
	if !interrupted || pendingReply || !stopRequested {
		t.Fatalf("successful interrupt bookkeeping: interrupted=%v pendingReply=%v stopRequested=%v",
			interrupted, pendingReply, stopRequested)
	}
	runtime.mu.Lock()
	timerCleared := run.bridgeTimer == nil
	runInterrupted := run.interrupted
	runtime.mu.Unlock()
	if !timerCleared || !runInterrupted {
		t.Fatalf("successful interrupt run state: timerCleared=%v runInterrupted=%v", timerCleared, runInterrupted)
	}
	// The successful stop releases the session: a new bridge turn is accepted.
	if _, err := runtime.runDSHBridgeResume(context.Background(), "cmd-send-2", "req-send-2", session, "second", nil); err != nil {
		t.Fatalf("send after interrupt = %v, want accepted", err)
	}
	runtime.Close()
}

func TestRuntimeDSHBridgeInterruptDoesNotPreCancelLaterSendCommand(t *testing.T) {
	root := t.TempDir()
	runtime := newDSHBridgeRuntimeForTest(t, root)
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime.index = index
	fake := &fakeRuntimeBridge{}
	runtime.dshBridge = fake
	session := &ParsedSession{SessionID: "sid-stop-then-send", NativeSessionID: "native-stop-then-send", HarnessKind: "dsh", Cwd: root}
	if _, err := runtime.runDSHBridgeResume(context.Background(), "cmd-send", "req-send", session, "hello", nil); err != nil {
		t.Fatal(err)
	}
	runtime.mu.Lock()
	runtime.pendingReply[session.SessionID] = time.Now()
	runtime.mu.Unlock()
	// Stop is received before the independent send command.
	stopCmd := &Command{CommandId: "cmd-bridge-stop", SessionId: session.SessionID, Kind: "session.interrupt", PayloadJson: `{}`}
	state, _, err := runtime.executeCommand(context.WithValue(context.Background(), commandSequenceKey{}, int64(2)), stopCmd)
	if state != "succeeded" || err != nil {
		t.Fatalf("bridge stop = %q err=%v", state, err)
	}
	observed := make(chan error, 1)
	runtime.execute = func(ctx context.Context, _ *Command) (string, []byte, error) {
		observed <- ctx.Err()
		return "failed", nil, nil
	}
	sendCmd := &Command{CommandId: "cmd-after-bridge-stop", SessionId: session.SessionID, Kind: "session.send", PayloadJson: `{"text":"next"}`}
	runtime.handleCommandSeq(context.Background(), nil, sendCmd, 3)
	if err := <-observed; err != nil {
		t.Fatalf("later send after bridge Stop was pre-cancelled: %v", err)
	}
	runtime.Close()
}

func TestRuntimeDSHBridgeInterruptFailureKeepsPendingRun(t *testing.T) {
	root := t.TempDir()
	runtime := newDSHBridgeRuntimeForTest(t, root)
	fake := &fakeRuntimeBridge{
		interrupt: func(context.Context, dshBridgeInterruptRequest) error {
			return &dshBridgeRPCError{Code: "dsh_bridge_unavailable", Message: "bridge down", Retryable: true}
		},
	}
	runtime.dshBridge = fake
	session := &ParsedSession{SessionID: "sid-fail", NativeSessionID: "native-fail", HarnessKind: "dsh", Cwd: root}
	result, err := runtime.runDSHBridgeResume(context.Background(), "cmd-send", "req-send", session, "hello", nil)
	if err != nil || result.Status != "sent" {
		t.Fatalf("resume = %+v err=%v", result, err)
	}
	runtime.mu.Lock()
	run := runtime.running[session.SessionID]
	runtime.pendingReply[session.SessionID] = time.Now()
	runtime.mu.Unlock()
	if run == nil {
		t.Fatal("accepted bridge turn has no active run")
	}
	state, raw, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-stop", SessionId: session.SessionID, Kind: "session.interrupt", PayloadJson: `{}`,
	})
	if state != "failed" || raw != nil || err == nil || commandFailureCode(err) != "dsh_bridge_unavailable" {
		t.Fatalf("failed bridge interrupt = state %q raw=%s err=%v", state, raw, err)
	}
	var commandErr *commandError
	if !errors.As(err, &commandErr) {
		t.Fatalf("failed bridge interrupt error type = %T, want *commandError", err)
	}
	runtime.mu.Lock()
	pending := runtime.running[session.SessionID]
	interrupted := runtime.interrupted[session.SessionID]
	_, pendingReply := runtime.pendingReply[session.SessionID]
	_, stopRequested := runtime.stopRequested[session.SessionID]
	runInterrupted := run.interrupted
	timerArmed := run.bridgeTimer != nil
	runtime.mu.Unlock()
	if pending != run || !pending.bridgePending || !timerArmed {
		t.Fatalf("failed bridge interrupt mutated the pending run/timer: run=%+v timer=%v", pending, timerArmed)
	}
	if interrupted || runInterrupted || !pendingReply || stopRequested {
		t.Fatalf("failed bridge interrupt mutated stop markers: interrupted=%v runInterrupted=%v pendingReply=%v stopRequested=%v",
			interrupted, runInterrupted, pendingReply, stopRequested)
	}
	// While the bridge turn is still pending, another send is rejected as busy
	// instead of racing the native turn.
	if _, err := runtime.runDSHBridgeResume(context.Background(), "cmd-send-2", "req-send-2", session, "second", nil); err == nil || commandFailureCode(err) != "session_busy" {
		t.Fatalf("second send error = %v, want session_busy", err)
	}
	// A retry of Stop succeeds once the bridge recovers; the pending run and
	// timer were left intact for exactly this.
	fake.mu.Lock()
	fake.interrupt = nil
	fake.mu.Unlock()
	state, raw, err = runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-stop-2", SessionId: session.SessionID, Kind: "session.interrupt", PayloadJson: `{}`,
	})
	if state != "succeeded" || err != nil || string(raw) != `{"status":"interrupted"}` {
		t.Fatalf("retried bridge interrupt = state %q raw=%s err=%v", state, raw, err)
	}
	runtime.mu.Lock()
	pending = runtime.running[session.SessionID]
	runtime.mu.Unlock()
	if pending != nil {
		t.Fatalf("successful retry left the pending bridge run behind: %+v", pending)
	}
	runtime.Close()
}

func TestRuntimeDSHBridgeInterruptFailurePreservesMappedCodes(t *testing.T) {
	for _, code := range []string{"unsupported_capability", "session_not_found", "dsh_bridge_timeout"} {
		t.Run(code, func(t *testing.T) {
			root := t.TempDir()
			runtime := newDSHBridgeRuntimeForTest(t, root)
			fake := &fakeRuntimeBridge{
				interrupt: func(context.Context, dshBridgeInterruptRequest) error {
					return &dshBridgeRPCError{Code: code, Message: "rpc failed", Retryable: true}
				},
			}
			runtime.dshBridge = fake
			session := &ParsedSession{SessionID: "sid-code", NativeSessionID: "native-code", HarnessKind: "dsh", Cwd: root}
			if _, err := runtime.runDSHBridgeResume(context.Background(), "cmd-send", "req-send", session, "hello", nil); err != nil {
				t.Fatal(err)
			}
			state, raw, err := runtime.executeCommand(context.Background(), &Command{
				CommandId: "cmd-stop", SessionId: session.SessionID, Kind: "session.interrupt", PayloadJson: `{}`,
			})
			if state != "failed" || raw != nil || commandFailureCode(err) != code {
				t.Fatalf("stop = state %q raw=%s err=%v, want failed code %s", state, raw, err, code)
			}
			runtime.mu.Lock()
			pending := runtime.running[session.SessionID]
			runtime.mu.Unlock()
			if pending == nil || !pending.bridgePending {
				t.Fatal("failed bridge interrupt did not keep the pending run")
			}
			runtime.Close()
		})
	}
}

func TestRuntimeDSHBridgeCreateInterruptWorksWithoutScanEntry(t *testing.T) {
	root := t.TempDir()
	runtime := newDSHBridgeRuntimeForTest(t, root)
	fake := &fakeRuntimeBridge{}
	runtime.dshBridge = fake
	result, err := runtime.runDSHBridgeCreate(context.Background(), "cmd-create", "req-create", root, "start", "", "", "workspace-write", nil)
	if err != nil {
		t.Fatal(err)
	}
	runtime.mu.Lock()
	_, inScan := runtime.scan.ByID[result.SessionID]
	runtime.mu.Unlock()
	if inScan {
		t.Fatal("test setup: freshly created bridge session unexpectedly in the scan")
	}
	state, raw, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-stop", SessionId: result.SessionID, Kind: "session.interrupt", PayloadJson: `{}`,
	})
	if state != "succeeded" || err != nil || string(raw) != `{"status":"interrupted"}` {
		t.Fatalf("stop after create = state %q raw=%s err=%v", state, raw, err)
	}
	created := fake.creates[0]
	fake.mu.Lock()
	interrupts := append([]dshBridgeInterruptRequest(nil), fake.interrupts...)
	fake.mu.Unlock()
	if len(interrupts) != 1 || interrupts[0].PlatformSessionID != created.PlatformSessionID ||
		interrupts[0].NativeSessionID != result.NativeSessionID {
		t.Fatalf("interrupt requests = %+v, want platform %q native %q", interrupts, created.PlatformSessionID, result.NativeSessionID)
	}
	runtime.mu.Lock()
	pending := runtime.running[result.SessionID]
	interrupted := runtime.interrupted[result.SessionID]
	runtime.mu.Unlock()
	if pending != nil || !interrupted {
		t.Fatalf("stop after create bookkeeping: run=%+v interrupted=%v", pending, interrupted)
	}
	runtime.Close()
}

func TestRuntimeDSHBridgeStopAfterSettledTurnReportsAlreadyStopped(t *testing.T) {
	root := t.TempDir()
	runtime := newDSHBridgeRuntimeForTest(t, root)
	fake := &fakeRuntimeBridge{}
	runtime.dshBridge = fake
	session := &ParsedSession{SessionID: "sid-settled", NativeSessionID: "native-settled", HarnessKind: "dsh", Cwd: root, LatestNativeMsgID: "msg-base"}
	if _, err := runtime.runDSHBridgeResume(context.Background(), "cmd-send", "req-send", session, "hello", nil); err != nil {
		t.Fatal(err)
	}
	settled := &ParsedSession{
		SessionID: session.SessionID, NativeSessionID: session.NativeSessionID,
		HarnessKind: "dsh", Cwd: root, UpdatedAtMS: 1_700_000_000_000, LatestNativeMsgID: "msg-next",
	}
	runtime.mu.Lock()
	runtime.scan = ScanResult{ByID: map[string]*ParsedSession{session.SessionID: settled}, Sessions: []*ParsedSession{settled}}
	runtime.mu.Unlock()
	runtime.reconcileBridgeRuns(runtime.scan)
	runtime.mu.Lock()
	pending := runtime.running[session.SessionID]
	runtime.mu.Unlock()
	if pending != nil {
		t.Fatal("test setup: settled bridge turn still pending")
	}
	state, raw, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-stop", SessionId: session.SessionID, Kind: "session.interrupt", PayloadJson: `{}`,
	})
	if state != "succeeded" || err != nil || !strings.Contains(string(raw), "already_stopped") {
		t.Fatalf("stop after settled bridge turn = state %q raw=%s err=%v", state, raw, err)
	}
	fake.mu.Lock()
	interrupts := len(fake.interrupts)
	fake.mu.Unlock()
	if interrupts != 0 {
		t.Fatalf("settled bridge turn still called interruptSession: %d", interrupts)
	}
	runtime.Close()
}

func TestRuntimeDSHBridgePendingRunReleasesOnTimeout(t *testing.T) {
	original := dshBridgePendingTimeout
	dshBridgePendingTimeout = 20 * time.Millisecond
	defer func() { dshBridgePendingTimeout = original }()
	root := t.TempDir()
	runtime := newDSHBridgeRuntimeForTest(t, root)
	runtime.dshBridge = &fakeRuntimeBridge{}
	session := &ParsedSession{SessionID: "sid-timeout", NativeSessionID: "native-timeout", HarnessKind: "dsh", Cwd: root}
	if _, err := runtime.runDSHBridgeResume(context.Background(), "cmd", "req", session, "hello", nil); err != nil {
		t.Fatal(err)
	}
	runtime.mu.Lock()
	runtime.pendingReply[session.SessionID] = time.Now()
	runtime.mu.Unlock()
	deadline := time.Now().Add(2 * time.Second)
	for {
		runtime.mu.Lock()
		run := runtime.running[session.SessionID]
		runtime.mu.Unlock()
		if run == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pending bridge run was not released by the scoped timeout")
		}
		time.Sleep(10 * time.Millisecond)
	}
	runtime.mu.Lock()
	_, replyPending := runtime.pendingReply[session.SessionID]
	runtime.mu.Unlock()
	if replyPending {
		t.Fatal("bridge timeout left pendingReply armed, keeping the turn open")
	}
	runtime.Close()
}

func TestRuntimeDSHBridgeSettlementRequiresNativeProgress(t *testing.T) {
	root := t.TempDir()
	runtime := newDSHBridgeRuntimeForTest(t, root)
	runtime.dshBridge = &fakeRuntimeBridge{}
	session := &ParsedSession{
		SessionID: "sid-progress", NativeSessionID: "native-progress", HarnessKind: "dsh",
		Cwd: root, UpdatedAtMS: 100, LatestNativeMsgID: "msg-base",
	}
	if _, err := runtime.runDSHBridgeResume(context.Background(), "cmd", "req", session, "hello", nil); err != nil {
		t.Fatal(err)
	}
	runtime.mu.Lock()
	runtime.pendingReply[session.SessionID] = time.Now()
	runtime.mu.Unlock()

	// A metadata-only mtime change must not release the turn.
	metadataOnly := &ParsedSession{
		SessionID: session.SessionID, NativeSessionID: session.NativeSessionID, HarnessKind: "dsh",
		Cwd: root, UpdatedAtMS: 200, LatestNativeMsgID: "msg-base",
	}
	runtime.reconcileBridgeRuns(ScanResult{ByID: map[string]*ParsedSession{session.SessionID: metadataOnly}})
	runtime.mu.Lock()
	run := runtime.running[session.SessionID]
	runtime.mu.Unlock()
	if run == nil {
		t.Fatal("metadata-only native update released the bridge turn")
	}

	// The turn is open in a later snapshot.
	open := &ParsedSession{
		SessionID: session.SessionID, NativeSessionID: session.NativeSessionID, HarnessKind: "dsh",
		Cwd: root, UpdatedAtMS: 300, LatestNativeMsgID: "msg-next", NativeTurnOpen: true,
	}
	runtime.reconcileBridgeRuns(ScanResult{ByID: map[string]*ParsedSession{session.SessionID: open}})
	runtime.mu.Lock()
	run = runtime.running[session.SessionID]
	runtime.mu.Unlock()
	if run == nil || !run.bridgeOpenSeen {
		t.Fatalf("open native turn did not pin the bridge run: %+v", run)
	}

	settled := &ParsedSession{
		SessionID: session.SessionID, NativeSessionID: session.NativeSessionID, HarnessKind: "dsh",
		Cwd: root, UpdatedAtMS: 400, LatestNativeMsgID: "msg-next",
	}
	runtime.reconcileBridgeRuns(ScanResult{ByID: map[string]*ParsedSession{session.SessionID: settled}})
	runtime.mu.Lock()
	run = runtime.running[session.SessionID]
	_, replyPending := runtime.pendingReply[session.SessionID]
	runtime.mu.Unlock()
	if run != nil {
		t.Fatal("closed native turn did not release the bridge run")
	}
	if replyPending {
		t.Fatal("bridge settlement left pendingReply armed")
	}
	runtime.Close()
}

func TestRuntimeDSHBridgePendingRunRestoredAfterRestartCanStop(t *testing.T) {
	root := t.TempDir()
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	session := &ParsedSession{
		SessionID: "sid-restart", NativeSessionID: "native-restart", HarnessKind: "dsh",
		Cwd: root, LatestNativeMsgID: "msg-base",
	}
	first := newDSHBridgeRuntimeForTest(t, root)
	first.index = index
	first.dshBridge = &fakeRuntimeBridge{}
	if _, err := first.runDSHBridgeResume(context.Background(), "cmd", "req", session, "hello", nil); err != nil {
		t.Fatal(err)
	}
	first.mu.Lock()
	run := first.running[session.SessionID]
	first.mu.Unlock()
	if run == nil {
		t.Fatal("bridge run was not retained")
	}
	preservedRun := run
	// Simulate a process restart: the in-memory map is gone, but the durable
	// pending run remains in SQLite.
	preservedRun.bridgeTimer.Stop()
	first.Close()

	restarted := newDSHBridgeRuntimeForTest(t, root)
	restarted.index = index
	fake := &fakeRuntimeBridge{}
	restarted.dshBridge = fake
	restarted.restoreBridgePendingRuns()
	restarted.mu.Lock()
	restored := restarted.running[session.SessionID]
	restarted.mu.Unlock()
	if restored == nil || !restored.bridgePending || restored.bridgePlatformID == "" || restored.bridgeNativeID != "native-restart" {
		t.Fatalf("restored bridge run = %+v", restored)
	}
	state, raw, err := restarted.executeCommand(context.Background(), &Command{
		CommandId: "cmd-restart-stop", SessionId: session.SessionID, Kind: "session.interrupt", PayloadJson: `{}`,
	})
	if state != "succeeded" || err != nil || !strings.Contains(string(raw), "interrupted") {
		t.Fatalf("stop after restart = state %q raw=%s err=%v", state, raw, err)
	}
	fake.mu.Lock()
	calls := append([]dshBridgeInterruptRequest(nil), fake.interrupts...)
	fake.mu.Unlock()
	if len(calls) != 1 || calls[0].NativeSessionID != "native-restart" || calls[0].PlatformSessionID == "" {
		t.Fatalf("interrupt calls after restart = %+v", calls)
	}
	records, err := index.LoadBridgePendingRuns()
	if err != nil || len(records) != 0 {
		t.Fatalf("pending bridge records after stop = %+v err=%v", records, err)
	}
	restarted.Close()
}

func TestRuntimeDSHBridgeStopCancelsEarlierQueuedSend(t *testing.T) {
	root := t.TempDir()
	runtime := newDSHBridgeRuntimeForTest(t, root)
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime.index = index
	runtime.dshBridge = &fakeRuntimeBridge{}
	session := &ParsedSession{SessionID: "sid-stop-earlier", NativeSessionID: "native-stop-earlier", HarnessKind: "dsh", Cwd: root}
	if _, err := runtime.runDSHBridgeResume(context.Background(), "cmd-send", "req-send", session, "hello", nil); err != nil {
		t.Fatal(err)
	}
	stopCtx := context.WithValue(context.Background(), commandSequenceKey{}, int64(2))
	if state, _, err := runtime.executeCommand(stopCtx, &Command{
		CommandId: "cmd-stop-earlier", SessionId: session.SessionID, Kind: "session.interrupt", PayloadJson: `{}`,
	}); state != "succeeded" || err != nil {
		t.Fatalf("stop = %q err=%v", state, err)
	}
	observed := make(chan error, 1)
	runtime.execute = func(ctx context.Context, _ *Command) (string, []byte, error) {
		observed <- ctx.Err()
		return "failed", nil, nil
	}
	send := &Command{CommandId: "cmd-before-stop", SessionId: session.SessionID, Kind: "session.send", PayloadJson: `{"text":"earlier"}`}
	runtime.handleCommandSeq(context.Background(), nil, send, 1)
	if err := <-observed; !errors.Is(err, context.Canceled) {
		t.Fatalf("send received before Stop ctx error = %v, want context.Canceled", err)
	}
	runtime.Close()
}

func TestRuntimeDSHBridgeResumeRefreshesBaselineBeforeStart(t *testing.T) {
	root := t.TempDir()
	runtime := newDSHBridgeRuntimeForTest(t, root)
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime.index = index
	runtime.dshBridge = &fakeRuntimeBridge{}
	stale := &ParsedSession{
		SessionID: "sid-stale", NativeSessionID: "native-stale", HarnessKind: "dsh",
		Cwd: root, UpdatedAtMS: 100, LatestNativeMsgID: "old-progress",
	}
	fresh := &ParsedSession{
		SessionID: "sid-stale", NativeSessionID: "native-stale", HarnessKind: "dsh",
		Cwd: root, UpdatedAtMS: 200, LatestNativeMsgID: "pre-existing-progress",
	}
	runtime.bridgeBaselineRefresh = func(context.Context, *ParsedSession) *ParsedSession { return fresh }
	if _, err := runtime.runDSHBridgeResume(context.Background(), "cmd-send", "req-send", stale, "hello", nil); err != nil {
		t.Fatal(err)
	}
	runtime.mu.Lock()
	run := runtime.running[stale.SessionID]
	runtime.mu.Unlock()
	if run == nil || run.bridgeBaselineMS != 200 || run.bridgeBaselineMsgID != "pre-existing-progress" {
		t.Fatalf("bridge baseline = %+v", run)
	}
	records, err := index.LoadBridgePendingRuns()
	if err != nil || len(records) != 1 || records[0].BaselineUpdatedAtMS != 200 || records[0].BaselineNativeMsgID != "pre-existing-progress" {
		t.Fatalf("persisted baseline = %+v err=%v", records, err)
	}
	// A scan showing the pre-existing progress must not settle the new turn.
	progress := &ParsedSession{
		SessionID: stale.SessionID, NativeSessionID: stale.NativeSessionID, HarnessKind: "dsh",
		Cwd: root, UpdatedAtMS: 200, LatestNativeMsgID: "pre-existing-progress",
	}
	runtime.reconcileBridgeRuns(ScanResult{ByID: map[string]*ParsedSession{stale.SessionID: progress}})
	runtime.mu.Lock()
	stillPending := runtime.running[stale.SessionID]
	runtime.mu.Unlock()
	if stillPending == nil {
		t.Fatal("stale baseline released the bridge turn before its own progress")
	}
	runtime.Close()
}

func TestRuntimeDSHBridgeStopDuringStartTurnInterruptsAcceptedTurn(t *testing.T) {
	root := t.TempDir()
	runtime := newDSHBridgeRuntimeForTest(t, root)
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime.index = index
	started := make(chan struct{})
	release := make(chan struct{})
	fake := &fakeRuntimeBridge{
		start: func(_ context.Context, request dshBridgeTurnRequest) (dshBridgeTurnResult, error) {
			close(started)
			<-release
			return dshBridgeTurnResult{Accepted: true, NativeSessionID: request.NativeSessionID}, nil
		},
	}
	runtime.dshBridge = fake
	session := &ParsedSession{
		SessionID: "sid-stop-during-start", NativeSessionID: "native-stop-during-start",
		HarnessKind: "dsh", Cwd: root,
	}
	sendDone := make(chan error, 1)
	go func() {
		_, runErr := runtime.runDSHBridgeResume(context.Background(), "cmd-send", "req-send", session, "hello", nil)
		sendDone <- runErr
	}()
	<-started
	type stopResult struct {
		state string
		err   error
	}
	stopDone := make(chan stopResult, 1)
	go func() {
		state, _, stopErr := runtime.executeCommand(context.Background(), &Command{
			CommandId: "cmd-stop-during-start", SessionId: session.SessionID, Kind: "session.interrupt", PayloadJson: `{}`,
		})
		stopDone <- stopResult{state: state, err: stopErr}
	}()
	select {
	case result := <-stopDone:
		close(release)
		t.Fatalf("Stop reported %q before StartTurn completed", result.state)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if err := <-sendDone; err != nil {
		t.Fatalf("send after release: %v", err)
	}
	select {
	case result := <-stopDone:
		if result.state != "succeeded" || result.err != nil {
			t.Fatalf("Stop result = %q err=%v", result.state, result.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Stop did not complete after StartTurn was accepted")
	}
	fake.mu.Lock()
	interrupts := append([]dshBridgeInterruptRequest(nil), fake.interrupts...)
	fake.mu.Unlock()
	if len(interrupts) != 1 || interrupts[0].NativeSessionID != session.NativeSessionID {
		t.Fatalf("interruptSession calls = %+v, want one for accepted turn", interrupts)
	}
	runtime.mu.Lock()
	pending := runtime.running[session.SessionID]
	runtime.mu.Unlock()
	if pending != nil {
		t.Fatalf("accepted bridge run survived Stop: %+v", pending)
	}
	runtime.Close()
}

func TestRuntimeDSHBridgeStopDuringStagingAbortsBeforeStart(t *testing.T) {
	root := t.TempDir()
	runtime := newDSHBridgeRuntimeForTest(t, root)
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime.index = index
	stagingStarted := make(chan struct{})
	releaseStaging := make(chan struct{})
	fake := &fakeRuntimeBridge{
		stage: func(context.Context, string, []attachmentDescriptor) ([]dshBridgeAttachment, func(), error) {
			close(stagingStarted)
			<-releaseStaging
			return nil, func() {}, nil
		},
	}
	runtime.dshBridge = fake
	session := &ParsedSession{
		SessionID: "sid-stop-staging", NativeSessionID: "native-stop-staging",
		HarnessKind: "dsh", Cwd: root,
	}
	type sendResult struct {
		result codexRunResult
		err    error
	}
	sendDone := make(chan sendResult, 1)
	go func() {
		result, runErr := runtime.runDSHBridgeResume(context.Background(), "cmd-send", "req-send", session, "hello", nil)
		sendDone <- sendResult{result: result, err: runErr}
	}()
	<-stagingStarted
	stopDone := make(chan struct {
		state string
		err   error
	}, 1)
	go func() {
		state, _, stopErr := runtime.executeCommand(context.Background(), &Command{
			CommandId: "cmd-stop-staging", SessionId: session.SessionID, Kind: "session.interrupt", PayloadJson: `{}`,
		})
		stopDone <- struct {
			state string
			err   error
		}{state: state, err: stopErr}
	}()
	select {
	case stop := <-stopDone:
		if stop.state != "succeeded" || stop.err != nil {
			close(releaseStaging)
			t.Fatalf("Stop during staging = %q err=%v", stop.state, stop.err)
		}
	case <-time.After(2 * time.Second):
		close(releaseStaging)
		t.Fatal("Stop blocked on slow staging instead of cancelling the pending send")
	}
	close(releaseStaging)
	select {
	case send := <-sendDone:
		if send.err != nil {
			t.Fatalf("send after cancelled staging = %v", send.err)
		}
		if send.result.Status != "interrupted" {
			t.Fatalf("send status after cancelled staging = %q, want interrupted", send.result.Status)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("send did not return after staging completed")
	}
	fake.mu.Lock()
	starts := len(fake.starts)
	interrupts := len(fake.interrupts)
	fake.mu.Unlock()
	if starts != 0 {
		t.Fatalf("StartTurn called %d times after pre-start Stop, want 0", starts)
	}
	if interrupts != 0 {
		t.Fatalf("interruptSession called %d times for unstarted turn, want 0", interrupts)
	}
	runtime.mu.Lock()
	pending := runtime.running[session.SessionID]
	runtime.mu.Unlock()
	if pending != nil {
		t.Fatalf("cancelled staging turn left a pending run: %+v", pending)
	}
	runtime.Close()
}
