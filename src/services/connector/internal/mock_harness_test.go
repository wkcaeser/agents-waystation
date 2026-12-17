package internal

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func newMockHarnessRuntime(t *testing.T) (*Runtime, *ParsedSession) {
	t.Helper()
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = index.Close() })
	cwd := t.TempDir()
	// The registry still scans every adapter; give the CLI adapters an empty
	// PATH so this unit test exercises only the mock and stays fast.
	t.Setenv("PATH", t.TempDir())
	runtime := NewRuntime(Config{
		CodexHome: t.TempDir(), ClaudeHome: t.TempDir(), DSHHome: t.TempDir(),
		WorkspaceRoots: []string{cwd}, MockHarness: true, IntervalSec: 30,
	}, State{DeviceID: "dev-1"}, index, slog.New(slog.NewTextHandler(io.Discard, nil)))
	runtime.claudeProbeFn = claudeTestProbe
	runtime.dshProbeFn = dshTestProbe
	scan, err := runtime.scanAll(context.Background())
	if err != nil {
		t.Fatalf("scanAll: %v", err)
	}
	runtime.mu.Lock()
	runtime.scan = scan
	runtime.mu.Unlock()
	var session *ParsedSession
	for _, candidate := range scan.Sessions {
		if candidate.HarnessKind == "mock" {
			session = candidate
			break
		}
	}
	if session == nil {
		t.Fatalf("mock session missing from scan: %+v", scan.Sessions)
	}
	return runtime, session
}

func TestMockHarnessListsOneSession(t *testing.T) {
	runtime, session := newMockHarnessRuntime(t)
	if session.HarnessKind != "mock" || session.Title == "" || session.Cwd == "" {
		t.Fatalf("mock session = %+v", session)
	}
	harness := harnessByKind(runtime.scan, "mock")
	if harness == nil || !harnessHasCapability(harness, "approve") || !harnessHasCapability(harness, "send") {
		t.Fatalf("mock descriptor = %+v", harness)
	}
}

func TestMockHarnessSendAllowApproval(t *testing.T) {
	runtime, session := newMockHarnessRuntime(t)
	payload, _ := json.Marshal(map[string]any{"text": "hello mock"})
	turn := make(chan string, 1)
	go func() {
		state, _, err := runtime.executeCommand(context.Background(), &Command{
			CommandId: "mock-send-1", SessionId: session.SessionID, Kind: "session.send", PayloadJson: string(payload),
		})
		if err != nil {
			turn <- "err=" + err.Error()
			return
		}
		turn <- state
	}()
	snapshot := waitForNoticeID(t, runtime, session.SessionID)
	if snapshot.Kind != NoticeKindCommandApproval {
		t.Fatalf("notice = %+v", snapshot)
	}
	respondMockNotice(t, runtime, session.SessionID, snapshot, "allow")
	select {
	case state := <-turn:
		if state != "succeeded" {
			t.Fatalf("send state = %q", state)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("mock send did not finish")
	}
	scan, err := runtime.scanAll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	current := scan.ByID[session.SessionID]
	if current == nil || len(current.Items) < 2 {
		t.Fatalf("mock timeline = %+v", current)
	}
	last := current.Items[len(current.Items)-1]
	var payloadItem struct {
		Role   string `json:"role"`
		Blocks []struct {
			Text string `json:"text"`
		} `json:"blocks"`
	}
	if err := json.Unmarshal(last.PayloadJSON, &payloadItem); err != nil {
		t.Fatal(err)
	}
	joined := ""
	for _, item := range current.Items {
		var parsed struct {
			Role   string `json:"role"`
			Blocks []struct {
				Text string `json:"text"`
			} `json:"blocks"`
		}
		if json.Unmarshal(item.PayloadJSON, &parsed) != nil {
			continue
		}
		for _, block := range parsed.Blocks {
			joined += block.Text + "\n"
		}
	}
	if !strings.Contains(joined, "Mock tool allowed. hello mock") || !strings.Contains(joined, "Mock run complete.") {
		t.Fatalf("mock timeline = %q", joined)
	}
}

func TestMockHarnessSendDenyApproval(t *testing.T) {
	runtime, session := newMockHarnessRuntime(t)
	payload, _ := json.Marshal(map[string]any{"text": "deny me"})
	turn := make(chan string, 1)
	go func() {
		state, _, err := runtime.executeCommand(context.Background(), &Command{
			CommandId: "mock-send-2", SessionId: session.SessionID, Kind: "session.send", PayloadJson: string(payload),
		})
		if err != nil {
			turn <- "err=" + err.Error()
			return
		}
		turn <- state
	}()
	snapshot := waitForNoticeID(t, runtime, session.SessionID)
	respondMockNotice(t, runtime, session.SessionID, snapshot, "deny")
	if state := <-turn; state != "succeeded" {
		t.Fatalf("deny send state = %q", state)
	}
	scan, err := runtime.scanAll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	current := scan.ByID[session.SessionID]
	if current == nil || len(current.Items) == 0 {
		t.Fatalf("mock session has no items: %+v", current)
	}
	last := current.Items[len(current.Items)-1]
	if !json.Valid(last.PayloadJSON) {
		t.Fatalf("last item = %+v", last)
	}
	var payloadItem struct {
		Blocks []struct {
			Text string `json:"text"`
		} `json:"blocks"`
	}
	_ = json.Unmarshal(last.PayloadJSON, &payloadItem)
	joined := ""
	for _, item := range current.Items {
		var parsed struct {
			Blocks []struct {
				Text string `json:"text"`
			} `json:"blocks"`
		}
		if json.Unmarshal(item.PayloadJSON, &parsed) != nil {
			continue
		}
		for _, block := range parsed.Blocks {
			joined += block.Text + "\n"
		}
	}
	if !strings.Contains(joined, "Mock tool denied. deny me") {
		t.Fatalf("mock deny timeline = %q", joined)
	}
}

func TestMockHarnessInterruptStopsRun(t *testing.T) {
	runtime, session := newMockHarnessRuntime(t)
	payload, _ := json.Marshal(map[string]any{"text": "stop me"})
	turn := make(chan string, 1)
	go func() {
		state, _, _ := runtime.executeCommand(context.Background(), &Command{
			CommandId: "mock-send-3", SessionId: session.SessionID, Kind: "session.send", PayloadJson: string(payload),
		})
		turn <- state
	}()
	_ = waitForNoticeID(t, runtime, session.SessionID)
	state, _, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "mock-stop", SessionId: session.SessionID, Kind: "session.interrupt", PayloadJson: `{}`,
	})
	if state != "succeeded" || err != nil {
		t.Fatalf("interrupt = %q err=%v", state, err)
	}
	select {
	case state := <-turn:
		if state != "succeeded" && state != "result_unknown" {
			t.Fatalf("interrupted send state = %q", state)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("mock run did not end after interrupt")
	}
}

func waitForNoticeID(t *testing.T, runtime *Runtime, sessionID string) NoticeSnapshot {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		for _, snapshot := range runtime.notices.SessionSnapshots(sessionID) {
			if snapshot.Status == NoticeStatusOpen {
				return snapshot
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no notice for session %s", sessionID)
	return NoticeSnapshot{}
}

func respondMockNotice(t *testing.T, runtime *Runtime, sessionID string, snapshot NoticeSnapshot, option string) {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{
		"noticeId": snapshot.NoticeID, "noticeRevision": snapshot.Revision, "optionId": option,
	})
	state, _, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "mock-respond-" + option, SessionId: sessionID, Kind: "notice.respond", PayloadJson: string(payload),
	})
	if err != nil || state != "succeeded" {
		t.Fatalf("notice.respond = %q err=%v", state, err)
	}
}

// TestAdapterRegistrationAddsHarness proves E1's rule without touching
// runtime.go: one Scan function plus one registration makes a harness appear in
// the scan and in dispatch lookups.
func TestAdapterRegistrationAddsHarness(t *testing.T) {
	kind := "test-only-adapter"
	registerHarnessAdapter(harnessAdapter{
		Kind: kind,
		Scan: func(ctx context.Context, r *Runtime) (ScanResult, error) {
			harness := &HarnessDescriptor{
				HarnessId: HarnessID(r.state.DeviceID, kind, "test"), Kind: kind, DisplayName: "Test Only",
				Enabled: true, Capabilities: []string{"discover", "read", "tail"},
			}
			session := &ParsedSession{
				SessionID: "test-session", NativeSessionID: "native", HarnessID: harness.GetHarnessId(),
				HarnessKind: kind, Title: "Test session", SourceState: "available",
			}
			return ScanResult{Harness: harness, Harnesses: []*HarnessDescriptor{harness},
				Sessions: []*ParsedSession{session}, ByID: map[string]*ParsedSession{session.SessionID: session}}, nil
		},
	})
	t.Cleanup(func() { unregisterHarnessAdapter(kind) })
	if adapterForKind(kind) == nil {
		t.Fatal("registered adapter is not reachable")
	}
	t.Setenv("PATH", t.TempDir())
	runtime := NewRuntime(Config{CodexHome: t.TempDir(), ClaudeHome: t.TempDir(), DSHHome: t.TempDir()}, State{DeviceID: "dev-1"}, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	runtime.claudeProbeFn = claudeTestProbe
	runtime.dshProbeFn = dshTestProbe
	scan, err := runtime.scanAll(context.Background())
	if err != nil {
		t.Fatalf("scanAll: %v", err)
	}
	if harnessByKind(scan, kind) == nil || scan.ByID["test-session"] == nil {
		t.Fatalf("registered adapter was not scanned: %+v", scan.Harnesses)
	}
}

func TestMockHarnessSessionSurvivesConnectorRestart(t *testing.T) {
	stateDir := t.TempDir()
	indexPath := t.TempDir()
	cfg := Config{
		CodexHome: t.TempDir(), ClaudeHome: t.TempDir(), DSHHome: t.TempDir(),
		WorkspaceRoots: []string{t.TempDir()}, MockHarness: true, StateDir: stateDir,
	}
	state := State{DeviceID: "dev-1"}
	open := func() (*Runtime, *Index) {
		index, err := OpenIndex(indexPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = index.Close() })
		t.Setenv("PATH", t.TempDir())
		runtime := NewRuntime(cfg, state, index, slog.New(slog.NewTextHandler(io.Discard, nil)))
		runtime.claudeProbeFn = claudeTestProbe
		runtime.dshProbeFn = dshTestProbe
		return runtime, index
	}
	first, _ := open()
	firstScan, err := first.scanAll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	first.mu.Lock()
	first.scan = firstScan
	first.mu.Unlock()
	var sessionID string
	for _, session := range firstScan.Sessions {
		if session.HarnessKind == "mock" {
			sessionID = session.SessionID
		}
	}
	if sessionID == "" {
		t.Fatal("first connector did not list the mock session")
	}
	// Simulate the restart: a brand-new Runtime and adapter state against the
	// same device/state directory.
	second, _ := open()
	secondScan, err := second.scanAll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	second.mu.Lock()
	second.scan = secondScan
	second.mu.Unlock()
	if secondScan.ByID[sessionID] == nil {
		t.Fatalf("mock session %s was not re-emitted after restart: %+v", sessionID, secondScan.Sessions)
	}
	if harnessByKind(secondScan, "mock") == nil {
		t.Fatal("mock harness descriptor was not re-emitted after restart")
	}
	payload, _ := json.Marshal(map[string]any{"text": "after restart"})
	turn := make(chan string, 1)
	go func() {
		state, _, err := second.executeCommand(context.Background(), &Command{
			CommandId: "mock-restart-send", SessionId: sessionID, Kind: "session.send", PayloadJson: string(payload),
		})
		if err != nil {
			turn <- "err=" + err.Error()
			return
		}
		turn <- state
	}()
	snapshot := waitForNoticeID(t, second, sessionID)
	respondMockNotice(t, second, sessionID, snapshot, "allow")
	if outcome := <-turn; outcome != "succeeded" {
		t.Fatalf("send after restart = %q", outcome)
	}
}

func TestMockHarnessRecoversWhenScanIsStale(t *testing.T) {
	runtime, session := newMockHarnessRuntime(t)
	// Simulate the post-restart state where the Server still routes the old
	// session but the in-memory scan has not been refreshed yet.
	runtime.mu.Lock()
	delete(runtime.scan.ByID, session.SessionID)
	runtime.scan.Sessions = nil
	runtime.mu.Unlock()
	payload, _ := json.Marshal(map[string]any{"text": "after stale scan"})
	turn := make(chan string, 1)
	go func() {
		state, _, err := runtime.executeCommand(context.Background(), &Command{
			CommandId: "mock-stale-send", SessionId: session.SessionID, Kind: "session.send", PayloadJson: string(payload),
		})
		if err != nil {
			turn <- "err=" + err.Error()
			return
		}
		turn <- state
	}()
	snapshot := waitForNoticeID(t, runtime, session.SessionID)
	respondMockNotice(t, runtime, session.SessionID, snapshot, "allow")
	if outcome := <-turn; outcome != "succeeded" {
		t.Fatalf("stale-scan mock send = %q", outcome)
	}
}

// TestMockHarnessRestartKeepsNewPromptUserMessage covers B3. The mock adapter
// keeps its session in memory, so a Connector restart rebuilds it from scratch
// with the same item positions. Before the ordinal watermark was resumed from
// the durable published-event index, the first prompt of the new lifetime was
// assigned the exact user:<ordinal> event id one of the previous lifetime's
// prompts already used, so the de-duplication index dropped its user/message
// row; the assistant reply (identity keyed by the native item id) still
// published. This reproduces the restart-then-first-prompt loss and proves the
// durable user message survives with its queue client id.
func TestMockHarnessRestartKeepsNewPromptUserMessage(t *testing.T) {
	indexPath := t.TempDir()
	cfg := Config{
		CodexHome: t.TempDir(), ClaudeHome: t.TempDir(), DSHHome: t.TempDir(),
		WorkspaceRoots: []string{t.TempDir()}, MockHarness: true, StateDir: t.TempDir(),
	}
	state := State{DeviceID: "dev-1"}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	t.Setenv("PATH", t.TempDir())

	var lastIndex *Index
	open := func() (*Runtime, *ParsedSession) {
		index, err := OpenIndex(indexPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = index.Close() })
		lastIndex = index
		runtime := NewRuntime(cfg, state, index, logger)
		runtime.claudeProbeFn = claudeTestProbe
		runtime.dshProbeFn = dshTestProbe
		runtime = withMockScan(t, runtime)
		var session *ParsedSession
		for _, candidate := range runtime.scan.Sessions {
			if candidate.HarnessKind == "mock" {
				session = candidate
			}
		}
		if session == nil {
			t.Fatal("mock session missing from scan")
		}
		return runtime, session
	}
	refreshScan := func(runtime *Runtime) {
		scan, err := runtime.scanAll(context.Background())
		if err != nil {
			t.Fatalf("scanAll: %v", err)
		}
		runtime.mu.Lock()
		runtime.scan = scan
		runtime.mu.Unlock()
	}
	publish := func(runtime *Runtime, sessionID string) {
		runtime.publishSessionEvents(context.Background(), newPeer(nil), sessionID, publishOptions{Final: true})
	}
	userText := func(event *waystationv2.ConversationEvent) string {
		var text strings.Builder
		for _, block := range event.GetBody().GetUserMessage().GetContent() {
			if chunk := block.GetText(); chunk != nil {
				text.WriteString(chunk.GetText())
			}
		}
		return text.String()
	}
	userMessages := func(marker string) []*waystationv2.ConversationEvent {
		out := []*waystationv2.ConversationEvent{}
		for _, batch := range outboxEventBatches(t, lastIndex) {
			for _, event := range batch.GetEvents() {
				if event.GetType() == EventUserMessage && strings.Contains(userText(event), marker) {
					out = append(out, event)
				}
			}
		}
		return out
	}

	// First lifetime: one prompt, published and recorded in the durable index.
	first, firstSession := open()
	firstState := first.mockState()
	firstState.mu.Lock()
	first.appendMockItem(firstState, "user", "[auto] B3 first prompt", "mock-user-first")
	first.appendMockItem(firstState, "assistant", "AUTO-OK B3 first prompt", "mock-assistant-first")
	firstState.mu.Unlock()
	refreshScan(first)
	publish(first, firstSession.SessionID)
	if got := len(userMessages("B3 first prompt")); got != 1 {
		t.Fatalf("first lifetime user/message count = %d, want 1", got)
	}

	// Restart: a brand-new Runtime and adapter state against the same durable
	// index (the published-event set survives; the in-memory mock session does
	// not). The item counter must resume past the previous lifetime's positions.
	second, secondSession := open()
	if secondSession.SessionID != firstSession.SessionID {
		t.Fatalf("mock session id changed across restart: %q -> %q", firstSession.SessionID, secondSession.SessionID)
	}
	secondState := second.mockState()
	secondState.mu.Lock()
	if secondState.ordinal <= 0 {
		t.Fatal("mock item ordinal watermark was not resumed after restart")
	}
	second.appendMockItem(secondState, "user", "[auto] B3 second prompt", "mock-user-second")
	second.appendMockItem(secondState, "assistant", "AUTO-OK B3 second prompt", "mock-assistant-second")
	secondState.mu.Unlock()
	second.notePendingClientMessage(secondSession.SessionID, "queue-item-second")
	refreshScan(second)
	publish(second, secondSession.SessionID)

	recovered := userMessages("B3 second prompt")
	if len(recovered) != 1 {
		t.Fatalf("first prompt after restart user/message count = %d, want 1 (B3: the draft was dropped as already published)", len(recovered))
	}
	if got := recovered[0].GetClientMessageId(); got != "queue-item-second" {
		t.Fatalf("first prompt after restart client_message_id = %q, want queue-item-second", got)
	}
	if got := recovered[0].GetBody().GetUserMessage().GetRpcId(); got != "queue-item-second" {
		t.Fatalf("first prompt after restart rpc_id = %q, want queue-item-second", got)
	}

	// A repeated scan/publish must not duplicate the recovered message.
	publish(second, secondSession.SessionID)
	if got := len(userMessages("B3 second prompt")); got != 1 {
		t.Fatalf("repeated publish duplicated the user/message: count = %d, want 1", got)
	}
}

// withMockScan runs one scan with the CLI adapters neutered so the test only
// exercises the mock adapter.
func withMockScan(t *testing.T, runtime *Runtime) *Runtime {
	t.Helper()
	scan, err := runtime.scanAll(context.Background())
	if err != nil {
		t.Fatalf("scanAll: %v", err)
	}
	runtime.mu.Lock()
	runtime.scan = scan
	runtime.mu.Unlock()
	return runtime
}
