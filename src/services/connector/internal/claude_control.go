package internal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	claudeProbeTimeout           = 15 * time.Second
	claudeAttachmentProbeTimeout = 10 * time.Second
	claudeProbeMaxRequestBytes   = 4 << 20
	claudeAttachmentProbePrompt  = "Waystation attachment capability probe. Reply OK."
	claudeAttachmentProbePNG     = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAusB9Y9Zl9sAAAAASUVORK5CYII="
	claudeProbeDummyCredential   = "waystation-attachment-probe"
	claudeProbeResponseBody      = `{"id":"msg_waystation_probe","type":"message","role":"assistant","model":"probe","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1}}`
)

var (
	claudeModelPattern      = regexp.MustCompile(`^[A-Za-z0-9._:/-]+$`)
	claudeEffortValues      = []string{"low", "medium", "high", "xhigh", "max"}
	claudePermissionValues  = []string{"acceptEdits", "auto", "bypassPermissions", "manual", "dontAsk", "plan"}
	claudeDefaultPermission = "manual"
)

type claudeProbe struct {
	Available         bool
	Version           string
	Control           bool
	SupportsSessionID bool
	// SupportsAttachments is set only after the installed CLI forwarded a
	// synthetic image data block to a local mock API endpoint. A --help flag
	// alone is never enough.
	SupportsAttachments bool
	// SupportsApproval is set only after the installed CLI emitted a real
	// can_use_tool control request and accepted a control response. A --help
	// flag or binary string alone is never enough.
	SupportsApproval bool
	// SupportsPartialMessages mirrors --include-partial-messages in --help.
	SupportsPartialMessages bool
	Error                   string
}

type claudeProbeFunc func(context.Context, Config) claudeProbe

func probeClaudeCLI(ctx context.Context, cfg Config) claudeProbe {
	binary, err := exec.LookPath("claude")
	if err != nil {
		return claudeProbe{Error: "claude CLI is not installed or not in PATH"}
	}
	probe := claudeProbe{Available: true, Version: "unknown"}
	versionCtx, cancel := context.WithTimeout(ctx, claudeProbeTimeout)
	version, versionErr := runClaudeProbeCommand(versionCtx, binary, cfg, "--version")
	cancel()
	if versionErr != nil {
		probe.Error = "claude --version failed"
		return probe
	}
	if trimmed := strings.TrimSpace(version); trimmed != "" {
		probe.Version = trimmed
	}
	authCtx, authCancel := context.WithTimeout(ctx, claudeProbeTimeout)
	authOutput, authErr := runClaudeProbeCommand(authCtx, binary, cfg, "auth", "status", "--json")
	authCancel()
	gatewayConfigured := claudeGatewayConfigured()
	if strings.TrimSpace(authOutput) != "" {
		var authStatus struct {
			LoggedIn bool `json:"loggedIn"`
		}
		if json.Unmarshal([]byte(authOutput), &authStatus) == nil && !authStatus.LoggedIn && !gatewayConfigured {
			probe.Error = "claude CLI is not logged in; sessions remain read-only"
		}
	} else if authErr != nil && !gatewayConfigured {
		probe.Error = "claude auth status failed; sessions remain read-only"
	}
	helpCtx, cancel := context.WithTimeout(ctx, claudeProbeTimeout)
	help, helpErr := runClaudeProbeCommand(helpCtx, binary, cfg, "--help")
	cancel()
	if helpErr != nil {
		probe.Error = "claude --help failed"
		return probe
	}
	probe.Control = strings.Contains(help, "--resume") &&
		strings.Contains(help, "--output-format") &&
		strings.Contains(help, "stream-json") &&
		strings.Contains(help, "--permission-mode")
	probe.SupportsSessionID = strings.Contains(help, "--session-id")
	probe.SupportsPartialMessages = strings.Contains(help, "--include-partial-messages")
	// The catalog must not advertise attachments from help text alone. Only a
	// forwarding probe against a synthetic image proves the installed CLI
	// accepts local image blocks in stream-json input.
	if probe.Error == "" && probe.Control && strings.Contains(help, "--input-format") {
		probe.SupportsAttachments = probeClaudeImageInput(ctx, binary)
	}
	if probe.Error == "" && probe.Control {
		supported, reason := probeClaudeApprovalReason(ctx, binary)
		probe.SupportsApproval = supported
		slog.Info("claude approval capability probe", "supported", supported, "reason", reason, "version", probe.Version)
	} else {
		slog.Info("claude approval capability probe skipped", "control", probe.Control, "error", probe.Error)
	}
	if probe.Error != "" {
		// Discovery/read still works without auth, but control must not be
		// advertised until a login/API key is present.
		probe.Control = false
	}
	if !probe.Control {
		probe.SupportsAttachments = false
	}
	return probe
}

func claudeGatewayConfigured() bool {
	base := strings.TrimSpace(os.Getenv("ANTHROPIC_BASE_URL"))
	token := strings.TrimSpace(os.Getenv("ANTHROPIC_AUTH_TOKEN"))
	key := strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY"))
	return base != "" && (token != "" || key != "")
}

func claudeDefaultModel() string {
	if value := strings.TrimSpace(os.Getenv("WAYSTATION_CLAUDE_MODEL")); value != "" {
		return value
	}
	if strings.TrimSpace(os.Getenv("OPENCODE_API_KEY")) != "" {
		return "deepseek-v4.1-flash"
	}
	return ""
}

func runClaudeProbeCommand(ctx context.Context, binary string, cfg Config, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = claudeEnv(cfg.ClaudeHome)
	out, err := cmd.Output()
	return string(out), err
}

// probeClaudeImageInput proves that the installed CLI accepts a local image
// content block on --input-format stream-json and forwards the bytes to the
// Anthropic-compatible endpoint. It runs with a temporary CLAUDE_CONFIG_DIR and
// dummy credentials against a loopback mock, so no user credentials, real
// endpoint, or paid tokens are involved. Any failure is a safe false: the
// connector then keeps attachments off.
func probeClaudeImageInput(ctx context.Context, binary string) bool {
	imageBytes, err := base64.StdEncoding.DecodeString(claudeAttachmentProbePNG)
	if err != nil || len(imageBytes) == 0 {
		return false
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, claudeAttachmentProbeTimeout)
	defer cancel()
	matched := make(chan struct{}, 1)
	server := &http.Server{
		ReadHeaderTimeout: 2 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				body, readErr := io.ReadAll(io.LimitReader(r.Body, claudeProbeMaxRequestBytes))
				if readErr == nil && claudeRequestContainsImage(body, imageBytes) {
					select {
					case matched <- struct{}{}:
					default:
					}
					// The proof is complete; stop the CLI instead of waiting for
					// a full turn against the mock endpoint.
					cancel()
					return
				}
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, claudeProbeResponseBody)
		}),
	}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()

	dir, err := os.MkdirTemp("", "waystation-claude-probe-")
	if err != nil {
		return false
	}
	defer os.RemoveAll(dir)
	imagePath := filepath.Join(dir, "probe.png")
	if err := os.WriteFile(imagePath, imageBytes, 0o600); err != nil {
		return false
	}
	// The CLI keeps its own image/socket copies under os.TMPDIR. Point it at
	// the probe's disposable directory so a capability probe leaves no litter.
	tempDir := filepath.Join(dir, "tmp")
	if err := os.Mkdir(tempDir, 0o700); err != nil {
		return false
	}
	input, err := os.OpenFile(filepath.Join(dir, "input.jsonl"), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return false
	}
	defer input.Close()
	attachments := []materializedAttachment{{
		Descriptor: attachmentDescriptor{MIME: "image/png"},
		Path:       imagePath,
		Image:      true,
	}}
	if err := writeClaudeStreamMessage(input, claudeAttachmentProbePrompt, attachments); err != nil {
		return false
	}
	if _, err := input.Seek(0, io.SeekStart); err != nil {
		return false
	}

	cmd := exec.CommandContext(probeCtx, binary,
		"-p", "--bare", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose")
	cmd.Env = claudeProbeEnv("http://"+listener.Addr().String(), dir, tempDir)
	cmd.Dir = dir
	cmd.Stdin = input
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	configureClaudeProbeCommand(cmd)
	if err := cmd.Start(); err != nil {
		return false
	}
	_ = cmd.Wait()
	// The probe context may have cancelled while the CLI shim's grandchild was
	// still alive; reap the tree before the disposable directory disappears.
	terminateProcessTree(cmd, claudeProbeKillGrace)
	select {
	case <-matched:
		return true
	default:
		return false
	}
}

// claudeRequestContainsImage inspects one Anthropic messages request body for a
// base64 image block whose decoded bytes exactly match want. Only the synthetic
// probe image is compared; no request content is logged or persisted.
func claudeRequestContainsImage(body, want []byte) bool {
	var payload struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return false
	}
	for _, message := range payload.Messages {
		var blocks []struct {
			Type   string `json:"type"`
			Source struct {
				Type      string `json:"type"`
				MediaType string `json:"media_type"`
				Data      string `json:"data"`
			} `json:"source"`
		}
		if json.Unmarshal(message.Content, &blocks) != nil {
			continue
		}
		for _, block := range blocks {
			if block.Type != "image" || block.Source.Type != "base64" {
				continue
			}
			if _, ok := claudeImageMediaType(block.Source.MediaType); !ok {
				continue
			}
			decoded, decodeErr := base64.StdEncoding.DecodeString(block.Source.Data)
			if decodeErr == nil && bytes.Equal(decoded, want) {
				return true
			}
		}
	}
	return false
}

// claudeProbeEnv strips the user's Anthropic credentials, provider switches,
// proxy settings, and Claude config directory before running the attachment
// probe. The CLI must talk only to the loopback mock with disposable values.
func claudeProbeEnv(baseURL, configDir, tempDir string) []string {
	env := childProcessEnv()
	out := make([]string, 0, len(env)+8)
	for _, item := range env {
		key := item
		if index := strings.IndexByte(item, '='); index >= 0 {
			key = item[:index]
		}
		switch {
		case strings.HasPrefix(key, "ANTHROPIC_"),
			strings.HasPrefix(key, "CLAUDE_CODE_USE_"),
			key == "CLAUDE_CONFIG_DIR",
			key == "CLAUDE_CODE_OAUTH_TOKEN",
			key == "CLAUDE_CODE_API_KEY_HELPER",
			key == "TMPDIR", key == "TMP", key == "TEMP",
			key == "HTTP_PROXY", key == "HTTPS_PROXY", key == "ALL_PROXY",
			key == "http_proxy", key == "https_proxy", key == "all_proxy",
			key == "NO_PROXY", key == "no_proxy":
			continue
		}
		out = append(out, item)
	}
	return append(out,
		"CLAUDE_CONFIG_DIR="+configDir,
		"ANTHROPIC_BASE_URL="+baseURL,
		"ANTHROPIC_AUTH_TOKEN="+claudeProbeDummyCredential,
		"ANTHROPIC_API_KEY="+claudeProbeDummyCredential,
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"DISABLE_TELEMETRY=1",
		"DISABLE_ERROR_REPORTING=1",
		"TMPDIR="+tempDir,
		"TMP="+tempDir,
		"TEMP="+tempDir,
		"NO_PROXY=127.0.0.1,localhost",
		"no_proxy=127.0.0.1,localhost",
	)
}

func buildClaudeCatalog(cfg Config, probe claudeProbe) (string, string) {
	roots := make([]string, 0, len(cfg.WorkspaceRoots))
	for _, root := range cfg.WorkspaceRoots {
		if absolute, err := filepath.Abs(root); err == nil {
			roots = append(roots, absolute)
		}
	}
	efforts := make([]catalogOption, 0, len(claudeEffortValues))
	for _, value := range claudeEffortValues {
		efforts = append(efforts, catalogOption{Value: value, Label: titleCase(value)})
	}
	permissions := make([]catalogOption, 0, len(claudePermissionValues))
	for _, value := range claudePermissionValues {
		permissions = append(permissions, catalogOption{Value: value, Label: claudePermissionLabel(value), Description: claudePermissionDescription(value)})
	}
	control := probe.Control
	attachments := control && probe.SupportsAttachments
	catalog := harnessCatalog{
		Revision: claudeCatalogRevision(roots, probe),
		Defaults: map[string]string{
			"model": claudeDefaultModel(), "reasoningEffort": "", "permissionMode": claudeDefaultPermission,
		},
		Fields: map[string]catalogField{
			"cwd": {
				Type: "path", Label: "Working directory", Required: true, Placeholder: "/path/to/project", Roots: roots,
			},
			"model": {
				Type: "text", Label: "Model", Placeholder: "sonnet / opus / full model name",
			},
			"reasoningEffort": {
				Type: "select", Label: "Reasoning effort", Options: efforts,
			},
			"permissionMode": {
				Type: "select", Label: "Permissions", Options: permissions,
			},
		},
		Capabilities: capabilitySet{
			control: control, resume: control, attachments: attachments,
			approve: control && probe.SupportsApproval, selection: control,
		}.catalogCapabilities(),
	}
	encoded, err := json.Marshal(catalog)
	if err != nil {
		return "{}", ""
	}
	return string(encoded), catalog.Revision
}

func claudeCatalogRevision(roots []string, probe claudeProbe) string {
	input := strings.Join([]string{
		probe.Version, fmt.Sprintf("control=%t", probe.Control),
		fmt.Sprintf("sessionId=%t", probe.SupportsSessionID),
		fmt.Sprintf("attachments=%t", probe.SupportsAttachments),
		fmt.Sprintf("approval=%t", probe.SupportsApproval),
		strings.Join(roots, "\x00"),
	}, "\x00")
	sum := sha256.Sum256([]byte(input))
	return "claude-" + sanitizeRevisionPart(probe.Version) + "-" + hex.EncodeToString(sum[:6])
}

func claudePermissionLabel(value string) string {
	switch value {
	case "acceptEdits":
		return "Accept edits"
	case "auto":
		return "Auto"
	case "bypassPermissions":
		return "Bypass permissions"
	case "manual":
		return "Manual"
	case "dontAsk":
		return "Don't ask"
	case "plan":
		return "Plan"
	default:
		return titleCase(value)
	}
}

func claudePermissionDescription(value string) string {
	switch value {
	case "acceptEdits":
		return "Automatically accept file edits."
	case "auto":
		return "Use the CLI's automatic permission handling."
	case "bypassPermissions":
		return "Disable permission checks. Use only in a trusted sandbox."
	case "manual":
		return "Ask before actions that need permission. Non-interactive runs may deny them."
	case "dontAsk":
		return "Do not prompt; deny actions that require approval."
	case "plan":
		return "Planning mode; do not modify files."
	default:
		return ""
	}
}

func validateClaudeSelection(model, reasoningEffort, permissionMode string) error {
	model = strings.TrimSpace(model)
	if model != "" && (len(model) > 128 || !claudeModelPattern.MatchString(model)) {
		return &commandError{Code: "invalid_model", Err: errors.New("invalid model id")}
	}
	reasoningEffort = strings.TrimSpace(reasoningEffort)
	if reasoningEffort != "" && !containsString(claudeEffortValues, reasoningEffort) {
		return &commandError{Code: "invalid_reasoning_effort", Err: errors.New("reasoningEffort must be low, medium, high, xhigh, or max")}
	}
	permissionMode = strings.TrimSpace(permissionMode)
	if permissionMode != "" && !containsString(claudePermissionValues, permissionMode) {
		return &commandError{Code: "invalid_permission_mode", Err: errors.New("permissionMode is not supported by Claude")}
	}
	return nil
}

func buildClaudeResumeArgs(nativeSessionID, prompt, model, reasoningEffort, permissionMode string, partial bool) []string {
	args := []string{"-p", prompt, "--resume", nativeSessionID, "--output-format", "stream-json", "--verbose"}
	args = appendClaudePartialArg(args, partial)
	args = appendClaudeSelectionArgs(args, model, reasoningEffort, permissionMode)
	return args
}

func buildClaudeCreateArgs(prompt, sessionID, model, reasoningEffort, permissionMode string, includeSessionID bool) []string {
	args := []string{"-p", prompt}
	if includeSessionID && strings.TrimSpace(sessionID) != "" {
		args = append(args, "--session-id", sessionID)
	}
	args = append(args, "--output-format", "stream-json", "--verbose")
	args = appendClaudeSelectionArgs(args, model, reasoningEffort, permissionMode)
	return args
}

// buildClaudeResumeStreamArgs sends the user turn over stdin as stream-json so
// text and local image content blocks travel together. The prompt must never be
// repeated on argv in this mode.
func buildClaudeResumeStreamArgs(nativeSessionID, model, reasoningEffort, permissionMode string, partial bool) []string {
	args := []string{"-p", "--resume", nativeSessionID, "--input-format", "stream-json", "--output-format", "stream-json", "--verbose"}
	args = appendClaudePartialArg(args, partial)
	args = appendClaudeSelectionArgs(args, model, reasoningEffort, permissionMode)
	return args
}

func appendClaudePartialArg(args []string, partial bool) []string {
	if partial {
		return append(args, "--include-partial-messages")
	}
	return args
}

func buildClaudeCreateStreamArgs(sessionID, model, reasoningEffort, permissionMode string, includeSessionID bool) []string {
	args := []string{"-p"}
	if includeSessionID && strings.TrimSpace(sessionID) != "" {
		args = append(args, "--session-id", sessionID)
	}
	args = append(args, "--input-format", "stream-json", "--output-format", "stream-json", "--verbose")
	args = appendClaudeSelectionArgs(args, model, reasoningEffort, permissionMode)
	return args
}

func appendClaudeSelectionArgs(args []string, model, reasoningEffort, permissionMode string) []string {
	if permissionMode = strings.TrimSpace(permissionMode); permissionMode != "" {
		args = append(args, "--permission-mode", permissionMode)
	}
	if model = strings.TrimSpace(model); model != "" {
		args = append(args, "--model", model)
	}
	if reasoningEffort = strings.TrimSpace(reasoningEffort); reasoningEffort != "" {
		args = append(args, "--effort", reasoningEffort)
	}
	return args
}

type claudeStreamEvent struct {
	Type      string          `json:"type"`
	Subtype   string          `json:"subtype"`
	SessionID string          `json:"session_id"`
	UUID      string          `json:"uuid"`
	IsError   bool            `json:"is_error"`
	Result    string          `json:"result"`
	Error     string          `json:"error"`
	Message   json.RawMessage `json:"message"`
	Event     json.RawMessage `json:"event"`
}

// claudeStreamParser consumes `--output-format stream-json --verbose` NDJSON
// one line at a time. It keeps the old final-result semantics and optionally
// reports partial assistant text so the connector can publish it live.
type claudeStreamParser struct {
	NativeSessionID string
	LastMessage     string
	IsError         bool
	ErrorMessage    string

	MessageID     string
	AssistantUUID string
	Text          string

	OnDelta     func(messageID, text string)
	OnAssistant func(uuid, messageID, text string)
}

// ConsumeLine handles one NDJSON line. Unknown lines are ignored; malformed
// output never crashes a command.
func (p *claudeStreamParser) ConsumeLine(line []byte) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return
	}
	var event claudeStreamEvent
	if json.Unmarshal(line, &event) != nil {
		return
	}
	if event.SessionID != "" {
		p.NativeSessionID = event.SessionID
	}
	switch event.Type {
	case "assistant":
		var message struct {
			ID      string          `json:"id"`
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(event.Message, &message) == nil {
			if message.ID != "" {
				p.MessageID = message.ID
			}
			if text := claudeStreamText(message.Content); text != "" {
				p.Text = text
				p.LastMessage = text
				p.AssistantUUID = event.UUID
				if p.OnAssistant != nil {
					p.OnAssistant(event.UUID, p.MessageID, text)
				}
			}
		}
	case "stream_event":
		var stream struct {
			Type    string `json:"type"`
			Message struct {
				ID string `json:"id"`
			} `json:"message"`
			Delta struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"delta"`
		}
		if json.Unmarshal(event.Event, &stream) != nil {
			return
		}
		switch stream.Type {
		case "message_start":
			if stream.Message.ID != "" {
				p.MessageID = stream.Message.ID
			}
		case "content_block_delta":
			if stream.Delta.Text == "" || (stream.Delta.Type != "" && stream.Delta.Type != "text_delta") {
				return
			}
			p.Text += stream.Delta.Text
			p.LastMessage = p.Text
			if p.OnDelta != nil && p.MessageID != "" {
				p.OnDelta(p.MessageID, p.Text)
			}
		}
	case "result":
		if event.Result != "" {
			p.LastMessage = event.Result
		}
		if event.IsError {
			p.IsError = true
			p.ErrorMessage = event.Error
			if p.ErrorMessage == "" {
				p.ErrorMessage = event.Result
			}
			if p.ErrorMessage == "" {
				p.ErrorMessage = event.Subtype
			}
		}
	case "error":
		p.IsError = true
		p.ErrorMessage = event.Error
		if p.ErrorMessage == "" {
			p.ErrorMessage = event.Result
		}
	}
}

// parseClaudeStreamOutput extracts the native session id and final text from a
// complete `--output-format stream-json` buffer.
func parseClaudeStreamOutput(output string) (nativeSessionID, lastMessage string, isError bool, errorMessage string) {
	parser := &claudeStreamParser{}
	for _, line := range strings.Split(output, "\n") {
		parser.ConsumeLine([]byte(line))
	}
	return parser.NativeSessionID, parser.LastMessage, parser.IsError, parser.ErrorMessage
}

func claudeStreamText(raw json.RawMessage) string {
	blocks, err := decodeClaudeContent(raw)
	if err != nil {
		return ""
	}
	parts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if block.Type == "text" && strings.TrimSpace(block.Text) != "" {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "\n\n")
}

func claudeEnv(claudeHome string) []string {
	env := childProcessEnv()
	if strings.TrimSpace(claudeHome) == "" {
		return env
	}
	prefix := "CLAUDE_CONFIG_DIR="
	out := make([]string, 0, len(env)+1)
	for _, item := range env {
		if !strings.HasPrefix(item, prefix) {
			out = append(out, item)
		}
	}
	return append(out, prefix+claudeHome)
}

func containsString(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}
