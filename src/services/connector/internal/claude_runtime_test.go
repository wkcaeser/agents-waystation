package internal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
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

func newClaudeRuntime(t *testing.T, script string) (*Runtime, *Index, string, string) {
	t.Helper()
	binDir := writeFakeClaude(t, script)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
	argsFile := filepath.Join(t.TempDir(), "args.txt")
	markerFile := filepath.Join(t.TempDir(), "started.txt")
	t.Setenv("FAKE_CLAUDE_ARGS", argsFile)
	t.Setenv("FAKE_CLAUDE_STDIN", argsFile+".stdin")
	t.Setenv("FAKE_CLAUDE_MARKER", markerFile)
	home := t.TempDir()
	cwd := t.TempDir()
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = index.Close() })
	runtime := NewRuntime(Config{
		CodexHome: t.TempDir(), ClaudeHome: home, WorkspaceRoots: []string{cwd},
	}, State{DeviceID: "dev-1"}, index, slog.New(slog.NewTextHandler(io.Discard, nil)))
	runtime.claudeControl = true
	runtime.claudeSupportsSessionID = true
	runtime.claudeProbeFn = claudeTestProbe
	harnessID := HarnessID("dev-1", "claude", claudeSessionRoot(home))
	harness := &HarnessDescriptor{
		HarnessId: harnessID, Kind: "claude", DisplayName: "Claude Code",
		Capabilities:   []string{"discover", "read", "tail", "catalog", "create", "send", "interrupt"},
		ConfigRevision: "claude-test",
	}
	session := &ParsedSession{
		SessionID: "ses-claude", NativeSessionID: "native-1", HarnessID: harnessID, HarnessKind: "claude",
		Path: filepath.Join(home, "projects", "-tmp", "native-1.jsonl"), Cwd: cwd, Title: "Claude",
		SourceState: "available", Model: "opus", ReasoningEffort: "high", PermissionMode: "plan",
	}
	runtime.scan = ScanResult{
		Harness: harness, Harnesses: []*HarnessDescriptor{harness},
		ByID: map[string]*ParsedSession{session.SessionID: session}, Sessions: []*ParsedSession{session},
	}
	return runtime, index, argsFile, markerFile
}

func readFakeArgs(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func TestClaudeSessionSendArgsAndResult(t *testing.T) {
	runtime, _, argsFile, _ := newClaudeRuntime(t, `#!/bin/sh
if [ "$1" = "--version" ]; then echo "2.1.319 (Claude Code)"; exit 0; fi
if [ "$1" = "--help" ]; then echo "--resume --output-format stream-json --permission-mode --session-id"; exit 0; fi
printf '%s\n' "$@" > "$FAKE_CLAUDE_ARGS"
echo '{"type":"system","subtype":"init","session_id":"native-1"}'
echo '{"type":"assistant","message":{"content":[{"type":"text","text":"CLAUDE OK"}]}}'
echo '{"type":"result","subtype":"success","is_error":false,"result":"CLAUDE OK","session_id":"native-1"}'
`)
	state, raw, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-send", SessionId: "ses-claude", Kind: "session.send",
		PayloadJson: `{"text":"hello claude"}`,
	})
	if err != nil || state != "succeeded" {
		t.Fatalf("send = state %q result %s err=%v", state, raw, err)
	}
	var result codexRunResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	if result.Runtime != "claude_cli" || result.LastMessage != "CLAUDE OK" || result.NativeSessionID != "native-1" {
		t.Fatalf("send result = %+v", result)
	}
	args := readFakeArgs(t, argsFile)
	if strings.Join(args, "\x00") != strings.Join([]string{
		"-p", "hello claude", "--resume", "native-1", "--output-format", "stream-json", "--verbose",
		"--permission-mode", "plan", "--model", "opus", "--effort", "high",
	}, "\x00") {
		t.Fatalf("resume args = %#v", args)
	}
}

func TestClaudeSessionCreateArgsAndSessionID(t *testing.T) {
	runtime, _, argsFile, _ := newClaudeRuntime(t, `#!/bin/sh
if [ "$1" = "--version" ]; then echo "2.1.319 (Claude Code)"; exit 0; fi
if [ "$1" = "--help" ]; then echo "--resume --output-format stream-json --permission-mode --session-id"; exit 0; fi
printf '%s\n' "$@" > "$FAKE_CLAUDE_ARGS"
echo '{"type":"system","subtype":"init","session_id":"native-created"}'
echo '{"type":"result","subtype":"success","is_error":false,"result":"CREATED","session_id":"native-created"}'
`)
	cwd := runtime.cfg.WorkspaceRoots[0]
	payload, _ := json.Marshal(map[string]any{
		"cwd": cwd, "initialText": "start", "model": "sonnet", "reasoningEffort": "low",
		"permissionMode": "acceptEdits", "harnessId": runtime.scan.Harnesses[0].GetHarnessId(),
	})
	state, raw, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-create", Kind: "session.create", PayloadJson: string(payload),
	})
	if err != nil || state != "succeeded" {
		t.Fatalf("create = state %q result %s err=%v", state, raw, err)
	}
	var result codexRunResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	if result.NativeSessionID != "native-created" || result.Status != "created" || result.Runtime != "claude_cli" {
		t.Fatalf("create result = %+v", result)
	}
	wantSessionID := SessionID("dev-1", HarnessID("dev-1", "claude", claudeSessionRoot(runtime.cfg.ClaudeHome)), "native-created")
	if result.SessionID != wantSessionID {
		t.Fatalf("session id = %q, want %q", result.SessionID, wantSessionID)
	}
	args := readFakeArgs(t, argsFile)
	found := false
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "--session-id" && strings.TrimSpace(args[i+1]) != "" {
			found = true
		}
	}
	if !found {
		t.Fatalf("create args missing --session-id: %#v", args)
	}
	if args[0] != "-p" || args[1] != "start" {
		t.Fatalf("create args prefix = %#v", args)
	}
	hinted := &ScanResult{Sessions: []*ParsedSession{{NativeSessionID: "native-created", HarnessKind: "claude"}}}
	runtime.applyClaudeControlSelections(hinted)
	if hinted.Sessions[0].Model != "sonnet" || hinted.Sessions[0].ReasoningEffort != "low" || hinted.Sessions[0].PermissionMode != "acceptEdits" {
		t.Fatalf("control hint not applied: %+v", hinted.Sessions[0])
	}
}

func TestClaudeSessionInterrupt(t *testing.T) {
	runtime, _, _, markerFile := newClaudeRuntime(t, `#!/bin/sh
if [ "$1" = "--version" ]; then echo "2.1.319 (Claude Code)"; exit 0; fi
if [ "$1" = "--help" ]; then echo "--resume --output-format stream-json --permission-mode --session-id"; exit 0; fi
printf '%s\n' "$@" > "$FAKE_CLAUDE_ARGS"
echo '{"type":"system","subtype":"init","session_id":"native-1"}'
echo started > "$FAKE_CLAUDE_MARKER"
trap 'exit 130' INT
sleep 30
`)
	done := make(chan struct {
		state string
		raw   []byte
		err   error
	}, 1)
	go func() {
		state, raw, err := runtime.executeCommand(context.Background(), &Command{
			CommandId: "cmd-send", SessionId: "ses-claude", Kind: "session.send", PayloadJson: `{"text":"long task"}`,
		})
		done <- struct {
			state string
			raw   []byte
			err   error
		}{state: state, raw: raw, err: err}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(markerFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fake Claude did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	state, raw, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-stop", SessionId: "ses-claude", Kind: "session.interrupt", PayloadJson: `{}`,
	})
	if err != nil || state != "succeeded" || !strings.Contains(string(raw), "interrupted") {
		t.Fatalf("interrupt = state %q result %s err=%v", state, raw, err)
	}
	select {
	case outcome := <-done:
		if outcome.err != nil || outcome.state != "succeeded" {
			t.Fatalf("interrupted send = state %q result %s err=%v", outcome.state, outcome.raw, outcome.err)
		}
		var result codexRunResult
		if err := json.Unmarshal(outcome.raw, &result); err != nil || result.Status != "interrupted" {
			t.Fatalf("interrupted send result = %s err=%v", outcome.raw, err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("interrupted Claude command did not finish")
	}
}

func TestClaudeSessionTimeout(t *testing.T) {
	runtime, _, _, markerFile := newClaudeRuntime(t, `#!/bin/sh
if [ "$1" = "--version" ]; then echo "2.1.319 (Claude Code)"; exit 0; fi
if [ "$1" = "--help" ]; then echo "--resume --output-format stream-json --permission-mode --session-id"; exit 0; fi
echo '{"type":"system","subtype":"init","session_id":"native-1"}'
echo started > "$FAKE_CLAUDE_MARKER"
trap 'exit 130' INT
sleep 30
`)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, _, err := runtime.executeCommand(ctx, &Command{
		CommandId: "cmd-timeout", SessionId: "ses-claude", Kind: "session.send", PayloadJson: `{"text":"timeout"}`,
	})
	if err == nil {
		t.Fatal("timeout did not return an error")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, statErr := os.Stat(markerFile); statErr == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("fake Claude did not start before timeout: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestHarnessKindForCreateRouting(t *testing.T) {
	runtime, _, _, _ := newClaudeRuntime(t, "#!/bin/sh\nexit 0\n")
	claudeHarnessID := runtime.scan.Harnesses[0].GetHarnessId()
	kind, err := runtime.harnessKindForCreate(claudeHarnessID)
	if err != nil || kind != "claude" {
		t.Fatalf("claude harness route = %q err=%v", kind, err)
	}
	codexHarness := &HarnessDescriptor{HarnessId: "codex-harness", Kind: "codex"}
	runtime.scan.Harnesses = append(runtime.scan.Harnesses, codexHarness)
	kind, err = runtime.harnessKindForCreate("codex-harness")
	if err != nil || kind != "codex" {
		t.Fatalf("codex harness route = %q err=%v", kind, err)
	}
	if _, err := runtime.harnessKindForCreate("missing"); commandFailureCode(err) != "harness_not_found" {
		t.Fatalf("missing harness error = %v", err)
	}
	kind, err = runtime.harnessKindForCreate("")
	if err != nil || kind != "codex" {
		t.Fatalf("default codex route = %q err=%v", kind, err)
	}
}

func readClaudeStreamImageInput(t *testing.T, path, wantPrompt string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read Claude stream input: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 1 || strings.TrimSpace(lines[0]) == "" {
		t.Fatalf("stream input is not exactly one JSON line: %q", string(data))
	}
	var message struct {
		Type    string `json:"type"`
		Message struct {
			Role    string `json:"role"`
			Content []struct {
				Type   string `json:"type"`
				Text   string `json:"text"`
				Source struct {
					Type      string `json:"type"`
					MediaType string `json:"media_type"`
					Data      string `json:"data"`
				} `json:"source"`
			} `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &message); err != nil {
		t.Fatalf("stream input JSON: %v", err)
	}
	if message.Type != "user" || message.Message.Role != "user" {
		t.Fatalf("stream input envelope = %+v", message)
	}
	if len(message.Message.Content) != 2 {
		t.Fatalf("stream content = %+v", message.Message.Content)
	}
	if block := message.Message.Content[0]; block.Type != "text" || block.Text != wantPrompt {
		t.Fatalf("stream text block = %+v, want prompt %q", block, wantPrompt)
	}
	image := message.Message.Content[1]
	if image.Type != "image" || image.Source.Type != "base64" || image.Source.MediaType != "image/png" {
		t.Fatalf("stream image block = %+v", image)
	}
	decoded, err := base64.StdEncoding.DecodeString(image.Source.Data)
	if err != nil {
		t.Fatalf("stream image base64: %v", err)
	}
	return decoded
}

func claudeStreamFakeScript() string {
	return `#!/bin/sh
printf '%s\n' "$@" > "$FAKE_CLAUDE_ARGS"
cat > "$FAKE_CLAUDE_STDIN"
echo '{"type":"system","subtype":"init","session_id":"native-1"}'
echo '{"type":"assistant","message":{"content":[{"type":"text","text":"CLAUDE IMAGE OK"}]}}'
echo '{"type":"result","subtype":"success","is_error":false,"result":"CLAUDE IMAGE OK","session_id":"native-1"}'
`
}

func newClaudeImageDescriptor(t *testing.T, serverURL string, data []byte) attachmentDescriptor {
	t.Helper()
	sum := sha256.Sum256(data)
	return attachmentDescriptor{
		ID: "asset-1", Name: "../../photo.png", MIME: "image/png", Size: int64(len(data)),
		SHA256: hex.EncodeToString(sum[:]), URL: serverURL + "/content?sig=test",
	}
}

func TestClaudeSessionSendStreamsImageAttachment(t *testing.T) {
	png := testPNGBytes(t)
	assetServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer assetServer.Close()
	descriptor := newClaudeImageDescriptor(t, assetServer.URL, png)

	runtime, _, argsFile, _ := newClaudeRuntime(t, claudeStreamFakeScript())
	runtime.scan.Harnesses[0].Capabilities = append(runtime.scan.Harnesses[0].Capabilities, "attachments")
	prompt := "what is in this image?"
	payload, _ := json.Marshal(map[string]any{
		"text": prompt, "attachmentIds": []string{"asset-1"},
		"attachments": []attachmentDescriptor{descriptor},
	})
	state, raw, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-attach-send", SessionId: "ses-claude", Kind: "session.send", PayloadJson: string(payload),
	})
	if err != nil || state != "succeeded" {
		t.Fatalf("send = state %q result %s err=%v", state, raw, err)
	}
	var result codexRunResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	if result.Runtime != "claude_cli" || result.LastMessage != "CLAUDE IMAGE OK" {
		t.Fatalf("send result = %+v", result)
	}

	args := readFakeArgs(t, argsFile)
	joinedArgs := strings.Join(args, "\x00")
	if args[0] != "-p" || strings.Contains(joinedArgs, prompt) {
		t.Fatalf("attachment args leaked or misplaced the prompt: %#v", args)
	}
	for _, pair := range [][2]string{
		{"--resume", "native-1"},
		{"--input-format", "stream-json"},
		{"--output-format", "stream-json"},
	} {
		found := false
		for index := 0; index < len(args)-1; index++ {
			if args[index] == pair[0] && args[index+1] == pair[1] {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("attachment args missing %s %s: %#v", pair[0], pair[1], args)
		}
	}
	decoded := readClaudeStreamImageInput(t, argsFile+".stdin", prompt)
	if !bytes.Equal(decoded, png) {
		t.Fatalf("streamed image bytes = %q, want %q", decoded, png)
	}
	if _, err := os.Stat(filepath.Join(runtime.attachments.tempBase, sanitizeCommandID("cmd-attach-send"))); !os.IsNotExist(err) {
		t.Fatalf("attachment temp root survived cleanup: %v", err)
	}
}

func TestClaudeSessionCreateStreamsImageAttachment(t *testing.T) {
	png := testPNGBytes(t)
	assetServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer assetServer.Close()
	descriptor := newClaudeImageDescriptor(t, assetServer.URL, png)

	runtime, _, argsFile, _ := newClaudeRuntime(t, claudeStreamFakeScript())
	runtime.scan.Harnesses[0].Capabilities = append(runtime.scan.Harnesses[0].Capabilities, "attachments")
	cwd := runtime.cfg.WorkspaceRoots[0]
	prompt := "start with this image"
	payload, _ := json.Marshal(map[string]any{
		"cwd": cwd, "initialText": prompt, "harnessId": runtime.scan.Harnesses[0].GetHarnessId(),
		"attachmentIds": []string{"asset-1"}, "attachments": []attachmentDescriptor{descriptor},
	})
	state, raw, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-attach-create", Kind: "session.create", PayloadJson: string(payload),
	})
	if err != nil || state != "succeeded" {
		t.Fatalf("create = state %q result %s err=%v", state, raw, err)
	}
	var result codexRunResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	if result.Status != "created" || result.NativeSessionID == "" {
		t.Fatalf("create result = %+v", result)
	}
	args := readFakeArgs(t, argsFile)
	joinedArgs := strings.Join(args, "\x00")
	if strings.Contains(joinedArgs, prompt) {
		t.Fatalf("create stream args leaked the prompt: %#v", args)
	}
	sessionIDFound := false
	for index := 0; index < len(args)-1; index++ {
		if args[index] == "--session-id" && strings.TrimSpace(args[index+1]) != "" {
			sessionIDFound = true
		}
	}
	if !sessionIDFound {
		t.Fatalf("create stream args missing --session-id: %#v", args)
	}
	for _, pair := range [][2]string{
		{"--input-format", "stream-json"},
		{"--output-format", "stream-json"},
	} {
		found := false
		for index := 0; index < len(args)-1; index++ {
			if args[index] == pair[0] && args[index+1] == pair[1] {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("create stream args missing %s %s: %#v", pair[0], pair[1], args)
		}
	}
	decoded := readClaudeStreamImageInput(t, argsFile+".stdin", prompt)
	if !bytes.Equal(decoded, png) {
		t.Fatalf("streamed image bytes = %q, want %q", decoded, png)
	}
}

func TestClaudeAttachmentRejectsUnsupportedImageMIME(t *testing.T) {
	var assetRequests int
	assetServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assetRequests++
		_, _ = w.Write([]byte("not really an image"))
	}))
	defer assetServer.Close()
	runtime, _, _, _ := newClaudeRuntime(t, "#!/bin/sh\nexit 0\n")
	runtime.scan.Harnesses[0].Capabilities = append(runtime.scan.Harnesses[0].Capabilities, "attachments")
	runtime.attachments = newAttachmentMaterializer(Config{AttachmentAllowedMIME: "image/svg+xml"})
	descriptor := attachmentDescriptor{
		ID: "asset-svg", Name: "drawing.svg", MIME: "image/svg+xml", Size: 1,
		SHA256: strings.Repeat("a", 64), URL: assetServer.URL + "/content",
	}
	payload, _ := json.Marshal(map[string]any{
		"text": "vector image", "attachments": []attachmentDescriptor{descriptor},
	})
	state, _, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-attach-svg", SessionId: "ses-claude", Kind: "session.send", PayloadJson: string(payload),
	})
	if state != "failed" || commandFailureCode(err) != "asset_type_not_allowed" {
		t.Fatalf("unsupported image MIME = state %q err=%v", state, err)
	}
	if assetRequests != 0 {
		t.Fatalf("unsupported image MIME was downloaded %d times", assetRequests)
	}
}

func TestClaudeRejectsAttachmentsAndNoticeResponses(t *testing.T) {
	runtime, _, _, _ := newClaudeRuntime(t, "#!/bin/sh\nexit 0\n")
	runtime.approvalAvailable = true
	state, _, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-attachments", SessionId: "ses-claude", Kind: "session.send",
		PayloadJson: `{"text":"image","attachments":[{"id":"a","name":"x.png","mime":"image/png","size":1,"sha256":"` + strings.Repeat("a", 64) + `","url":"http://127.0.0.1/x"}]}`,
	})
	if state != "failed" || commandFailureCode(err) != "unsupported_capability" {
		t.Fatalf("attachment send = state %q err=%v", state, err)
	}
	state, _, err = runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-notice", SessionId: "ses-claude", Kind: "notice.respond",
		PayloadJson: `{"noticeId":"n","noticeRevision":1,"optionId":"accept"}`,
	})
	if state != "failed" || commandFailureCode(err) != "unsupported_capability" {
		t.Fatalf("claude notice respond = state %q err=%v", state, err)
	}
}
