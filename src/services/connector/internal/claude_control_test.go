package internal

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func writeFakeClaude(t *testing.T, script string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake Claude CLI script is Unix-only")
	}
	binDir := t.TempDir()
	path := filepath.Join(binDir, "claude")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return binDir
}

func TestProbeClaudeCLI(t *testing.T) {
	binDir := writeFakeClaude(t, `#!/bin/sh
if [ "$1" = "--version" ]; then echo "2.1.319 (Claude Code)"; exit 0; fi
if [ "$1" = "--help" ]; then echo "--resume --output-format stream-json --permission-mode --session-id"; exit 0; fi
exit 0
`)
	t.Setenv("PATH", binDir)
	probe := probeClaudeCLI(context.Background(), Config{})
	if !probe.Available || !probe.Control || !probe.SupportsSessionID {
		t.Fatalf("probe = %+v", probe)
	}
	if probe.SupportsAttachments {
		t.Fatalf("attachments advertised without an image forwarding probe: %+v", probe)
	}
	if !strings.HasPrefix(probe.Version, "2.1.319") {
		t.Fatalf("version = %q", probe.Version)
	}

	t.Setenv("PATH", t.TempDir())
	missing := probeClaudeCLI(context.Background(), Config{})
	if missing.Available || missing.Control {
		t.Fatalf("missing probe = %+v", missing)
	}
}

func TestProbeClaudeCLIAttachmentsRequireFunctionalProbe(t *testing.T) {
	// --help names --input-format, but the fake CLI never forwards an image to
	// the probe endpoint, so the connector must keep attachments off. This
	// pins the rule: a help flag alone is not capability evidence.
	binDir := writeFakeClaude(t, `#!/bin/sh
if [ "$1" = "--version" ]; then echo "2.1.319 (Claude Code)"; exit 0; fi
if [ "$1" = "--help" ]; then echo "--resume --input-format --output-format stream-json --permission-mode --session-id"; exit 0; fi
if [ "$1" = "auth" ] && [ "$2" = "status" ]; then echo '{"loggedIn":true}'; exit 0; fi
exit 0
`)
	t.Setenv("PATH", binDir)
	probe := probeClaudeCLI(context.Background(), Config{})
	if !probe.Control || probe.Error != "" {
		t.Fatalf("control probe = %+v", probe)
	}
	if probe.SupportsAttachments {
		t.Fatalf("attachments advertised without a forwarded image: %+v", probe)
	}
}

// TestClaudeProbeFakeCLIHelper is the child process used by the functional
// attachment probe test below. It reads the stream-json line the probe wrote
// and forwards it to the loopback endpoint as the real CLI would.
func TestClaudeProbeFakeCLIHelper(t *testing.T) {
	if os.Getenv("WAYSTATION_CLAUDE_PROBE_HELPER") != "1" {
		t.Skip("helper process only")
	}
	body, err := io.ReadAll(os.Stdin)
	if err != nil {
		os.Exit(2)
	}
	if os.Getenv("WAYSTATION_CLAUDE_PROBE_MODE") != "image" {
		body = []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"no image"}]}]}`)
	} else {
		// The CLI turns a stream-json user turn into an Anthropic messages
		// request. Forward the content array in the same shape so the probe
		// sees what a real provider call would carry.
		var input struct {
			Message struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(body, &input) == nil && len(input.Message.Content) > 0 {
			role := input.Message.Role
			if role == "" {
				role = "user"
			}
			body, _ = json.Marshal(map[string]any{
				"model": "probe", "max_tokens": 16,
				"messages": []any{map[string]any{"role": role, "content": json.RawMessage(input.Message.Content)}},
			})
		}
	}
	baseURL := os.Getenv("ANTHROPIC_BASE_URL")
	request, err := http.NewRequest(http.MethodPost, baseURL+"/v1/messages", bytes.NewReader(body))
	if err == nil {
		request.Header.Set("Content-Type", "application/json")
		client := &http.Client{Timeout: 3 * time.Second}
		if response, doErr := client.Do(request); doErr == nil {
			_ = response.Body.Close()
		}
	}
	os.Exit(0)
}

func TestProbeClaudeImageInputDetectsForwardedImage(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binDir := writeFakeClaude(t, `#!/bin/sh
exec "$WAYSTATION_CLAUDE_PROBE_HELPER_BIN" -test.run '^TestClaudeProbeFakeCLIHelper$' -- "$@"
`)
	t.Setenv("WAYSTATION_CLAUDE_PROBE_HELPER", "1")
	t.Setenv("WAYSTATION_CLAUDE_PROBE_HELPER_BIN", binary)
	t.Setenv("WAYSTATION_CLAUDE_PROBE_MODE", "image")
	if !probeClaudeImageInput(context.Background(), filepath.Join(binDir, "claude")) {
		t.Fatal("probe did not detect a forwarded image")
	}
	t.Setenv("WAYSTATION_CLAUDE_PROBE_MODE", "text")
	if probeClaudeImageInput(context.Background(), filepath.Join(binDir, "claude")) {
		t.Fatal("probe accepted a request without an image")
	}
}

func TestProbeClaudeImageInputRealCLI(t *testing.T) {
	if os.Getenv("WAYSTATION_TEST_REAL_CLAUDE_PROBE") != "1" {
		t.Skip("set WAYSTATION_TEST_REAL_CLAUDE_PROBE=1 to probe the installed claude CLI")
	}
	binary, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("claude CLI is not installed")
	}
	if !probeClaudeImageInput(context.Background(), binary) {
		t.Fatal("installed claude CLI did not forward a stream-json image block")
	}
	// A gateway bypasses the local login check, so the full probe should now
	// advertise both control and attachments on a capable CLI.
	t.Setenv("ANTHROPIC_BASE_URL", "http://127.0.0.1:1")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "probe-token")
	t.Setenv("ANTHROPIC_API_KEY", "probe-token")
	probe := probeClaudeCLI(context.Background(), Config{})
	if !probe.Available || !probe.Control || !probe.SupportsAttachments {
		t.Fatalf("real CLI probe = %+v", probe)
	}
}

func TestBuildClaudeCatalog(t *testing.T) {
	probe := claudeProbe{Available: true, Version: "2.1.319 (Claude Code)", Control: true, SupportsSessionID: true}
	encoded, revision := buildClaudeCatalog(Config{WorkspaceRoots: []string{"/tmp/project"}}, probe)
	if revision == "" || !strings.HasPrefix(revision, "claude-2.1.319") {
		t.Fatalf("revision = %q", revision)
	}
	var catalog harnessCatalog
	if err := json.Unmarshal([]byte(encoded), &catalog); err != nil {
		t.Fatal(err)
	}
	if !catalog.Capabilities["create"] || !catalog.Capabilities["send"] || !catalog.Capabilities["interrupt"] || !catalog.Capabilities["resume"] {
		t.Fatalf("control capabilities = %+v", catalog.Capabilities)
	}
	if catalog.Capabilities["approve"] || catalog.Capabilities["attachments"] || !catalog.Capabilities["selection"] {
		t.Fatalf("unexpected capabilities = %+v", catalog.Capabilities)
	}
	if catalog.Fields["model"].Type != "text" || len(catalog.Fields["reasoningEffort"].Options) != 5 ||
		len(catalog.Fields["permissionMode"].Options) != 6 || len(catalog.Fields["cwd"].Roots) != 1 {
		t.Fatalf("fields = %+v", catalog.Fields)
	}
	if catalog.Defaults["permissionMode"] != "manual" {
		t.Fatalf("permission default = %q", catalog.Defaults["permissionMode"])
	}

	attachedProbe := probe
	attachedProbe.SupportsAttachments = true
	attachedJSON, attachedRevision := buildClaudeCatalog(Config{WorkspaceRoots: []string{"/tmp/project"}}, attachedProbe)
	var attachedCatalog harnessCatalog
	if err := json.Unmarshal([]byte(attachedJSON), &attachedCatalog); err != nil {
		t.Fatal(err)
	}
	if !attachedCatalog.Capabilities["attachments"] {
		t.Fatalf("attachments capability = %+v", attachedCatalog.Capabilities)
	}
	if attachedRevision == revision {
		t.Fatalf("catalog revision did not change with attachments: %q", attachedRevision)
	}

	readOnlyAttached, _ := buildClaudeCatalog(Config{}, claudeProbe{
		Available: true, Version: "2.1.319", Control: false, SupportsAttachments: true,
	})
	var readOnlyAttachedCatalog harnessCatalog
	if err := json.Unmarshal([]byte(readOnlyAttached), &readOnlyAttachedCatalog); err != nil {
		t.Fatal(err)
	}
	if readOnlyAttachedCatalog.Capabilities["attachments"] {
		t.Fatalf("read-only catalog advertised attachments: %+v", readOnlyAttachedCatalog.Capabilities)
	}

	readOnly, _ := buildClaudeCatalog(Config{}, claudeProbe{Available: true, Version: "2.1.319", Control: false})
	var readOnlyCatalog harnessCatalog
	if err := json.Unmarshal([]byte(readOnly), &readOnlyCatalog); err != nil {
		t.Fatal(err)
	}
	if readOnlyCatalog.Capabilities["create"] || readOnlyCatalog.Capabilities["send"] ||
		readOnlyCatalog.Capabilities["interrupt"] || readOnlyCatalog.Capabilities["resume"] {
		t.Fatalf("read-only capabilities = %+v", readOnlyCatalog.Capabilities)
	}
}

func TestBuildClaudeArgs(t *testing.T) {
	create := buildClaudeCreateArgs("hello", "00000000-0000-7000-8000-000000000000", "sonnet", "low", "manual", true)
	wantCreate := []string{
		"-p", "hello", "--session-id", "00000000-0000-7000-8000-000000000000",
		"--output-format", "stream-json", "--verbose", "--permission-mode", "manual", "--model", "sonnet", "--effort", "low",
	}
	if strings.Join(create, "\x00") != strings.Join(wantCreate, "\x00") {
		t.Fatalf("create args = %#v, want %#v", create, wantCreate)
	}
	createWithoutID := buildClaudeCreateArgs("hello", "id", "sonnet", "low", "manual", false)
	for _, arg := range createWithoutID {
		if arg == "--session-id" {
			t.Fatalf("session-id should be omitted: %#v", createWithoutID)
		}
	}
	resume := buildClaudeResumeArgs("native-1", "hello", "opus", "high", "plan", false)
	wantResume := []string{
		"-p", "hello", "--resume", "native-1", "--output-format", "stream-json", "--verbose",
		"--permission-mode", "plan", "--model", "opus", "--effort", "high",
	}
	if strings.Join(resume, "\x00") != strings.Join(wantResume, "\x00") {
		t.Fatalf("resume args = %#v, want %#v", resume, wantResume)
	}

	createStream := buildClaudeCreateStreamArgs("00000000-0000-7000-8000-000000000000", "sonnet", "low", "manual", true)
	wantCreateStream := []string{
		"-p", "--session-id", "00000000-0000-7000-8000-000000000000",
		"--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--permission-mode", "manual", "--model", "sonnet", "--effort", "low",
	}
	if strings.Join(createStream, "\x00") != strings.Join(wantCreateStream, "\x00") {
		t.Fatalf("create stream args = %#v, want %#v", createStream, wantCreateStream)
	}
	resumeStream := buildClaudeResumeStreamArgs("native-1", "opus", "high", "plan", false)
	wantResumeStream := []string{
		"-p", "--resume", "native-1", "--input-format", "stream-json",
		"--output-format", "stream-json", "--verbose",
		"--permission-mode", "plan", "--model", "opus", "--effort", "high",
	}
	if strings.Join(resumeStream, "\x00") != strings.Join(wantResumeStream, "\x00") {
		t.Fatalf("resume stream args = %#v, want %#v", resumeStream, wantResumeStream)
	}
	for _, args := range [][]string{createStream, resumeStream} {
		for _, arg := range args {
			if arg == "hello" || arg == "start" {
				t.Fatalf("stream args leaked the prompt onto argv: %#v", args)
			}
		}
	}
}

func TestParseClaudeStreamOutput(t *testing.T) {
	output := `{"type":"system","subtype":"init","session_id":"native-1"}
{"type":"assistant","message":{"content":[{"type":"text","text":"Working"}]}}
{"type":"result","subtype":"success","is_error":false,"result":"done","session_id":"native-1"}
not json
`
	sessionID, message, isError, errorMessage := parseClaudeStreamOutput(output)
	if sessionID != "native-1" || message != "done" || isError || errorMessage != "" {
		t.Fatalf("stream result = %q %q %v %q", sessionID, message, isError, errorMessage)
	}

	errorOutput := `{"type":"result","subtype":"error_during_execution","is_error":true,"result":"boom","session_id":"native-2"}`
	_, _, isError, errorMessage = parseClaudeStreamOutput(errorOutput)
	if !isError || errorMessage != "boom" {
		t.Fatalf("error stream = %v %q", isError, errorMessage)
	}
}

func TestValidateClaudeSelection(t *testing.T) {
	if err := validateClaudeSelection("sonnet", "low", "manual"); err != nil {
		t.Fatalf("valid selection rejected: %v", err)
	}
	if err := validateClaudeSelection("bad model\n", "", ""); commandFailureCode(err) != "invalid_model" {
		t.Fatalf("model error = %v", err)
	}
	if err := validateClaudeSelection("", "ultra", ""); commandFailureCode(err) != "invalid_reasoning_effort" {
		t.Fatalf("effort error = %v", err)
	}
	if err := validateClaudeSelection("", "", "workspace-write"); commandFailureCode(err) != "invalid_permission_mode" {
		t.Fatalf("permission error = %v", err)
	}
}

func TestProbeClaudeCLIRequiresLoginForControl(t *testing.T) {
	binDir := writeFakeClaude(t, `#!/bin/sh
if [ "$1" = "--version" ]; then echo "2.1.319 (Claude Code)"; exit 0; fi
if [ "$1" = "--help" ]; then echo "--resume --output-format stream-json --permission-mode --session-id"; exit 0; fi
if [ "$1" = "auth" ] && [ "$2" = "status" ]; then echo '{"loggedIn":false}'; exit 1; fi
exit 0
`)
	t.Setenv("PATH", binDir)
	probe := probeClaudeCLI(context.Background(), Config{})
	if !probe.Available || probe.Control {
		t.Fatalf("logged-out probe = %+v", probe)
	}
	if !strings.Contains(probe.Error, "not logged in") {
		t.Fatalf("probe error = %q", probe.Error)
	}
}

func TestProbeClaudeCLIGatewayAllowsControlWithoutLogin(t *testing.T) {
	binDir := writeFakeClaude(t, `#!/bin/sh
if [ "$1" = "--version" ]; then echo "2.1.319 (Claude Code)"; exit 0; fi
if [ "$1" = "--help" ]; then echo "--resume --output-format stream-json --permission-mode --session-id"; exit 0; fi
if [ "$1" = "auth" ] && [ "$2" = "status" ]; then echo '{"loggedIn":false}'; exit 1; fi
exit 0
`)
	t.Setenv("PATH", binDir)
	t.Setenv("ANTHROPIC_BASE_URL", "https://opencode.ai/inference/go/anthropic")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "test-token")
	probe := probeClaudeCLI(context.Background(), Config{})
	if !probe.Available || !probe.Control || probe.Error != "" {
		t.Fatalf("gateway probe = %+v", probe)
	}
}

func TestClaudeDefaultModelPrefersGateway(t *testing.T) {
	t.Setenv("OPENCODE_API_KEY", "test-key")
	t.Setenv("WAYSTATION_CLAUDE_MODEL", "")
	if got := claudeDefaultModel(); got != "deepseek-v4.1-flash" {
		t.Fatalf("default model = %q", got)
	}
	t.Setenv("WAYSTATION_CLAUDE_MODEL", "custom-model")
	if got := claudeDefaultModel(); got != "custom-model" {
		t.Fatalf("override model = %q", got)
	}
}
