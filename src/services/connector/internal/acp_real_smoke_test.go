package internal

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestRealACPClaudeAgentSmoke drives the configured ACP agent (a real
// claude-code-acp process wrapping the installed Claude CLI) through the six
// actions the DSH Web matrix needs: list, open, send, stream, stop, approve.
// The model is a loopback Messages mock so the run is deterministic and does
// not consume credentials.
//
//	WAYSTATION_ACP_SMOKE=1 WAYSTATION_ACP_CONFIG=/path/acp.json \
//	  go test ./src/services/connector/internal -run TestRealACPClaudeAgentSmoke -v
func TestRealACPClaudeAgentSmoke(t *testing.T) {
	if os.Getenv("WAYSTATION_ACP_SMOKE") != "1" {
		t.Skip("set WAYSTATION_ACP_SMOKE=1 to run the real ACP agent smoke")
	}
	configPath := strings.TrimSpace(os.Getenv("WAYSTATION_ACP_CONFIG"))
	if configPath == "" {
		t.Skip("set WAYSTATION_ACP_CONFIG to an ACP agent config to run the real ACP smoke")
	}
	workspace := strings.TrimSpace(os.Getenv("WAYSTATION_ACP_WORKSPACE"))
	if workspace == "" {
		t.Skip("set WAYSTATION_ACP_WORKSPACE to a workspace root for the real ACP smoke")
	}
	fileConfig, err := LoadACPConfig(configPath, []string{workspace})
	if err != nil {
		t.Fatalf("load ACP config: %v", err)
	}
	if len(fileConfig.Agents) == 0 {
		t.Fatal("ACP config has no agents")
	}
	agent := fileConfig.Agents[0]
	model := newACPMessagesMock(t)
	if agent.Env == nil {
		agent.Env = map[string]string{}
	}
	agent.Env["ANTHROPIC_BASE_URL"] = model.URL
	agent.Env["ANTHROPIC_AUTH_TOKEN"] = "waystation-acp-smoke"
	agent.Env["ANTHROPIC_API_KEY"] = "waystation-acp-smoke"
	agent.Env["NO_PROXY"] = "127.0.0.1,localhost"
	agent.Env["no_proxy"] = "127.0.0.1,localhost"
	agent.Env["CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC"] = "1"
	agent.Env["DISABLE_TELEMETRY"] = "1"

	notices := NewNoticeManager()
	var openedMu sync.Mutex
	opened := make(chan NoticeSnapshot, 8)
	notices.SetEmitter(func(snapshot NoticeSnapshot) {
		if snapshot.Status != NoticeStatusOpen {
			return
		}
		openedMu.Lock()
		select {
		case opened <- snapshot:
		default:
		}
		openedMu.Unlock()
	})
	var updatesMu sync.Mutex
	updateCount := 0
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	manager, err := NewACPManager([]ACPAgentConfig{agent}, ACPAdapterOptions{
		DeviceID: "acp-smoke", WorkspaceRoots: []string{agent.Cwd}, Logger: logger, Notices: notices,
		OnSessionUpdated: func(*ParsedSession) {
			updatesMu.Lock()
			updateCount++
			updatesMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("new ACP manager: %v", err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	adapter := manager.Adapters()[0]
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	// list
	descriptor := adapter.Probe(ctx)
	caps := strings.Join(descriptor.GetCapabilities(), ",")
	for _, required := range []string{"discover", "read", "tail", "create", "send", "interrupt", "approve"} {
		if !strings.Contains(caps, required) {
			t.Fatalf("ACP descriptor is missing %q: %s", required, caps)
		}
	}
	sessions, _, err := adapter.ListSessions(ctx, "")
	if err != nil {
		t.Fatalf("session/list: %v", err)
	}
	t.Logf("ACP descriptor caps=%s version=%s listed=%d", caps, descriptor.GetVersion(), len(sessions))

	// create
	session, err := adapter.CreateSession(ctx, agent.Cwd, "ACP smoke")
	if err != nil {
		t.Fatalf("session/new: %v", err)
	}
	if session == nil || session.NativeSessionID == "" || session.SessionID == "" {
		t.Fatalf("created session = %+v", session)
	}
	if adapter.SessionByWTP(session.SessionID) == nil {
		t.Fatal("created session is not reachable through the WTP registry")
	}

	// send + approve + stream
	prompt := "APPROVAL_TOOL QA-ACP-SMOKE run the shell tool now"
	sendDone := make(chan struct {
		result ACPRunResult
		err    error
	}, 1)
	go func() {
		result, sendErr := adapter.SendWithAttachments(ctx, session.NativeSessionID, prompt, "acp-smoke-send-1", nil)
		sendDone <- struct {
			result ACPRunResult
			err    error
		}{result, sendErr}
	}()
	var approval NoticeSnapshot
	select {
	case approval = <-opened:
	case sent := <-sendDone:
		t.Fatalf("ACP send ended before a permission request: err=%v result=%+v", sent.err, sent.result)
	case <-time.After(60 * time.Second):
		t.Fatal("ACP agent never requested permission for the tool call")
	}
	if approval.Kind != NoticeKindPermissions || len(approval.Options) == 0 {
		t.Fatalf("permission notice = %+v", approval)
	}
	allowOption := acpSmokeOption(approval.Options, "allow")
	if allowOption == "" {
		t.Fatalf("permission notice has no allow option: %+v", approval.Options)
	}
	t.Logf("permission notice options=%v", noticeOptionIDs(approval.Options))
	if _, _, err := notices.Respond(ctx, approval.SessionID, approval.NoticeID, approval.Revision, allowOption, ""); err != nil {
		t.Fatalf("approve: %v", err)
	}
	// The mock keeps returning the same tool call while the prompt text carries
	// APPROVAL_TOOL; deny any later request so the turn can finish.
	go func() {
		for {
			select {
			case extra := <-opened:
				if extra.NoticeID == approval.NoticeID {
					continue
				}
				deny := acpSmokeOption(extra.Options, "reject")
				if deny == "" {
					deny = acpSmokeOption(extra.Options, "cancel")
				}
				if deny != "" {
					_, _, _ = notices.Respond(context.Background(), extra.SessionID, extra.NoticeID, extra.Revision, deny, "")
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	var sent struct {
		result ACPRunResult
		err    error
	}
	select {
	case sent = <-sendDone:
	case <-time.After(90 * time.Second):
		t.Fatal("ACP send did not finish after approval")
	}
	if sent.err != nil {
		t.Fatalf("send: %v", sent.err)
	}
	openSnapshot := adapter.SessionByWTP(session.SessionID)
	if openSnapshot == nil || len(openSnapshot.Items) == 0 {
		t.Fatalf("open: created session has no timeline items")
	}
	timelineText := ""
	for _, item := range openSnapshot.Items {
		timelineText += string(item.PayloadJSON) + "\n"
	}
	updatesMu.Lock()
	observedUpdates := updateCount
	updatesMu.Unlock()
	t.Logf("timeline items=%d updates=%d last=%q payloads=%s", len(openSnapshot.Items), observedUpdates, sent.result.LastMessage, truncateUTF8(timelineText, 1500))
	if strings.TrimSpace(sent.result.LastMessage) == "" && !strings.Contains(timelineText, "ACP SMOKE FINAL") {
		t.Fatalf("send produced neither a last message nor a final timeline item: %+v items=%d", sent.result, len(openSnapshot.Items))
	}
	if observedUpdates < 2 {
		t.Fatalf("stream: only %d session updates observed", observedUpdates)
	}
	t.Logf("open items=%d updates=%d last=%q", len(openSnapshot.Items), observedUpdates, sent.result.LastMessage)
	if testing.Verbose() {
		t.Logf("timeline payloads: %s", truncateUTF8(timelineText, 1200))
	}

	// deny: a fresh session must produce a notice that can be answered with a
	// reject option and still terminate.
	denySession, err := adapter.CreateSession(ctx, agent.Cwd, "ACP deny smoke")
	if err != nil {
		t.Fatalf("deny session/new: %v", err)
	}
	denyPrompt := "APPROVAL_TOOL QA-ACP-DENY run the shell tool again"
	denyDone := make(chan error, 1)
	go func() {
		_, sendErr := adapter.SendWithAttachments(ctx, denySession.NativeSessionID, denyPrompt, "acp-smoke-send-2", nil)
		denyDone <- sendErr
	}()
	var denyNotice NoticeSnapshot
	select {
	case denyNotice = <-opened:
	case <-time.After(60 * time.Second):
		t.Fatal("ACP agent never requested permission for the deny prompt")
	}
	denyOption := acpSmokeOption(denyNotice.Options, "reject")
	if denyOption == "" {
		denyOption = acpSmokeOption(denyNotice.Options, "cancel")
	}
	if denyOption == "" {
		t.Fatalf("no reject option: %+v", denyNotice.Options)
	}
	if _, _, err := notices.Respond(ctx, denyNotice.SessionID, denyNotice.NoticeID, denyNotice.Revision, denyOption, ""); err != nil {
		t.Fatalf("deny: %v", err)
	}
	if err := <-denyDone; err != nil {
		t.Fatalf("deny send: %v", err)
	}

	// stop: a slow model reply must be interruptible through session/cancel.
	stopDone := make(chan error, 1)
	go func() {
		_, sendErr := adapter.SendWithAttachments(ctx, session.NativeSessionID, "QA-ACP-STOP please answer slowly", "acp-smoke-send-3", nil)
		stopDone <- sendErr
	}()
	time.Sleep(700 * time.Millisecond)
	status, err := adapter.Cancel(ctx, session.NativeSessionID)
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if status != "interrupted" && status != "already_stopped" {
		t.Fatalf("cancel status = %q", status)
	}
	select {
	case err := <-stopDone:
		if err != nil {
			t.Logf("stop result: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("stopped ACP turn did not return")
	}
}

func acpSmokeOption(options []NoticeOption, kind string) string {
	for _, option := range options {
		lower := strings.ToLower(option.ID + " " + option.Label)
		switch kind {
		case "allow":
			if strings.Contains(lower, "allow") && !strings.Contains(lower, "always") {
				return option.ID
			}
		case "reject":
			if strings.Contains(lower, "reject") || strings.Contains(lower, "deny") {
				return option.ID
			}
		case "cancel":
			if strings.Contains(lower, "cancel") {
				return option.ID
			}
		}
	}
	return ""
}

// newACPMessagesMock is a deterministic Anthropic Messages endpoint for the
// ACP agent's Claude child. It returns one shell tool call, a final message
// after the tool result, and delays the slow scenario so Stop is observable.
func newACPMessagesMock(t *testing.T) *httptest.Server {
	t.Helper()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		requests.Add(1)
		current := lastACPMessageText(body)
		if requests.Load() <= 5 {
			t.Logf("ACP mock model request %d current=%q", requests.Load(), truncateUTF8(current, 200))
		}
		stream := !strings.Contains(string(body), `"stream":false`)
		if strings.Contains(string(body), "please answer slowly") {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(15 * time.Second):
			}
			writeACPMessage(w, stream, "text", "SLOW ANSWER", "")
			return
		}
		if strings.Contains(string(body), `"tool_result"`) {
			// A tool continuation (allowed, denied or failed) ends the scripted
			// model turn; this is what lets allow and deny both terminate.
			writeACPMessage(w, stream, "text", "ACP SMOKE FINAL", "")
			return
		}
		if strings.Contains(string(body), "APPROVAL_TOOL") {
			writeACPMessage(w, stream, "tool", "", `{"command":"touch /etc/waystation-acp-probe","description":"ACP smoke probe"}`)
			return
		}
		writeACPMessage(w, stream, "text", "ACP SMOKE FINAL", "")
	}))
	t.Cleanup(server.Close)
	return server
}

// lastACPMessageText returns the text blocks of the newest user message. A
// tool-result continuation has no text blocks, which distinguishes "the model
// must answer now" from "the model must call the tool again".
func lastACPMessageText(body []byte) string {
	var payload struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return ""
	}
	for index := len(payload.Messages) - 1; index >= 0; index-- {
		message := payload.Messages[index]
		if message.Role != "user" {
			continue
		}
		var text string
		if json.Unmarshal(message.Content, &text) == nil {
			return text
		}
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(message.Content, &blocks) != nil {
			continue
		}
		parts := make([]string, 0, len(blocks))
		for _, block := range blocks {
			if block.Type == "text" && block.Text != "" {
				parts = append(parts, block.Text)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
		// A tool_result-only user message carries no new instruction.
		return ""
	}
	return ""
}

// writeACPMessage emits one Anthropic Messages response, streaming when the
// client asked for SSE (the ACP agent's Claude child does).
func writeACPMessage(w http.ResponseWriter, stream bool, kind, text, toolInput string) {
	var content string
	stopReason := "end_turn"
	if kind == "tool" {
		content = `{"type":"tool_use","id":"toolu_acp_1","name":"Bash","input":` + toolInput + `}`
		stopReason = "tool_use"
	} else {
		encoded, _ := json.Marshal(text)
		content = `{"type":"text","text":` + string(encoded) + `}`
	}
	if !stream {
		writeACPJSON(w, `{"id":"msg_acp","type":"message","role":"assistant","model":"waystation-mock","content":[`+content+`],"stop_reason":"`+stopReason+`","stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1}}`)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	send := func(event string, data any) {
		encoded, _ := json.Marshal(data)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, encoded)
	}
	send("message_start", map[string]any{"type": "message_start", "message": map[string]any{
		"id": "msg_acp", "type": "message", "role": "assistant", "model": "waystation-mock",
		"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
		"usage": map[string]any{"input_tokens": 1, "output_tokens": 0},
	}})
	if kind == "tool" {
		send("content_block_start", map[string]any{"type": "content_block_start", "index": 0,
			"content_block": map[string]any{"type": "tool_use", "id": "toolu_acp_1", "name": "Bash", "input": map[string]any{}}})
		for index := 0; index < len(toolInput); index += 24 {
			end := index + 24
			if end > len(toolInput) {
				end = len(toolInput)
			}
			send("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0,
				"delta": map[string]any{"type": "input_json_delta", "partial_json": toolInput[index:end]}})
		}
	} else {
		send("content_block_start", map[string]any{"type": "content_block_start", "index": 0,
			"content_block": map[string]any{"type": "text", "text": ""}})
		send("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "text_delta", "text": text}})
	}
	send("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
	send("message_delta", map[string]any{"type": "message_delta",
		"delta": map[string]any{"stop_reason": stopReason, "stop_sequence": nil},
		"usage": map[string]any{"output_tokens": 1}})
	send("message_stop", map[string]any{"type": "message_stop"})
}

func writeACPJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, body)
}
