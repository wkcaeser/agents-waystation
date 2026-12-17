package internal

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// claudeApprovalScript is a fake CLI harness that speaks the real Claude
// control-protocol shape: it answers the host initialize request, reads the
// stream-json user turn, emits one can_use_tool control request and waits for
// the matching control_response before finishing the turn.
const claudeApprovalScript = `#!/bin/sh
printf '%s\n' "$@" > "$FAKE_CLAUDE_ARGS"
IFS= read -r init
request_id=$(printf '%s\n' "$init" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
printf '{"type":"control_response","response":{"subtype":"success","request_id":"%s","response":{}}}\n' "$request_id"
IFS= read -r user
printf '%s\n' "$user" > "$FAKE_CLAUDE_USER"
printf '%s\n' '{"type":"control_request","request_id":"req-1","request":{"subtype":"can_use_tool","tool_name":"Bash","display_name":"Bash","description":"run a command","decision_reason_type":"subcommandResults","input":{"command":"echo approval-proof"},"tool_use_id":"toolu-1"}}'
IFS= read -r answer
printf '%s\n' "$answer" > "$FAKE_CLAUDE_ANSWER"
printf '%s\n' '{"type":"assistant","message":{"content":[{"type":"text","text":"APPROVAL TURN DONE"}]}}'
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"APPROVAL TURN DONE","session_id":"native-1"}'
`

func newClaudeApprovalRuntime(t *testing.T) (*Runtime, string, string) {
	t.Helper()
	runtime, _, argsFile, _ := newClaudeRuntime(t, claudeApprovalScript)
	answerFile := filepath.Join(t.TempDir(), "answer.json")
	t.Setenv("FAKE_CLAUDE_ANSWER", answerFile)
	t.Setenv("FAKE_CLAUDE_USER", answerFile+".user")
	runtime.scan.Harnesses[0].Capabilities = append(runtime.scan.Harnesses[0].Capabilities, "approve")
	runtime.scan.Harness = runtime.scan.Harnesses[0]
	// The fixture fabricates an approve descriptor; mirror what a real scan
	// would have cached so the send path and advertisement agree.
	runtime.claudeSupportsApproval = true
	runtime.claudeProbeObserved = true
	return runtime, argsFile, answerFile
}

func waitForNotice(t *testing.T, runtime *Runtime) NoticeSnapshot {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		for _, snapshot := range runtime.notices.SessionSnapshots("ses-claude") {
			if snapshot.Status == NoticeStatusOpen {
				return snapshot
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("Claude did not publish an approval notice")
	return NoticeSnapshot{}
}

func sendClaudeTurn(t *testing.T, runtime *Runtime) <-chan string {
	t.Helper()
	result := make(chan string, 1)
	go func() {
		state, _, err := runtime.executeCommand(context.Background(), &Command{
			CommandId: "cmd-approval", SessionId: "ses-claude", Kind: "session.send",
			PayloadJson: `{"text":"please run it"}`,
		})
		if err != nil || state != "succeeded" {
			result <- "state=" + state + " err=" + errorString(err)
			return
		}
		result <- "succeeded"
	}()
	return result
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func respondToClaudeNotice(t *testing.T, runtime *Runtime, snapshot NoticeSnapshot, optionID string) {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{
		"noticeId": snapshot.NoticeID, "noticeRevision": snapshot.Revision,
		"optionId": optionID, "responseJson": "",
	})
	state, _, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-respond-" + optionID, SessionId: "ses-claude",
		Kind: "notice.respond", PayloadJson: string(payload),
	})
	if err != nil || state != "succeeded" {
		t.Fatalf("notice.respond %s = state %q err=%v", optionID, state, err)
	}
}

func readClaudeAnswer(t *testing.T, path string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err == nil && len(strings.TrimSpace(string(data))) > 0 {
			var answer map[string]any
			if err := json.Unmarshal(data, &answer); err != nil {
				t.Fatalf("answer is not JSON: %v (%s)", err, data)
			}
			return answer
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("Claude never received a control_response at %s", path)
	return nil
}

func TestClaudeApprovalAllowRoundTrip(t *testing.T) {
	runtime, argsFile, answerFile := newClaudeApprovalRuntime(t)
	turn := sendClaudeTurn(t, runtime)
	snapshot := waitForNotice(t, runtime)
	if snapshot.Kind != NoticeKindCommandApproval || snapshot.Title != "Run command?" {
		t.Fatalf("notice kind/title = %q/%q", snapshot.Kind, snapshot.Title)
	}
	if len(snapshot.Options) != 2 || snapshot.Options[0].ID != "allow" || snapshot.Options[1].ID != "deny" {
		t.Fatalf("notice options = %+v", snapshot.Options)
	}
	if !strings.Contains(snapshot.Body, "echo approval-proof") {
		t.Fatalf("notice body = %q", snapshot.Body)
	}
	respondToClaudeNotice(t, runtime, snapshot, "allow")
	answer := readClaudeAnswer(t, answerFile)
	response, ok := answer["response"].(map[string]any)
	if !ok || response["subtype"] != "success" {
		t.Fatalf("control response = %+v", answer)
	}
	if response["request_id"] != "req-1" {
		t.Fatalf("control response request_id = %v", response["request_id"])
	}
	payload, _ := response["response"].(map[string]any)
	if payload["behavior"] != "allow" {
		t.Fatalf("permission payload = %+v", payload)
	}
	if outcome := <-turn; outcome != "succeeded" {
		t.Fatalf("turn outcome = %q", outcome)
	}
	args, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	argv := strings.Split(strings.TrimSpace(string(args)), "\n")
	joined := strings.Join(argv, " ")
	if !strings.Contains(joined, "--permission-prompt-tool=stdio") {
		t.Fatalf("send args did not enable the stdio permission bridge: %v", argv)
	}
	if strings.Contains(joined, "please run it") {
		t.Fatalf("prompt leaked onto Claude argv: %v", argv)
	}
	user, err := os.ReadFile(answerFile + ".user")
	if err != nil {
		t.Fatal(err)
	}
	var frame struct {
		Type    string `json:"type"`
		Message struct {
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(user, &frame); err != nil {
		t.Fatalf("streamed user frame = %v (%s)", err, user)
	}
	if frame.Type != "user" || frame.Message.Role != "user" || len(frame.Message.Content) == 0 || frame.Message.Content[0].Text != "please run it" {
		t.Fatalf("streamed user frame = %+v", frame)
	}
}

func TestClaudeApprovalDenyRoundTrip(t *testing.T) {
	runtime, _, answerFile := newClaudeApprovalRuntime(t)
	turn := sendClaudeTurn(t, runtime)
	snapshot := waitForNotice(t, runtime)
	respondToClaudeNotice(t, runtime, snapshot, "deny")
	answer := readClaudeAnswer(t, answerFile)
	response, _ := answer["response"].(map[string]any)
	payload, _ := response["response"].(map[string]any)
	if payload["behavior"] != "deny" {
		t.Fatalf("permission payload = %+v", payload)
	}
	if message, _ := payload["message"].(string); !strings.Contains(message, "denied") {
		t.Fatalf("deny message = %q", message)
	}
	if outcome := <-turn; outcome != "succeeded" {
		t.Fatalf("deny turn outcome = %q", outcome)
	}
	resolved := false
	for _, notice := range runtime.notices.SessionSnapshots("ses-claude") {
		if notice.NoticeID == snapshot.NoticeID && notice.Status == NoticeStatusResolved && notice.ResolvedOptionID == "deny" {
			resolved = true
		}
	}
	if !resolved {
		t.Fatal("denied Claude notice was not resolved")
	}
}

func TestClaudeNoticeRespondRequiresAdvertisedApproval(t *testing.T) {
	runtime, _, _ := newClaudeApprovalRuntime(t)
	// Revoke the capability after the fixture advertised it; notice.respond
	// must follow the probe/descriptor, not a global switch.
	runtime.claudeSupportsApproval = false
	runtime.scan.Harnesses[0].Capabilities = []string{"discover", "read", "tail", "catalog", "create", "send", "interrupt"}
	runtime.approvalAvailable = true
	state, _, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-notice", SessionId: "ses-claude", Kind: "notice.respond",
		PayloadJson: `{"noticeId":"n","noticeRevision":1,"optionId":"allow"}`,
	})
	if state != "failed" || commandFailureCode(err) != "unsupported_capability" {
		t.Fatalf("notice.respond without advertised approve = state %q err=%v", state, err)
	}
}

func TestClaudeApprovalNoticeCancelOnInterrupt(t *testing.T) {
	runtime, _, _ := newClaudeApprovalRuntime(t)
	turn := sendClaudeTurn(t, runtime)
	snapshot := waitForNotice(t, runtime)
	state, _, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-stop", SessionId: "ses-claude", Kind: "session.interrupt", PayloadJson: `{}`,
	})
	if state != "succeeded" || err != nil {
		t.Fatalf("interrupt = state %q err=%v", state, err)
	}
	select {
	case outcome := <-turn:
		if outcome == "succeeded" {
			// An interrupted turn is allowed to report success with the
			// interrupted status on the result; the Notice must still settle.
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Claude turn did not end after interrupt")
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		for _, notice := range runtime.notices.SessionSnapshots("ses-claude") {
			if notice.NoticeID == snapshot.NoticeID && notice.Status != NoticeStatusOpen {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("open Claude notice was not cancelled when the turn ended")
}

func TestClaudeApprovalUsesStickyProbeWhenScanIsStale(t *testing.T) {
	runtime, _, answerFile := newClaudeApprovalRuntime(t)
	// Reproduce the production defect: the probe proved support, the current
	// scan snapshot no longer advertises approve, and the send must still take
	// the control-protocol path.
	runtime.claudeSupportsApproval = true
	runtime.mu.Lock()
	runtime.scan.Harnesses[0].Capabilities = []string{"discover", "read", "tail", "catalog", "create", "send", "interrupt"}
	runtime.scan.Harness.Capabilities = runtime.scan.Harnesses[0].Capabilities
	runtime.mu.Unlock()
	if !runtime.claudeApprovalAvailable() {
		t.Fatal("sticky probe result did not keep approval available")
	}
	turn := sendClaudeTurn(t, runtime)
	snapshot := waitForNotice(t, runtime)
	respondToClaudeNotice(t, runtime, snapshot, "allow")
	answer := readClaudeAnswer(t, answerFile)
	response, _ := answer["response"].(map[string]any)
	payload, _ := response["response"].(map[string]any)
	if payload["behavior"] != "allow" {
		t.Fatalf("permission payload = %+v", payload)
	}
	if outcome := <-turn; outcome != "succeeded" {
		t.Fatalf("stale-scan approval turn = %q", outcome)
	}
}

// TestClaudeApprovalAdvertisementMatchesProbe is the capability-honesty
// guard: the descriptor's approve bit and the runtime behavior flag are
// produced by the same cached probe and may not diverge.
func TestClaudeApprovalAdvertisementMatchesProbe(t *testing.T) {
	for _, supported := range []bool{false, true} {
		supported := supported
		t.Run(map[bool]string{false: "unsupported", true: "supported"}[supported], func(t *testing.T) {
			index, err := OpenIndex(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = index.Close() })
			home := t.TempDir()
			runtime := NewRuntime(Config{ClaudeHome: home, WorkspaceRoots: []string{t.TempDir()}}, State{DeviceID: "dev-1"}, index,
				slog.New(slog.NewTextHandler(io.Discard, nil)))
			runtime.claudeProbeFn = func(context.Context, Config) claudeProbe {
				return claudeProbe{
					Available: true, Version: "2.1.319 (Claude Code)", Control: true,
					SupportsSessionID: true, SupportsApproval: supported,
				}
			}
			result, err := runtime.scanClaudeAdapter(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			advertised := harnessHasCapability(result.Harness, "approve")
			runtime.mu.Lock()
			sticky := runtime.claudeSupportsApproval
			observed := runtime.claudeProbeObserved
			runtime.mu.Unlock()
			if advertised != supported || sticky != supported {
				t.Fatalf("probe supported=%t advertised=%t sticky=%t", supported, advertised, sticky)
			}
			if !observed {
				t.Fatal("scan did not record that it observed the probe")
			}
			if runtime.claudeApprovalAvailable() != supported {
				t.Fatalf("send path approval = %t, probe = %t", runtime.claudeApprovalAvailable(), supported)
			}
		})
	}
}

// TestClaudeProbeCleanupReapsProcessTree reproduces the Windows npm-shim
// shape: the direct child is cmd.exe and a grandchild keeps the stderr pipe
// open. Wait waits for that pipe's copy goroutine, so killing only the direct
// child blocks the probe (and Connector startup) until the orphan exits.
func TestClaudeProbeCleanupReapsProcessTree(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("process tree regression is specific to the Windows claude.cmd shim")
	}
	cmd := exec.CommandContext(context.Background(), "cmd", "/c", "cmd /c ping -n 60 127.0.0.1")
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	configureClaudeProbeCommand(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start fake probe: %v", err)
	}
	// Let the inner cmd.exe start and inherit the pipes.
	time.Sleep(300 * time.Millisecond)
	started := time.Now()
	finishClaudeProbeCommand(cmd, nil)
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("probe cleanup took %v; Wait blocked on an orphaned descendant", elapsed)
	}
}
