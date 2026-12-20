package internal

import (
	"context"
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
	starts       []dshBridgeTurnRequest
	creates      []dshBridgeCreateRequest
}

func (f *fakeRuntimeBridge) Probe(context.Context, bool) dshBridgeCapabilities {
	if f.capabilities.Available || f.capabilities.Reason != "" {
		return f.capabilities
	}
	return dshBridgeCapabilities{Available: true, Send: true, Attachments: true}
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

func newDSHBridgeRuntimeForTest(t *testing.T, root string) *Runtime {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return &Runtime{
		cfg:   Config{WorkspaceRoots: []string{root}, DSHHome: filepath.Join(root, ".dsh")},
		state: State{DeviceID: "dev-1"}, logger: logger,
		running: map[string]*activeRun{}, dshBridge: nil,
	}
}

func TestRuntimeDSHBridgeResumeUsesBridgeAndStableIdentity(t *testing.T) {
	root := t.TempDir()
	runtime := newDSHBridgeRuntimeForTest(t, root)
	fake := &fakeRuntimeBridge{}
	runtime.dshBridge = fake
	session := &ParsedSession{SessionID: "sid-1", NativeSessionID: "native-1", HarnessKind: "dsh", Cwd: root}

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
	// The Bridge accepted the turn but exposes no cancel/status RPC, so the
	// run stays pending until the native session settles.
	runtime.mu.Lock()
	pending := runtime.running[session.SessionID]
	runtime.mu.Unlock()
	if pending == nil || !pending.bridgePending {
		t.Fatal("accepted bridge turn must stay pending until it settles")
	}
	// A native snapshot that advanced past the baseline and has no open turn
	// releases the pending run.
	settled := &ParsedSession{
		SessionID: session.SessionID, NativeSessionID: session.NativeSessionID,
		HarnessKind: "dsh", Cwd: root, UpdatedAtMS: 1_700_000_000_000,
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
	if pending == nil || !pending.bridgePending || pending.interruptUnsupported == "" {
		t.Fatalf("bridge create did not retain a pending non-cancellable run: %+v", pending)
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

func TestRuntimeDSHBridgeStopWhilePendingIsTruthful(t *testing.T) {
	root := t.TempDir()
	runtime := newDSHBridgeRuntimeForTest(t, root)
	fake := &fakeRuntimeBridge{}
	runtime.dshBridge = fake
	session := &ParsedSession{SessionID: "sid-stop", NativeSessionID: "native-stop", HarnessKind: "dsh", Cwd: root}
	result, err := runtime.runDSHBridgeResume(context.Background(), "cmd-send", "req-send", session, "hello", nil)
	if err != nil || result.Status != "sent" {
		t.Fatalf("resume = %+v err=%v", result, err)
	}
	state, raw, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-stop", SessionId: session.SessionID, Kind: "session.interrupt", PayloadJson: `{}`,
	})
	if state != "failed" || err == nil || commandFailureCode(err) != "unsupported_capability" {
		t.Fatalf("stop on pending bridge turn = state %q raw=%s err=%v", state, raw, err)
	}
	runtime.mu.Lock()
	run := runtime.running[session.SessionID]
	interrupted := runtime.interrupted[session.SessionID]
	runtime.mu.Unlock()
	if run == nil || interrupted {
		t.Fatalf("truthful failed stop mutated run state: run=%v interrupted=%v", run, interrupted)
	}
	// While the bridge turn is pending, another send is rejected as busy
	// instead of racing the native turn.
	_, err = runtime.runDSHBridgeResume(context.Background(), "cmd-send-2", "req-send-2", session, "second", nil)
	if err == nil || commandFailureCode(err) != "session_busy" {
		t.Fatalf("second send error = %v, want session_busy", err)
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
	runtime.Close()
}
