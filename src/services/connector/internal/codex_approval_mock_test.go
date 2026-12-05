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
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestRealCodexApprovalMock proves GW-42 against the real codex app-server and
// the shared deterministic mock model. It is opt-in because it needs the mock
// Responses API on 127.0.0.1:18090 and the installed codex CLI:
//
//	WAYSTATION_CODEX_APPROVAL_MOCK=1 go test ./src/services/connector/internal \
//	  -run TestRealCodexApprovalMock -v -timeout 5m
func TestRealCodexApprovalMock(t *testing.T) {
	if os.Getenv("WAYSTATION_CODEX_APPROVAL_MOCK") != "1" {
		t.Skip("set WAYSTATION_CODEX_APPROVAL_MOCK=1 to run the real Codex approval smoke")
	}
	t.Setenv("WAYSTATION_MOCK_KEY", "waystation-mock-key")
	server := newCodexResponsesMock(t)
	codexHome := writeMockCodexHome(t, server.URL+"/v1")
	nonce := "QA-GW42-" + time.Now().Format("150405.000")

	runTurn := func(t *testing.T, option string) (NoticeSnapshot, codexRunResult, error) {
		t.Helper()
		cwd := t.TempDir()
		index, err := OpenIndex(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = index.Close() })
		runtime := NewRuntime(Config{CodexHome: codexHome, WorkspaceRoots: []string{cwd}}, State{DeviceID: "codex-smoke"}, index,
			slog.New(slog.NewTextHandler(io.Discard, nil)))
		runtime.approvalAvailable = true
		opened := make(chan NoticeSnapshot, 4)
		resolved := make(chan NoticeSnapshot, 4)
		runtime.notices.SetEmitter(func(snapshot NoticeSnapshot) {
			switch snapshot.Status {
			case NoticeStatusOpen:
				select {
				case opened <- snapshot:
				default:
				}
			case NoticeStatusResolved:
				select {
				case resolved <- snapshot:
				default:
				}
			}
		})
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		type outcome struct {
			result codexRunResult
			err    error
		}
		done := make(chan outcome, 1)
		go func() {
			result, _, err := runtime.runCodexAppServerTurn(ctx, appServerTurnOptions{
				Cwd: cwd, PermissionMode: permissionWorkspaceWrite, NewSession: true,
				Prompt: "[tool] Use the shell to run the requested probe. " + nonce,
			})
			done <- outcome{result: result, err: err}
		}()
		var notice NoticeSnapshot
		deadline := time.Now().Add(60 * time.Second)
		for time.Now().Before(deadline) && notice.NoticeID == "" {
			select {
			case candidate := <-opened:
				notice = candidate
			case result := <-done:
				t.Fatalf("turn ended before an approval notice: err=%v result=%+v", result.err, result.result)
			case <-time.After(100 * time.Millisecond):
			}
		}
		if notice.NoticeID == "" {
			t.Fatal("real Codex app-server did not request approval")
		}
		if notice.Revision != 1 || notice.Kind != NoticeKindCommandApproval {
			t.Fatalf("notice = %+v", notice)
		}
		if notice.ExpiresAt == "" || len(notice.Options) == 0 {
			t.Fatalf("notice is missing options or expiry: %+v", notice)
		}
		found := false
		for _, candidate := range notice.Options {
			if candidate.ID == option {
				found = true
			}
		}
		if !found {
			t.Fatalf("approval notice has no %q option: %v", option, noticeOptionIDs(notice.Options))
		}
		if _, _, err := runtime.notices.Respond(ctx, notice.SessionID, notice.NoticeID, notice.Revision, option, ""); err != nil {
			t.Fatalf("notice.respond: %v", err)
		}
		select {
		case settled := <-resolved:
			if settled.Revision <= notice.Revision {
				t.Fatalf("resolved notice revision = %d", settled.Revision)
			}
		case <-ctx.Done():
			t.Fatal("notice did not resolve")
		}
		select {
		case result := <-done:
			return notice, result.result, result.err
		case <-ctx.Done():
			t.Fatal("Codex turn did not terminate after the approval answer")
			return notice, codexRunResult{}, nil
		}
	}

	t.Run("allow", func(t *testing.T) {
		notice, result, err := runTurn(t, "accept")
		if err != nil {
			t.Fatalf("approved turn failed: %v", err)
		}
		if result.LastMessage == "" {
			t.Fatalf("approved turn returned no message: %+v", result)
		}
		if !codexSessionContains(t, codexHome, nonce, "waystation-approval-probe") {
			t.Fatal("native Codex session did not record the approved command")
		}
		t.Logf("GW-42 allow: notice=%s options=%v last=%q", notice.NoticeID, noticeOptionIDs(notice.Options), result.LastMessage)
	})
	t.Run("deny", func(t *testing.T) {
		notice, result, err := runTurn(t, "deny")
		if err != nil {
			t.Fatalf("denied turn failed: %v", err)
		}
		// "decline" means "do not run this tool; let the agent continue the
		// turn", so the model's follow-up text must be present.
		if result.LastMessage != "GW42 turn finished" {
			t.Fatalf("deny did not continue the turn normally: %+v", result)
		}
		foundDeny := false
		for _, option := range notice.Options {
			if option.ID == "deny" && option.Label == "Deny" && option.Style == "danger" {
				foundDeny = true
			}
		}
		if !foundDeny {
			t.Fatalf("notice has no Deny option: %v", noticeOptionIDs(notice.Options))
		}
		// A denied approval must terminate the turn. The app-server may report
		// the denial as a turn error or as a normal turn end; both are valid as
		// long as it returns promptly instead of hanging.
		if err != nil && strings.Contains(err.Error(), "context canceled") {
			t.Fatalf("denied turn hung: %v", err)
		}
	})
}

// TestRealCodexFullAccessSkipsApproval proves the permission mapping against
// the real app-server: a Full access session must start the thread with
// approval_policy=never (visible in the native turn_context) and must not open
// any approval notice for a command outside the workspace.
func TestRealCodexFullAccessSkipsApproval(t *testing.T) {
	if os.Getenv("WAYSTATION_CODEX_APPROVAL_MOCK") != "1" {
		t.Skip("set WAYSTATION_CODEX_APPROVAL_MOCK=1 to run the real Codex approval smoke")
	}
	t.Setenv("WAYSTATION_MOCK_KEY", "waystation-mock-key")
	server := newCodexResponsesMock(t)
	codexHome := writeMockCodexHome(t, server.URL+"/v1")
	cwd := t.TempDir()
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := NewRuntime(Config{CodexHome: codexHome, WorkspaceRoots: []string{cwd}}, State{DeviceID: "codex-full"}, index,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	runtime.approvalAvailable = true
	var opened []NoticeSnapshot
	runtime.notices.SetEmitter(func(snapshot NoticeSnapshot) {
		if snapshot.Status == NoticeStatusOpen {
			opened = append(opened, snapshot)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	result, started, err := runtime.runCodexAppServerTurn(ctx, appServerTurnOptions{
		Cwd: cwd, PermissionMode: permissionFullAccess, NewSession: true,
		Prompt: "[tool] Run the requested probe without asking for approval.",
	})
	if err != nil {
		t.Fatalf("full-access turn failed: %v", err)
	}
	if !started || result.LastMessage != "GW42 turn finished" {
		t.Fatalf("full-access turn = %+v started=%v", result, started)
	}
	if len(opened) != 0 {
		t.Fatalf("Full access opened %d approval notice(s): %+v", len(opened), opened)
	}
	found := false
	_ = filepath.WalkDir(filepath.Join(codexHome, "sessions"), func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil || entry == nil || entry.IsDir() || !strings.HasSuffix(path, ".jsonl") {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr == nil && strings.Contains(string(data), `"approval_policy":"never"`) {
			found = true
		}
		return nil
	})
	if !found {
		t.Fatal("native turn_context did not record approval_policy=never")
	}

	// The same rollout must convert to a well-ordered conversation: the tool
	// call and its result come before the single closing turn/end, never after.
	var rolloutPath string
	_ = filepath.WalkDir(filepath.Join(codexHome, "sessions"), func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr == nil && entry != nil && !entry.IsDir() && strings.HasSuffix(path, ".jsonl") {
			rolloutPath = path
			return filepath.SkipAll
		}
		return nil
	})
	if rolloutPath == "" {
		t.Fatal("no Codex rollout written")
	}
	session, err := ParseCodexSession("codex-full", codexHome, rolloutPath)
	if err != nil {
		t.Fatalf("parse rollout: %v", err)
	}
	if session.NativeTurnOpen {
		t.Fatal("task_complete must leave the native turn closed")
	}
	drafts, err := codexSessionEvents(session, converterContext{FallbackTS: session.UpdatedAtMS})
	if err != nil {
		t.Fatalf("convert rollout: %v", err)
	}
	if len(drafts) == 0 || drafts[0].Event.GetType() != EventTurnStart || drafts[len(drafts)-1].Event.GetType() != EventTurnEnd {
		t.Fatalf("turn must start at turn/start and end at turn/end: %v", eventTypes(draftEvents(drafts)))
	}
	closed := false
	for _, draft := range drafts {
		if draft.Event.GetType() == EventTurnEnd {
			closed = true
			continue
		}
		if closed && draft.Event.GetType() == EventToolCall {
			t.Fatalf("tool call arrived after turn/end: %v", eventTypes(draftEvents(drafts)))
		}
	}
}

func writeMockCodexHome(t *testing.T, baseURL string) string {
	t.Helper()
	home := t.TempDir()
	config := `model = "waystation-mock"
model_provider = "waystation-mock"
approval_policy = "on-request"
sandbox_mode = "workspace-write"
suppress_unstable_features_warning = true

[model_providers.waystation-mock]
name = "Waystation Mock"
base_url = "` + baseURL + `"
env_key = "WAYSTATION_MOCK_KEY"
wire_api = "responses"
`
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	return home
}

func codexSessionContains(t *testing.T, codexHome, nonce, command string) bool {
	t.Helper()
	found := false
	_ = filepath.WalkDir(filepath.Join(codexHome, "sessions"), func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry == nil || entry.IsDir() || !strings.HasSuffix(path, ".jsonl") {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil
		}
		if strings.Contains(string(data), nonce) && strings.Contains(string(data), command) {
			found = true
		}
		return nil
	})
	return found
}

func noticeOptionIDs(options []NoticeOption) []string {
	ids := make([]string, 0, len(options))
	for _, option := range options {
		ids = append(ids, option.ID)
	}
	return ids
}

// newCodexResponsesMock serves the Responses API for one escalating tool call
// followed by a final text answer. Using an in-process mock keeps the proof
// deterministic and independent of the shared 18090 instance, while the
// codex app-server, its sandbox and its JSONL sessions stay real.
func newCodexResponsesMock(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/responses") {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		send := func(event string, data any) {
			encoded, _ := json.Marshal(data)
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, encoded)
		}
		send("response.created", map[string]any{
			"type": "response.created",
			"response": map[string]any{
				"id": "resp_gw42", "object": "response", "status": "in_progress",
				"model": "waystation-mock", "output": []any{}, "usage": nil,
			},
		})
		if strings.Contains(string(body), `"function_call_output"`) {
			item := map[string]any{
				"id": "msg_gw42", "type": "message", "status": "completed", "role": "assistant",
				"content": []any{map[string]any{"type": "output_text", "text": "GW42 turn finished", "annotations": []any{}}},
			}
			send("response.output_item.done", map[string]any{"type": "response.output_item.done", "output_index": 0, "item": item})
			send("response.completed", map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"id": "resp_gw42", "object": "response", "status": "completed",
					"model": "waystation-mock", "output": []any{item},
					"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
				},
			})
			return
		}
		toolName := codexShellToolName(body)
		arguments := `{"cmd":"touch /etc/waystation-approval-probe"}`
		item := map[string]any{
			"id": "fc_gw42", "type": "function_call", "status": "in_progress",
			"call_id": "call_gw42", "name": toolName, "arguments": "",
		}
		send("response.output_item.added", map[string]any{"type": "response.output_item.added", "output_index": 0, "item": item})
		for index := 0; index < len(arguments); index += 16 {
			end := index + 16
			if end > len(arguments) {
				end = len(arguments)
			}
			send("response.function_call_arguments.delta", map[string]any{
				"type": "response.function_call_arguments.delta", "item_id": "fc_gw42",
				"output_index": 0, "delta": arguments[index:end],
			})
		}
		send("response.function_call_arguments.done", map[string]any{
			"type": "response.function_call_arguments.done", "item_id": "fc_gw42",
			"output_index": 0, "arguments": arguments,
		})
		completed := map[string]any{
			"id": "fc_gw42", "type": "function_call", "status": "completed",
			"call_id": "call_gw42", "name": toolName, "arguments": arguments,
		}
		send("response.output_item.done", map[string]any{"type": "response.output_item.done", "output_index": 0, "item": completed})
		send("response.completed", map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id": "resp_gw42", "object": "response", "status": "completed",
				"model": "waystation-mock", "output": []any{completed},
				"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
			},
		})
	}))
	t.Cleanup(server.Close)
	return server
}

// codexShellToolName picks Codex's command tool from the request's tool list
// instead of hard-coding a CLI version's schema.
func codexShellToolName(body []byte) string {
	var request struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if json.Unmarshal(body, &request) == nil {
		for _, tool := range request.Tools {
			if tool.Name == "exec_command" || tool.Name == "shell" {
				return tool.Name
			}
		}
		for _, tool := range request.Tools {
			if strings.Contains(tool.Name, "exec") || strings.Contains(tool.Name, "shell") {
				return tool.Name
			}
		}
	}
	return "exec_command"
}
