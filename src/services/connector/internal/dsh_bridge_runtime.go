package internal

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
)

const dshBridgeInterruptUnsupported = "the DSH Desktop Bridge does not expose turn cancellation; stop this turn in DSH Desktop"

// dshBridgePendingTimeout bounds how long an accepted Bridge turn keeps the
// session marked active/running when the native scan never reports a terminal
// state. It matches the DSH native-open-turn fallback window.
var dshBridgePendingTimeout = 30 * time.Minute

// probeDSHBridge feeds the DSH scanner's capability hook. A nil bridge (the
// default) yields a zero capability set, so headless behavior is unchanged.
func (r *Runtime) probeDSHBridge(ctx context.Context) dshBridgeCapabilities {
	if r.dshBridge == nil {
		return dshBridgeCapabilities{}
	}
	return r.dshBridge.Probe(ctx, false)
}

func (r *Runtime) runDSHBridgeResume(ctx context.Context, commandID, requestID string, session *ParsedSession, prompt string, descriptors []attachmentDescriptor) (codexRunResult, error) {
	if session == nil || strings.TrimSpace(session.NativeSessionID) == "" {
		return codexRunResult{}, &commandError{Code: "session_not_found", Err: errors.New("DSH native session id is missing")}
	}
	if strings.TrimSpace(prompt) == "" && len(descriptors) == 0 {
		return codexRunResult{}, &commandError{Code: "invalid_payload", Err: errors.New("message text is empty")}
	}
	if session.Cwd != "" {
		if err := r.validateWorkspacePath(session.Cwd); err != nil {
			return codexRunResult{}, &commandError{Code: "invalid_workspace", Err: err}
		}
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	r.mu.Lock()
	if existing := r.running[session.SessionID]; existing != nil {
		r.mu.Unlock()
		return codexRunResult{}, &commandError{Code: "session_busy", Err: errors.New("this session already has an active DSH run")}
	}
	run := &activeRun{cancel: cancel}
	r.running[session.SessionID] = run
	r.mu.Unlock()
	accepted := false
	defer func() {
		if accepted {
			return
		}
		r.mu.Lock()
		if r.running[session.SessionID] == run {
			delete(r.running, session.SessionID)
		}
		r.mu.Unlock()
	}()
	baselineUpdatedAtMS := session.UpdatedAtMS

	result := codexRunResult{
		NativeSessionID: session.NativeSessionID, SessionID: session.SessionID,
		Runtime: "dsh_bridge",
	}
	staged, cleanup, err := r.dshBridge.StageAttachments(runCtx, commandID, descriptors)
	if err != nil {
		return result, commandErrorFromBridge(err)
	}
	if cleanup == nil {
		cleanup = func() {}
	}
	defer cleanup()

	platformID := dshBridgePlatformSessionID(dshBridgeNamespace(r.state.DeviceID), session.NativeSessionID)
	turn, err := r.dshBridge.StartTurn(runCtx, dshBridgeTurnRequest{
		PlatformSessionID: platformID,
		NativeSessionID:   session.NativeSessionID,
		Content:           prompt,
		ClientMessageID:   bridgeClientMessageID(commandID, requestID),
		Cwd:               session.Cwd,
		Attachments:       staged,
	})
	if err != nil {
		r.mu.Lock()
		interrupted := run.interrupted
		r.mu.Unlock()
		if interrupted {
			result.Status = "interrupted"
			return result, nil
		}
		return result, dshBridgeCommandError(err)
	}
	result.NativeSessionID = turn.NativeSessionID
	result.Status = "sent"
	// The plugin accepted the turn, but the Bridge has no completion or cancel
	// RPC. Keep the run active so Stop/status stay truthful and a second prompt
	// cannot race the running turn; the native scan (or the scoped timeout)
	// releases it when the turn actually settles.
	r.retainBridgePendingRun(session.SessionID, run, baselineUpdatedAtMS)
	accepted = true
	return result, nil
}

// retainBridgePendingRun marks an accepted Bridge turn as pending until the
// native scan observes it settle or the scoped timeout expires. A run already
// present in r.running (resume) is updated in place; create registers a fresh
// run. Returns false when another active run already owns the session.
func (r *Runtime) retainBridgePendingRun(sessionID string, run *activeRun, baselineUpdatedAtMS int64) bool {
	if sessionID == "" || run == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if current := r.running[sessionID]; current != nil && current != run {
		return false
	}
	run.bridgePending = true
	run.bridgeBaselineMS = baselineUpdatedAtMS
	run.interruptUnsupported = dshBridgeInterruptUnsupported
	if run.bridgeTimer == nil {
		run.bridgeTimer = time.AfterFunc(dshBridgePendingTimeout, func() {
			r.finishBridgePendingRun(sessionID, run, "timeout")
		})
	}
	r.running[sessionID] = run
	return true
}

// bridgeTurnSettled reports whether a native DSH snapshot shows the pending
// Bridge turn reached a terminal state: the transcript advanced past the start
// baseline and no turn is open anymore.
func bridgeTurnSettled(run *activeRun, session *ParsedSession) bool {
	if run == nil || session == nil {
		return false
	}
	if session.NativeTurnOpen {
		return false
	}
	if run.bridgeBaselineMS <= 0 {
		return session.UpdatedAtMS > 0
	}
	return session.UpdatedAtMS > run.bridgeBaselineMS
}

// reconcileBridgeRuns releases Bridge-owned active runs whose native session
// reached a terminal state. Called after every scan.
func (r *Runtime) reconcileBridgeRuns(scan ScanResult) {
	type finished struct {
		sessionID string
		run       *activeRun
	}
	var done []finished
	r.mu.Lock()
	for sessionID, run := range r.running {
		if run == nil || !run.bridgePending {
			continue
		}
		session := scan.ByID[sessionID]
		if !bridgeTurnSettled(run, session) {
			continue
		}
		if run.bridgeTimer != nil {
			run.bridgeTimer.Stop()
			run.bridgeTimer = nil
		}
		delete(r.running, sessionID)
		done = append(done, finished{sessionID: sessionID, run: run})
	}
	r.mu.Unlock()
	for _, item := range done {
		r.logger.Info("DSH Desktop Bridge turn settled in native session", "session", item.sessionID)
		peer := r.currentPeer()
		if peer == nil {
			continue
		}
		r.reportRuntimeForSession(peer, item.sessionID, "idle", "bridge_turn_complete")
		r.publishSessionEvents(context.Background(), peer, item.sessionID, publishOptions{Final: true, Source: "bridge-turn"})
	}
}

// finishBridgePendingRun releases an accepted Bridge run on timeout (or an
// explicit terminal signal). It never cancels the native DSH turn; it only
// stops reporting the session as active on this connector.
func (r *Runtime) finishBridgePendingRun(sessionID string, run *activeRun, reason string) {
	r.mu.Lock()
	current := r.running[sessionID]
	if current != run || run == nil {
		r.mu.Unlock()
		return
	}
	if run.bridgeTimer != nil {
		run.bridgeTimer.Stop()
		run.bridgeTimer = nil
	}
	delete(r.running, sessionID)
	r.mu.Unlock()
	if r.logger != nil {
		if reason == "timeout" {
			r.logger.Warn("DSH Desktop Bridge turn did not report completion before the scoped timeout; releasing the active state without cancelling the native turn",
				"session", sessionID, "timeout", dshBridgePendingTimeout)
		} else {
			r.logger.Info("DSH Desktop Bridge turn ended", "session", sessionID, "reason", reason)
		}
	}
	peer := r.currentPeer()
	if peer == nil {
		return
	}
	r.reportRuntimeForSession(peer, sessionID, "idle", "bridge_turn_"+reason)
	r.publishSessionEvents(context.Background(), peer, sessionID, publishOptions{Final: true, Source: "bridge-turn"})
}

func (r *Runtime) runDSHBridgeCreate(ctx context.Context, commandID, requestID, cwd, prompt, model, reasoningEffort, permissionMode string, descriptors []attachmentDescriptor) (codexRunResult, error) {
	if strings.TrimSpace(cwd) == "" {
		return codexRunResult{}, &commandError{Code: "invalid_workspace", Err: errors.New("cwd is required")}
	}
	if strings.TrimSpace(prompt) == "" && len(descriptors) == 0 {
		return codexRunResult{}, &commandError{Code: "invalid_payload", Err: errors.New("initial message is required for a new DSH session")}
	}
	if strings.TrimSpace(model) != "" || strings.TrimSpace(reasoningEffort) != "" {
		return codexRunResult{}, &commandError{Code: "unsupported_capability", Err: errors.New("DSH Desktop Bridge does not expose model or reasoning-effort selection")}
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
	// The Bridge creates through DSH's Desktop controller. A new session needs an
	// explicit model and permission preset, so the transport resolves defaults
	// from the plugin's catalogs and only overrides the permission when
	// permissionMode is one DSH actually offers.

	platformID := uuid.NewString()
	staged, cleanup, err := r.dshBridge.StageAttachments(ctx, commandID, descriptors)
	if err != nil {
		return codexRunResult{}, commandErrorFromBridge(err)
	}
	if cleanup == nil {
		cleanup = func() {}
	}
	defer cleanup()

	nativeNamespace := dshBridgeNamespace(r.state.DeviceID)
	created, err := r.dshBridge.CreateAndStart(ctx, dshBridgeCreateRequest{
		PlatformSessionID: platformID,
		Content:           prompt,
		ClientMessageID:   bridgeClientMessageID(commandID, requestID),
		Cwd:               abs,
		Permission:        permissionMode,
		Attachments:       staged,
	})
	if err != nil {
		return codexRunResult{}, dshBridgeCommandError(err)
	}
	nativeID := strings.TrimSpace(created.NativeSessionID)
	if nativeID == "" {
		return codexRunResult{}, &commandError{Code: "session_id_missing", Err: errors.New("DSH did not report a native session id")}
	}
	if expected := dshBridgeNativeSessionID(nativeNamespace, platformID); expected != nativeID {
		// The plugin scopes created sessions by the caller namespace. A
		// mismatch means another bridge/namespace answered and the native
		// identity cannot be trusted.
		return codexRunResult{}, &commandError{Code: "dsh_bridge_protocol_error", Err: errors.New("DSH returned an unexpected native session id")}
	}
	sessionID := SessionID(r.state.DeviceID, HarnessID(r.state.DeviceID, "dsh", dshSessionRoot(r.cfg.DSHHome)), nativeID)
	// CreateAndStart also starts the first turn. Keep it pending until the
	// native session settles so Stop after create is truthful and cannot race
	// the running turn.
	run := &activeRun{cancel: func() {}}
	if !r.retainBridgePendingRun(sessionID, run, 0) {
		return codexRunResult{}, &commandError{Code: "session_busy", Err: errors.New("this session already has an active DSH run")}
	}
	return codexRunResult{NativeSessionID: nativeID, SessionID: sessionID, Runtime: "dsh_bridge", Status: "created"}, nil
}

// bridgeClientMessageID prefers the stable client message id over the
// per-delivery command id. A queue retry gets a fresh command id for the same
// client message, and the Desktop Bridge deduplicates turns by this id.
func bridgeClientMessageID(commandID, requestID string) string {
	if value := strings.TrimSpace(requestID); value != "" {
		return value
	}
	return strings.TrimSpace(commandID)
}
