package internal

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"
)

type fakeAppServer struct {
	t      *testing.T
	reader *bufio.Reader
	writer io.Writer
}

func newFakeAppServer(t *testing.T, clientIn io.Reader, serverOut io.Writer) *fakeAppServer {
	return &fakeAppServer{t: t, reader: bufio.NewReader(clientIn), writer: serverOut}
}

func (f *fakeAppServer) read() map[string]json.RawMessage {
	f.t.Helper()
	line, err := f.reader.ReadBytes('\n')
	if err != nil {
		f.t.Fatalf("fake app-server read: %v", err)
	}
	var message map[string]json.RawMessage
	if err := json.Unmarshal(line, &message); err != nil {
		f.t.Fatalf("fake app-server decode %q: %v", string(line), err)
	}
	return message
}

func (f *fakeAppServer) write(value any) {
	f.t.Helper()
	payload, err := json.Marshal(value)
	if err != nil {
		f.t.Fatalf("fake app-server encode: %v", err)
	}
	if _, err := f.writer.Write(append(payload, '\n')); err != nil {
		f.t.Fatalf("fake app-server write: %v", err)
	}
}

func (f *fakeAppServer) expectMethod(message map[string]json.RawMessage, want string) {
	f.t.Helper()
	var method string
	if err := json.Unmarshal(message["method"], &method); err != nil || method != want {
		f.t.Fatalf("fake app-server method = %q err=%v, want %q (message %+v)", method, err, want, message)
	}
}

func (f *fakeAppServer) respond(id json.RawMessage, result any) {
	f.t.Helper()
	f.write(map[string]any{"id": id, "result": result})
}

func pipeAppServer(t *testing.T) (*appServerClient, *fakeAppServer) {
	t.Helper()
	serverInput, clientOutput := io.Pipe()
	clientInput, serverOutput := io.Pipe()
	client := newAppServerClient(clientInput, clientOutput, func() error {
		_ = clientOutput.Close()
		_ = serverOutput.Close()
		return nil
	})
	fake := newFakeAppServer(t, serverInput, serverOutput)
	client.start()
	t.Cleanup(func() { _ = client.Close() })
	return client, fake
}

func TestAppServerClientInitializeServerRequestAndDecisionReply(t *testing.T) {
	client, fake := pipeAppServer(t)
	requests := make(chan struct {
		id     json.RawMessage
		method string
		params json.RawMessage
	}, 1)
	notifications := make(chan string, 4)
	client.SetHandlers(func(id json.RawMessage, method string, params json.RawMessage) {
		requests <- struct {
			id     json.RawMessage
			method string
			params json.RawMessage
		}{id: id, method: method, params: params}
	}, func(method string, _ json.RawMessage) { notifications <- method })

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		initMessage := fake.read()
		fake.expectMethod(initMessage, "initialize")
		fake.respond(initMessage["id"], map[string]any{"codexHome": "/tmp/codex"})
		initialized := fake.read()
		fake.expectMethod(initialized, "initialized")

		fake.write(map[string]any{
			"id": 0, "method": "item/commandExecution/requestApproval",
			"params": map[string]any{"threadId": "thread-1", "turnId": "turn-1", "itemId": "item-1", "command": "ls", "cwd": "/tmp"},
		})
		reply := fake.read()
		var result struct {
			Decision string `json:"decision"`
		}
		if err := json.Unmarshal(reply["result"], &result); err != nil || result.Decision != "accept" {
			fake.t.Errorf("decision reply = %s err=%v", reply["result"], err)
		}
		fake.write(map[string]any{"method": "thread/started", "params": map[string]any{"thread": map[string]any{"id": "thread-1"}}})
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Initialize(ctx); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	var request struct {
		id     json.RawMessage
		method string
		params json.RawMessage
	}
	select {
	case request = <-requests:
	case <-ctx.Done():
		t.Fatal("server request was not delivered")
	}
	if request.method != "item/commandExecution/requestApproval" {
		t.Fatalf("request method = %q", request.method)
	}
	if err := client.Reply(request.id, map[string]any{"decision": "accept"}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	select {
	case method := <-notifications:
		if method != "thread/started" {
			t.Fatalf("notification = %q", method)
		}
	case <-ctx.Done():
		t.Fatal("notification was not delivered")
	}
	select {
	case <-serverDone:
	case <-ctx.Done():
		t.Fatal("fake server did not finish")
	}
}

func TestAppServerClientRejectsUnknownServerRequest(t *testing.T) {
	client, fake := pipeAppServer(t)
	// No onRequest handler is installed: the client itself must reject an
	// unknown server request without crashing or hanging the reader.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		initMessage := fake.read()
		fake.respond(initMessage["id"], map[string]any{})
		_ = fake.read() // initialized
		fake.write(map[string]any{"id": 7, "method": "unknown/method", "params": map[string]any{}})
		reply := fake.read()
		var rpcError struct {
			Code int64 `json:"code"`
		}
		if err := json.Unmarshal(reply["error"], &rpcError); err != nil || rpcError.Code != -32601 {
			fake.t.Errorf("error reply = %s err=%v", reply["error"], err)
		}
	}()
	if err := client.Initialize(ctx); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	select {
	case <-serverDone:
	case <-ctx.Done():
		t.Fatal("fake server did not finish")
	}
}

func TestAppServerClientReturnsCallErrors(t *testing.T) {
	client, fake := pipeAppServer(t)
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		initMessage := fake.read()
		fake.respond(initMessage["id"], map[string]any{})
		_ = fake.read()
		request := fake.read()
		fake.write(map[string]any{"id": request["id"], "error": map[string]any{"code": -32000, "message": "nope"}})
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Initialize(ctx); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	err := client.Call(ctx, "thread/start", map[string]any{}, nil)
	if err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("call error = %v", err)
	}
	select {
	case <-serverDone:
	case <-ctx.Done():
		t.Fatal("fake server did not finish")
	}
}

func TestAppServerTurnInterruptSendsTurnInterrupt(t *testing.T) {
	client, fake := pipeAppServer(t)
	turn := newAppServerTurn(client, NewNoticeManager(), "ses-1")
	turn.setThreadID("thread-1")
	turn.setTurnID("turn-1")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- turn.interrupt(ctx) }()
	message := fake.read()
	fake.expectMethod(message, "turn/interrupt")
	var params struct {
		ThreadID string `json:"threadId"`
		TurnID   string `json:"turnId"`
	}
	if err := json.Unmarshal(message["params"], &params); err != nil || params.ThreadID != "thread-1" || params.TurnID != "turn-1" {
		t.Fatalf("turn/interrupt params = %s err=%v", message["params"], err)
	}
	fake.respond(message["id"], map[string]any{})
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("interrupt: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("interrupt did not return")
	}
}

func TestAppServerCommandApprovalMapping(t *testing.T) {
	params := json.RawMessage(`{
	  "threadId":"thread-1","turnId":"turn-1","itemId":"item-1","approvalId":"approval-1",
	  "command":"/bin/bash -c ls","cwd":"/tmp","reason":"list files","startedAtMs":42,
	  "commandActions":[{"type":"listFiles","command":"ls","path":null}],
	  "availableDecisions":["accept",{"acceptWithExecpolicyAmendment":{"execpolicy_amendment":["ls"]}},"cancel"]
	}`)
	notice, supported, err := buildAppServerNotice("item/commandExecution/requestApproval", params)
	if err != nil || !supported {
		t.Fatalf("build = supported=%v err=%v", supported, err)
	}
	if notice.open.Kind != NoticeKindCommandApproval || notice.open.Title != "Run command?" || notice.open.Body != "/bin/bash -c ls" {
		t.Fatalf("notice = %+v", notice.open)
	}
	if got := optionIDs(notice.open.Options); strings.Join(got, ",") != "accept,acceptWithExecpolicyAmendment,deny,cancel" {
		t.Fatalf("options = %v", got)
	}
	if notice.open.Details["command"] != "/bin/bash -c ls" || notice.open.Details["cwd"] != "/tmp" {
		t.Fatalf("details = %+v", notice.open.Details)
	}
	result, err := notice.decide(NoticeDecision{OptionID: "accept"})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(result)
	if string(raw) != `{"decision":"accept"}` {
		t.Fatalf("accept decision = %s", raw)
	}
	result, err = notice.decide(NoticeDecision{TimedOut: true})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(result)
	if string(raw) != `{"decision":"cancel"}` {
		t.Fatalf("timeout decision = %s", raw)
	}
	// Deny is always offered even though this app-server's availableDecisions
	// omitted decline, and it maps to the native continue-the-turn decision.
	result, err = notice.decide(NoticeDecision{OptionID: "deny"})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(result)
	if string(raw) != `{"decision":"decline"}` {
		t.Fatalf("deny decision = %s", raw)
	}
	// Cancel stays the abort decision.
	result, err = notice.decide(NoticeDecision{OptionID: "cancel"})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(result)
	if string(raw) != `{"decision":"cancel"}` {
		t.Fatalf("cancel decision = %s", raw)
	}
	if _, err := notice.decide(NoticeDecision{OptionID: "decline"}); commandFailureCode(err) != "invalid_option" {
		t.Fatalf("wire-form decline must not be a public option: %v", err)
	}
}

func TestAppServerFileChangeAndPermissionsMapping(t *testing.T) {
	fileNotice, supported, err := buildAppServerNotice("item/fileChange/requestApproval", json.RawMessage(`{
	  "threadId":"thread-1","turnId":"turn-1","itemId":"item-2","reason":"edit files","grantRoot":"/tmp"
	}`))
	if err != nil || !supported {
		t.Fatalf("file change build = supported=%v err=%v", supported, err)
	}
	if fileNotice.open.Kind != NoticeKindFileChangeApproval || len(fileNotice.open.Options) != 4 {
		t.Fatalf("file change notice = %+v", fileNotice.open)
	}
	if got := strings.Join(optionIDs(fileNotice.open.Options), ","); got != "accept,acceptForSession,deny,cancel" {
		t.Fatalf("file change options = %s", got)
	}
	decision, err := fileNotice.decide(NoticeDecision{OptionID: "acceptForSession"})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(decision)
	if string(raw) != `{"decision":"acceptForSession"}` {
		t.Fatalf("file change decision = %s", raw)
	}

	permissionNotice, supported, err := buildAppServerNotice("item/permissions/requestApproval", json.RawMessage(`{
	  "threadId":"thread-1","turnId":"turn-1","itemId":"item-3","cwd":"/tmp","reason":"network",
	  "permissions":{"network":{"enabled":true}}
	}`))
	if err != nil || !supported {
		t.Fatalf("permissions build = supported=%v err=%v", supported, err)
	}
	if permissionNotice.open.Kind != NoticeKindPermissions || len(permissionNotice.open.Options) != 2 {
		t.Fatalf("permissions notice = %+v", permissionNotice.open)
	}
	decision, err = permissionNotice.decide(NoticeDecision{OptionID: "accept"})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(decision)
	if string(raw) != `{"permissions":{"network":{"enabled":true}},"scope":"turn"}` {
		t.Fatalf("permissions accept = %s", raw)
	}
	decision, _ = permissionNotice.decide(NoticeDecision{OptionID: "deny"})
	raw, _ = json.Marshal(decision)
	if string(raw) != `{"permissions":{},"scope":"turn"}` {
		t.Fatalf("permissions deny = %s", raw)
	}
	if got := strings.Join(optionIDs(permissionNotice.open.Options), ","); got != "accept,deny" {
		t.Fatalf("permissions options = %s", got)
	}
}

func TestAppServerQuestionMapping(t *testing.T) {
	params := json.RawMessage(`{
	  "threadId":"thread-1","turnId":"turn-1","itemId":"item-4","isBlocking":true,
	  "questions":[
	    {"id":"q1","header":"Choice","question":"Pick one","options":[{"label":"A","description":"first"}]},
	    {"id":"q2","header":"Free text","question":"Type something"}
	  ]
	}`)
	notice, supported, err := buildAppServerNotice("item/tool/requestUserInput", params)
	if err != nil || !supported {
		t.Fatalf("build = supported=%v err=%v", supported, err)
	}
	if notice.open.Kind != NoticeKindQuestion || notice.open.Title != "Choice" || notice.open.Body != "Pick one" {
		t.Fatalf("question notice = %+v", notice.open)
	}
	fields, ok := notice.open.Details["fields"]
	if !ok {
		t.Fatalf("question details have no provider-neutral fields: %+v", notice.open.Details)
	}
	fieldsJSON, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	wantFields := `[{"label":"Choice","name":"q1","options":[{"description":"first","label":"A","value":"A"}],"required":true,"type":"select"},{"label":"Free text","name":"q2","required":true,"type":"input"}]`
	if string(fieldsJSON) != wantFields {
		t.Fatalf("question fields = %s, want %s", fieldsJSON, wantFields)
	}
	if questions, ok := notice.open.Details["questions"].([]any); !ok || len(questions) != 2 {
		t.Fatalf("raw questions detail = %#v", notice.open.Details["questions"])
	}
	if len(notice.open.Options) != 1 || notice.open.Options[0].ID != "submit" || notice.open.Options[0].Label != "提交" {
		t.Fatalf("question options = %+v", notice.open.Options)
	}
	decision, err := notice.decide(NoticeDecision{OptionID: "submit", ResponseJSON: `{"q1":"A"}`})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(decision)
	if string(raw) != `{"answers":{"q1":{"answers":["A"]}}}` {
		t.Fatalf("neutral string answer = %s", raw)
	}
	decision, err = notice.decide(NoticeDecision{OptionID: "submit", ResponseJSON: `{"q1":["A","B"]}`})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(decision)
	if string(raw) != `{"answers":{"q1":{"answers":["A","B"]}}}` {
		t.Fatalf("neutral array answer = %s", raw)
	}
	if _, err := notice.decide(NoticeDecision{OptionID: "submit", ResponseJSON: "nope"}); commandFailureCode(err) != "invalid_payload" {
		t.Fatalf("invalid response error = %v", err)
	}
	if _, err := notice.decide(NoticeDecision{OptionID: "submit", ResponseJSON: `{"missing":"A"}`}); commandFailureCode(err) != "invalid_payload" {
		t.Fatalf("unknown question id error = %v", err)
	}
	if _, err := notice.decide(NoticeDecision{OptionID: "submit", ResponseJSON: `{"q1":42}`}); commandFailureCode(err) != "invalid_payload" {
		t.Fatalf("non-string answer error = %v", err)
	}
	// The native Codex shape is not accepted; the public client contract is the
	// provider-neutral {fieldName: value} object.
	if _, err := notice.decide(NoticeDecision{OptionID: "submit", ResponseJSON: `{"answers":{"q1":{"answers":["A"]}}}`}); commandFailureCode(err) != "invalid_payload" {
		t.Fatalf("native-shape response error = %v", err)
	}
	if _, err := notice.decide(NoticeDecision{OptionID: "cancel"}); commandFailureCode(err) != "invalid_option" {
		t.Fatalf("cancel option error = %v", err)
	}
	if _, supported, _ := buildAppServerNotice("item/tool/call", nil); supported {
		t.Fatal("unknown server request was reported as supported")
	}
}

func optionIDs(options []NoticeOption) []string {
	out := make([]string, 0, len(options))
	for _, option := range options {
		out = append(out, option.ID)
	}
	return out
}

func TestAppServerApprovalPolicyMapping(t *testing.T) {
	cases := map[string]string{
		permissionFullAccess:     "never",
		permissionWorkspaceWrite: "untrusted",
		permissionReadOnly:       "untrusted",
		"":                       "untrusted",
	}
	for mode, want := range cases {
		if got := appServerApprovalPolicy(mode); got != want {
			t.Fatalf("approval policy for %q = %q, want %q", mode, got, want)
		}
	}
}

// TestRuntimeCodexCreateRegistersRunAndMapsApprovalPolicy covers two related
// fixes: Full access must start the thread with approvalPolicy=never, and a new
// session must be registered as the active run before turn/start so a reconcile
// scan cannot publish the turn as completed while it is still running.
func TestRuntimeCodexCreateRegistersRunAndMapsApprovalPolicy(t *testing.T) {
	client, fake := pipeAppServer(t)
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	codexHome := t.TempDir()
	runtime := NewRuntime(Config{CodexHome: codexHome}, State{DeviceID: "dev-1"}, index, slog.New(slog.NewTextHandler(io.Discard, nil)))
	runtime.startAppServer = func(context.Context) (*appServerClient, error) { return client, nil }
	runtime.approvalAvailable = true

	go func() {
		initMessage := fake.read()
		fake.expectMethod(initMessage, "initialize")
		fake.respond(initMessage["id"], map[string]any{})
		initialized := fake.read()
		fake.expectMethod(initialized, "initialized")

		start := fake.read()
		fake.expectMethod(start, "thread/start")
		var params struct {
			ApprovalPolicy string `json:"approvalPolicy"`
			Sandbox        string `json:"sandbox"`
		}
		if err := json.Unmarshal(start["params"], &params); err != nil {
			fake.t.Errorf("thread/start params = %s err=%v", start["params"], err)
		} else if params.ApprovalPolicy != "never" || params.Sandbox != permissionFullAccess {
			fake.t.Errorf("thread/start policy = %q sandbox = %q", params.ApprovalPolicy, params.Sandbox)
		}
		fake.respond(start["id"], map[string]any{"thread": map[string]any{"id": "thread-new"}})

		turnStart := fake.read()
		fake.expectMethod(turnStart, "turn/start")
		expected := SessionID(runtime.state.DeviceID, HarnessID(runtime.state.DeviceID, "codex", codexHarnessRoot(codexHome)), "thread-new")
		runtime.mu.Lock()
		_, registered := runtime.running[expected]
		runtime.mu.Unlock()
		if !registered {
			fake.t.Errorf("new Codex session %s was not registered as running before turn/start", expected)
		}
		fake.respond(turnStart["id"], map[string]any{"turn": map[string]any{"id": "turn-new"}})
		fake.write(map[string]any{
			"method": "turn/completed",
			"params": map[string]any{"threadId": "thread-new", "turn": map[string]any{"id": "turn-new", "status": "completed"}},
		})
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	runCtx, cancelRun := context.WithTimeout(ctx, 10*time.Second)
	defer cancelRun()
	result, started, err := runtime.runCodexAppServerTurn(runCtx, appServerTurnOptions{
		Cwd: t.TempDir(), Prompt: "upgrade", NewSession: true,
		PermissionMode: permissionFullAccess, Run: &activeRun{cancel: cancelRun},
	})
	if err != nil {
		t.Fatalf("app-server turn: %v", err)
	}
	if !started || result.NativeSessionID != "thread-new" {
		t.Fatalf("turn result = %+v started=%v", result, started)
	}
	runtime.mu.Lock()
	remaining := len(runtime.running)
	runtime.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("active runs after the turn = %d, want 0", remaining)
	}
}

// TestRuntimeAppServerTurnPublishesApprovalNotice wires the JSON-RPC client,
// NoticeManager and Runtime together over pipes. It does not claim a real Codex
// E2E; the real process smoke is a separate opt-in test.
func TestRuntimeAppServerTurnPublishesApprovalNotice(t *testing.T) {
	client, fake := pipeAppServer(t)
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := NewRuntime(Config{CodexHome: t.TempDir()}, State{DeviceID: "dev-1"}, index, slog.New(slog.NewTextHandler(io.Discard, nil)))
	runtime.startAppServer = func(context.Context) (*appServerClient, error) { return client, nil }
	runtime.approvalAvailable = true

	noticeOpened := make(chan NoticeSnapshot, 1)
	runtime.notices.SetEmitter(func(snapshot NoticeSnapshot) {
		if snapshot.Status == NoticeStatusOpen {
			select {
			case noticeOpened <- snapshot:
			default:
			}
		}
	})

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		initMessage := fake.read()
		fake.expectMethod(initMessage, "initialize")
		fake.respond(initMessage["id"], map[string]any{})
		initialized := fake.read()
		fake.expectMethod(initialized, "initialized")

		resume := fake.read()
		fake.expectMethod(resume, "thread/resume")
		var resumeParams struct {
			ApprovalPolicy string `json:"approvalPolicy"`
			Sandbox        string `json:"sandbox"`
		}
		if err := json.Unmarshal(resume["params"], &resumeParams); err != nil {
			fake.t.Errorf("thread/resume params = %s err=%v", resume["params"], err)
		} else if resumeParams.ApprovalPolicy != "untrusted" || resumeParams.Sandbox != permissionReadOnly {
			fake.t.Errorf("thread/resume policy = %q sandbox = %q", resumeParams.ApprovalPolicy, resumeParams.Sandbox)
		}
		fake.respond(resume["id"], map[string]any{"thread": map[string]any{"id": "thread-1"}})

		turnStart := fake.read()
		fake.expectMethod(turnStart, "turn/start")
		var turnParams struct {
			Input []struct {
				Type string `json:"type"`
				Path string `json:"path"`
				Text string `json:"text"`
			} `json:"input"`
		}
		if err := json.Unmarshal(turnStart["params"], &turnParams); err != nil {
			fake.t.Errorf("turn/start params = %s err=%v", turnStart["params"], err)
		} else {
			if len(turnParams.Input) != 3 || turnParams.Input[0].Type != "text" ||
				turnParams.Input[1].Type != "localImage" || turnParams.Input[1].Path != "/tmp/one.png" ||
				turnParams.Input[2].Type != "localImage" || turnParams.Input[2].Path != "/tmp/two.png" {
				fake.t.Errorf("turn/start input = %+v", turnParams.Input)
			}
		}
		fake.respond(turnStart["id"], map[string]any{"turn": map[string]any{"id": "turn-1"}})

		fake.write(map[string]any{
			"id": 0, "method": "item/commandExecution/requestApproval",
			"params": map[string]any{
				"threadId": "thread-1", "turnId": "turn-1", "itemId": "item-1",
				"command": "ls", "cwd": "/tmp", "availableDecisions": []string{"accept", "cancel"},
			},
		})
		reply := fake.read()
		var result struct {
			Decision string `json:"decision"`
		}
		if err := json.Unmarshal(reply["result"], &result); err != nil || result.Decision != "accept" {
			fake.t.Errorf("approval reply = %s err=%v", reply["result"], err)
		}
		fake.write(map[string]any{
			"method": "item/completed",
			"params": map[string]any{"threadId": "thread-1", "turnId": "turn-1", "item": map[string]any{"type": "agentMessage", "text": "APPROVED"}},
		})
		fake.write(map[string]any{
			"method": "turn/completed",
			"params": map[string]any{"threadId": "thread-1", "turn": map[string]any{"id": "turn-1", "status": "completed", "items": []any{map[string]any{"type": "agentMessage", "text": "APPROVED"}}}},
		})
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resultCh := make(chan struct {
		result codexRunResult
		err    error
	}, 1)
	go func() {
		result, _, err := runtime.runCodexAppServerTurn(ctx, appServerTurnOptions{
			SessionID: "ses-1", NativeSessionID: "thread-1", Cwd: "/tmp", Prompt: "run ls", PermissionMode: permissionReadOnly,
			ImagePaths: []string{"/tmp/one.png", "/tmp/two.png"},
		})
		resultCh <- struct {
			result codexRunResult
			err    error
		}{result: result, err: err}
	}()

	var notice NoticeSnapshot
	select {
	case notice = <-noticeOpened:
	case <-ctx.Done():
		t.Fatal("approval notice was not opened")
	}
	if notice.Kind != NoticeKindCommandApproval || notice.SessionID != "ses-1" {
		t.Fatalf("opened notice = %+v", notice)
	}
	if _, _, err := runtime.notices.Respond(ctx, "ses-1", notice.NoticeID, notice.Revision, "accept", ""); err != nil {
		t.Fatalf("respond to notice: %v", err)
	}

	select {
	case outcome := <-resultCh:
		if outcome.err != nil {
			t.Fatalf("app-server turn: %v", outcome.err)
		}
		if outcome.result.Runtime != "codex_app_server" || outcome.result.NativeSessionID != "thread-1" || outcome.result.LastMessage != "APPROVED" {
			t.Fatalf("turn result = %+v", outcome.result)
		}
	case <-ctx.Done():
		t.Fatal("app-server turn did not complete")
	}
	resolved, ok := runtime.notices.Snapshot(notice.NoticeID)
	if !ok || resolved.Status != NoticeStatusResolved || resolved.Revision != 2 {
		t.Fatalf("resolved notice = %+v ok=%v", resolved, ok)
	}
	select {
	case <-serverDone:
	case <-ctx.Done():
		t.Fatal("fake server did not finish")
	}
}
