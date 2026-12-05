package internal

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func faultLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newFaultRuntime(t *testing.T, serverURL string) (*Runtime, *Index) {
	t.Helper()
	t.Setenv("PATH", t.TempDir())
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = index.Close() })
	runtime := NewRuntime(Config{
		ServerURL: serverURL, IntervalSec: 1,
		CodexHome: t.TempDir(), ClaudeHome: t.TempDir(), DSHHome: t.TempDir(),
		WorkspaceRoots: []string{t.TempDir()},
	}, State{DeviceID: "dev-1", Token: "token", Hostname: "fault-test", HostKind: "server"}, index, faultLogger())
	runtime.networkWatcher = func(context.Context) <-chan struct{} { return make(chan struct{}) }
	runtime.reconnect = reconnectPolicy{base: 10 * time.Millisecond, max: 40 * time.Millisecond, jitter: func(d time.Duration) time.Duration { return d }}
	return runtime, index
}

func TestReconnectPolicyExponentialCappedWithJitter(t *testing.T) {
	identity := reconnectPolicy{base: time.Second, max: 30 * time.Second, jitter: func(d time.Duration) time.Duration { return d }}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second, 30 * time.Second}
	for attempt, expected := range want {
		if got := identity.delay(attempt + 1); got != expected {
			t.Fatalf("attempt %d delay = %s, want %s", attempt+1, got, expected)
		}
	}
	if got := identity.delay(1000); got != 30*time.Second {
		t.Fatalf("high attempt delay = %s, want 30s", got)
	}

	full := defaultReconnectPolicy()
	for attempt := 1; attempt <= 10; attempt++ {
		cap := identity.delay(attempt)
		got := full.delay(attempt)
		if got < 0 || got > cap {
			t.Fatalf("jittered attempt %d delay = %s, want [0,%s]", attempt, got, cap)
		}
	}
}

func TestRunReconnectsWithExponentialBackoffAndSingleConnection(t *testing.T) {
	var active, maxActive atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		current := active.Add(1)
		for {
			previous := maxActive.Load()
			if current <= previous || maxActive.CompareAndSwap(previous, current) {
				break
			}
		}
		defer active.Add(-1)
		_ = ws.Close(websocket.StatusNormalClosure, "drop")
	}))
	defer server.Close()
	runtime, _ := newFaultRuntime(t, server.URL)
	delays := make(chan time.Duration, 10)
	runtime.reconnectObserver = func(delay time.Duration) { delays <- delay }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runtime.Run(ctx) }()
	var got []time.Duration
	for len(got) < 5 {
		select {
		case delay := <-delays:
			got = append(got, delay)
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d reconnect delays observed: %v", len(got), got)
		}
	}
	want := []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond, 40 * time.Millisecond, 40 * time.Millisecond}
	if len(got) != len(want) {
		t.Fatalf("delays = %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("delays[%d] = %s, want %s (all %v)", i, got[i], want[i], got)
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("run returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("connector run did not stop")
	}
	if maxActive.Load() > 1 {
		t.Fatalf("concurrent connections = %d, want <= 1", maxActive.Load())
	}
}

func TestRunReconnectsAfterServerRefusal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	runtime, _ := newFaultRuntime(t, server.URL)
	delays := make(chan time.Duration, 10)
	runtime.reconnectObserver = func(delay time.Duration) { delays <- delay }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runtime.Run(ctx) }()
	var got []time.Duration
	for len(got) < 3 {
		select {
		case delay := <-delays:
			got = append(got, delay)
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d reconnect delays observed: %v", len(got), got)
		}
	}
	if got[0] != 10*time.Millisecond || got[1] != 20*time.Millisecond || got[2] != 40*time.Millisecond {
		t.Fatalf("delays = %v", got)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("connector run did not stop")
	}
}

func TestNetworkChangeClosesPeerAndReconnectsImmediately(t *testing.T) {
	connections := make(chan struct{}, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, Subprotocols: []string{SubprotocolV2}})
		if err != nil {
			return
		}
		defer ws.Close(websocket.StatusNormalClosure, "test")
		connections <- struct{}{}
		for {
			if _, _, err := ws.Read(r.Context()); err != nil {
				return
			}
		}
	}))
	defer server.Close()
	runtime, _ := newFaultRuntime(t, server.URL)
	runtime.reconnect = reconnectPolicy{base: time.Second, max: time.Second, jitter: func(d time.Duration) time.Duration { return d }}
	networkChanges := make(chan struct{}, 1)
	runtime.networkWatcher = func(context.Context) <-chan struct{} { return networkChanges }
	delays := make(chan time.Duration, 10)
	runtime.reconnectObserver = func(delay time.Duration) { delays <- delay }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runtime.Run(ctx) }()

	select {
	case <-connections:
	case <-time.After(5 * time.Second):
		t.Fatal("first connection did not arrive")
	}
	var firstPeer *wsPeer
	deadline := time.Now().Add(2 * time.Second)
	for firstPeer == nil && time.Now().Before(deadline) {
		runtime.mu.Lock()
		firstPeer = runtime.peer
		runtime.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	if firstPeer == nil {
		t.Fatal("runtime did not expose the first peer")
	}
	networkChanges <- struct{}{}
	select {
	case <-connections:
	case <-time.After(1 * time.Second):
		t.Fatal("network change did not reconnect immediately")
	}
	select {
	case delay := <-delays:
		t.Fatalf("network change slept for %s instead of reconnecting immediately", delay)
	default:
	}
	select {
	case <-firstPeer.done:
	case <-time.After(2 * time.Second):
		t.Fatal("old peer did not close on network change")
	}
	var secondPeer *wsPeer
	deadline = time.Now().Add(2 * time.Second)
	for (secondPeer == nil || secondPeer == firstPeer) && time.Now().Before(deadline) {
		runtime.mu.Lock()
		secondPeer = runtime.peer
		runtime.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	if secondPeer == nil || secondPeer == firstPeer {
		t.Fatalf("peer after network change = %p, first = %p", secondPeer, firstPeer)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("connector run did not stop")
	}
}

func faultFrame(kind string, batchID string) *waystationv2.ConnectorFrame {
	switch kind {
	case "harnesses":
		return &waystationv2.ConnectorFrame{BatchId: batchID, Body: &waystationv2.ConnectorFrame_Harnesses{Harnesses: &waystationv2.HarnessSnapshot{}}}
	case "sessions":
		return &waystationv2.ConnectorFrame{BatchId: batchID, Body: &waystationv2.ConnectorFrame_Sessions{Sessions: &waystationv2.SessionSnapshot{}}}
	case "event_batch":
		return &waystationv2.ConnectorFrame{BatchId: batchID, Body: &waystationv2.ConnectorFrame_Events{Events: &waystationv2.EventBatch{SessionId: "s1", Final: true}}}
	default:
		return &waystationv2.ConnectorFrame{BatchId: batchID, Body: &waystationv2.ConnectorFrame_CommandResult{CommandResult: &waystationv2.CommandResultFrame{CommandId: "c1", State: "succeeded"}}}
	}
}

func TestOutboxReplaySurvivesReopenAndOnlyAcceptedAckDeletes(t *testing.T) {
	stateDir := t.TempDir()
	index, err := OpenIndex(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	kinds := []string{"harnesses", "sessions", "event_batch", "command_result"}
	wantIDs := []string{"out-harness", "out-sessions", "out-events", "out-result"}
	for i, kind := range kinds {
		frame := faultFrame(kind, wantIDs[i])
		payload, err := proto.Marshal(frame)
		if err != nil {
			t.Fatal(err)
		}
		if err := index.EnqueueOutbox(OutboxRecord{ID: frame.GetBatchId(), Kind: kind, SessionID: "s1", Payload: payload, CreatedAtMS: nowMS()}); err != nil {
			t.Fatal(err)
		}
	}
	runtime := NewRuntime(Config{}, State{}, index, faultLogger())
	received := make(chan *waystationv2.ConnectorFrame, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, Subprotocols: []string{SubprotocolV2}})
		if err != nil {
			return
		}
		defer ws.Close(websocket.StatusNormalClosure, "done")
		for {
			_, data, err := ws.Read(r.Context())
			if err != nil {
				return
			}
			var frame waystationv2.ConnectorFrame
			if proto.Unmarshal(data, &frame) == nil {
				received <- &frame
			}
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dialCtx, dialCancel := context.WithTimeout(ctx, 2*time.Second)
	ws, _, err := websocket.Dial(dialCtx, websocketURLForTest(server.URL), &websocket.DialOptions{Subprotocols: []string{SubprotocolV2}})
	dialCancel()
	if err != nil {
		t.Fatal(err)
	}
	peer := newPeer(ws)
	go peer.writer(ctx)
	runtime.flushOutbox(ctx, peer)
	var ids []string
	for len(ids) < len(kinds) {
		select {
		case frame := <-received:
			ids = append(ids, frame.GetBatchId())
		case <-time.After(2 * time.Second):
			t.Fatalf("received %v", ids)
		}
	}
	for i := range wantIDs {
		if ids[i] != wantIDs[i] {
			t.Fatalf("outbox order = %v, want %v", ids, wantIDs)
		}
	}
	pending, _ := index.PendingOutbox(10)
	if len(pending) != 4 {
		t.Fatalf("pending before ack = %d", len(pending))
	}
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{BatchId: "out-harness", State: "processing"})
	if pending, _ = index.PendingOutbox(10); len(pending) != 4 {
		t.Fatalf("non-accepted ack deleted rows: %d", len(pending))
	}
	runtime.acknowledgeOutbox(&waystationv2.ConnectorAckFrame{BatchId: "out-harness", State: "accepted"})
	if pending, _ = index.PendingOutbox(10); len(pending) != 3 {
		t.Fatalf("accepted ack pending = %d, want 3", len(pending))
	}
	peer.close("test")
	if err := index.Close(); err != nil {
		t.Fatal(err)
	}

	// Process-style restart: reopen SQLite, flush the unacked rows in order.
	index, err = OpenIndex(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime = NewRuntime(Config{}, State{}, index, faultLogger())
	received = make(chan *waystationv2.ConnectorFrame, 10)
	server2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, Subprotocols: []string{SubprotocolV2}})
		if err != nil {
			return
		}
		defer ws.Close(websocket.StatusNormalClosure, "done")
		for {
			_, data, err := ws.Read(r.Context())
			if err != nil {
				return
			}
			var frame waystationv2.ConnectorFrame
			if proto.Unmarshal(data, &frame) == nil {
				received <- &frame
			}
		}
	}))
	defer server2.Close()
	ws, _, err = websocket.Dial(ctx, websocketURLForTest(server2.URL), &websocket.DialOptions{Subprotocols: []string{SubprotocolV2}})
	if err != nil {
		t.Fatal(err)
	}
	peer = newPeer(ws)
	go peer.writer(ctx)
	runtime.flushOutbox(ctx, peer)
	ids = nil
	for len(ids) < 3 {
		select {
		case frame := <-received:
			ids = append(ids, frame.GetBatchId())
		case <-time.After(2 * time.Second):
			t.Fatalf("redelivered %v", ids)
		}
	}
	wantIDs = []string{"out-sessions", "out-events", "out-result"}
	for i := range wantIDs {
		if ids[i] != wantIDs[i] {
			t.Fatalf("redelivery order = %v, want %v", ids, wantIDs)
		}
	}
}

func websocketURLForTest(serverURL string) string {
	return "ws" + strings.TrimPrefix(serverURL, "http") + "/api/v1/connector/ws"
}

func TestTerminalCommandResultSurvivesRestartWithoutReexecution(t *testing.T) {
	stateDir := t.TempDir()
	index, err := OpenIndex(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := index.SaveCommandResult("cmd-terminal", CommandResultRecord{State: "succeeded", ResultJSON: `{"status":"ok"}`}); err != nil {
		t.Fatal(err)
	}
	_ = index.Close()
	index, err = OpenIndex(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := NewRuntime(Config{}, State{}, index, faultLogger())
	var calls atomic.Int32
	runtime.execute = func(context.Context, *Command) (string, []byte, error) {
		calls.Add(1)
		return "succeeded", []byte(`{"status":"should-not-run"}`), nil
	}
	runtime.handleCommand(context.Background(), nil, &Command{
		CommandId: "cmd-terminal", SessionId: "ses-1", Kind: "session.interrupt", PayloadJson: "{}",
	})
	if calls.Load() != 0 {
		t.Fatalf("terminal command re-executed %d times", calls.Load())
	}
	results := outboxCommandResults(t, index)
	last := lastCommandResult(results, "cmd-terminal")
	if last == nil || last.GetState() != "succeeded" || last.GetResultJson() != `{"status":"ok"}` {
		t.Fatalf("terminal replay = %+v", last)
	}
}

func TestScanLoopFallsBackToPeriodicReconcileWhenWatcherUnavailable(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	codexHome := t.TempDir()
	writeCodexFixture(t, codexHome)
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := NewRuntime(Config{
		CodexHome: codexHome, ClaudeHome: t.TempDir(), DSHHome: t.TempDir(),
		WorkspaceRoots: []string{codexHome}, IntervalSec: 1,
	}, State{DeviceID: "dev-1"}, index, faultLogger())
	watcherErr := func(string, *slog.Logger) (*CodexWatcher, error) {
		return nil, errors.New("watcher unavailable")
	}
	runtime.codexWatcherFactory = watcherErr
	runtime.claudeWatcherFactory = watcherErr
	runtime.dshWatcherFactory = watcherErr
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.scanLoop(ctx, nil)
	}()
	deadline := time.Now().Add(4 * time.Second)
	for {
		records, err := index.PendingOutbox(20)
		if err == nil {
			for _, record := range records {
				var frame waystationv2.ConnectorFrame
				if proto.Unmarshal(record.Payload, &frame) == nil && frame.GetSessions() != nil && len(frame.GetSessions().GetSessions()) == 1 {
					cancel()
					<-done
					return
				}
			}
		}
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatal("periodic reconcile did not emit session metadata when watcher creation failed")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestSlowPeerIsClosedWithoutBlockingAnotherPeer(t *testing.T) {
	slowDone := make(chan struct{})
	defer close(slowDone)
	slowServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		<-slowDone
		_ = ws.Close(websocket.StatusNormalClosure, "done")
	}))
	defer slowServer.Close()
	defer slowServer.CloseClientConnections()
	fastFrames := make(chan struct{}, 20)
	fastServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer ws.Close(websocket.StatusNormalClosure, "done")
		for {
			_, _, err := ws.Read(r.Context())
			if err != nil {
				return
			}
			fastFrames <- struct{}{}
		}
	}))
	defer fastServer.Close()
	defer fastServer.CloseClientConnections()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	slowWS, _, err := websocket.Dial(ctx, websocketURLForTest(slowServer.URL), nil)
	if err != nil {
		t.Fatal(err)
	}
	slowPeer := newPeer(slowWS)
	go slowPeer.writer(ctx)
	fastWS, _, err := websocket.Dial(ctx, websocketURLForTest(fastServer.URL), nil)
	if err != nil {
		t.Fatal(err)
	}
	fastPeer := newPeer(fastWS)
	go fastPeer.writer(ctx)
	payload := string(make([]byte, 32*1024))
	for i := 0; i < 200; i++ {
		slowPeer.enqueue(&waystationv2.ConnectorFrame{Body: &waystationv2.ConnectorFrame_Events{Events: &waystationv2.EventBatch{
			SessionId: "s", Events: []*waystationv2.ConversationEvent{{
				EventId: "e", Type: EventUnknownNative, Ignorable: true,
				Body: &waystationv2.EventBody{Event: &waystationv2.EventBody_UnknownNative{UnknownNative: &waystationv2.UnknownNative{NativeType: "raw", RawJson: payload}}},
			}},
		}}})
	}
	select {
	case <-slowPeer.done:
	case <-time.After(2 * time.Second):
		t.Fatal("slow peer was not closed by the bounded queue")
	}
	for i := 0; i < 10; i++ {
		fastPeer.enqueue(&waystationv2.ConnectorFrame{Body: &waystationv2.ConnectorFrame_Ping{Ping: &waystationv2.PingFrame{ClientTimeUnixMs: int64(i)}}})
	}
	select {
	case <-fastPeer.done:
		t.Fatal("fast peer was closed while draining")
	case <-time.After(100 * time.Millisecond):
	}
	fastPeer.close("test")
	slowPeer.close("test")
	_ = fastWS.Close(websocket.StatusNormalClosure, "test")
	_ = slowWS.Close(websocket.StatusNormalClosure, "test")
}

func TestNetworkChangeInterruptsBackoffSleep(t *testing.T) {
	attempts := make(chan struct{}, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts <- struct{}{}
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	runtime, _ := newFaultRuntime(t, server.URL)
	runtime.reconnect = reconnectPolicy{base: time.Second, max: time.Second, jitter: func(d time.Duration) time.Duration { return d }}
	networkChanges := make(chan struct{}, 1)
	runtime.networkWatcher = func(context.Context) <-chan struct{} { return networkChanges }
	delays := make(chan time.Duration, 10)
	runtime.reconnectObserver = func(delay time.Duration) { delays <- delay }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runtime.Run(ctx) }()
	select {
	case <-attempts:
	case <-time.After(5 * time.Second):
		t.Fatal("first connection attempt did not happen")
	}
	select {
	case delay := <-delays:
		if delay != time.Second {
			t.Fatalf("backoff = %s, want 1s", delay)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("backoff was not scheduled")
	}
	started := time.Now()
	networkChanges <- struct{}{}
	select {
	case <-attempts:
		if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
			t.Fatalf("network change slept for %s instead of reconnecting immediately", elapsed)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("network change did not interrupt backoff sleep")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("connector run did not stop")
	}
}

func TestCodexProcessKillBecomesResultUnknownWithoutReexecution(t *testing.T) {
	binDir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "runs.txt")
	script := "#!/bin/sh\necho run >> \"$FAKE_CODEX_MARKER\"\nexec sleep 30\n"
	if err := os.WriteFile(filepath.Join(binDir, "codex"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
	t.Setenv("FAKE_CODEX_MARKER", marker)
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := NewRuntime(Config{CodexHome: t.TempDir()}, State{DeviceID: "dev-1"}, index, faultLogger())
	harness := &HarnessDescriptor{HarnessId: "codex-harness", Kind: "codex", Capabilities: []string{"send"}}
	session := &ParsedSession{SessionID: "ses-1", NativeSessionID: "native-1", HarnessID: "codex-harness", HarnessKind: "codex", SourceState: "available"}
	runtime.scan = ScanResult{Harness: harness, Harnesses: []*HarnessDescriptor{harness}, ByID: map[string]*ParsedSession{"ses-1": session}, Sessions: []*ParsedSession{session}}
	cmd := &Command{CommandId: "cmd-kill", SessionId: "ses-1", Kind: "session.send", PayloadJson: `{"text":"long task"}`}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	runtime.handleCommand(ctx, nil, cmd)
	stored, ok := index.CommandResult("cmd-kill")
	if !ok || stored.State != "result_unknown" || stored.ErrorCode != "result_unknown" {
		t.Fatalf("killed command result = %+v ok=%v", stored, ok)
	}
	runtime.handleCommand(context.Background(), nil, cmd)
	if data, err := os.ReadFile(marker); err != nil || strings.Count(string(data), "run") != 1 {
		t.Fatalf("duplicate command re-executed: marker=%q err=%v", data, err)
	}
	results := outboxCommandResults(t, index)
	last := lastCommandResult(results, "cmd-kill")
	if last == nil || last.GetState() != "result_unknown" || last.GetErrorCode() != "result_unknown" {
		t.Fatalf("terminal result = %+v", last)
	}
}

func TestMalformedAndPartialLinesDoNotAdvancePastIncompleteRecord(t *testing.T) {
	cfg, state, index, path := setupCodexFixture(t)
	defer index.Close()
	scanner, err := NewCodexScanner(cfg, state, index)
	if err != nil {
		t.Fatal(err)
	}
	first, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	session := singleSession(t, first)
	beforeOffset := fileSize(t, path)
	beforeItems := len(session.Items)
	malformed := "{not-json}\n"
	partial := codexAgentMessageLine(50, "partial", "Incomplete") // no newline
	appendFile(t, path, malformed+partial)
	second, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := len(second.ByID[session.SessionID].Items); got != beforeItems {
		t.Fatalf("partial line produced items: %d -> %d", beforeItems, got)
	}
	record, ok, err := index.FileOffset(path)
	if err != nil || !ok {
		t.Fatal(err)
	}
	if want := beforeOffset + int64(len(malformed)); record.Offset != want {
		t.Fatalf("offset after malformed+partial = %d, want %d", record.Offset, want)
	}
	appendFile(t, path, "\n")
	third, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := len(third.ByID[session.SessionID].Items); got != beforeItems+1 {
		t.Fatalf("completed line items = %d, want %d", got, beforeItems+1)
	}
}
