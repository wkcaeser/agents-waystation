package internal

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

func (r *Runtime) claudeControlAvailable() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.claudeControl
}

func (r *Runtime) claudeSessionIDSupported() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.claudeSupportsSessionID
}

// claudeAttachmentsAvailable reports whether the native Claude CLI driver can
// carry image attachments. It checks the Claude probe/native capability, never
// the merged Harness union: a bound ACP driver may advertise attachments while
// the native Claude CLI path that is about to execute does not support them.
func (r *Runtime) claudeAttachmentsAvailable() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.claudeProbeObserved {
		return r.claudeSupportsAttachments
	}
	// Fixture/snapshot fallback before a probe ran: consult the native driver's
	// own capability list, not the post-merge union.
	for _, harness := range r.scan.Harnesses {
		if harness != nil && strings.EqualFold(strings.TrimSpace(harness.Kind), "claude") {
			return harness.nativeHasCapability("attachments")
		}
	}
	return false
}

func (r *Runtime) claudeAttachmentTotalLimit() int64 {
	if r.attachments == nil {
		return 0
	}
	return r.attachments.maxBytes
}

// claudeImageMediaType limits Claude to the image media types the Anthropic
// messages API accepts, even if the connector-wide attachment allowlist is
// broader.
func claudeImageMediaType(raw string) (string, bool) {
	switch mediaType := normalizeAttachmentMIME(raw); mediaType {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return mediaType, true
	default:
		return "", false
	}
}

func validateClaudeAttachmentDescriptors(descriptors []attachmentDescriptor, maxTotal int64) error {
	total := int64(0)
	for _, descriptor := range descriptors {
		if _, ok := claudeImageMediaType(descriptor.MIME); !ok {
			return attachmentCommandError("asset_type_not_allowed", "Claude only accepts PNG, JPEG, GIF, or WebP image attachments")
		}
		if descriptor.Size > 0 {
			total += descriptor.Size
		}
		if maxTotal > 0 && total > maxTotal {
			return attachmentCommandError("asset_too_large", fmt.Sprintf("Claude attachments exceed the %d byte total limit", maxTotal))
		}
	}
	return nil
}

// writeClaudeStreamMessage writes one stream-json user turn. Images are read
// from the materializer's private temporary files and base64-encoded directly
// into the stream, never through user-controlled paths or argv.
func writeClaudeStreamMessage(w io.Writer, prompt string, attachments []materializedAttachment) error {
	promptJSON, err := json.Marshal(prompt)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, `{"type":"user","message":{"role":"user","content":[{"type":"text","text":%s}`, promptJSON); err != nil {
		return err
	}
	for _, attachment := range attachments {
		if !attachment.Image {
			continue
		}
		mediaType, ok := claudeImageMediaType(attachment.Descriptor.MIME)
		if !ok {
			return errors.New("unsupported Claude image MIME type")
		}
		image, err := os.Open(attachment.Path)
		if err != nil {
			return err
		}
		mediaJSON, err := json.Marshal(mediaType)
		if err != nil {
			_ = image.Close()
			return err
		}
		if _, err := fmt.Fprintf(w, `,{"type":"image","source":{"type":"base64","media_type":%s,"data":"`, mediaJSON); err != nil {
			_ = image.Close()
			return err
		}
		encoder := base64.NewEncoder(base64.StdEncoding, w)
		_, copyErr := io.Copy(encoder, image)
		encodeErr := encoder.Close()
		closeErr := image.Close()
		if copyErr != nil {
			return copyErr
		}
		if encodeErr != nil {
			return encodeErr
		}
		if closeErr != nil {
			return closeErr
		}
		if _, err := io.WriteString(w, `"}}`); err != nil {
			return err
		}
	}
	_, err = io.WriteString(w, "]}}\n")
	return err
}

// buildClaudeStreamInput materializes one stream-json line as a private file so
// large images do not have to be held in memory. The caller owns the returned
// file and the materializer cleanup removes its directory after the run.
func buildClaudeStreamInput(dir, prompt string, attachments []materializedAttachment) (*os.File, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("attachment directory is missing")
	}
	file, err := os.OpenFile(filepath.Join(dir, "stdin.jsonl"), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	fail := func() (*os.File, error) {
		_ = file.Close()
		_ = os.Remove(file.Name())
		return nil, errors.New("could not prepare the Claude attachment input")
	}
	if err := writeClaudeStreamMessage(file, prompt, attachments); err != nil {
		return fail()
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return fail()
	}
	return file, nil
}

func (r *Runtime) runClaudeResume(ctx context.Context, commandID string, session *ParsedSession, prompt string, descriptors []attachmentDescriptor) (codexRunResult, error) {
	if strings.TrimSpace(prompt) == "" {
		return codexRunResult{}, &commandError{Code: "invalid_payload", Err: errors.New("message text is empty")}
	}
	hasAttachments := len(descriptors) > 0
	if hasAttachments {
		if !r.claudeAttachmentsAvailable() || r.attachments == nil {
			return codexRunResult{}, &commandError{Code: "unsupported_capability", Err: errors.New("Claude attachments are not available on this host")}
		}
		if err := validateClaudeAttachmentDescriptors(descriptors, r.claudeAttachmentTotalLimit()); err != nil {
			return codexRunResult{}, err
		}
	}
	if !r.claudeControlAvailable() {
		return codexRunResult{}, &commandError{Code: "unsupported_capability", Err: errors.New("Claude CLI control is unavailable on this host")}
	}
	if r.claudeApprovalAvailable() {
		return r.runClaudeApprovalResume(ctx, commandID, session, prompt, descriptors)
	}
	if strings.TrimSpace(session.NativeSessionID) == "" {
		return codexRunResult{}, &commandError{Code: "session_not_found", Err: errors.New("Claude native session id is missing")}
	}
	if session.Cwd != "" {
		if err := r.validateWorkspacePath(session.Cwd); err != nil {
			return codexRunResult{}, &commandError{Code: "invalid_workspace", Err: err}
		}
	}
	binary, err := exec.LookPath("claude")
	if err != nil {
		return codexRunResult{}, &commandError{Code: "claude_unavailable", Err: errors.New("claude CLI is not installed or not in PATH")}
	}
	// No wall-clock cap on an agent turn: explicit Stop still cancels runCtx.
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	run := &activeRun{cancel: cancel}
	r.mu.Lock()
	if existing := r.running[session.SessionID]; existing != nil {
		r.mu.Unlock()
		return codexRunResult{}, &commandError{Code: "session_busy", Err: errors.New("this session already has an active Claude run")}
	}
	beforeItems := sessionItemIDs(r.scan.ByID[session.SessionID])
	r.running[session.SessionID] = run
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		if r.running[session.SessionID] == run {
			delete(r.running, session.SessionID)
		}
		r.mu.Unlock()
	}()

	model := strings.TrimSpace(session.Model)
	if model == "" {
		model = claudeDefaultModel()
	}
	var stdin *os.File
	if hasAttachments {
		materialized, cleanup, err := r.attachments.Materialize(ctx, commandID, descriptors)
		if err != nil {
			return codexRunResult{}, err
		}
		defer cleanup()
		if len(materialized) == 0 {
			return codexRunResult{}, attachmentCommandError("asset_download_failed", "no Claude image attachment was materialized")
		}
		stdin, err = buildClaudeStreamInput(filepath.Dir(materialized[0].Path), prompt, materialized)
		if err != nil {
			return codexRunResult{}, attachmentCommandError("asset_download_failed", "could not prepare the Claude image input")
		}
		defer stdin.Close()
	}
	var args []string
	partial := r.claudePartialMessages()
	if hasAttachments {
		args = buildClaudeResumeStreamArgs(session.NativeSessionID, model, session.ReasoningEffort, session.PermissionMode, partial)
	} else {
		args = buildClaudeResumeArgs(session.NativeSessionID, prompt, model, session.ReasoningEffort, session.PermissionMode, partial)
	}
	cmd := exec.CommandContext(runCtx, binary, args...)
	cmd.Env = claudeEnv(r.cfg.ClaudeHome)
	cmd.Dir = session.Cwd
	if stdin != nil {
		cmd.Stdin = stdin
	}
	cmd.Cancel = func() error {
		// The npm shim starts the real CLI as a child; killing only cmd.exe
		// would leave generation running. Terminate the tree so stop works.
		terminateProcessTree(cmd, claudeProbeKillGrace)
		return nil
	}
	cmd.WaitDelay = 5 * time.Second
	parser, stderrText, err := r.runClaudeStreamingCommand(cmd, session.SessionID, true)
	nativeID, lastMessage, isError, errorMessage := parser.NativeSessionID, parser.LastMessage, parser.IsError, parser.ErrorMessage
	result := codexRunResult{
		NativeSessionID: session.NativeSessionID, SessionID: session.SessionID,
		LastMessage: lastMessage, Runtime: "claude_cli",
	}
	if nativeID != "" {
		result.NativeSessionID = nativeID
	}
	if cmd.ProcessState != nil {
		result.ExitCode = cmd.ProcessState.ExitCode()
	}
	r.mu.Lock()
	interrupted := run.interrupted
	r.mu.Unlock()
	if interrupted {
		result.Status = "interrupted"
		return result, nil
	}
	if err != nil {
		if runCtx.Err() != nil {
			return result, fmt.Errorf("claude exec interrupted: %w", runCtx.Err())
		}
		return result, fmt.Errorf("claude exec failed: %w: %s", err, truncateUTF8(strings.TrimSpace(stderrText), 2*1024))
	}
	if isError {
		if errorMessage == "" {
			errorMessage = "Claude reported an error"
		}
		return result, fmt.Errorf("claude reported an error: %s", truncateUTF8(errorMessage, 2*1024))
	}
	if scan, scanErr := r.scanAll(ctx); scanErr == nil {
		result.UserMessageItemID = findNewUserMessageItemID(scan.ByID[session.SessionID], beforeItems, prompt)
	}
	return result, nil
}

// runClaudeStreamingCommand starts one Claude CLI turn and consumes its
// stream-json stdout line by line. When publish is set, partial assistant text
// is emitted as a progressive timeline item; the assistant event records the
// uuid mapping the scanner will use.
func (r *Runtime) runClaudeStreamingCommand(cmd *exec.Cmd, sessionID string, publish bool) (*claudeStreamParser, string, error) {
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, "", err
	}
	stderr := &bytes.Buffer{}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return nil, stderr.String(), err
	}
	parser := &claudeStreamParser{}
	if publish && sessionID != "" {
		var throttleMu sync.Mutex
		var lastEmit time.Time
		parser.OnDelta = func(messageID, text string) {
			throttleMu.Lock()
			if time.Since(lastEmit) < 80*time.Millisecond {
				throttleMu.Unlock()
				return
			}
			lastEmit = time.Now()
			throttleMu.Unlock()
			r.publishStreamingAssistant(sessionID, "claude_msg_"+messageID, text)
		}
		parser.OnAssistant = func(_, messageID, text string) {
			if messageID == "" {
				return
			}
			r.publishStreamingAssistant(sessionID, "claude_msg_"+messageID, text)
		}
	}
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 8<<20)
	for scanner.Scan() {
		parser.ConsumeLine(scanner.Bytes())
	}
	scanErr := scanner.Err()
	waitErr := cmd.Wait()
	if scanErr != nil && waitErr == nil {
		waitErr = scanErr
	}
	return parser, stderr.String(), waitErr
}

func (r *Runtime) runClaudeCreate(ctx context.Context, commandID, cwd, prompt, model, reasoningEffort, permissionMode string, descriptors []attachmentDescriptor) (codexRunResult, error) {
	if strings.TrimSpace(cwd) == "" {
		return codexRunResult{}, &commandError{Code: "invalid_workspace", Err: errors.New("cwd is required")}
	}
	if strings.TrimSpace(prompt) == "" {
		return codexRunResult{}, &commandError{Code: "invalid_payload", Err: errors.New("initial message is required for a new Claude session")}
	}
	hasAttachments := len(descriptors) > 0
	if hasAttachments {
		if !r.claudeAttachmentsAvailable() || r.attachments == nil {
			return codexRunResult{}, &commandError{Code: "unsupported_capability", Err: errors.New("Claude attachments are not available on this host")}
		}
		if err := validateClaudeAttachmentDescriptors(descriptors, r.claudeAttachmentTotalLimit()); err != nil {
			return codexRunResult{}, err
		}
	}
	if strings.TrimSpace(model) == "" {
		model = claudeDefaultModel()
	}
	if err := validateClaudeSelection(model, reasoningEffort, permissionMode); err != nil {
		return codexRunResult{}, err
	}
	if !r.claudeControlAvailable() {
		return codexRunResult{}, &commandError{Code: "unsupported_capability", Err: errors.New("Claude CLI control is unavailable on this host")}
	}
	if r.claudeApprovalAvailable() {
		return r.runClaudeApprovalCreate(ctx, commandID, cwd, prompt, model, reasoningEffort, permissionMode, descriptors)
	}
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return codexRunResult{}, &commandError{Code: "invalid_workspace", Err: err}
	}
	if err := r.validateWorkspacePath(abs); err != nil {
		return codexRunResult{}, &commandError{Code: "invalid_workspace", Err: err}
	}
	binary, err := exec.LookPath("claude")
	if err != nil {
		return codexRunResult{}, &commandError{Code: "claude_unavailable", Err: errors.New("claude CLI is not installed or not in PATH")}
	}
	requestedID := uuid.Must(uuid.NewV7()).String()
	includeSessionID := r.claudeSessionIDSupported()
	// No wall-clock cap on an agent turn: explicit Stop still cancels runCtx.
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var stdin *os.File
	if hasAttachments {
		materialized, cleanup, err := r.attachments.Materialize(ctx, commandID, descriptors)
		if err != nil {
			return codexRunResult{}, err
		}
		defer cleanup()
		if len(materialized) == 0 {
			return codexRunResult{}, attachmentCommandError("asset_download_failed", "no Claude image attachment was materialized")
		}
		stdin, err = buildClaudeStreamInput(filepath.Dir(materialized[0].Path), prompt, materialized)
		if err != nil {
			return codexRunResult{}, attachmentCommandError("asset_download_failed", "could not prepare the Claude image input")
		}
		defer stdin.Close()
	}
	var args []string
	if hasAttachments {
		args = buildClaudeCreateStreamArgs(requestedID, model, reasoningEffort, permissionMode, includeSessionID)
	} else {
		args = buildClaudeCreateArgs(prompt, requestedID, model, reasoningEffort, permissionMode, includeSessionID)
	}
	cmd := exec.CommandContext(runCtx, binary, args...)
	cmd.Env = claudeEnv(r.cfg.ClaudeHome)
	cmd.Dir = abs
	if stdin != nil {
		cmd.Stdin = stdin
	}
	cmd.Cancel = func() error {
		// The npm shim starts the real CLI as a child; killing only cmd.exe
		// would leave generation running. Terminate the tree so stop works.
		terminateProcessTree(cmd, claudeProbeKillGrace)
		return nil
	}
	cmd.WaitDelay = 5 * time.Second
	parser, stderrText, err := r.runClaudeStreamingCommand(cmd, "", false)
	nativeID, lastMessage, isError, errorMessage := parser.NativeSessionID, parser.LastMessage, parser.IsError, parser.ErrorMessage
	if nativeID == "" && includeSessionID {
		nativeID = requestedID
	}
	result := codexRunResult{
		NativeSessionID: nativeID, LastMessage: lastMessage, Status: "created", Runtime: "claude_cli",
	}
	if cmd.ProcessState != nil {
		result.ExitCode = cmd.ProcessState.ExitCode()
	}
	if nativeID != "" {
		result.SessionID = SessionID(r.state.DeviceID, HarnessID(r.state.DeviceID, "claude", claudeSessionRoot(r.cfg.ClaudeHome)), nativeID)
	}
	if err != nil {
		if runCtx.Err() != nil {
			return result, fmt.Errorf("claude create interrupted: %w", runCtx.Err())
		}
		return result, fmt.Errorf("claude create failed: %w: %s", err, truncateUTF8(strings.TrimSpace(stderrText), 2*1024))
	}
	if isError {
		if errorMessage == "" {
			errorMessage = "Claude reported an error"
		}
		return result, fmt.Errorf("claude reported an error: %s", truncateUTF8(errorMessage, 2*1024))
	}
	if nativeID == "" {
		return result, &commandError{Code: "session_id_missing", Err: errors.New("Claude did not report a native session id")}
	}
	r.rememberClaudeControl(nativeID, model, reasoningEffort, permissionMode)
	return result, nil
}
