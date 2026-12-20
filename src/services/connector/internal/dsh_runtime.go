package internal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func (r *Runtime) dshControlAvailable() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dshControl
}

func (r *Runtime) dshHeadlessControlAvailable() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dshHeadlessControl
}

func (r *Runtime) dshApprovalPolicySupported() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dshSupportsApprovalPolicy
}

func (r *Runtime) runDSHResume(ctx context.Context, commandID, requestID string, session *ParsedSession, prompt string, descriptors []attachmentDescriptor) (codexRunResult, error) {
	// A session owned by DSH Web must stay with that writer. If DSH Web is
	// transiently unavailable, fail closed with a retryable queue error
	// instead of falling through to the headless CLI or Desktop Bridge, either
	// of which would create a second writer on the same native session.
	if r.dshWebOwns(session.SessionID) {
		if r.dshWeb != nil && r.dshWebAvailable(ctx) {
			return r.runDSHWebResume(ctx, commandID, requestID, session, prompt, descriptors)
		}
		return codexRunResult{}, &commandError{
			Code: "session_busy",
			Err:  errors.New("DSH Web owns this session but is temporarily unavailable; the prompt was not sent to another writer and can be retried"),
		}
	}
	// An explicitly configured Desktop Bridge owns every DSH prompt. Falling
	// back to headless on a transient bridge failure would race the DSH
	// Desktop writer on the same native session, so this path fails closed.
	if r.dshBridge != nil {
		return r.runDSHBridgeResume(ctx, commandID, requestID, session, prompt, descriptors)
	}
	// With DSH Web available, use its session controller for every prompt:
	// it is the only DSH transport that can change model/effort, and it keeps
	// one writer per native session. runDSHWebResume persists Web ownership
	// before sending so a later outage fails closed instead of switching
	// transports.
	if r.dshWeb != nil && r.dshWebAvailable(ctx) {
		return r.runDSHWebResume(ctx, commandID, requestID, session, prompt, descriptors)
	}
	if len(descriptors) > 0 {
		return codexRunResult{}, &commandError{Code: "unsupported_capability", Err: errors.New("DSH attachments are not verified by this connector")}
	}
	if strings.TrimSpace(prompt) == "" {
		return codexRunResult{}, &commandError{Code: "invalid_payload", Err: errors.New("message text is empty")}
	}
	if !r.dshControlAvailable() {
		return codexRunResult{}, &commandError{Code: "unsupported_capability", Err: errors.New("DSH headless control is unavailable on this host")}
	}
	if strings.TrimSpace(session.NativeSessionID) == "" {
		return codexRunResult{}, &commandError{Code: "session_not_found", Err: errors.New("DSH native session id is missing")}
	}
	if session.Cwd != "" {
		if err := r.validateWorkspacePath(session.Cwd); err != nil {
			return codexRunResult{}, &commandError{Code: "invalid_workspace", Err: err}
		}
	}
	binary, err := exec.LookPath("dsh")
	if err != nil {
		return codexRunResult{}, &commandError{Code: "dsh_unavailable", Err: errors.New("dsh CLI is not installed or not in PATH")}
	}
	// No wall-clock cap on an agent turn: explicit Stop still cancels runCtx.
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	run := &activeRun{cancel: cancel}
	r.mu.Lock()
	if existing := r.running[session.SessionID]; existing != nil {
		r.mu.Unlock()
		return codexRunResult{}, &commandError{Code: "session_busy", Err: errors.New("this session already has an active DSH run")}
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

	args := buildDSHStdinArgs(session.NativeSessionID, session.PermissionMode, r.dshApprovalPolicySupported(), true)
	cmd := exec.CommandContext(runCtx, binary, args...)
	configureProcessTree(cmd)
	cmd.Env = dshEnv(r.cfg.DSHHome)
	cmd.Dir = session.Cwd
	cmd.Stdin = strings.NewReader(prompt)
	cmd.Cancel = func() error {
		return interruptProcessTree(cmd)
	}
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	nativeID, lastMessage, isError, errorMessage := parseDSHHeadlessOutput(stdout.String())
	result := codexRunResult{
		NativeSessionID: session.NativeSessionID, SessionID: session.SessionID,
		LastMessage: lastMessage, Runtime: "dsh_headless",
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
			return result, fmt.Errorf("dsh headless interrupted: %w", runCtx.Err())
		}
		return result, fmt.Errorf("dsh headless failed: %w: %s", err, truncateUTF8(strings.TrimSpace(stderr.String()), 2*1024))
	}
	if isError {
		if errorMessage == "" {
			errorMessage = "DSH reported an error"
		}
		return result, fmt.Errorf("dsh reported an error: %s", truncateUTF8(errorMessage, 2*1024))
	}
	if scan, scanErr := r.scanAll(ctx); scanErr == nil {
		result.UserMessageItemID = findNewUserMessageItemID(scan.ByID[session.SessionID], beforeItems, prompt)
	}
	return result, nil
}

func (r *Runtime) runDSHCreate(ctx context.Context, commandID, requestID, cwd, prompt, model, reasoningEffort, permissionMode string, descriptors []attachmentDescriptor) (codexRunResult, error) {
	if r.dshBridge != nil {
		return r.runDSHBridgeCreate(ctx, commandID, requestID, cwd, prompt, model, reasoningEffort, permissionMode, descriptors)
	}
	// Attachments are only verified on the DSH Web session controller; a
	// headless one-shot cannot carry images. The model catalog probe decides
	// whether Web is usable, so an old/new model-catalog endpoint mismatch
	// falls back to headless only when the request has no image to lose.
	needsWeb := strings.TrimSpace(model) != "" ||
		strings.TrimSpace(reasoningEffort) != "" ||
		len(descriptors) > 0 ||
		!r.dshHeadlessControlAvailable()
	if r.dshWeb != nil && needsWeb && r.dshWebAvailable(ctx) {
		return r.runDSHWebCreate(ctx, commandID, requestID, cwd, prompt, model, reasoningEffort, permissionMode, descriptors)
	}
	if len(descriptors) > 0 {
		return codexRunResult{}, &commandError{Code: "unsupported_capability", Err: errors.New("DSH attachments are not verified by this connector")}
	}
	if strings.TrimSpace(cwd) == "" {
		return codexRunResult{}, &commandError{Code: "invalid_workspace", Err: errors.New("cwd is required")}
	}
	if strings.TrimSpace(prompt) == "" {
		return codexRunResult{}, &commandError{Code: "invalid_payload", Err: errors.New("initial message is required for a new DSH session")}
	}
	if strings.TrimSpace(model) != "" || strings.TrimSpace(reasoningEffort) != "" {
		return codexRunResult{}, &commandError{Code: "unsupported_capability", Err: errors.New("DSH Web is unavailable; the headless CLI does not expose model or reasoning-effort selection")}
	}
	if err := validateDSHSelection(permissionMode); err != nil {
		return codexRunResult{}, err
	}
	if !r.dshControlAvailable() {
		return codexRunResult{}, &commandError{Code: "unsupported_capability", Err: errors.New("DSH headless control is unavailable on this host")}
	}
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return codexRunResult{}, &commandError{Code: "invalid_workspace", Err: err}
	}
	if err := r.validateWorkspacePath(abs); err != nil {
		return codexRunResult{}, &commandError{Code: "invalid_workspace", Err: err}
	}
	binary, err := exec.LookPath("dsh")
	if err != nil {
		return codexRunResult{}, &commandError{Code: "dsh_unavailable", Err: errors.New("dsh CLI is not installed or not in PATH")}
	}
	// No wall-clock cap on an agent turn: explicit Stop still cancels runCtx.
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	args := buildDSHStdinArgs("", permissionMode, r.dshApprovalPolicySupported(), false)
	cmd := exec.CommandContext(runCtx, binary, args...)
	configureProcessTree(cmd)
	cmd.Env = dshEnv(r.cfg.DSHHome)
	cmd.Dir = abs
	cmd.Stdin = strings.NewReader(prompt)
	cmd.Cancel = func() error {
		return interruptProcessTree(cmd)
	}
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	nativeID, lastMessage, isError, errorMessage := parseDSHHeadlessOutput(stdout.String())
	result := codexRunResult{LastMessage: lastMessage, Status: "created", Runtime: "dsh_headless"}
	if cmd.ProcessState != nil {
		result.ExitCode = cmd.ProcessState.ExitCode()
	}
	if nativeID != "" {
		result.NativeSessionID = nativeID
		result.SessionID = SessionID(r.state.DeviceID, HarnessID(r.state.DeviceID, "dsh", dshSessionRoot(r.cfg.DSHHome)), nativeID)
	}
	if err != nil {
		if runCtx.Err() != nil {
			return result, fmt.Errorf("dsh create interrupted: %w", runCtx.Err())
		}
		return result, fmt.Errorf("dsh create failed: %w: %s", err, truncateUTF8(strings.TrimSpace(stderr.String()), 2*1024))
	}
	if isError {
		if errorMessage == "" {
			errorMessage = "DSH reported an error"
		}
		return result, fmt.Errorf("dsh reported an error: %s", truncateUTF8(errorMessage, 2*1024))
	}
	if result.NativeSessionID == "" {
		return result, &commandError{Code: "session_id_missing", Err: errors.New("DSH did not report a native session id")}
	}
	return result, nil
}
