package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestDSHWebWaitRetryable(t *testing.T) {
	if dshWebWaitRetryable(&dshWebRemoteError{Code: "session_not_found", Message: "gone"}) {
		t.Fatal("a Host-side rejection must not be retried")
	}
	if dshWebWaitRetryable(context.Canceled) || dshWebWaitRetryable(context.DeadlineExceeded) {
		t.Fatal("cancellation must not be retried")
	}
	if !dshWebWaitRetryable(io.EOF) || !dshWebWaitRetryable(io.ErrUnexpectedEOF) {
		t.Fatal("EOF must be retried")
	}
	if !dshWebWaitRetryable(&net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}) {
		t.Fatal("a dial failure must be retried")
	}
	if dshWebWaitRetryable(errors.New("DSH Web session/wait returned invalid JSON")) {
		t.Fatal("an unrelated protocol error must not be retried")
	}
}

// TestAwaitDSHWebTurnRetriesAfterEOF covers the DSH Web restart case: one
// session/wait connection dies with EOF while the native turn is alive, and the
// next slice reattaches instead of failing the whole Aw turn.
func TestAwaitDSHWebTurnRetriesAfterEOF(t *testing.T) {
	fake, _, cfg := newDSHWebFake(t)
	fake.failNextWait()
	runtime := &Runtime{
		dshWeb: newDSHWebClient(cfg),
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	wait, err := runtime.awaitDSHWebTurn(ctx, "session-1", "native-1")
	if err != nil {
		t.Fatalf("wait after one EOF: %v", err)
	}
	if wait.Reason != "idle" {
		t.Fatalf("wait reason = %q, want idle", wait.Reason)
	}
}

type dshWebFake struct {
	mu       sync.Mutex
	calls    []string
	payloads map[string][]map[string]any
	catalog  string
	// legacyCatalog serves only the pre-0.2.3-alpha.4 session/modelCatalog path.
	legacyCatalog bool
	// waitReasons queues the reason of the next session/wait calls; empty means
	// "idle" (the turn finished normally).
	waitReasons []string
	// waitEOF closes the next session/wait connections without a response.
	waitEOF int
}

func newDSHWebFake(t *testing.T) (*dshWebFake, *httptest.Server, Config) {
	t.Helper()
	fake := &dshWebFake{
		payloads: map[string][]map[string]any{},
		catalog: `{"default":{"provider":"opencode-go","model":"model-a","reasoningEffort":"max"},` +
			`"routableProviders":["opencode-go"],"groups":[{"id":"opencode-go","name":"OpenCode Go","models":[` +
			`{"id":"model-a","name":"Model A","reasoning":{"efforts":[{"id":"low","name":"Low"},{"id":"high","name":"High"},{"id":"max","name":"Max"}],"defaultEffort":"max"}},` +
			`{"id":"model-b","name":"Model B","reasoning":{"efforts":[{"id":"low","name":"Low"},{"id":"max","name":"Max"}],"defaultEffort":"max"}}]}],"failures":[]}`,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		fake.calls = append(fake.calls, r.URL.Path)
		fake.mu.Unlock()
		switch r.URL.Path {
		case "/connect":
			if r.URL.Query().Get("token") != "test-token" {
				http.Error(w, "bad token", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Set-Cookie", "dsh-auth-test=abc; Path=/; HttpOnly")
			w.WriteHeader(http.StatusFound)
		case "/api/workspace/create":
			fake.record(t, r, "workspace/create")
			_, _ = io.WriteString(w, `{"type":"server-response","rpcId":"x","result":{"ok":true,"value":{"workspace":{"workspaceId":"workspace-projects","path":"/home/user/projects","title":"projects","sessionIds":[],"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"},"created":true}}}`)
		case "/api/models/catalog":
			if fake.legacyCatalog {
				http.NotFound(w, r)
				return
			}
			fake.record(t, r, "models/catalog")
			_, _ = io.WriteString(w, `{"type":"server-response","rpcId":"x","result":{"ok":true,"value":`+fake.catalog+`}}`)
		case "/api/session/modelCatalog":
			if !fake.legacyCatalog {
				http.NotFound(w, r)
				return
			}
			fake.record(t, r, "session/modelCatalog")
			_, _ = io.WriteString(w, `{"type":"server-response","rpcId":"x","result":{"ok":true,"value":`+fake.catalog+`}}`)
		case "/api/session/selectModel":
			payload := fake.record(t, r, "session/selectModel")
			request := payload["args"].(map[string]any)["request"].(map[string]any)
			selected := map[string]any{"provider": request["provider"], "model": request["model"]}
			if effort, ok := request["reasoningEffort"]; ok {
				selected["reasoningEffort"] = effort
			}
			body, _ := json.Marshal(map[string]any{"type": "server-response", "rpcId": "x", "result": map[string]any{"ok": true, "value": map[string]any{"selected": selected}}})
			_, _ = w.Write(body)
		case "/api/commands/execute":
			fake.record(t, r, "commands/execute")
			_, _ = io.WriteString(w, `{"type":"server-response","rpcId":"x","result":{"ok":true,"value":{"commandId":"cmd-1","result":{"kind":"success","text":"preset"}}}}`)
		case "/api/session/prompt":
			fake.record(t, r, "session/prompt")
			_, _ = io.WriteString(w, `{"type":"server-response","rpcId":"x","result":{"ok":true,"value":{"accepted":true}}}`)
		case "/api/session/wait":
			if fake.takeWaitEOF() {
				if hijacker, ok := w.(http.Hijacker); ok {
					if conn, _, err := hijacker.Hijack(); err == nil {
						_ = conn.Close()
						return
					}
				}
				http.Error(w, "connection reset", http.StatusInternalServerError)
				return
			}
			fake.record(t, r, "session/wait")
			reason, pending := fake.nextWait()
			pendingJSON, _ := json.Marshal(pending)
			_, _ = io.WriteString(w, fmt.Sprintf(
				`{"type":"server-response","rpcId":"x","result":{"ok":true,"value":{"reason":%q,"state":{"cursor":3,"active":true,"running":%t,"queue":[],"pendingInput":%s},"output":{"records":[{"type":"event","event":{"type":"assistant/message","data":{"message":{"content":[{"type":"text","text":"DSH-WEB-DONE"}]}}}}]}}}}`,
				reason, reason != "idle", string(pendingJSON)))
		case "/api/session/create":
			payload := fake.record(t, r, "session/create")
			request := payload["args"].(map[string]any)["request"].(map[string]any)
			sessionID, _ := request["sessionId"].(string)
			body, _ := json.Marshal(map[string]any{"type": "server-response", "rpcId": "x", "result": map[string]any{"ok": true, "value": map[string]any{"sessionId": sessionID}}})
			_, _ = w.Write(body)
		case "/api/session/cancel":
			fake.record(t, r, "session/cancel")
			_, _ = io.WriteString(w, `{"type":"server-response","rpcId":"x","result":{"ok":true,"value":{"accepted":true}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	home := t.TempDir()
	logPath := filepath.Join(home, "web.log")
	if err := os.WriteFile(logPath, []byte("dsh web: "+server.URL+"/?token=test-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return fake, server, Config{DSHHome: home, DSHWebURL: server.URL, DSHWebTokenLog: logPath, WorkspaceRoots: []string{home}}
}

// TestDSHWebModelCatalogUsesModelsNamespace covers the DSH 0.3.0 move of the
// model catalog from session/modelCatalog to models/catalog: the Connector must
// use the new Remote so DSH Web stays available (and attachments remain usable).
func TestDSHWebModelCatalogUsesModelsNamespace(t *testing.T) {
	fake, _, cfg := newDSHWebFake(t)
	client := newDSHWebClient(cfg)
	catalog, err := client.modelCatalog(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if catalog.Default.Model != "model-a" || len(catalog.Groups) != 1 {
		t.Fatalf("catalog = %+v", catalog)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.payloads["models/catalog"]) != 1 {
		t.Fatalf("models/catalog calls = %d, want 1", len(fake.payloads["models/catalog"]))
	}
	if len(fake.payloads["session/modelCatalog"]) != 0 {
		t.Fatalf("legacy catalog endpoint was called on a 0.3.0 Host: %v", fake.calls)
	}
}

// TestDSHWebModelCatalogFallsBackToLegacyEndpoint keeps Connectors working
// against pre-0.2.3-alpha.4 DSH Hosts that still publish session/modelCatalog.
func TestDSHWebModelCatalogFallsBackToLegacyEndpoint(t *testing.T) {
	fake, _, cfg := newDSHWebFake(t)
	fake.legacyCatalog = true
	client := newDSHWebClient(cfg)
	catalog, err := client.modelCatalog(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if catalog.Default.Model != "model-a" || len(catalog.Groups) != 1 {
		t.Fatalf("catalog = %+v", catalog)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.payloads["session/modelCatalog"]) != 1 {
		t.Fatalf("legacy catalog calls = %d, want 1", len(fake.payloads["session/modelCatalog"]))
	}
}

// failNextWait closes the next session/wait connection, simulating a DSH Web
// restart between two long-poll slices.
func (f *dshWebFake) failNextWait() {
	f.mu.Lock()
	f.waitEOF++
	f.mu.Unlock()
}

func (f *dshWebFake) takeWaitEOF() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.waitEOF == 0 {
		return false
	}
	f.waitEOF--
	return true
}

// queueWait queues one session/wait outcome: "input-required" or "idle".
func (f *dshWebFake) queueWait(reason string) {
	f.mu.Lock()
	f.waitReasons = append(f.waitReasons, reason)
	f.mu.Unlock()
}

// nextWait pops the next queued wait outcome, defaulting to a finished turn.
func (f *dshWebFake) nextWait() (string, []any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.waitReasons) == 0 {
		return "idle", []any{}
	}
	reason := f.waitReasons[0]
	f.waitReasons = f.waitReasons[1:]
	if reason == "input-required" {
		return reason, []any{"question"}
	}
	return reason, []any{}
}

// waitCalls reports how many session/wait calls the fake served.
func (f *dshWebFake) waitCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.payloads["session/wait"])
}

func (f *dshWebFake) hasCall(endpoint string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.payloads[endpoint]) > 0
}

func (f *dshWebFake) record(t *testing.T, r *http.Request, endpoint string) map[string]any {
	t.Helper()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	var envelope map[string]any
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatalf("%s body: %v (%s)", endpoint, err, raw)
	}
	payload, _ := envelope["payload"].(map[string]any)
	f.mu.Lock()
	f.payloads[endpoint] = append(f.payloads[endpoint], payload)
	f.mu.Unlock()
	return payload
}

func dshWebTestRuntime(t *testing.T, cfg Config) *Runtime {
	t.Helper()
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = index.Close() })
	runtime := NewRuntime(cfg, State{DeviceID: "dev-dsh-web"}, index, slog.New(slog.NewTextHandler(io.Discard, nil)))
	harness := &HarnessDescriptor{
		HarnessId: "harness-dsh", Kind: "dsh", DisplayName: "DSH", Enabled: true,
		Capabilities: []string{"catalog", "send", "create", "selection"},
		CatalogJson:  `{"revision":"base","fields":{},"defaults":{},"capabilities":{"catalog":true}}`,
	}
	session := &ParsedSession{
		SessionID: "dsh-session-1", NativeSessionID: "session-native-1", HarnessID: "harness-dsh", HarnessKind: "dsh",
		Title: "DSH", Cwd: cfg.WorkspaceRoots[0], SourceState: "available", Model: "model-a", ReasoningEffort: "max",
	}
	runtime.scan = ScanResult{Harness: harness, Harnesses: []*HarnessDescriptor{harness}, ByID: map[string]*ParsedSession{session.SessionID: session}, Sessions: []*ParsedSession{session}}
	return runtime
}

func TestDSHWebSelectionUpdateUsesSessionController(t *testing.T) {
	fake, _, cfg := newDSHWebFake(t)
	runtime := dshWebTestRuntime(t, cfg)
	runtime.enrichDSHWebCatalog(context.Background(), &runtime.scan)
	harness := runtime.scan.Harness
	if !containsString(harness.GetCapabilities(), "selection") {
		t.Fatalf("selection not advertised: %v", harness.GetCapabilities())
	}
	// The DSH Web adapter implements run.steer; a host whose headless probe
	// failed must still advertise it once the web bridge owns prompts.
	if !containsString(harness.GetCapabilities(), "steer") {
		t.Fatalf("DSH Web steer not advertised: %v", harness.GetCapabilities())
	}
	var catalog harnessCatalog
	if err := json.Unmarshal([]byte(harness.GetCatalogJson()), &catalog); err != nil {
		t.Fatal(err)
	}
	if len(catalog.Fields["model"].Options) != 2 || catalog.Defaults["model"] != "model-a" {
		t.Fatalf("catalog = %+v", catalog.Fields["model"])
	}
	if !catalog.Capabilities["steer"] {
		t.Fatalf("catalog capabilities missing steer: %+v", catalog.Capabilities)
	}
	state, raw, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-dsh-web", SessionId: "dsh-session-1", Kind: "selection.update",
		PayloadJson: `{"catalogRevision":"` + harness.GetConfigRevision() + `","selectionJson":"{\"model\":\"model-b\",\"reasoningEffort\":\"low\",\"permissionMode\":\"read-only\"}"}`,
	})
	if err != nil || state != "succeeded" {
		t.Fatalf("selection state=%s raw=%s err=%v", state, raw, err)
	}
	selection, _ := runtime.selectionForSession("dsh-session-1")
	if !selection.Web || selection.Model != "model-b" || selection.ReasoningEffort != "low" || selection.PermissionMode != "read-only" {
		t.Fatalf("selection = %+v", selection)
	}
	if session := runtime.scan.ByID["dsh-session-1"]; session.Model != "model-b" || session.ReasoningEffort != "low" {
		t.Fatalf("session = %+v", session)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.payloads["session/selectModel"]) == 0 || len(fake.payloads["commands/execute"]) == 0 {
		t.Fatalf("calls = %v payloads=%v", fake.calls, fake.payloads)
	}
}

func TestDSHWebResumePromptsAndWaits(t *testing.T) {
	_, _, cfg := newDSHWebFake(t)
	runtime := dshWebTestRuntime(t, cfg)
	runtime.persistSelection("dsh-session-1", SessionSelection{Model: "model-a", ReasoningEffort: "max", Web: true})
	result, err := runtime.runDSHWebResume(context.Background(), "cmd", "req-cmd", runtime.scan.ByID["dsh-session-1"], "hello", nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != "completed" || result.LastMessage != "DSH-WEB-DONE" || result.Runtime != "dsh_web" {
		t.Fatalf("result = %+v", result)
	}
}

// With a configured Desktop Bridge owning DSH prompts, Web enrichment must
// restore interrupt (the Bridge interruptSession RPC) while still withholding
// steer, which has no Bridge RPC.
func TestDSHWebCatalogAdvertisesBridgeInterruptWithoutSteer(t *testing.T) {
	_, _, cfg := newDSHWebFake(t)
	runtime := dshWebTestRuntime(t, cfg)
	runtime.dshBridge = &fakeRuntimeBridge{}
	runtime.enrichDSHWebCatalog(context.Background(), &runtime.scan)
	harness := runtime.scan.Harness
	requireCapability(t, harness, "interrupt", true)
	requireCapability(t, harness, "steer", false)
	catalog := harnessCatalogForTest(t, harness)
	requireCatalogCapability(t, catalog, "interrupt", true)
	requireCatalogCapability(t, catalog, "steer", false)
}

// Queue retries get a fresh command id for the same client message. DSH Web
// deduplicates prompts by requestId, so the stable client message id must be
// the prompt requestId; using the command id (or a random one) queues the same
// user prompt once per retry.
func TestDSHWebSendReusesClientMessageIDAsPromptRequestID(t *testing.T) {
	fake, _, cfg := newDSHWebFake(t)
	runtime := dshWebTestRuntime(t, cfg)
	runtime.persistSelection("dsh-session-1", SessionSelection{Model: "model-a", ReasoningEffort: "max", Web: true})
	const clientMessageID = "6f1f5a86-3c6d-4a26-9a31-5c1f9d3b7e42"
	for _, commandID := range []string{"queue:item:1:1", "queue:item:2:2"} {
		state, raw, err := runtime.executeCommand(context.Background(), &Command{
			CommandId: commandID, ClientMessageId: clientMessageID, SessionId: "dsh-session-1",
			Kind: "session.send", PayloadJson: `{"text":"hello"}`,
		})
		if err != nil || state != "succeeded" {
			t.Fatalf("send %s: state=%s raw=%s err=%v", commandID, state, raw, err)
		}
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	prompts := fake.payloads["session/prompt"]
	if len(prompts) != 2 {
		t.Fatalf("prompt calls = %d, want 2", len(prompts))
	}
	for index, payload := range prompts {
		request := payload["args"].(map[string]any)["request"].(map[string]any)
		if request["requestId"] != clientMessageID {
			t.Fatalf("prompt %d requestId = %v, want %s", index, request["requestId"], clientMessageID)
		}
	}
}

// TestDSHWebInputRequiredWaitsInsteadOfCancelling guards the user-question bug:
// when DSH reports that it is waiting for a client answer (the agent called
// ask_user_question), the connector must not cancel the native turn. Cancelling
// aborted the turn one second after the question and the user saw a silent
// "已停止" with an ASK_ABORTED question. The turn has to stay open so the user can
// answer it from the DSH Web UI; the next wait then reports the real outcome.
func TestDSHWebInputRequiredWaitsInsteadOfCancelling(t *testing.T) {
	fake, _, cfg := newDSHWebFake(t)
	runtime := dshWebTestRuntime(t, cfg)
	runtime.persistSelection("dsh-session-1", SessionSelection{Model: "model-a", ReasoningEffort: "max", Web: true})
	fake.queueWait("input-required")
	fake.queueWait("idle")

	result, err := runtime.runDSHWebResume(context.Background(), "cmd", "req-cmd", runtime.scan.ByID["dsh-session-1"], "hello", nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != "completed" {
		t.Fatalf("status = %q, want completed", result.Status)
	}
	if fake.hasCall("session/cancel") {
		t.Fatal("input-required must not cancel the native turn")
	}
	if got := fake.waitCalls(); got < 2 {
		t.Fatalf("wait calls = %d, want at least 2 (poll until answered)", got)
	}
}

// TestDSHWebInputRequiredStopStillCancels keeps an explicit Stop authoritative:
// when the run is interrupted while DSH waits for a user answer, the connector
// still cancels the native turn and reports the interrupted status.
func TestDSHWebInputRequiredStopStillCancels(t *testing.T) {
	fake, _, cfg := newDSHWebFake(t)
	runtime := dshWebTestRuntime(t, cfg)
	runtime.persistSelection("dsh-session-1", SessionSelection{Model: "model-a", ReasoningEffort: "max", Web: true})
	for index := 0; index < 64; index += 1 {
		fake.queueWait("input-required")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type outcome struct {
		result codexRunResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := runtime.runDSHWebResume(ctx, "cmd", "req-cmd", runtime.scan.ByID["dsh-session-1"], "hello", nil)
		done <- outcome{result: result, err: err}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for fake.waitCalls() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if fake.waitCalls() < 2 {
		t.Fatal("connector never reached the input-required wait")
	}
	runtime.mu.Lock()
	if run := runtime.running["dsh-session-1"]; run != nil {
		run.interrupted = true
	}
	runtime.mu.Unlock()
	cancel()
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("err = %v", got.err)
		}
		if got.result.Status != "interrupted" {
			t.Fatalf("status = %q, want interrupted", got.result.Status)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("interrupted run did not finish")
	}
	if !fake.hasCall("session/cancel") {
		t.Fatal("an explicit stop must cancel the native turn")
	}
}

func TestDSHWebCreateSelectsModelAndPermission(t *testing.T) {
	fake, _, cfg := newDSHWebFake(t)
	runtime := dshWebTestRuntime(t, cfg)
	cwd := t.TempDir()
	runtime.cfg.WorkspaceRoots = append(runtime.cfg.WorkspaceRoots, cwd)
	result, err := runtime.runDSHWebCreate(context.Background(), "cmd", "req-create", cwd, "hello", "model-b", "low", "read-only", nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != "created" || result.NativeSessionID == "" || result.LastMessage != "DSH-WEB-DONE" {
		t.Fatalf("result = %+v", result)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.payloads["workspace/create"]) != 1 || len(fake.payloads["session/create"]) != 1 || len(fake.payloads["session/selectModel"]) != 1 || len(fake.payloads["commands/execute"]) != 1 {
		t.Fatalf("payloads = %v", fake.payloads)
	}
	createPayload := fake.payloads["session/create"][0]["args"].(map[string]any)["request"].(map[string]any)
	if createPayload["workspaceId"] != "workspace-projects" || createPayload["cwd"] != nil {
		t.Fatalf("create payload = %+v", createPayload)
	}
	selectPayload := fake.payloads["session/selectModel"][0]["args"].(map[string]any)["request"].(map[string]any)
	if selectPayload["model"] != "model-b" || selectPayload["reasoningEffort"] != "low" {
		t.Fatalf("select payload = %+v", selectPayload)
	}
}

func TestDSHWebClientRejectsNonLoopback(t *testing.T) {
	if client := newDSHWebClient(Config{DSHWebURL: "http://example.com:3080"}); client != nil {
		t.Fatal("non-loopback DSH Web URL must be disabled")
	}
}

func TestDSHWebPromptCarriesInlineImages(t *testing.T) {
	fake, _, cfg := newDSHWebFake(t)
	client := newDSHWebClient(cfg)
	if client == nil {
		t.Fatal("DSH Web client was not created")
	}
	err := client.prompt(context.Background(), "dsh-session-1", "look", "cmd", []dshWebImage{
		{Data: "cG5n", MimeType: "image/png", Name: "shot.png"},
	})
	if err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.payloads["session/prompt"]) != 1 {
		t.Fatalf("prompt calls = %v", fake.payloads["session/prompt"])
	}
	request := fake.payloads["session/prompt"][0]["args"].(map[string]any)["request"].(map[string]any)
	content := request["content"].([]any)
	if len(content) != 2 {
		t.Fatalf("content = %#v", content)
	}
	image := content[1].(map[string]any)
	if image["type"] != "image" || image["data"] != "cG5n" || image["mediaType"] != "image/png" || image["name"] != "shot.png" {
		t.Fatalf("image block = %#v", image)
	}
}

// TestDSHWebDisconnectDoesNotCancelNativeTurn guards the bug where a lost
// Server/Connector connection canceled the command context and the connector
// then sent session/cancel to DSH Web, stopping a turn the user was still
// watching. Only an explicit Stop (activeRun.interrupted) may cancel it.
func TestDSHWebDisconnectDoesNotCancelNativeTurn(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntime(t, index)
	runtime.running["ses-1"] = &activeRun{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result, err := runtime.dshWaitCanceled(ctx, "ses-1", "native-1", codexRunResult{})
	if err != context.Canceled {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if result.Status != "result_unknown" {
		t.Fatalf("status = %q, want result_unknown", result.Status)
	}
}

func TestDSHWebSteerUsesSteerMode(t *testing.T) {
	fake, _, cfg := newDSHWebFake(t)
	runtime := dshWebTestRuntime(t, cfg)
	steerRequestID := "6f1f5a86-3c6d-4a26-9a31-5c1f9d3b7e42"
	if err := runtime.dshWeb.steer(context.Background(), "session-native-1", "adjust course", steerRequestID, nil); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.payloads["session/prompt"]) != 1 {
		t.Fatalf("prompt payloads = %v", fake.payloads)
	}
	request := fake.payloads["session/prompt"][0]["args"].(map[string]any)["request"].(map[string]any)
	if request["mode"] != "steer" || request["sessionId"] != "session-native-1" {
		t.Fatalf("steer request = %+v", request)
	}
	if request["requestId"] != steerRequestID && request["rpcId"] != steerRequestID {
		t.Fatalf("steer request lost the client message id: %+v", request)
	}
}

func TestDSHWebSteerAcceptsImages(t *testing.T) {
	fake, _, cfg := newDSHWebFake(t)
	runtime := dshWebTestRuntime(t, cfg)
	requestID := "2de4c2de-54dc-4be7-a9bc-77a6a9e0c61c"
	if err := runtime.dshWeb.steer(context.Background(), "session-native-1", "adjust course", requestID, []dshWebImage{
		{Data: "cG5n", MimeType: "image/png", Name: "shot.png"},
	}); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.payloads["session/prompt"]) != 1 {
		t.Fatalf("prompt payloads = %v", fake.payloads)
	}
	request := fake.payloads["session/prompt"][0]["args"].(map[string]any)["request"].(map[string]any)
	if request["mode"] != "steer" {
		t.Fatalf("steer mode = %v", request["mode"])
	}
	content := request["content"].([]any)
	if len(content) != 2 {
		t.Fatalf("steer content = %#v", content)
	}
	image := content[1].(map[string]any)
	if image["type"] != "image" || image["data"] != "cG5n" || image["mediaType"] != "image/png" || image["name"] != "shot.png" {
		t.Fatalf("steer image block = %#v", image)
	}
}

func TestRuntimeTerminalStateKeepsOpenDSHTurnRunning(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntime(t, index)
	runtime.scan.ByID = map[string]*ParsedSession{"ses-dsh": {
		SessionID: "ses-dsh", HarnessKind: "dsh", NativeTurnOpen: true,
		UpdatedAtMS: time.Now().UnixMilli(),
	}}
	state, reason := runtime.runtimeWithOpenNativeTurn("ses-dsh", "error", "command_result_unknown")
	if state != "running" || reason != "session_active" {
		t.Fatalf("terminal state = %s/%s, want running/session_active", state, reason)
	}
	runtime.scan.ByID["ses-dsh"].UpdatedAtMS = time.Now().Add(-(maxDSHNativeOpenTurnAge + time.Minute)).UnixMilli()
	state, reason = runtime.runtimeWithOpenNativeTurn("ses-dsh", "error", "command_result_unknown")
	if state != "error" || reason != "command_result_unknown" {
		t.Fatalf("stale terminal state = %s/%s, want error/command_result_unknown", state, reason)
	}
}

// TestDSHWebPromptRequestIDStableForStableClientIDs guards idempotency for
// non-UUID request ids (for example queue rows like "req_..."). A retry with
// the same stable client message id must map to the same deterministic UUIDv5
// requestId instead of a fresh random UUID that queues a duplicate DSH turn.
func TestDSHWebPromptRequestIDStableForStableClientIDs(t *testing.T) {
	if got := dshWebPromptRequestID("6f1f5a86-3c6d-4a26-9a31-5c1f9d3b7e42"); got != "6f1f5a86-3c6d-4a26-9a31-5c1f9d3b7e42" {
		t.Fatalf("UUID request id changed: %q", got)
	}
	first := dshWebPromptRequestID("req_queue_item_1")
	second := dshWebPromptRequestID("req_queue_item_1")
	if first != second {
		t.Fatalf("stable request id is not deterministic: %q vs %q", first, second)
	}
	if _, err := uuid.Parse(first); err != nil {
		t.Fatalf("derived request id %q is not a UUID: %v", first, err)
	}
	if other := dshWebPromptRequestID("req_queue_item_2"); other == first {
		t.Fatalf("different client ids mapped to the same request id %q", first)
	}
	if empty := dshWebPromptRequestID(""); empty == "" {
		t.Fatal("empty request id should generate a UUID")
	}

	fake, _, cfg := newDSHWebFake(t)
	runtime := dshWebTestRuntime(t, cfg)
	for index := 0; index < 2; index++ {
		if err := runtime.dshWeb.prompt(context.Background(), "session-native-1", "hello", "req_queue_item_1", nil); err != nil {
			t.Fatal(err)
		}
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	prompts := fake.payloads["session/prompt"]
	if len(prompts) != 2 {
		t.Fatalf("prompt calls = %d, want 2", len(prompts))
	}
	firstID := prompts[0]["args"].(map[string]any)["request"].(map[string]any)["requestId"]
	secondID := prompts[1]["args"].(map[string]any)["request"].(map[string]any)["requestId"]
	if firstID != secondID || firstID != first {
		t.Fatalf("retry requestIds = %v, %v; want identical %q", firstID, secondID, first)
	}
}
