package internal

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	// claudeControlInitializeTimeout bounds the control-protocol handshake. A
	// CLI that does not answer initialize cannot forward permission prompts, so
	// the turn fails instead of silently auto-denying tools.
	claudeControlInitializeTimeout = 10 * time.Second
	// claudeApprovalProbeTimeout bounds the real can_use_tool probe.
	claudeApprovalProbeTimeout = 25 * time.Second
	// claudeProbeWaitDelay bounds how long Wait blocks after the probe context
	// ends. The Claude npm shim starts a real CLI child, so killing only the
	// shim can leave that child holding the stdout pipe forever.
	claudeProbeWaitDelay = 5 * time.Second
	// claudeProbeKillGrace is the graceful → forced window for the probe tree.
	claudeProbeKillGrace = 2 * time.Second
	// claudePermissionOptionAllow and claudePermissionOptionDeny are the two
	// one-shot choices every Claude permission Notice offers.
	claudePermissionOptionAllow = "allow"
	claudePermissionOptionDeny  = "deny"
)

// claudeControlRequest is the envelope Claude Code writes to stdout when it
// needs its SDK host to decide something. Only can_use_tool is handled;
// unknown subtypes are answered with a control error so the CLI never hangs.
type claudeControlRequest struct {
	Type      string `json:"type"`
	RequestID string `json:"request_id"`
	Request   struct {
		Subtype               string          `json:"subtype"`
		ToolName              string          `json:"tool_name"`
		DisplayName           string          `json:"display_name"`
		Description           string          `json:"description"`
		DecisionReasonType    string          `json:"decision_reason_type"`
		ToolUseID             string          `json:"tool_use_id"`
		Input                 json.RawMessage `json:"input"`
		PermissionSuggestions json.RawMessage `json:"permission_suggestions"`
	} `json:"request"`
}

type claudeControlResponse struct {
	Type     string `json:"type"`
	Response struct {
		Subtype   string          `json:"subtype"`
		RequestID string          `json:"request_id"`
		Response  json.RawMessage `json:"response,omitempty"`
		Error     string          `json:"error,omitempty"`
	} `json:"response"`
}

// claudeControlWriter serializes writes to the CLI stdin. The reader goroutine
// (control errors), the initialize waiter and a user notice response may all
// write concurrently.
type claudeControlWriter struct {
	mu     sync.Mutex
	w      *bufio.Writer
	closer io.Closer
	closed bool
	err    error
}

func newClaudeControlWriter(w io.Writer) *claudeControlWriter {
	writer := &claudeControlWriter{w: bufio.NewWriterSize(w, 32*1024)}
	if closer, ok := w.(io.Closer); ok {
		writer.closer = closer
	}
	return writer
}

// writeJSON writes one newline-delimited JSON frame.
func (w *claudeControlWriter) writeJSON(value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return w.writeRaw(append(data, '\n'))
}

func (w *claudeControlWriter) writeRaw(data []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return errors.New("claude control channel is closed")
	}
	if w.err != nil {
		return w.err
	}
	if _, err := w.w.Write(data); err != nil {
		w.err = err
		return err
	}
	if err := w.w.Flush(); err != nil {
		w.err = err
		return err
	}
	return nil
}

// writeStreamMessage writes one stream-json user frame under the same lock so
// it cannot interleave with a control response.
func (w *claudeControlWriter) writeStreamMessage(prompt string, attachments []materializedAttachment) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return errors.New("claude control channel is closed")
	}
	if w.err != nil {
		return w.err
	}
	if err := writeClaudeStreamMessage(w.w, prompt, attachments); err != nil {
		w.err = err
		return err
	}
	if err := w.w.Flush(); err != nil {
		w.err = err
		return err
	}
	return nil
}

func (w *claudeControlWriter) close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	w.closed = true
	_ = w.w.Flush()
	if w.closer != nil {
		// EOF on stdin is what ends a print-mode turn after its result frame.
		_ = w.closer.Close()
	}
}

func (w *claudeControlWriter) sendControlResponse(requestID string, payload any) error {
	return w.writeJSON(map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "success",
			"request_id": requestID,
			"response":   payload,
		},
	})
}

func (w *claudeControlWriter) sendControlError(requestID, message string) error {
	return w.writeJSON(map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "error",
			"request_id": requestID,
			"error":      message,
		},
	})
}

// claudeApprovalRun is the state of one approval-capable Claude turn.
type claudeApprovalRun struct {
	runtime   *Runtime
	sessionID string
	writer    *claudeControlWriter
	run       *activeRun

	mu              sync.Mutex
	noticesByReq    map[string]string
	initializeReady chan struct{}
	initializeErr   error
	initializeOnce  sync.Once
}

func newClaudeApprovalRun(r *Runtime, sessionID string, writer *claudeControlWriter, run *activeRun) *claudeApprovalRun {
	return &claudeApprovalRun{
		runtime: r, sessionID: sessionID, writer: writer, run: run,
		noticesByReq:    map[string]string{},
		initializeReady: make(chan struct{}),
	}
}

type claudeApprovalOutcome struct {
	nativeSessionID string
	lastMessage     string
	isError         bool
	errorMessage    string
	exitCode        int
	stderr          string
}

// runClaudeApprovalTurn starts a Claude process that forwards permission
// prompts over the control protocol, drives one user turn, surfaces every
// can_use_tool request as a Notice and writes the validated answer back.
func (r *Runtime) runClaudeApprovalTurn(ctx context.Context, spec claudeApprovalSpec) (claudeApprovalOutcome, error) {
	cmd := exec.CommandContext(ctx, spec.binary, spec.args...)
	cmd.Env = claudeEnv(r.cfg.ClaudeHome)
	cmd.Dir = spec.cwd

	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return claudeApprovalOutcome{}, err
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		return claudeApprovalOutcome{}, err
	}
	cmd.Stdin = stdinR
	cmd.Stdout = stdoutW
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.Cancel = func() error {
		// The npm shim starts the real CLI as a child; an interrupt that only
		// reaches cmd.exe would leave the model turn running. Terminate the
		// whole tree so stop actually stops generation.
		terminateProcessTree(cmd, claudeProbeKillGrace)
		return nil
	}
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		return claudeApprovalOutcome{}, err
	}
	// The child owns the other ends; keeping ours open would prevent EOF on
	// stdout and make a finished CLI look hung.
	_ = stdinR.Close()
	_ = stdoutW.Close()
	defer stdoutR.Close()
	writer := newClaudeControlWriter(stdinW)
	approval := newClaudeApprovalRun(r, spec.sessionID, writer, spec.run)
	defer func() {
		writer.close()
		r.notices.CancelSession(spec.sessionID, "the Claude turn ended before the permission request was answered")
		_ = stdinW.Close()
	}()

	output := &claudeTurnOutput{}
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		approval.readLoop(stdoutR, output)
	}()

	initID := "waystation-init-" + uuid.Must(uuid.NewV7()).String()
	if err := writer.writeJSON(map[string]any{
		"type": "control_request", "request_id": initID,
		"request": map[string]any{"subtype": "initialize"},
	}); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return claudeApprovalOutcome{}, fmt.Errorf("claude control initialize: %w", err)
	}
	select {
	case <-approval.initializeReady:
		if approval.initializeErr != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			return claudeApprovalOutcome{}, approval.initializeErr
		}
	case <-time.After(claudeControlInitializeTimeout):
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return claudeApprovalOutcome{}, errors.New("claude did not answer the control initialize request; permission prompts cannot be forwarded")
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return claudeApprovalOutcome{}, ctx.Err()
	}

	if err := writer.writeStreamMessage(spec.prompt, spec.attachments); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return claudeApprovalOutcome{}, fmt.Errorf("claude prompt write: %w", err)
	}

	waitErr := cmd.Wait()
	<-readDone
	outcome := claudeApprovalOutcome{stderr: strings.TrimSpace(stderr.String())}
	if cmd.ProcessState != nil {
		outcome.exitCode = cmd.ProcessState.ExitCode()
	}
	outcome.nativeSessionID, outcome.lastMessage, outcome.isError, outcome.errorMessage = parseClaudeStreamOutput(output.String())
	return outcome, waitErr
}

type claudeTurnOutput struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (o *claudeTurnOutput) add(line string) {
	o.mu.Lock()
	o.buf.WriteString(line)
	o.buf.WriteByte('\n')
	o.mu.Unlock()
}

func (o *claudeTurnOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.String()
}

// readLoop decodes every stdout line. Control frames drive the approval
// protocol; ordinary stream-json events are retained for the legacy parser.
func (a *claudeApprovalRun) readLoop(stdout io.Reader, output *claudeTurnOutput) {
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	var sawResult bool
	for scanner.Scan() {
		line := scanner.Text()
		if strings.TrimSpace(line) == "" {
			continue
		}
		var envelope struct {
			Type      string          `json:"type"`
			RequestID string          `json:"request_id"`
			Response  json.RawMessage `json:"response"`
		}
		if json.Unmarshal([]byte(line), &envelope) != nil {
			output.add(line)
			continue
		}
		switch envelope.Type {
		case "control_request":
			a.handleControlRequest(line)
		case "control_response":
			a.handleControlResponse(envelope.RequestID, envelope.Response)
		case "result":
			sawResult = true
			output.add(line)
			// A print-mode CLI waits for stdin EOF after its result frame.
			// Closing here is required; waiting for process exit deadlocks.
			a.writer.close()
		default:
			output.add(line)
		}
	}
	_ = sawResult
	a.finishInitializeIfPending(errors.New("claude exited before answering control initialize"))
	a.writer.close()
}

func (a *claudeApprovalRun) finishInitializeIfPending(err error) {
	a.initializeOnce.Do(func() {
		a.initializeErr = err
		close(a.initializeReady)
	})
}

func (a *claudeApprovalRun) handleControlResponse(requestID string, raw json.RawMessage) {
	var response struct {
		Subtype string          `json:"subtype"`
		Error   string          `json:"error"`
		Payload json.RawMessage `json:"response"`
	}
	_ = json.Unmarshal(raw, &response)
	if response.Subtype == "error" {
		a.finishInitializeIfPending(fmt.Errorf("claude control initialize failed: %s", response.Error))
		return
	}
	a.finishInitializeIfPending(nil)
}

func (a *claudeApprovalRun) handleControlRequest(line string) {
	var request claudeControlRequest
	if err := json.Unmarshal([]byte(line), &request); err != nil || request.RequestID == "" {
		a.runtime.logger.Warn("claude control request is malformed")
		return
	}
	switch request.Request.Subtype {
	case "can_use_tool":
		a.openPermissionNotice(request)
	case "control_cancel_request", "interrupt":
		// Cancellation arrives as a separate control_request in some builds;
		// the request id to withdraw is carried in the request payload.
		var cancel struct {
			Request struct {
				RequestID string `json:"request_id"`
			} `json:"request"`
		}
		_ = json.Unmarshal([]byte(line), &cancel)
		if cancel.Request.RequestID != "" {
			a.cancelPermission(cancel.Request.RequestID)
		}
	default:
		// The CLI blocks until a control request is answered. An error-shaped
		// response lets it continue for subtypes the Connector does not serve.
		if err := a.writer.sendControlError(request.RequestID, "this control request is not supported by the Waystation Connector"); err != nil {
			a.runtime.logger.Debug("claude control error response failed", "subtype", request.Request.Subtype, "error", err)
		}
	}
}

func (a *claudeApprovalRun) cancelPermission(requestID string) {
	a.mu.Lock()
	noticeID := a.noticesByReq[requestID]
	a.mu.Unlock()
	if strings.TrimSpace(noticeID) != "" {
		a.runtime.notices.Cancel(noticeID, "Claude withdrew the permission request")
	}
}

func (a *claudeApprovalRun) openPermissionNotice(request claudeControlRequest) {
	kind, title, body, details := claudeNoticeContent(request)
	requestID := request.RequestID
	open := NoticeOpen{
		SessionID: a.sessionID,
		Kind:      kind,
		Title:     title,
		Body:      body,
		Options: []NoticeOption{
			{ID: claudePermissionOptionAllow, Label: "Allow once", Style: "primary"},
			{ID: claudePermissionOptionDeny, Label: "Deny", Style: "danger"},
		},
		Details:   details,
		TTL:       NoNoticeTTL,
		DedupeKey: "claude|" + requestID,
		Respond: func(_ context.Context, decision NoticeDecision) error {
			payload := map[string]any{}
			switch {
			case decision.Cancelled || decision.TimedOut:
				payload["behavior"] = "deny"
				payload["message"] = "The permission request is no longer being answered."
			case decision.OptionID == claudePermissionOptionAllow:
				payload["behavior"] = "allow"
				if updated, ok := claudeUpdatedInput(decision.ResponseJSON); ok {
					payload["updatedInput"] = updated
				}
			default:
				payload["behavior"] = "deny"
				payload["message"] = "The user denied this action."
			}
			if err := a.writer.sendControlResponse(requestID, payload); err != nil {
				return fmt.Errorf("could not deliver the permission answer to Claude: %w", err)
			}
			return nil
		},
	}
	snapshot, err := a.runtime.notices.Open(open)
	if err != nil {
		a.runtime.logger.Error("could not open Claude permission notice; denying the tool", "error", err, "tool", request.Request.ToolName)
		_ = a.writer.sendControlResponse(requestID, map[string]any{
			"behavior": "deny",
			"message":  "The Connector could not publish this permission request.",
		})
		return
	}
	a.mu.Lock()
	a.noticesByReq[requestID] = snapshot.NoticeID
	a.mu.Unlock()
}

// claudeUpdatedInput accepts an optional responseJson of the shape
// {"updatedInput": {...}} so a client can amend the tool input. Anything else
// is ignored and the CLI keeps the model's original input.
func claudeUpdatedInput(raw string) (json.RawMessage, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, false
	}
	var value struct {
		UpdatedInput json.RawMessage `json:"updatedInput"`
	}
	if json.Unmarshal([]byte(raw), &value) != nil || len(value.UpdatedInput) == 0 {
		return nil, false
	}
	var object map[string]any
	if json.Unmarshal(value.UpdatedInput, &object) != nil || object == nil {
		return nil, false
	}
	return value.UpdatedInput, true
}

// claudeNoticeContent maps a can_use_tool request to the provider-neutral
// Notice contract. The UI only renders kind/title/body/options; it never sees
// a Claude-specific branch.
func claudeNoticeContent(request claudeControlRequest) (kind, title, body string, details map[string]any) {
	input := request.Request.Input
	details = map[string]any{
		"toolName":  request.Request.ToolName,
		"toolUseId": request.Request.ToolUseID,
		"requestId": request.RequestID,
	}
	if request.Request.DisplayName != "" {
		details["displayName"] = request.Request.DisplayName
	}
	if request.Request.Description != "" {
		details["description"] = request.Request.Description
	}
	if request.Request.DecisionReasonType != "" {
		details["decisionReasonType"] = request.Request.DecisionReasonType
	}
	if len(request.Request.PermissionSuggestions) > 0 && string(request.Request.PermissionSuggestions) != "null" {
		details["permissionSuggestions"] = request.Request.PermissionSuggestions
	}
	if len(input) > 0 {
		details["input"] = input
	}
	tool := request.Request.ToolName
	switch tool {
	case "Bash", "BashOutput", "KillBash":
		kind = NoticeKindCommandApproval
		title = "Run command?"
		body = claudeToolInputString(input, "command")
	case "Edit", "Write", "NotebookEdit", "MultiEdit":
		kind = NoticeKindFileChangeApproval
		title = "Modify files?"
		body = claudeToolInputString(input, "file_path")
		if body == "" {
			body = claudeToolInputString(input, "notebook_path")
		}
	default:
		kind = NoticeKindPermissions
		title = "Allow tool?"
		body = request.Request.Description
		if body == "" {
			body = tool
		}
	}
	if body == "" && request.Request.Description != "" {
		body = request.Request.Description
	}
	return kind, title, truncateUTF8(body, 4*1024), details
}

func claudeToolInputString(raw json.RawMessage, field string) string {
	if len(raw) == 0 {
		return ""
	}
	var value map[string]json.RawMessage
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	item, ok := value[field]
	if !ok {
		return ""
	}
	var text string
	if json.Unmarshal(item, &text) == nil {
		return text
	}
	return ""
}

// claudeApprovalSpec is the process input for one approval-capable turn.
type claudeApprovalSpec struct {
	binary      string
	args        []string
	cwd         string
	prompt      string
	attachments []materializedAttachment
	sessionID   string
	run         *activeRun
}

// claudeApprovalAvailable follows the advertised descriptor instead of the
// probe directly, so a command can never use a path the catalog does not
// advertise.
func (r *Runtime) claudeApprovalAvailable() bool {
	r.mu.Lock()
	sticky := r.claudeSupportsApproval
	observed := r.claudeProbeObserved
	advertised := harnessHasCapability(harnessByKind(r.scan, "claude"), "approve")
	r.mu.Unlock()
	// The advertised capability and the behavior decision both derive from the
	// same cached probe. The descriptor is only a fallback for snapshots that
	// replace r.scan between the probe and the first send.
	if advertised && !sticky {
		if observed {
			slog.Warn("claude advertise/probe disagreement: a scan advertised approve but its probe did not support it")
		} else {
			// Tests and fixtures may fabricate a descriptor without running the
			// probe; that is not a product inconsistency.
			slog.Debug("claude descriptor advertises approve from a fixture without a probe result")
		}
	}
	if sticky && !advertised {
		slog.Debug("claude approval uses the probe result while the current scan does not advertise approve")
	}
	return sticky || advertised
}

// claudeApprovalArgs adds the hidden stdio permission bridge. The public
// --permission-prompts host flag alone is not enough for print mode: the SDK
// passes --permission-prompt-tool=stdio so can_use_tool reaches its host.
func claudeApprovalArgs(args []string, permissionMode string) []string {
	if strings.TrimSpace(permissionMode) == "" {
		args = append(args, "--permission-mode", "manual")
	}
	args = append(args, "--permission-prompts", "host", "--permission-prompt-tool=stdio")
	return args
}

// configureClaudeProbeCommand makes a capability probe's whole process tree
// die when the probe context ends. `claude` resolves through the npm .cmd shim
// on Windows, so the direct child is cmd.exe while the real CLI is a
// grandchild. Killing only cmd.exe leaves claude.exe holding the stdout pipe
// and cmd.Wait blocks forever; taskkill /T plus WaitDelay bounds both.
func configureClaudeProbeCommand(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.WaitDelay = claudeProbeWaitDelay
	cmd.Cancel = func() error {
		terminateProcessTree(cmd, claudeProbeKillGrace)
		return nil
	}
}

// finishClaudeProbeCommand closes the probe's stdin, reaps the whole tree and
// waits for the direct child. It is safe to call after the probe context has
// already cancelled the command.
func finishClaudeProbeCommand(cmd *exec.Cmd, stdin io.Closer) {
	if stdin != nil {
		_ = stdin.Close()
	}
	terminateProcessTree(cmd, claudeProbeKillGrace)
	_ = cmd.Wait()
}

// probeClaudeApproval drives the installed CLI against a loopback mock model
// until it emits a real can_use_tool control request. A helper/flag match alone
// is never enough to advertise the approve capability.
func probeClaudeApproval(ctx context.Context, binary string) bool {
	ok, _ := probeClaudeApprovalReason(ctx, binary)
	return ok
}

// probeClaudeApprovalReason is the diagnosable form used at startup: it
// reports why the probe failed instead of silently leaving approve off.
func probeClaudeApprovalReason(ctx context.Context, binary string) (bool, string) {
	probeCtx, cancel := context.WithTimeout(ctx, claudeApprovalProbeTimeout)
	defer cancel()
	dir, err := os.MkdirTemp("", "waystation-claude-approval-")
	if err != nil {
		return false, "could not create the probe directory: " + err.Error()
	}
	defer os.RemoveAll(dir)
	tempDir := filepath.Join(dir, "tmp")
	if err := os.Mkdir(tempDir, 0o700); err != nil {
		return false, "could not create the probe temp directory: " + err.Error()
	}
	configDir := filepath.Join(dir, "config")
	if err := os.Mkdir(configDir, 0o700); err != nil {
		return false, "could not create the probe config directory: " + err.Error()
	}
	captured := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, claudeProbeMaxRequestBytes))
		// A multi-operation Bash command is not auto-approved by the CLI, so
		// it exercises the same ask path as a user command that needs consent.
		body := `{"id":"msg_waystation_approval_probe","type":"message","role":"assistant","model":"probe","content":[{"type":"tool_use","id":"toolu_waystation_probe","name":"Bash","input":{"command":"rm -f waystation-probe-file && echo WAYSTATION_APPROVAL_PROBE"}}],"stop_reason":"tool_use","stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1}}`
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, body)
		select {
		case captured <- struct{}{}:
		default:
		}
	}))
	defer server.Close()
	cmd := exec.CommandContext(probeCtx, binary,
		"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--permission-mode", "manual", "--permission-prompts", "host", "--permission-prompt-tool=stdio")
	cmd.Env = claudeProbeEnv(server.URL, configDir, tempDir)
	cmd.Dir = dir
	configureClaudeProbeCommand(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return false, "could not open Claude stdin: " + err.Error()
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return false, "could not open Claude stdout: " + err.Error()
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return false, "could not start Claude: " + err.Error()
	}
	defer finishClaudeProbeCommand(cmd, stdin)
	writer := newClaudeControlWriter(stdin)
	if err := writer.writeJSON(map[string]any{
		"type": "control_request", "request_id": "waystation-probe-init",
		"request": map[string]any{"subtype": "initialize"},
	}); err != nil {
		return false, "could not write the control initialize request: " + err.Error()
	}
	if err := writer.writeStreamMessage("Waystation permission capability probe.", nil); err != nil {
		return false, "could not write the probe prompt: " + err.Error()
	}
	lines := make(chan string, 16)
	go func() {
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for scanner.Scan() {
			select {
			case lines <- scanner.Text():
			case <-probeCtx.Done():
				return
			}
		}
		close(lines)
	}()
	for {
		select {
		case line, ok := <-lines:
			if !ok {
				return false, "Claude exited before emitting can_use_tool"
			}
			var envelope claudeControlRequest
			if json.Unmarshal([]byte(line), &envelope) != nil || envelope.Type != "control_request" {
				continue
			}
			if envelope.Request.Subtype != "can_use_tool" {
				_ = writer.sendControlError(envelope.RequestID, "probe")
				continue
			}
			_ = writer.sendControlResponse(envelope.RequestID, map[string]any{
				"behavior": "deny", "message": "Waystation capability probe",
			})
			return true, "observed a real can_use_tool request"
		case <-probeCtx.Done():
			if errors.Is(probeCtx.Err(), context.DeadlineExceeded) {
				return false, "timed out waiting for can_use_tool"
			}
			return false, "probe context ended: " + probeCtx.Err().Error()
		}
	}
}

// runClaudeApprovalResume is the approval-capable equivalent of
// runClaudeResume. It keeps stdin open for control responses and never repeats
// the prompt on argv.
func (r *Runtime) runClaudeApprovalResume(ctx context.Context, commandID string, session *ParsedSession, prompt string, descriptors []attachmentDescriptor) (codexRunResult, error) {
	if strings.TrimSpace(prompt) == "" {
		return codexRunResult{}, &commandError{Code: "invalid_payload", Err: errors.New("message text is empty")}
	}
	if strings.TrimSpace(session.NativeSessionID) == "" {
		return codexRunResult{}, &commandError{Code: "session_not_found", Err: errors.New("Claude native session id is missing")}
	}
	if session.Cwd != "" {
		if err := r.validateWorkspacePath(session.Cwd); err != nil {
			return codexRunResult{}, &commandError{Code: "invalid_workspace", Err: err}
		}
	}
	if !r.claudeControlAvailable() {
		return codexRunResult{}, &commandError{Code: "unsupported_capability", Err: errors.New("Claude CLI control is unavailable on this host")}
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
	materialized, cleanup, err := r.materializeClaudeAttachments(ctx, commandID, descriptors)
	if err != nil {
		return codexRunResult{}, err
	}
	defer cleanup()

	args := []string{"-p", "--resume", session.NativeSessionID, "--input-format", "stream-json", "--output-format", "stream-json", "--verbose"}
	args = appendClaudeSelectionArgs(args, model, session.ReasoningEffort, session.PermissionMode)
	args = claudeApprovalArgs(args, session.PermissionMode)
	outcome, waitErr := r.runClaudeApprovalTurn(runCtx, claudeApprovalSpec{
		binary: binary, args: args, cwd: session.Cwd, prompt: prompt,
		attachments: materialized, sessionID: session.SessionID, run: run,
	})
	result := codexRunResult{
		NativeSessionID: session.NativeSessionID, SessionID: session.SessionID,
		LastMessage: outcome.lastMessage, Runtime: "claude_cli", ExitCode: outcome.exitCode,
	}
	if outcome.nativeSessionID != "" {
		result.NativeSessionID = outcome.nativeSessionID
	}
	r.mu.Lock()
	interrupted := run.interrupted
	r.mu.Unlock()
	if interrupted {
		result.Status = "interrupted"
		return result, nil
	}
	if waitErr != nil {
		if runCtx.Err() != nil {
			return result, fmt.Errorf("claude exec interrupted: %w", runCtx.Err())
		}
		return result, fmt.Errorf("claude exec failed: %w: %s", waitErr, truncateUTF8(outcome.stderr, 2*1024))
	}
	if outcome.isError {
		message := outcome.errorMessage
		if message == "" {
			message = "Claude reported an error"
		}
		return result, fmt.Errorf("claude reported an error: %s", truncateUTF8(message, 2*1024))
	}
	if scan, scanErr := r.scanAll(ctx); scanErr == nil {
		result.UserMessageItemID = findNewUserMessageItemID(scan.ByID[session.SessionID], beforeItems, prompt)
	}
	return result, nil
}

// runClaudeApprovalCreate is the approval-capable equivalent of
// runClaudeCreate.
func (r *Runtime) runClaudeApprovalCreate(ctx context.Context, commandID, cwd, prompt, model, reasoningEffort, permissionMode string, descriptors []attachmentDescriptor) (codexRunResult, error) {
	if strings.TrimSpace(cwd) == "" {
		return codexRunResult{}, &commandError{Code: "invalid_workspace", Err: errors.New("cwd is required")}
	}
	if strings.TrimSpace(prompt) == "" {
		return codexRunResult{}, &commandError{Code: "invalid_payload", Err: errors.New("initial message is required for a new Claude session")}
	}
	if !r.claudeControlAvailable() {
		return codexRunResult{}, &commandError{Code: "unsupported_capability", Err: errors.New("Claude CLI control is unavailable on this host")}
	}
	if strings.TrimSpace(model) == "" {
		model = claudeDefaultModel()
	}
	if err := validateClaudeSelection(model, reasoningEffort, permissionMode); err != nil {
		return codexRunResult{}, err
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
	materialized, cleanup, err := r.materializeClaudeAttachments(ctx, commandID, descriptors)
	if err != nil {
		return codexRunResult{}, err
	}
	defer cleanup()
	args := []string{"-p"}
	if includeSessionID {
		args = append(args, "--session-id", requestedID)
	}
	args = append(args, "--input-format", "stream-json", "--output-format", "stream-json", "--verbose")
	args = appendClaudeSelectionArgs(args, model, reasoningEffort, permissionMode)
	args = claudeApprovalArgs(args, permissionMode)
	outcome, waitErr := r.runClaudeApprovalTurn(runCtx, claudeApprovalSpec{
		binary: binary, args: args, cwd: abs, prompt: prompt,
		attachments: materialized, sessionID: SessionID(r.state.DeviceID, HarnessID(r.state.DeviceID, "claude", claudeSessionRoot(r.cfg.ClaudeHome)), requestedID),
	})
	nativeID := outcome.nativeSessionID
	if nativeID == "" && includeSessionID {
		nativeID = requestedID
	}
	result := codexRunResult{
		NativeSessionID: nativeID, LastMessage: outcome.lastMessage, Status: "created",
		Runtime: "claude_cli", ExitCode: outcome.exitCode,
	}
	if nativeID != "" {
		result.SessionID = SessionID(r.state.DeviceID, HarnessID(r.state.DeviceID, "claude", claudeSessionRoot(r.cfg.ClaudeHome)), nativeID)
	}
	if waitErr != nil {
		if runCtx.Err() != nil {
			return result, fmt.Errorf("claude create interrupted: %w", runCtx.Err())
		}
		return result, fmt.Errorf("claude create failed: %w: %s", waitErr, truncateUTF8(outcome.stderr, 2*1024))
	}
	if outcome.isError {
		message := outcome.errorMessage
		if message == "" {
			message = "Claude reported an error"
		}
		return result, fmt.Errorf("claude reported an error: %s", truncateUTF8(message, 2*1024))
	}
	if nativeID == "" {
		return result, &commandError{Code: "session_id_missing", Err: errors.New("Claude did not report a native session id")}
	}
	r.rememberClaudeControl(nativeID, model, reasoningEffort, permissionMode)
	return result, nil
}

func (r *Runtime) materializeClaudeAttachments(ctx context.Context, commandID string, descriptors []attachmentDescriptor) ([]materializedAttachment, func(), error) {
	if len(descriptors) == 0 {
		return nil, func() {}, nil
	}
	if !r.claudeAttachmentsAvailable() || r.attachments == nil {
		return nil, nil, &commandError{Code: "unsupported_capability", Err: errors.New("Claude attachments are not available on this host")}
	}
	if err := validateClaudeAttachmentDescriptors(descriptors, r.claudeAttachmentTotalLimit()); err != nil {
		return nil, nil, err
	}
	materialized, cleanup, err := r.attachments.Materialize(ctx, commandID, descriptors)
	if err != nil {
		return nil, nil, err
	}
	if len(materialized) == 0 {
		cleanup()
		return nil, nil, attachmentCommandError("asset_download_failed", "no Claude image attachment was materialized")
	}
	return materialized, cleanup, nil
}
