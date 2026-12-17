package internal

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newDSHRuntime(t *testing.T, script string) (*Runtime, *Index, string, string) {
	t.Helper()
	binDir := writeFakeDSH(t, script)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
	argsFile := filepath.Join(t.TempDir(), "args.txt")
	markerFile := filepath.Join(t.TempDir(), "started.txt")
	t.Setenv("FAKE_DSH_ARGS", argsFile)
	t.Setenv("FAKE_DSH_STDIN", argsFile+".stdin")
	t.Setenv("FAKE_DSH_MARKER", markerFile)
	dshHome := t.TempDir()
	cwd := t.TempDir()
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = index.Close() })
	runtime := NewRuntime(Config{
		CodexHome: t.TempDir(), ClaudeHome: t.TempDir(), DSHHome: dshHome,
		WorkspaceRoots: []string{cwd},
	}, State{DeviceID: "dev-1"}, index, slog.New(slog.NewTextHandler(io.Discard, nil)))
	runtime.dshControl = true
	runtime.dshSupportsApprovalPolicy = true
	runtime.dshProbeFn = dshTestProbe
	harnessID := HarnessID("dev-1", "dsh", dshSessionRoot(dshHome))
	harness := &HarnessDescriptor{
		HarnessId: harnessID, Kind: "dsh", DisplayName: "DeepSeek Harness",
		Capabilities:   []string{"discover", "read", "tail", "catalog", "create", "send", "interrupt"},
		ConfigRevision: "dsh-test",
	}
	session := &ParsedSession{
		SessionID: "ses-dsh", NativeSessionID: "session-native", HarnessID: harnessID, HarnessKind: "dsh",
		Path: filepath.Join(dshHome, "sessions", "--tmp--", "session-native", "session.v4.jsonl.zstd"),
		Cwd:  cwd, Title: "DSH", SourceState: "available", PermissionMode: "read-only",
	}
	runtime.scan = ScanResult{
		Harness: harness, Harnesses: []*HarnessDescriptor{harness},
		ByID: map[string]*ParsedSession{session.SessionID: session}, Sessions: []*ParsedSession{session},
	}
	return runtime, index, argsFile, markerFile
}

func readDSHArgs(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func TestDSHSessionSendArgsAndResult(t *testing.T) {
	runtime, _, argsFile, _ := newDSHRuntime(t, `#!/bin/sh
if [ "$1" = "--version" ]; then echo "0.2.2-rc.1"; exit 0; fi
if [ "$1" = "--profile" ] && [ "$3" = "--help" ]; then echo "--json --session-id --permission-mode --approval-policy"; exit 0; fi
printf '%s\n' "$@" > "$FAKE_DSH_ARGS"
cat > "$FAKE_DSH_STDIN"
echo '{"type":"session","sessionId":"session-native","cwd":"/tmp"}'
echo '{"type":"status","phase":"running","turn":1}'
echo '{"type":"final","sessionId":"session-native","reason":{"kind":"ok"},"text":"DSH OK"}'
`)
	state, raw, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-dsh-send", SessionId: "ses-dsh", Kind: "session.send",
		PayloadJson: `{"text":"hello dsh"}`,
	})
	if err != nil || state != "succeeded" {
		t.Fatalf("send = state %q result %s err=%v", state, raw, err)
	}
	var result codexRunResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	if result.Runtime != "dsh_headless" || result.LastMessage != "DSH OK" || result.NativeSessionID != "session-native" {
		t.Fatalf("send result = %+v", result)
	}
	args := readDSHArgs(t, argsFile)
	want := []string{
		"--profile", "headless", "--json", "--session-id", "session-native",
		"--permission-mode", "read-only", "--approval-policy", "never", "-",
	}
	if strings.Join(args, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("send args = %#v, want %#v", args, want)
	}
	stdin, err := os.ReadFile(argsFile + ".stdin")
	if err != nil {
		t.Fatal(err)
	}
	if string(stdin) != "hello dsh" {
		t.Fatalf("send stdin = %q", stdin)
	}
}

func TestDSHSessionCreateArgsAndSessionID(t *testing.T) {
	runtime, _, argsFile, _ := newDSHRuntime(t, `#!/bin/sh
if [ "$1" = "--version" ]; then echo "0.2.2-rc.1"; exit 0; fi
if [ "$1" = "--profile" ] && [ "$3" = "--help" ]; then echo "--json --session-id --permission-mode --approval-policy"; exit 0; fi
printf '%s\n' "$@" > "$FAKE_DSH_ARGS"
cat > "$FAKE_DSH_STDIN"
echo '{"type":"session","sessionId":"session-new","cwd":"/tmp"}'
echo '{"type":"final","sessionId":"session-new","reason":{"kind":"ok"},"text":"CREATED"}'
`)
	cwd := runtime.cfg.WorkspaceRoots[0]
	payload, _ := json.Marshal(map[string]any{
		"cwd": cwd, "initialText": "start", "permissionMode": "workspace-write",
		"harnessId": runtime.scan.Harnesses[0].GetHarnessId(),
	})
	state, raw, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-dsh-create", Kind: "session.create", PayloadJson: string(payload),
	})
	if err != nil || state != "succeeded" {
		t.Fatalf("create = state %q result %s err=%v", state, raw, err)
	}
	var result codexRunResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	if result.NativeSessionID != "session-new" || result.Status != "created" || result.Runtime != "dsh_headless" {
		t.Fatalf("create result = %+v", result)
	}
	wantSessionID := SessionID("dev-1", HarnessID("dev-1", "dsh", dshSessionRoot(runtime.cfg.DSHHome)), "session-new")
	if result.SessionID != wantSessionID {
		t.Fatalf("session id = %q, want %q", result.SessionID, wantSessionID)
	}
	args := readDSHArgs(t, argsFile)
	if containsString(args, "--session-id") {
		t.Fatalf("create must not adopt an existing session id: %#v", args)
	}
	want := []string{
		"--profile", "headless", "--json", "--permission-mode", "workspace-write",
		"--approval-policy", "never", "-",
	}
	if strings.Join(args, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("create args = %#v, want %#v", args, want)
	}
	stdin, err := os.ReadFile(argsFile + ".stdin")
	if err != nil {
		t.Fatal(err)
	}
	if string(stdin) != "start" {
		t.Fatalf("create stdin = %q", stdin)
	}
}

func TestDSHCreateRejectsModelAndEffort(t *testing.T) {
	runtime, _, _, _ := newDSHRuntime(t, "#!/bin/sh\nexit 0\n")
	payload := `{"cwd":"` + runtime.cfg.WorkspaceRoots[0] + `","initialText":"x","model":"m","harnessId":"` + runtime.scan.Harnesses[0].GetHarnessId() + `"}`
	state, _, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-dsh-model", Kind: "session.create", PayloadJson: payload,
	})
	if state != "failed" || commandFailureCode(err) != "unsupported_capability" {
		t.Fatalf("model create = state %q err=%v", state, err)
	}
}

func TestDSHSessionInterrupt(t *testing.T) {
	runtime, _, _, markerFile := newDSHRuntime(t, `#!/bin/sh
if [ "$1" = "--version" ]; then echo "0.2.2-rc.1"; exit 0; fi
if [ "$1" = "--profile" ] && [ "$3" = "--help" ]; then echo "--json --session-id --permission-mode --approval-policy"; exit 0; fi
echo '{"type":"session","sessionId":"session-native"}'
echo started > "$FAKE_DSH_MARKER"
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
			CommandId: "cmd-dsh-send", SessionId: "ses-dsh", Kind: "session.send", PayloadJson: `{"text":"long task"}`,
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
			t.Fatal("fake DSH did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	state, raw, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-dsh-stop", SessionId: "ses-dsh", Kind: "session.interrupt", PayloadJson: `{}`,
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
			t.Fatalf("interrupted result = %s err=%v", outcome.raw, err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("interrupted DSH command did not finish")
	}
}

func TestDSHSessionTimeout(t *testing.T) {
	runtime, _, _, markerFile := newDSHRuntime(t, `#!/bin/sh
if [ "$1" = "--version" ]; then echo "0.2.2-rc.1"; exit 0; fi
if [ "$1" = "--profile" ] && [ "$3" = "--help" ]; then echo "--json --session-id --permission-mode --approval-policy"; exit 0; fi
echo '{"type":"session","sessionId":"session-native"}'
echo started > "$FAKE_DSH_MARKER"
trap 'exit 130' INT
sleep 30
`)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, _, err := runtime.executeCommand(ctx, &Command{
		CommandId: "cmd-dsh-timeout", SessionId: "ses-dsh", Kind: "session.send", PayloadJson: `{"text":"timeout"}`,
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
			t.Fatalf("fake DSH did not start before timeout: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDSHRejectsAttachmentsAndNoticeResponses(t *testing.T) {
	runtime, _, _, _ := newDSHRuntime(t, "#!/bin/sh\nexit 0\n")
	runtime.approvalAvailable = true
	state, _, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-dsh-attachments", SessionId: "ses-dsh", Kind: "session.send",
		PayloadJson: `{"text":"image","attachments":[{"id":"a","name":"x.png","mime":"image/png","size":1,"sha256":"` + strings.Repeat("a", 64) + `","url":"http://127.0.0.1/x"}]}`,
	})
	if state != "failed" || commandFailureCode(err) != "unsupported_capability" {
		t.Fatalf("attachment send = state %q err=%v", state, err)
	}
	state, _, err = runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-dsh-notice", SessionId: "ses-dsh", Kind: "notice.respond",
		PayloadJson: `{"noticeId":"n","noticeRevision":1,"optionId":"accept"}`,
	})
	if state != "failed" || commandFailureCode(err) != "unsupported_capability" {
		t.Fatalf("dsh notice respond = state %q err=%v", state, err)
	}
}
