package internal

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
)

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
	platformID := dshBridgePlatformSessionID(dshBridgeNamespace(r.state.DeviceID), session.NativeSessionID)
	startDone := make(chan struct{})

	r.mu.Lock()
	if existing := r.running[session.SessionID]; existing != nil {
		r.mu.Unlock()
		return codexRunResult{}, &commandError{Code: "session_busy", Err: errors.New("this session already has an active DSH run")}
	}
	run := &activeRun{cancel: cancel}
	run.bridgePlatformID = platformID
	run.bridgeNativeID = session.NativeSessionID
	run.bridgeStartDone = startDone
	run.interruptFailClosed = true
	run.interrupt = func(interruptCtx context.Context) error {
		r.mu.Lock()
		if !run.bridgeStartTurnCalled {
			// Stop before StartTurn: cancel the pending send immediately. It is
			// re-checked after staging/baseline and before StartTurn, so a slow
			// attachment stage cannot let the turn launch after Stop timed out.
			run.bridgePreStartStop = true
			cancel := run.cancel
			r.mu.Unlock()
			if cancel != nil {
				cancel()
			}
			return nil
		}
		r.mu.Unlock()
		select {
		case <-startDone:
		case <-interruptCtx.Done():
			return interruptCtx.Err()
		}
		r.mu.Lock()
		accepted := run.bridgeAccepted
		nativeID := run.bridgeNativeID
		platformID := run.bridgePlatformID
		bridge := r.dshBridge
		r.mu.Unlock()
		if !accepted {
			return nil
		}
		if bridge == nil {
			return &dshBridgeRPCError{Code: "unsupported_capability", Message: "the DSH Desktop Bridge is not configured"}
		}
		return bridge.Interrupt(interruptCtx, dshBridgeInterruptRequest{
			PlatformSessionID: platformID,
			NativeSessionID:   nativeID,
		})
	}
	r.running[session.SessionID] = run
	r.mu.Unlock()
	accepted := false
	defer func() {
		r.mu.Lock()
		if run.bridgeStartDone != nil {
			run.bridgeStartDone = nil
			close(startDone)
		}
		if !accepted && r.running[session.SessionID] == run {
			delete(r.running, session.SessionID)
		}
		r.mu.Unlock()
	}()
	result := codexRunResult{
		NativeSessionID: session.NativeSessionID, SessionID: session.SessionID,
		Runtime: "dsh_bridge",
	}
	staged, cleanup, err := r.dshBridge.StageAttachments(runCtx, commandID, descriptors)
	if err != nil {
		r.mu.Lock()
		stopped := run.bridgePreStartStop || run.interrupted
		r.mu.Unlock()
		if stopped || runCtx.Err() != nil {
			result.Status = "interrupted"
			return result, nil
		}
		return result, commandErrorFromBridge(err)
	}
	if cleanup == nil {
		cleanup = func() {}
	}
	defer cleanup()
	// Capture the baseline from the freshest native snapshot immediately before
	// StartTurn. A stale r.scan snapshot could already differ from the file by
	// the time the bridge turn starts, making earlier native progress look like
	// this turn's completion.
	r.mu.Lock()
	stopped := run.bridgePreStartStop || run.interrupted
	r.mu.Unlock()
	if stopped || runCtx.Err() != nil {
		result.Status = "interrupted"
		return result, nil
	}
	baselineSession := r.freshBridgeBaselineSession(runCtx, session)
	baselineUpdatedAtMS := session.UpdatedAtMS
	baselineMsgID := session.LatestNativeMsgID
	if baselineSession != nil {
		baselineUpdatedAtMS = baselineSession.UpdatedAtMS
		baselineMsgID = baselineSession.LatestNativeMsgID
	}
	r.mu.Lock()
	stopped = run.bridgePreStartStop || run.interrupted
	if !stopped && runCtx.Err() == nil {
		run.bridgeStartTurnCalled = true
	} else {
		run.bridgePreStartStop = true
	}
	r.mu.Unlock()
	if stopped || runCtx.Err() != nil {
		result.Status = "interrupted"
		return result, nil
	}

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
	r.mu.Lock()
	run.bridgeAccepted = true
	if nativeID := strings.TrimSpace(turn.NativeSessionID); nativeID != "" {
		run.bridgeNativeID = nativeID
	}
	run.bridgePlatformID = platformID
	r.mu.Unlock()
	// The plugin accepted the turn, but the Bridge has no completion/status
	// subscription RPC. Keep the run active so Stop/status stay truthful and a
	// second prompt cannot race the running turn; Stop uses interruptSession,
	// while the native scan (or the scoped timeout) releases it when the turn
	// actually settles.
	if !r.retainBridgePendingRun(session.SessionID, run, baselineUpdatedAtMS, baselineMsgID, platformID, turn.NativeSessionID) {
		r.mu.Lock()
		run.bridgeAccepted = false
		r.mu.Unlock()
		return result, &commandError{Code: "session_busy", Err: errors.New("this session already has an active DSH run")}
	}
	r.persistBridgePendingRun(session.SessionID, run)
	accepted = true
	return result, nil
}

func (r *Runtime) freshBridgeBaselineSession(ctx context.Context, session *ParsedSession) *ParsedSession {
	if r == nil || session == nil {
		return session
	}
	if r.bridgeBaselineRefresh != nil {
		if fresh := r.bridgeBaselineRefresh(ctx, session); fresh != nil {
			return fresh
		}
		return session
	}
	r.mu.Lock()
	scanner := r.dshScanner
	r.mu.Unlock()
	if scanner == nil || strings.TrimSpace(session.Path) == "" {
		return session
	}
	r.scanMu.Lock()
	defer r.scanMu.Unlock()
	if fresh := scanner.RefreshSession(ctx, session); fresh != nil {
		return fresh
	}
	return session
}

// retainBridgePendingRun marks an accepted Bridge turn as pending until the
// native scan observes it settle or the scoped timeout expires. A run already
// present in r.running (resume) is updated in place; create registers a fresh
// run. The platform and native identities are stored on the run so Stop works
// before the new session appears in the native scan. Returns false when another
// active run already owns the session.
func (r *Runtime) retainBridgePendingRun(sessionID string, run *activeRun, baselineUpdatedAtMS int64, baselineMsgID, platformSessionID, nativeSessionID string) bool {
	if sessionID == "" || run == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if current := r.running[sessionID]; current != nil && current != run {
		return false
	}
	platformSessionID = strings.TrimSpace(platformSessionID)
	nativeSessionID = strings.TrimSpace(nativeSessionID)
	run.bridgePending = true
	run.bridgeBaselineMS = baselineUpdatedAtMS
	run.bridgeBaselineMsgID = strings.TrimSpace(baselineMsgID)
	run.bridgeStartedAtMS = nowMS()
	run.interruptFailClosed = true
	run.bridgePlatformID = platformSessionID
	run.bridgeNativeID = nativeSessionID
	run.interrupt = func(ctx context.Context) error {
		if r.dshBridge == nil {
			return &dshBridgeRPCError{Code: "unsupported_capability", Message: "the DSH Desktop Bridge is not configured"}
		}
		return r.dshBridge.Interrupt(ctx, dshBridgeInterruptRequest{
			PlatformSessionID: platformSessionID,
			NativeSessionID:   nativeSessionID,
		})
	}
	if run.bridgeTimer == nil {
		timeout := dshBridgePendingTimeout
		run.bridgeTimer = time.AfterFunc(timeout, func() {
			r.finishBridgePendingRun(sessionID, run, "timeout", timeout)
		})
	}
	r.running[sessionID] = run
	return true
}

func (r *Runtime) bridgeInterruptFunc(platformSessionID, nativeSessionID string) func(context.Context) error {
	return func(ctx context.Context) error {
		if r.dshBridge == nil {
			return &dshBridgeRPCError{Code: "unsupported_capability", Message: "the DSH Desktop Bridge is not configured"}
		}
		return r.dshBridge.Interrupt(ctx, dshBridgeInterruptRequest{
			PlatformSessionID: platformSessionID,
			NativeSessionID:   nativeSessionID,
		})
	}
}

func (r *Runtime) persistBridgePendingRun(sessionID string, run *activeRun) {
	if r == nil || r.index == nil || run == nil {
		return
	}
	record := BridgePendingRunRecord{
		SessionID: sessionID, NativeSessionID: run.bridgeNativeID, PlatformSessionID: run.bridgePlatformID,
		BaselineUpdatedAtMS: run.bridgeBaselineMS, BaselineNativeMsgID: run.bridgeBaselineMsgID,
		OpenSeen: run.bridgeOpenSeen, StartedAtMS: run.bridgeStartedAtMS,
	}
	if err := r.index.SaveBridgePendingRun(record); err != nil && r.logger != nil {
		r.logger.Warn("persist DSH bridge pending run", "session", sessionID, "error", err)
	}
}

func (r *Runtime) deleteBridgePendingRun(sessionID string) {
	if r == nil || r.index == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	if err := r.index.DeleteBridgePendingRun(sessionID); err != nil && r.logger != nil {
		r.logger.Warn("delete DSH bridge pending run", "session", sessionID, "error", err)
	}
}

// restoreBridgePendingRuns rehydrates Bridge-owned pending turns after a
// Connector restart so Stop can still reach interruptSession. Without this the
// in-memory pending run is lost and Stop would report already_stopped while DSH
// keeps running.
func (r *Runtime) restoreBridgePendingRuns() {
	if r == nil || r.index == nil {
		return
	}
	records, err := r.index.LoadBridgePendingRuns()
	if err != nil {
		if r.logger != nil {
			r.logger.Warn("load DSH bridge pending runs", "error", err)
		}
		return
	}
	if len(records) == 0 {
		return
	}
	if r.dshBridge == nil {
		for _, record := range records {
			r.deleteBridgePendingRun(record.SessionID)
		}
		return
	}
	now := nowMS()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, record := range records {
		if _, exists := r.running[record.SessionID]; exists {
			continue
		}
		run := &activeRun{
			cancel:              func() {},
			interruptFailClosed: true,
			bridgePending:       true,
			bridgeBaselineMS:    record.BaselineUpdatedAtMS,
			bridgeBaselineMsgID: strings.TrimSpace(record.BaselineNativeMsgID),
			bridgeOpenSeen:      record.OpenSeen,
			bridgeStartedAtMS:   record.StartedAtMS,
			bridgePlatformID:    record.PlatformSessionID,
			bridgeNativeID:      record.NativeSessionID,
		}
		run.interrupt = r.bridgeInterruptFunc(record.PlatformSessionID, record.NativeSessionID)
		remaining := dshBridgePendingTimeout - time.Duration(now-record.StartedAtMS)*time.Millisecond
		if remaining <= 0 {
			remaining = time.Millisecond
		}
		sessionID, restored := record.SessionID, run
		run.bridgeTimer = time.AfterFunc(remaining, func() {
			r.finishBridgePendingRun(sessionID, restored, "timeout", dshBridgePendingTimeout)
		})
		r.running[sessionID] = run
	}
}

// interruptBridgeRun stops an accepted Bridge turn through interruptSession.
// The stop fails closed: when the RPC fails the pending run, its timer and the
// stop/reply markers stay untouched so the session keeps reporting active and
// Stop can be retried. Only a successful RPC releases the run and publishes the
// interrupted state like the normal stop path.
func (r *Runtime) interruptBridgeRun(sessionID string, run *activeRun, interrupt func(context.Context) error, stopSequence int64) (string, []byte, error) {
	if interrupt == nil {
		return "failed", nil, &commandError{Code: "unsupported_capability", Err: errors.New("the DSH Desktop Bridge cannot interrupt this turn")}
	}
	interruptCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	err := interrupt(interruptCtx)
	cancel()
	if err != nil {
		return "failed", nil, dshBridgeCommandError(err)
	}
	released := false
	r.mu.Lock()
	if r.running[sessionID] == run {
		if run.bridgeTimer != nil {
			run.bridgeTimer.Stop()
			run.bridgeTimer = nil
		}
		delete(r.running, sessionID)
		released = true
	}
	if run != nil {
		run.interrupted = true
	}
	r.interrupted[sessionID] = true
	// Preserve the Stop ordering for sends that were already received. A later
	// independent send has a higher sequence and clears this marker without
	// being cancelled; an earlier in-flight send must not start a new turn after
	// this successful interrupt released the bridge run.
	r.stopRequested[sessionID] = stopRequest{At: time.Now(), Sequence: stopSequence}
	delete(r.pendingReply, sessionID)
	pendingCancel := r.pendingCommandCancel[sessionID]
	r.mu.Unlock()
	if released {
		r.deleteBridgePendingRun(sessionID)
	}
	if pendingCancel != nil {
		pendingCancel()
	}
	r.publishAfterInterrupt(sessionID, 0)
	return "succeeded", []byte(`{"status":"interrupted"}`), nil
}

// bridgeTurnSettled reports whether a native DSH snapshot shows the pending
// Bridge turn reached a terminal state: the transcript advanced past the start
// baseline and no turn is open anymore.
func bridgeTurnSettled(run *activeRun, session *ParsedSession) bool {
	if run == nil || session == nil {
		return false
	}
	if session.NativeTurnOpen {
		run.bridgeOpenSeen = true
		return false
	}
	if run.bridgeOpenSeen {
		if run.bridgeBaselineMS <= 0 {
			return session.UpdatedAtMS > 0
		}
		return session.UpdatedAtMS > run.bridgeBaselineMS
	}
	// Never saw the turn open: a metadata-only mtime update must not look like
	// completion. Require a new native message identity after the baseline.
	latest := strings.TrimSpace(session.LatestNativeMsgID)
	if latest == "" || latest == strings.TrimSpace(run.bridgeBaselineMsgID) {
		return false
	}
	if run.bridgeBaselineMS > 0 && session.UpdatedAtMS > 0 && session.UpdatedAtMS <= run.bridgeBaselineMS {
		return false
	}
	return true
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
		delete(r.pendingReply, sessionID)
		done = append(done, finished{sessionID: sessionID, run: run})
	}
	r.mu.Unlock()
	for _, item := range done {
		r.deleteBridgePendingRun(item.sessionID)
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
func (r *Runtime) finishBridgePendingRun(sessionID string, run *activeRun, reason string, timeout time.Duration) {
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
	delete(r.pendingReply, sessionID)
	r.mu.Unlock()
	r.deleteBridgePendingRun(sessionID)
	if r.logger != nil {
		if reason == "timeout" {
			r.logger.Warn("DSH Desktop Bridge turn did not report completion before the scoped timeout; releasing the active state without cancelling the native turn",
				"session", sessionID, "timeout", timeout)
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
	if !r.retainBridgePendingRun(sessionID, run, 0, "", platformID, nativeID) {
		return codexRunResult{}, &commandError{Code: "session_busy", Err: errors.New("this session already has an active DSH run")}
	}
	r.persistBridgePendingRun(sessionID, run)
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
