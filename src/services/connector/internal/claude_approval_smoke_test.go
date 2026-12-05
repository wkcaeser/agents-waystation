package internal

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestRealClaudeApprovalSmoke drives the installed claude CLI against a local
// mock Messages API. It proves the provenance an approval needs: a real CLI
// process emits can_use_tool, receives the connector's control_response, and
// the allowed command actually runs (or is skipped on deny).
//
//	WAYSTATION_CLAUDE_APPROVAL_SMOKE=1 go test ./src/services/connector/internal \
//	  -run TestRealClaudeApprovalSmoke -v -timeout 5m
//
// It is opt-in because it launches the real CLI; it never uses the user's
// credentials or the public API (all traffic goes to 127.0.0.1).
func TestRealClaudeApprovalSmoke(t *testing.T) {
	if os.Getenv("WAYSTATION_CLAUDE_APPROVAL_SMOKE") != "1" {
		t.Skip("set WAYSTATION_CLAUDE_APPROVAL_SMOKE=1 to run the real Claude approval smoke")
	}
	binary, err := exec.LookPath("claude")
	if err != nil {
		t.Fatal("claude CLI is not installed")
	}
	probeCtx, probeCancel := context.WithTimeout(context.Background(), claudeApprovalProbeTimeout)
	probed := probeClaudeApproval(probeCtx, binary)
	probeCancel()
	if !probed {
		t.Fatal("probeClaudeApproval did not observe a real can_use_tool request")
	}

	run := func(t *testing.T, option string) (notice NoticeSnapshot, marker string) {
		t.Helper()
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				http.NotFound(w, r)
				return
			}
			body, _ := io.ReadAll(io.LimitReader(r.Body, claudeProbeMaxRequestBytes))
			calls.Add(1)
			if strings.Contains(string(body), `"tool_result"`) {
				writeJSONBody(w, `{"id":"msg_smoke_2","type":"message","role":"assistant","model":"mock","content":[{"type":"text","text":"SMOKE FINAL"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":2,"output_tokens":1}}`)
				return
			}
			writeJSONBody(w, `{"id":"msg_smoke_1","type":"message","role":"assistant","model":"mock","content":[{"type":"tool_use","id":"toolu_smoke","name":"Bash","input":{"command":"sh -c 'printf WAYSTATION_SMOKE > waystation-smoke-marker.txt'"}}],"stop_reason":"tool_use","stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1}}`)
		}))
		defer server.Close()
		t.Setenv("ANTHROPIC_BASE_URL", server.URL)
		t.Setenv("ANTHROPIC_API_KEY", "waystation-smoke-key")
		t.Setenv("ANTHROPIC_AUTH_TOKEN", "waystation-smoke-key")
		t.Setenv("CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", "1")
		t.Setenv("DISABLE_TELEMETRY", "1")
		t.Setenv("DISABLE_ERROR_REPORTING", "1")
		t.Setenv("NO_PROXY", "127.0.0.1,localhost")
		t.Setenv("no_proxy", "127.0.0.1,localhost")

		home := t.TempDir()
		cwd := t.TempDir()
		index, err := OpenIndex(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = index.Close() })
		runtime := NewRuntime(Config{ClaudeHome: home, WorkspaceRoots: []string{cwd}}, State{DeviceID: "claude-smoke"}, index,
			slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug})))
		runtime.claudeControl = true
		runtime.claudeSupportsSessionID = true
		runtime.claudeSupportsApproval = true
		runtime.claudeProbeObserved = true
		harnessID := HarnessID("claude-smoke", "claude", claudeSessionRoot(home))
		harness := &HarnessDescriptor{
			HarnessId: harnessID, Kind: "claude", DisplayName: "Claude Code",
			Capabilities: []string{"discover", "read", "tail", "catalog", "create", "send", "interrupt", "approve"},
		}
		session := &ParsedSession{
			SessionID: "ses-smoke", NativeSessionID: "native-smoke", HarnessID: harnessID, HarnessKind: "claude",
			Cwd: cwd, SourceState: "available",
		}
		runtime.scan = ScanResult{Harness: harness, Harnesses: []*HarnessDescriptor{harness},
			ByID: map[string]*ParsedSession{session.SessionID: session}, Sessions: []*ParsedSession{session}}

		opened := make(chan NoticeSnapshot, 4)
		runtime.notices.SetEmitter(func(snapshot NoticeSnapshot) {
			if snapshot.Status == NoticeStatusOpen {
				select {
				case opened <- snapshot:
				default:
				}
			}
		})
		turn := make(chan struct {
			state string
			err   error
		}, 1)
		createPayload, _ := json.Marshal(map[string]any{
			"cwd": cwd, "initialText": "run the approval smoke command",
		})
		go func() {
			state, _, err := runtime.executeCommand(context.Background(), &Command{
				CommandId: "cmd-claude-smoke", Kind: "session.create",
				PayloadJson: string(createPayload),
			})
			turn <- struct {
				state string
				err   error
			}{state, err}
		}()
		var snapshot NoticeSnapshot
		select {
		case snapshot = <-opened:
		case result := <-turn:
			t.Fatalf("real Claude turn ended before a permission notice: state=%q err=%v", result.state, result.err)
		case <-time.After(30 * time.Second):
			t.Fatal("real Claude did not publish a permission notice")
		}
		if snapshot.Kind != NoticeKindCommandApproval || !strings.Contains(snapshot.Body, "WAYSTATION_SMOKE") {
			t.Fatalf("notice = %+v", snapshot)
		}
		payload, _ := json.Marshal(map[string]any{
			"noticeId": snapshot.NoticeID, "noticeRevision": snapshot.Revision, "optionId": option,
		})
		state, _, err := runtime.executeCommand(context.Background(), &Command{
			CommandId: "cmd-claude-smoke-answer", SessionId: snapshot.SessionID, Kind: "notice.respond", PayloadJson: string(payload),
		})
		if err != nil || state != "succeeded" {
			t.Fatalf("notice.respond = %q err=%v", state, err)
		}
		select {
		case result := <-turn:
			if result.err != nil || result.state != "succeeded" {
				t.Fatalf("turn = %q err=%v", result.state, result.err)
			}
		case <-time.After(60 * time.Second):
			t.Fatal("real Claude turn did not finish after the permission answer")
		}
		if calls.Load() < 2 {
			t.Fatalf("mock Messages API saw %d calls; expected the tool result round trip", calls.Load())
		}
		return snapshot, filepath.Join(cwd, "waystation-smoke-marker.txt")
	}

	t.Run("allow", func(t *testing.T) {
		_, marker := run(t, "allow")
		data, err := os.ReadFile(marker)
		if err != nil {
			t.Fatalf("allowed command did not run: %v", err)
		}
		if string(data) != "WAYSTATION_SMOKE" {
			t.Fatalf("marker = %q", data)
		}
	})
	t.Run("deny", func(t *testing.T) {
		_, marker := run(t, "deny")
		if _, err := os.Stat(marker); err == nil {
			t.Fatal("denied command ran and created the marker")
		}
	})
}

func writeJSONBody(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, body)
}
