package internal

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
)

// driverRouting resolves the bound execution drivers for one canonical native
// Harness family. The Harness descriptor is the public identity; drivers are
// internal transports (native CLI/app-server plus an optional ACP wrapper).

func (r *Runtime) nativeHarnessForKind(kind string) *HarnessDescriptor {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind == "" || kind == "acp" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, harness := range r.scan.Harnesses {
		if harness != nil && harness.Kind != "acp" &&
			strings.EqualFold(strings.TrimSpace(harness.Kind), kind) {
			return harness
		}
	}
	return nil
}

// boundACPAdapterForKind returns the ACP agent folded into the native Harness
// family, or nil when the family does not exist or has no ACP driver.
func (r *Runtime) boundACPAdapterForKind(kind string) *ACPAdapter {
	kind = acpFamilyKind(kind)
	if r.nativeHarnessForKind(kind) == nil {
		return nil
	}
	manager := r.activeACPManager()
	if manager == nil {
		return nil
	}
	for _, adapter := range manager.Adapters() {
		if adapter != nil && acpFamilyKind(adapter.Name()) == kind {
			return adapter
		}
	}
	return nil
}

// boundACPAdapterForSession prefers the ACP adapter that already knows this
// native session when more than one ACP agent is bound to the same family.
func (r *Runtime) boundACPAdapterForSession(kind string, session *ParsedSession) *ACPAdapter {
	kind = acpFamilyKind(kind)
	if r.nativeHarnessForKind(kind) == nil {
		return nil
	}
	manager := r.activeACPManager()
	if manager == nil {
		return nil
	}
	var fallback *ACPAdapter
	nativeID := ""
	if session != nil {
		nativeID = strings.TrimSpace(session.NativeSessionID)
	}
	for _, adapter := range manager.Adapters() {
		if adapter == nil || acpFamilyKind(adapter.Name()) != kind {
			continue
		}
		if fallback == nil {
			fallback = adapter
		}
		if nativeID != "" && (adapter.Session(nativeID) != nil || adapter.hasActivePrompt(nativeID)) {
			return adapter
		}
	}
	return fallback
}

// acpCanonicalSessionID is the ACPAdapter callback used by ACP notices and
// callbacks so they reference the native canonical session without waiting for
// a scan pass.
func (r *Runtime) acpCanonicalSessionID(agentName, nativeSessionID string) string {
	nativeSessionID = strings.TrimSpace(nativeSessionID)
	if nativeSessionID == "" {
		return ""
	}
	native := r.nativeHarnessForKind(acpFamilyKind(agentName))
	if native == nil || native.HarnessId == "" {
		return ""
	}
	return SessionID(r.state.DeviceID, native.HarnessId, nativeSessionID)
}

func (r *Runtime) canonicalSessionIDForKind(kind, nativeSessionID string) string {
	nativeSessionID = strings.TrimSpace(nativeSessionID)
	if nativeSessionID == "" {
		return ""
	}
	native := r.nativeHarnessForKind(acpFamilyKind(kind))
	if native == nil || native.HarnessId == "" {
		return ""
	}
	return SessionID(r.state.DeviceID, native.HarnessId, nativeSessionID)
}

// canonicalizeACPSnapshot maps one ACP-adapter snapshot into the native
// Harness session identity. Standalone ACP sessions (no bound native family)
// are returned unchanged.
func (r *Runtime) canonicalizeACPSnapshot(adapter *ACPAdapter, session *ParsedSession) *ParsedSession {
	if adapter == nil || session == nil || session.HarnessKind != "acp" {
		return session
	}
	native := r.nativeHarnessForKind(acpFamilyKind(adapter.Name()))
	if native == nil || native.HarnessId == "" || strings.TrimSpace(session.NativeSessionID) == "" {
		return session
	}
	canonical := *session
	canonical.HarnessID = native.HarnessId
	canonical.HarnessKind = native.Kind
	canonical.SessionID = SessionID(r.state.DeviceID, native.HarnessId, session.NativeSessionID)
	canonical.EventDialect = "acp"
	return &canonical
}

func (r *Runtime) acpDriverIsBound(adapter *ACPAdapter) bool {
	if adapter == nil {
		return false
	}
	return r.nativeHarnessForKind(acpFamilyKind(adapter.Name())) != nil
}

// shouldUseACPDriverForSession chooses the ACP transport when the session is
// backed only by ACP data, when the native control path is unavailable, or when
// an ACP prompt is already running for it.
func (r *Runtime) shouldUseACPDriverForSession(session *ParsedSession, adapter *ACPAdapter) bool {
	if session == nil || adapter == nil {
		return false
	}
	if session.EventDialect == "acp" {
		return true
	}
	if adapter.hasActivePrompt(session.NativeSessionID) {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(session.HarnessKind)) {
	case "claude":
		return !r.claudeControlAvailable()
	}
	return false
}

// isDriverFallbackError reports command errors that happened before the native
// driver delivered the prompt/created a session, where retrying through the
// bound ACP driver is safe. Errors after side effects (session_busy, protocol
// errors after a run started, etc.) are deliberately excluded.
func isDriverFallbackError(err error) bool {
	if err == nil {
		return false
	}
	var commandErr *commandError
	if !errors.As(err, &commandErr) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(commandErr.Code)) {
	case "unsupported_capability", "harness_not_found", "agent_not_available",
		"claude_unavailable", "codex_unavailable", "dsh_unavailable",
		"session_not_found":
		return true
	default:
		return false
	}
}

// shouldFallbackCreateToACP decides whether a create that failed on the native
// driver (before side effects) may be retried through the bound ACP driver.
// A selection request the native Harness advertised cannot be silently dropped
// by ACP, which has no selection channel.
func shouldFallbackCreateToACP(native *HarnessDescriptor, payload sessionCreatePayload, err error, adapter *ACPAdapter) bool {
	if adapter == nil || !isDriverFallbackError(err) {
		return false
	}
	selectionRequested := strings.TrimSpace(payload.Model) != "" ||
		strings.TrimSpace(payload.ReasoningEffort) != "" ||
		strings.TrimSpace(payload.PermissionMode) != ""
	if selectionRequested && native != nil && native.nativeHasCapability("selection") {
		return false
	}
	return true
}

// shouldFallbackSendToACP decides whether a send that failed before reaching
// the native harness may be retried through the bound ACP driver.
func shouldFallbackSendToACP(adapter *ACPAdapter, err error) bool {
	return adapter != nil && isDriverFallbackError(err)
}

func (r *Runtime) driverApprovalAvailable(kind string, native bool) bool {
	if native {
		return true
	}
	adapter := r.boundACPAdapterForKind(kind)
	return adapter != nil && adapter.approvalAvailable()
}

// rewriteACPRunResult canonicalizes an ACP result JSON for a session bound to
// a native Harness. The ACP run result uses the ACP WTP id internally; the
// client/Server must only ever see the canonical native session id.
func rewriteACPRunResult(data []byte, sessionID, nativeID string) []byte {
	if len(data) == 0 || strings.TrimSpace(sessionID) == "" {
		return data
	}
	var result map[string]any
	if err := json.Unmarshal(data, &result); err != nil {
		return data
	}
	result["sessionId"] = sessionID
	if nativeID != "" {
		result["nativeSessionId"] = nativeID
	}
	rewritten, err := json.Marshal(result)
	if err != nil {
		return data
	}
	return rewritten
}

// runACPSendWithAdapter is the canonical-driver variant of runACPSend. It
// rewrites the ACP result to the passed canonical session identity.
func (r *Runtime) runACPSendWithAdapter(ctx context.Context, cmd *Command, adapter *ACPAdapter, session *ParsedSession, text string, descriptors []attachmentDescriptor) (string, []byte, error) {
	state, data, err := r.runACPSendOnAdapter(ctx, cmd, adapter, session, text, descriptors)
	if err != nil {
		return state, data, err
	}
	data = rewriteACPRunResult(data, session.SessionID, session.NativeSessionID)
	return state, data, nil
}

// runACPCreateWithAdapter creates an ACP session for a native Harness family
// and returns the canonical native session id, not the ACP adapter's internal
// WTP id.
func (r *Runtime) runACPCreateWithAdapter(ctx context.Context, cmd *Command, adapter *ACPAdapter, canonicalKind, cwd, initialText, model, reasoningEffort, permissionMode string, descriptors []attachmentDescriptor) (string, []byte, error) {
	state, data, err := r.runACPCreateOnAdapter(ctx, cmd, adapter, cwd, initialText, model, reasoningEffort, permissionMode, descriptors)
	if err != nil {
		return state, data, err
	}
	var result ACPRunResult
	if json.Unmarshal(data, &result) == nil {
		if canonical := r.canonicalSessionIDForKind(canonicalKind, result.NativeSessionID); canonical != "" {
			data = rewriteACPRunResult(data, canonical, result.NativeSessionID)
		}
	}
	return state, data, nil
}
