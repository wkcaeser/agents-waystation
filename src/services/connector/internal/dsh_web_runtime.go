package internal

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
)

func (r *Runtime) dshWebOwns(sessionID string) bool {
	selection, ok := r.selectionForSession(sessionID)
	return ok && selection.Web
}

// persistDSHWebOwnership records that DSH Web is the session writer before a
// prompt is sent through it. Once set, send paths fail closed when DSH Web is
// transiently unavailable instead of falling back to the headless CLI or
// Desktop Bridge and creating a second writer.
func (r *Runtime) persistDSHWebOwnership(sessionID string) {
	if sessionID == "" || r.dshWebOwns(sessionID) {
		return
	}
	selection, _ := r.selectionForSession(sessionID)
	selection.Web = true
	r.persistSelection(sessionID, selection)
}

func (r *Runtime) dshWebSendAvailable(ctx context.Context) bool {
	return r.dshWeb != nil && r.dshWebAvailable(ctx)
}

func (r *Runtime) probeDSHWebSessionAccess(ctx context.Context, session *ParsedSession) sessionAccessResult {
	unknown := sessionAccessResult{Status: "unknown"}
	if r.dshWeb == nil || session.NativeSessionID == "" || !r.dshWebOwns(session.SessionID) {
		return unknown
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	result, err := r.dshWeb.wait(probeCtx, session.NativeSessionID, 200*time.Millisecond)
	if err != nil {
		return unknown
	}
	if result.State.Running || len(result.State.PendingInput) != 0 || result.Reason == "input-required" || result.Reason == "timeout" {
		return sessionAccessResult{Status: "occupied"}
	}
	if result.Reason == "idle" {
		return sessionAccessResult{Status: "available"}
	}
	return unknown
}

func (r *Runtime) cancelDSHWebSession(nativeID string) {
	if r.dshWeb == nil || strings.TrimSpace(nativeID) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.dshWeb.cancel(ctx, nativeID); err != nil {
		r.logger.Warn("cancel DSH Web session", "sessionId", nativeID, "error", err)
	}
}

// dshWebImages materializes attachment descriptors and converts verified
// raster images to the base64 blocks accepted by DSH Web's session/prompt.
func (r *Runtime) dshWebImages(ctx context.Context, commandID string, descriptors []attachmentDescriptor) ([]dshWebImage, func(), error) {
	noop := func() {}
	if len(descriptors) == 0 {
		return nil, noop, nil
	}
	if r.attachments == nil {
		return nil, noop, &commandError{Code: "unsupported_capability", Err: errors.New("DSH Web attachment materializer is unavailable")}
	}
	materialized, cleanup, err := r.attachments.Materialize(ctx, commandID, descriptors)
	if err != nil {
		return nil, cleanup, err
	}
	images := make([]dshWebImage, 0, len(materialized))
	for _, attachment := range materialized {
		mime := normalizeAttachmentMIME(attachment.Descriptor.MIME)
		switch mime {
		case "image/png", "image/jpeg", "image/webp", "image/gif":
		default:
			cleanup()
			return nil, noop, &commandError{Code: "unsupported_capability", Err: fmt.Errorf("DSH Web only accepts PNG/JPEG/WebP/GIF images (got %s)", mime)}
		}
		if !attachment.Image {
			cleanup()
			return nil, noop, &commandError{Code: "unsupported_capability", Err: errors.New("DSH Web only accepts image attachments")}
		}
		data, readErr := os.ReadFile(attachment.Path)
		if readErr != nil {
			cleanup()
			return nil, noop, fmt.Errorf("read DSH Web attachment: %w", readErr)
		}
		images = append(images, dshWebImage{
			Data: base64.StdEncoding.EncodeToString(data), MimeType: mime, Name: attachment.Descriptor.Name,
		})
	}
	return images, cleanup, nil
}

// runDSHWebResume sends one prompt through the DSH Web session controller.
// DSH Web keeps the session's write handle, so this path never falls back to
// the headless CLI while the session is web-owned.
func (r *Runtime) runDSHWebResume(ctx context.Context, commandID, requestID string, session *ParsedSession, prompt string, descriptors []attachmentDescriptor) (codexRunResult, error) {
	if r.dshWeb == nil {
		return codexRunResult{}, &commandError{Code: "unsupported_capability", Err: errors.New("DSH Web is not configured")}
	}
	images, cleanup, err := r.dshWebImages(ctx, commandID, descriptors)
	if err != nil {
		return codexRunResult{}, err
	}
	defer cleanup()
	if strings.TrimSpace(prompt) == "" && len(images) == 0 {
		return codexRunResult{}, &commandError{Code: "invalid_payload", Err: errors.New("message text is empty")}
	}
	if strings.TrimSpace(session.NativeSessionID) == "" {
		return codexRunResult{}, &commandError{Code: "session_not_found", Err: errors.New("DSH native session id is missing")}
	}
	if session.Cwd != "" {
		if err := r.validateWorkspacePath(session.Cwd); err != nil {
			return codexRunResult{}, &commandError{Code: "invalid_workspace", Err: err}
		}
	}
	if !r.dshWebAvailable(ctx) {
		return codexRunResult{}, &commandError{Code: "dsh_web_unavailable", Err: errors.New("DSH Web is unavailable")}
	}
	// Persist single-writer ownership before the prompt can reach DSH Web: a
	// crash or a later DSH Web outage must leave the session owned by Web,
	// never silently switched to the headless CLI.
	r.persistDSHWebOwnership(session.SessionID)
	// No wall-clock cap on an agent turn: explicit Stop still cancels runCtx.
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	run := &activeRun{cancel: cancel, accessNeedsInterrupt: true}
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
	permissionMode := ""
	if selection, ok := r.selectionForSession(session.SessionID); ok {
		permissionMode = selection.PermissionMode
	}
	return r.runDSHWebTurn(runCtx, session.SessionID, session.NativeSessionID, prompt, requestID, beforeItems, permissionMode, "completed", images)
}

// runDSHWebCreate creates a session in DSH Web, applies the requested
// model/effort/permission, and runs the first prompt through the same session
// controller so the write handle and the selection agree.
func (r *Runtime) runDSHWebCreate(ctx context.Context, commandID, requestID, cwd, prompt, model, reasoningEffort, permissionMode string, descriptors []attachmentDescriptor) (codexRunResult, error) {
	if r.dshWeb == nil {
		return codexRunResult{}, &commandError{Code: "unsupported_capability", Err: errors.New("DSH Web is not configured")}
	}
	images, cleanup, err := r.dshWebImages(ctx, commandID, descriptors)
	if err != nil {
		return codexRunResult{}, err
	}
	defer cleanup()
	if strings.TrimSpace(cwd) == "" {
		return codexRunResult{}, &commandError{Code: "invalid_workspace", Err: errors.New("cwd is required")}
	}
	if strings.TrimSpace(prompt) == "" && len(images) == 0 {
		return codexRunResult{}, &commandError{Code: "invalid_payload", Err: errors.New("initial message is required for a new DSH session")}
	}
	if err := validateDSHSelection(permissionMode); err != nil {
		return codexRunResult{}, err
	}
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return codexRunResult{}, &commandError{Code: "invalid_workspace", Err: err}
	}
	if err := r.validateWorkspacePath(abs); err != nil {
		return codexRunResult{}, &commandError{Code: "invalid_workspace", Err: err}
	}
	catalog, err := r.dshWebCatalog(ctx, false)
	if err != nil {
		return codexRunResult{}, &commandError{Code: "dsh_web_unavailable", Err: err}
	}
	resolved, err := resolveDSHWebSelection(catalog, model, reasoningEffort)
	if err != nil {
		return codexRunResult{}, &commandError{Code: "invalid_selection", Err: err}
	}
	createCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	nativeID := "session-" + uuid.NewString()
	workspaceID, err := r.dshWeb.ensureWorkspace(createCtx, abs)
	if err != nil {
		cancel()
		return codexRunResult{}, &commandError{Code: "dsh_web_workspace_failed", Err: err}
	}
	createdID, err := r.dshWeb.create(createCtx, workspaceID, nativeID)
	cancel()
	if err != nil {
		return codexRunResult{}, &commandError{Code: "dsh_web_create_failed", Err: err}
	}
	if strings.TrimSpace(createdID) != "" {
		nativeID = createdID
	}
	selectCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	selected, err := r.dshWeb.selectModel(selectCtx, nativeID, resolved)
	cancel()
	if err != nil {
		r.cancelDSHWebSession(nativeID)
		return codexRunResult{}, &commandError{Code: "dsh_web_selection_failed", Err: err}
	}
	if strings.TrimSpace(permissionMode) != "" {
		permissionCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		err = r.dshWeb.executePermission(permissionCtx, nativeID, permissionMode)
		cancel()
		if err != nil {
			r.cancelDSHWebSession(nativeID)
			return codexRunResult{}, &commandError{Code: "dsh_web_permission_failed", Err: err}
		}
	}
	harnessID := HarnessID(r.state.DeviceID, "dsh", dshSessionRoot(r.cfg.DSHHome))
	sessionID := SessionID(r.state.DeviceID, harnessID, nativeID)
	selection := SessionSelection{
		Model: selected.Model, ReasoningEffort: selected.ReasoningEffort,
		PermissionMode: permissionMode, Web: true,
	}
	r.persistSelection(sessionID, selection)
	// The question waterfall of the very first turn can arrive before the next
	// filesystem scan lists this session; pin the mapping now.
	r.rememberDSHWebCreatedSession(nativeID, sessionID)
	// No wall-clock cap on an agent turn: explicit Stop still cancels runCtx.
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	run := &activeRun{cancel: cancel, accessNeedsInterrupt: true}
	r.mu.Lock()
	if existing := r.running[sessionID]; existing != nil {
		r.mu.Unlock()
		return codexRunResult{}, &commandError{Code: "session_busy", Err: errors.New("this session already has an active DSH run")}
	}
	beforeItems := sessionItemIDs(r.scan.ByID[sessionID])
	r.running[sessionID] = run
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		if r.running[sessionID] == run {
			delete(r.running, sessionID)
		}
		r.mu.Unlock()
	}()
	result, err := r.runDSHWebTurn(runCtx, sessionID, nativeID, prompt, requestID, beforeItems, "", "created", images)
	if result.NativeSessionID == "" {
		result.NativeSessionID = nativeID
	}
	return result, err
}

// dshWaitCanceled distinguishes an explicit Stop from a lost Server/Connector
// connection. A disconnect must not cancel the native DSH turn: the agent keeps
// running and the Connector re-attaches later. Only an explicit stop cancels it.
func (r *Runtime) dshWaitCanceled(ctx context.Context, sessionID, nativeID string, result codexRunResult) (codexRunResult, error) {
	r.mu.Lock()
	run := r.running[sessionID]
	interrupted := run != nil && run.interrupted
	r.mu.Unlock()
	if interrupted {
		r.cancelDSHWebSession(nativeID)
		result.Status = "interrupted"
		return result, nil
	}
	result.Status = "result_unknown"
	return result, ctx.Err()
}

// dshWebWaitSlice bounds one session/wait call so the connector re-checks the
// turn outcome (and keeps steering available) without polling aggressively.
const dshWebWaitSlice = 30 * time.Second

// dshWebInputPollInterval spaces the session/wait retries while the Host is
// waiting for a user answer; each call returns immediately in that state.
const dshWebInputPollInterval = 500 * time.Millisecond

// dshWebWaitRetryWindow bounds how long a lost session/wait is retried. The
// usual cause is a DSH Web restart (`systemctl restart dsh-web`): the long-poll
// connection ends with EOF while the native turn is still alive, and the new
// process re-accepts the session a few seconds later. Failing the turn
// immediately surfaced "DSH Web wait failed ... EOF" and closed an otherwise
// healthy turn.
const dshWebWaitRetryWindow = 2 * time.Minute

const dshWebWaitRetryInitial = 500 * time.Millisecond
const dshWebWaitRetryMax = 5 * time.Second

// awaitDSHWebTurn waits for the Host turn to stop. While DSH reports
// "input-required" (the agent asked a question, or an approval is pending) the
// turn is deliberately NOT cancelled: only a connected DSH client can answer
// that prompt, so cancelling here aborted the turn one second after the agent
// asked, and the question came back as ASK_ABORTED. The user can answer in the
// DSH Web UI while this keeps waiting; an explicit Stop still cancels through
// ctx. The wait reports the pending kind once so clients can show it.
func (r *Runtime) awaitDSHWebTurn(ctx context.Context, sessionID, nativeID string) (dshWebWaitResult, error) {
	reportedInput := false
	var retryDeadline time.Time
	retryDelay := dshWebWaitRetryInitial
	for {
		wait, err := r.dshWeb.wait(ctx, nativeID, dshWebWaitSlice)
		if err != nil {
			if ctx.Err() != nil || !dshWebWaitRetryable(err) {
				return wait, err
			}
			if retryDeadline.IsZero() {
				retryDeadline = time.Now().Add(dshWebWaitRetryWindow)
				r.logger.Warn("DSH Web wait interrupted; retrying while the native turn is alive",
					"session", sessionID, "nativeSession", nativeID, "error", err)
			}
			if time.Now().After(retryDeadline) {
				return wait, err
			}
			timer := time.NewTimer(retryDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return wait, ctx.Err()
			case <-timer.C:
			}
			if retryDelay < dshWebWaitRetryMax {
				retryDelay *= 2
				if retryDelay > dshWebWaitRetryMax {
					retryDelay = dshWebWaitRetryMax
				}
			}
			continue
		}
		// A successful wait proves the Host is reachable again.
		retryDeadline = time.Time{}
		retryDelay = dshWebWaitRetryInitial
		switch wait.Reason {
		case "input-required":
			if !reportedInput {
				reportedInput = true
				state, reason := "waiting_input", "dsh_input_required"
				if !containsString(wait.State.PendingInput, "question") && containsString(wait.State.PendingInput, "approval") {
					state, reason = "waiting_approval", "dsh_approval_required"
				}
				r.reportRuntimeForSession(r.currentPeer(), sessionID, state, reason)
				r.logger.Info("dsh turn waiting for client input",
					"session", sessionID, "nativeSession", nativeID, "pending", wait.State.PendingInput)
			}
			select {
			case <-ctx.Done():
				return wait, ctx.Err()
			case <-time.After(dshWebInputPollInterval):
			}
			continue
		case "timeout":
			// One slice elapsed while the turn kept running; wait again.
			continue
		case "idle":
			return wait, nil
		default:
			return wait, nil
		}
	}
}

// dshWebWaitRetryable reports whether a session/wait failure is a transient
// transport loss rather than a Host-side rejection. A remote error (unknown
// session, invalid state) is authoritative and must fail the turn.
func dshWebWaitRetryable(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var remote *dshWebRemoteError
	if errors.As(err, &remote) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return true
	}
	message := strings.ToLower(err.Error())
	for _, fragment := range []string{
		"eof", "connection reset", "connection refused", "broken pipe",
		"server closed idle connection", "use of closed network connection",
	} {
		if strings.Contains(message, fragment) {
			return true
		}
	}
	return false
}

func (r *Runtime) runDSHWebTurn(ctx context.Context, sessionID, nativeID, prompt, requestID string, beforeItems map[string]struct{}, permissionMode, status string, images []dshWebImage) (codexRunResult, error) {
	result := codexRunResult{NativeSessionID: nativeID, SessionID: sessionID, Runtime: "dsh_web", Status: status}
	if strings.TrimSpace(permissionMode) != "" {
		permissionCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		err := r.dshWeb.executePermission(permissionCtx, nativeID, permissionMode)
		cancel()
		if err != nil {
			return result, fmt.Errorf("DSH Web permission failed: %w", err)
		}
	}
	promptCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	err := r.dshWeb.prompt(promptCtx, nativeID, prompt, requestID, images)
	cancel()
	_ = err
	if err == nil {
		// Expose native DSH steering while this turn is active.
		r.mu.Lock()
		if run := r.running[sessionID]; run != nil {
			run.accessInterrupt = func(stopCtx context.Context) error { return r.dshWeb.cancel(stopCtx, nativeID) }
			run.steer = func(steerCtx context.Context, text, clientMessageID, commandID string, descriptors []attachmentDescriptor) error {
				images, cleanup, err := r.dshWebImages(steerCtx, commandID, descriptors)
				if err != nil {
					return err
				}
				defer cleanup()
				return r.dshWeb.steer(steerCtx, nativeID, text, clientMessageID, images)
			}
		}
		r.mu.Unlock()
		// Mirror the model's live output into AW while the step is still
		// running; the durable scan remains the source of truth for the
		// settlement and the stream is closed with this turn.
		if stream := r.startDSHWebAssistantStream(ctx, sessionID, nativeID); stream != nil {
			defer stream.Stop()
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return r.dshWaitCanceled(ctx, sessionID, nativeID, result)
		}
		return result, fmt.Errorf("DSH Web prompt failed: %w", err)
	}
	wait, err := r.awaitDSHWebTurn(ctx, sessionID, nativeID)
	if err != nil {
		if ctx.Err() != nil {
			return r.dshWaitCanceled(ctx, sessionID, nativeID, result)
		}
		return result, fmt.Errorf("DSH Web wait failed: %w", err)
	}
	if wait.Reason != "idle" {
		return result, fmt.Errorf("DSH Web returned wait reason %q", wait.Reason)
	}
	result.LastMessage = wait.lastAssistantText()
	r.mu.Lock()
	run := r.running[sessionID]
	interrupted := run != nil && run.interrupted
	r.mu.Unlock()
	if interrupted {
		result.Status = "interrupted"
	} else if status == "created" {
		result.Status = "created"
	} else {
		result.Status = "completed"
	}
	if scan, scanErr := r.scanAll(ctx); scanErr == nil {
		result.UserMessageItemID = findNewUserMessageItemID(scan.ByID[sessionID], beforeItems, prompt)
	}
	return result, nil
}
