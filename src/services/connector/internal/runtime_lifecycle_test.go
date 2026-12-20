package internal

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"
)

func newLifecycleTestRuntime(t *testing.T) (*Runtime, *Index) {
	t.Helper()
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = index.Close() })
	cfg := Config{
		StateDir: t.TempDir(), CodexHome: t.TempDir(), ClaudeHome: t.TempDir(), DSHHome: t.TempDir(),
		WorkspaceRoots: []string{t.TempDir()},
	}
	return NewRuntime(cfg, State{DeviceID: "dev-life"}, index, slog.New(slog.NewTextHandler(io.Discard, nil))), index
}

func TestRuntimeCloseCancelsDetachedCommandAndWaitsForBackgroundWork(t *testing.T) {
	runtime, _ := newLifecycleTestRuntime(t)
	entered := make(chan struct{})
	finished := make(chan struct{})
	runtime.execute = func(ctx context.Context, cmd *Command) (string, []byte, error) {
		close(entered)
		<-ctx.Done()
		close(finished)
		return "failed", nil, ctx.Err()
	}
	peer := newV2TestPeer()
	runtime.goBackground(func() {
		runtime.handleCommand(context.Background(), peer, &Command{
			CommandId: "cmd-close", SessionId: "ses-close", Kind: "session.send",
			PayloadJson: `{"text":"hi"}`, ClientMessageId: "cm-close",
		})
	})
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("command did not start")
	}
	started := time.Now()
	runtime.Close()
	select {
	case <-finished:
	default:
		t.Fatal("Close returned before the detached command observed cancellation")
	}
	if time.Since(started) > 5*time.Second {
		t.Fatalf("Close took too long: %v", time.Since(started))
	}
	// Close is idempotent and background work started afterwards is skipped.
	runtime.Close()
	ran := false
	runtime.goBackground(func() { ran = true })
	time.Sleep(20 * time.Millisecond)
	if ran {
		t.Fatal("background task started after Close")
	}
}

func TestRuntimeCloseClosesACPManager(t *testing.T) {
	runtime, _ := newLifecycleTestRuntime(t)
	adapter, _ := newFakeACPAdapter(t, "full", ACPAdapterOptions{Logger: runtime.logger})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	adapter.Probe(ctx)
	runtime.acpLoadMu.Lock()
	runtime.acpLoaded = true
	runtime.acpManager = &ACPManager{
		adapters:  []*ACPAdapter{adapter},
		byName:    map[string]*ACPAdapter{adapter.cfg.Name: adapter},
		byHarness: map[string]*ACPAdapter{adapter.harnessID(): adapter},
	}
	runtime.acpLoadMu.Unlock()
	runtime.Close()
	adapter.mu.Lock()
	closed := adapter.closed
	adapter.mu.Unlock()
	if !closed {
		t.Fatal("Runtime.Close did not close the ACP manager/adapter")
	}
}

func TestRuntimeCloseStopsBridgeSettleTimer(t *testing.T) {
	original := dshBridgePendingTimeout
	dshBridgePendingTimeout = 30 * time.Millisecond
	defer func() { dshBridgePendingTimeout = original }()
	runtime, _ := newLifecycleTestRuntime(t)
	run := &activeRun{cancel: func() {}}
	sessionID := "ses-bridge-close"
	runtime.mu.Lock()
	runtime.running[sessionID] = run
	runtime.mu.Unlock()
	if !runtime.retainBridgePendingRun(sessionID, run, 0, "", "platform-1", "native-1") {
		t.Fatal("retainBridgePendingRun failed")
	}
	runtime.Close()
	time.Sleep(60 * time.Millisecond)
	runtime.mu.Lock()
	_, retryAfterClose := runtime.running[sessionID]
	runtime.mu.Unlock()
	if retryAfterClose {
		// Close does not need to delete the map entry, but the timer must not
		// fire and rewrite the map after Close returned.
		runtime.mu.Lock()
		entry := runtime.running[sessionID]
		runtime.mu.Unlock()
		if entry != run {
			t.Fatal("bridge timer mutated running map after Close")
		}
	}
}

func TestRuntimeDetachedContextSurvivesConnectionCancelAndDiesAtClose(t *testing.T) {
	runtime, _ := newLifecycleTestRuntime(t)
	defer runtime.Close()
	connCtx, cancelConn := context.WithCancel(context.Background())
	detached, cancel := runtime.detachedContext(connCtx)
	defer cancel()
	cancelConn()
	select {
	case <-detached.Done():
		t.Fatal("detached command context died with the connection context")
	case <-time.After(20 * time.Millisecond):
	}
	runtime.Close()
	select {
	case <-detached.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("detached command context survived Runtime.Close")
	}
	_ = filepath.Separator
}
