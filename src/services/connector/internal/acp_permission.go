package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

type acpPermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

type acpPermissionRequest struct {
	SessionID string                     `json:"sessionId"`
	ToolCall  map[string]json.RawMessage `json:"toolCall"`
	Options   []acpPermissionOption      `json:"options"`
}

// handleAgentRequest is the ACP client-side request dispatcher. Today the only
// server-to-client request the adapter implements is permission approval;
// everything else is rejected with the JSON-RPC method-not-found code.
func (a *ACPAdapter) handleAgentRequest(ctx context.Context, id json.RawMessage, method string, params json.RawMessage) (any, *acpRPCError) {
	if method != "session/request_permission" {
		return nil, &acpRPCError{Code: -32601, Message: "method not found"}
	}
	return a.handlePermissionRequest(ctx, id, params)
}

func (a *ACPAdapter) handlePermissionRequest(ctx context.Context, requestID json.RawMessage, params json.RawMessage) (any, *acpRPCError) {
	var request acpPermissionRequest
	if err := json.Unmarshal(params, &request); err != nil {
		a.metric("permission_invalid")
		return cancelledPermissionOutcome(), nil
	}
	nativeSessionID := strings.TrimSpace(request.SessionID)
	if nativeSessionID == "" {
		a.metric("permission_invalid")
		return cancelledPermissionOutcome(), nil
	}
	toolCallID := acpStringValue(request.ToolCall["toolCallId"])
	dedupeKey := "acp:" + nativeSessionID + ":"
	if toolCallID != "" {
		dedupeKey += "tool:" + toolCallID
	} else {
		dedupeKey += "request:" + rpcIDKey(requestID)
	}

	// Resolve the canonical native id before taking a.mu: the runtime callback
	// locks the Runtime mutex, and no adapter lock may be held across it.
	canonicalSessionID := ""
	if a.canonicalSessionID != nil {
		canonicalSessionID = strings.TrimSpace(a.canonicalSessionID(a.cfg.Name, nativeSessionID))
	}
	a.mu.Lock()
	wtpSessionID := canonicalSessionID
	if wtpSessionID == "" {
		wtpSessionID = nativeSessionID
		if session := a.sessions[nativeSessionID]; session != nil {
			wtpSessionID = session.sessionID
		}
	}
	noticeID := stableUUID(wtpSessionID, "notice", dedupeKey)
	if existing := a.pendingPermissions[noticeID]; existing != nil {
		a.mu.Unlock()
		a.metric("permission_duplicate")
		return cancelledPermissionOutcome(), nil
	}
	options := make([]NoticeOption, 0, len(request.Options))
	optionIDs := make(map[string]struct{}, len(request.Options))
	optionDetails := make([]map[string]any, 0, len(request.Options))
	for _, option := range request.Options {
		optionID := strings.TrimSpace(option.OptionID)
		if optionID == "" {
			continue
		}
		label := strings.TrimSpace(option.Name)
		if label == "" {
			label = optionID
		}
		kind := strings.TrimSpace(option.Kind)
		options = append(options, NoticeOption{ID: optionID, Label: label, Style: acpOptionStyle(kind)})
		optionIDs[optionID] = struct{}{}
		optionDetails = append(optionDetails, map[string]any{"optionId": optionID, "name": label, "kind": kind})
	}
	if len(options) == 0 {
		a.mu.Unlock()
		a.metric("permission_no_options")
		return cancelledPermissionOutcome(), nil
	}
	title := acpStringValue(request.ToolCall["title"])
	if title == "" {
		title = "ACP permission request"
	}
	pending := &acpPendingPermission{
		noticeID: noticeID, nativeSession: nativeSessionID, wtpSession: wtpSessionID,
		options: optionIDs, choices: make(chan acpPermissionChoice, 1),
	}
	a.pendingPermissions[noticeID] = pending
	if session := a.sessions[nativeSessionID]; session != nil {
		session.pendingCommands[noticeID] = struct{}{}
	}
	manager := a.notices
	a.mu.Unlock()

	details := map[string]any{
		"nativeSessionId": nativeSessionID,
		"toolCall":        acpPermissionToolCallDetails(request.ToolCall),
		"options":         optionDetails,
	}
	if manager != nil {
		noticeTTL := a.permTO
		if noticeTTL <= 0 {
			noticeTTL = NoNoticeTTL
		}
		snapshot, err := manager.Open(NoticeOpen{
			SessionID: wtpSessionID, Kind: NoticeKindPermissions, Title: title,
			Body: "The ACP agent is waiting for permission to continue.", Options: options,
			Details: details, TTL: noticeTTL, DedupeKey: dedupeKey,
			Respond: func(_ context.Context, decision NoticeDecision) error {
				if decision.Cancelled || decision.TimedOut || strings.TrimSpace(decision.OptionID) == "" {
					a.cancelPermission(noticeID)
					return nil
				}
				return a.RespondPermission(noticeID, decision.OptionID)
			},
		})
		if err != nil {
			a.rpcErrorf("open permission notice: %v", err)
			a.removePendingPermission(noticeID)
			a.metric("permission_open_failed")
			return cancelledPermissionOutcome(), nil
		}
		if snapshot.Status != NoticeStatusOpen {
			// A deduped notice from an earlier request: do not hang the agent
			// forever waiting for a response that the client already gave.
			a.removePendingPermission(noticeID)
			if snapshot.ResolvedOptionID != "" {
				if _, ok := optionIDs[snapshot.ResolvedOptionID]; ok {
					return selectedPermissionOutcome(snapshot.ResolvedOptionID), nil
				}
			}
			return cancelledPermissionOutcome(), nil
		}
		a.metric("permission_open")
	}

	timeout := a.permissionWaitTimeout()
	var timerC <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		timerC = timer.C
	}
	client := a.currentClient()
	var clientDone <-chan struct{}
	if client != nil {
		clientDone = client.Done()
	}
	select {
	case choice := <-pending.choices:
		a.removePendingPermission(noticeID)
		if choice.cancelled || choice.optionID == "" {
			a.metric("permission_cancelled")
			return cancelledPermissionOutcome(), nil
		}
		a.metric("permission_selected")
		return selectedPermissionOutcome(choice.optionID), nil
	case <-timerC:
		a.metric("permission_expired")
		if manager != nil {
			manager.expire(noticeID)
		}
		a.cancelPermission(noticeID)
		a.removePendingPermission(noticeID)
		return cancelledPermissionOutcome(), nil
	case <-ctx.Done():
		a.metric("permission_cancelled")
		if manager != nil {
			manager.Cancel(noticeID, "turn cancelled")
		}
		a.cancelPermission(noticeID)
		a.removePendingPermission(noticeID)
		return cancelledPermissionOutcome(), nil
	case <-clientDone:
		a.metric("permission_cancelled")
		a.removePendingPermission(noticeID)
		return cancelledPermissionOutcome(), nil
	}
}

func (a *ACPAdapter) permissionWaitTimeout() time.Duration {
	if a.permTO <= 0 {
		return 0
	}
	if a.notices != nil {
		// Let the NoticeManager's TTL expire first so the user-visible notice
		// reaches status=expired before the transport answers cancelled.
		return a.permTO + 5*time.Second
	}
	return a.permTO
}

func (a *ACPAdapter) currentClient() *acpClient {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.client
}

func (a *ACPAdapter) currentChoice(noticeID string) *acpPermissionChoice {
	a.mu.Lock()
	defer a.mu.Unlock()
	pending := a.pendingPermissions[noticeID]
	if pending == nil || !pending.resolved || pending.resolvedOption == "" {
		return nil
	}
	return &acpPermissionChoice{optionID: pending.resolvedOption}
}

func (a *ACPAdapter) removePendingPermission(noticeID string) {
	a.mu.Lock()
	pending := a.pendingPermissions[noticeID]
	delete(a.pendingPermissions, noticeID)
	if pending != nil {
		if session := a.sessions[pending.nativeSession]; session != nil {
			delete(session.pendingCommands, noticeID)
		}
	}
	a.mu.Unlock()
}

func (a *ACPAdapter) rpcErrorf(format string, args ...any) {
	if a.logger != nil {
		a.logger.Warn("ACP permission request failed", "agent", a.cfg.Name, "error", fmt.Sprintf(format, args...))
	}
}

func (a *ACPAdapter) cancelPermission(noticeID string) {
	a.mu.Lock()
	pending := a.pendingPermissions[noticeID]
	if pending == nil || pending.resolved {
		a.mu.Unlock()
		return
	}
	pending.resolved = true
	pending.resolvedOption = ""
	select {
	case pending.choices <- acpPermissionChoice{cancelled: true}:
	default:
	}
	a.mu.Unlock()
}

// RespondPermission maps a validated notice option id into the ACP response
// selected earlier by session/request_permission. An empty option id means the
// notice was cancelled or expired, which must answer ACP with cancelled.
func (a *ACPAdapter) RespondPermission(noticeID, optionID string) error {
	noticeID = strings.TrimSpace(noticeID)
	optionID = strings.TrimSpace(optionID)
	a.mu.Lock()
	pending := a.pendingPermissions[noticeID]
	if pending == nil {
		a.mu.Unlock()
		return &commandError{Code: "notice_not_found", Err: errors.New("permission notice does not exist or is already resolved")}
	}
	if pending.resolved {
		if pending.resolvedOption == optionID && optionID != "" {
			a.mu.Unlock()
			return nil
		}
		a.mu.Unlock()
		return &commandError{Code: "notice_not_open", Err: errors.New("permission notice was already resolved")}
	}
	if optionID == "" {
		a.mu.Unlock()
		return &commandError{Code: "invalid_option", Err: errors.New("optionId is required")}
	}
	if _, ok := pending.options[optionID]; !ok {
		a.mu.Unlock()
		return &commandError{Code: "invalid_option", Err: errors.New("optionId is not offered by this permission request")}
	}
	pending.resolved = true
	pending.resolvedOption = optionID
	select {
	case pending.choices <- acpPermissionChoice{optionID: optionID}:
	default:
	}
	a.mu.Unlock()
	return nil
}

func (a *ACPAdapter) cancelPendingForSession(nativeSessionID, reason string) {
	a.mu.Lock()
	ids := make([]string, 0, len(a.pendingPermissions))
	for noticeID, pending := range a.pendingPermissions {
		if pending.nativeSession == nativeSessionID {
			ids = append(ids, noticeID)
		}
	}
	manager := a.notices
	a.mu.Unlock()
	for _, noticeID := range ids {
		a.cancelPermission(noticeID)
		if manager != nil {
			manager.Cancel(noticeID, reason)
		}
	}
}

func (a *ACPAdapter) expirePendingForSession(nativeSessionID string) {
	a.mu.Lock()
	ids := make([]string, 0, len(a.pendingPermissions))
	for noticeID, pending := range a.pendingPermissions {
		if pending.nativeSession == nativeSessionID {
			ids = append(ids, noticeID)
		}
	}
	manager := a.notices
	a.mu.Unlock()
	for _, noticeID := range ids {
		a.cancelPermission(noticeID)
		if manager != nil {
			manager.expire(noticeID)
		}
	}
}

func (a *ACPAdapter) cancelAllPending(reason string) {
	a.mu.Lock()
	ids := make([]string, 0, len(a.pendingPermissions))
	for noticeID := range a.pendingPermissions {
		ids = append(ids, noticeID)
	}
	manager := a.notices
	a.mu.Unlock()
	for _, noticeID := range ids {
		a.cancelPermission(noticeID)
		if manager != nil {
			manager.Cancel(noticeID, reason)
		}
	}
}

func acpPermissionToolCallDetails(toolCall map[string]json.RawMessage) map[string]any {
	details := map[string]any{}
	for _, key := range []string{"toolCallId", "title", "kind", "status", "locations"} {
		if raw, ok := toolCall[key]; ok {
			if value, err := acpAnyValue(raw); err == nil {
				details[key] = truncateJSONValue(value, 16<<10)
			}
		}
	}
	if raw, ok := toolCall["rawInput"]; ok {
		details["rawInput"] = redactACPRaw(raw, 64<<10)
	}
	return details
}

func selectedPermissionOutcome(optionID string) map[string]any {
	return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": optionID}}
}

func cancelledPermissionOutcome() map[string]any {
	return map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
}

func acpOptionStyle(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "allow_once", "allow_always":
		return "primary"
	case "reject_once", "reject_always":
		return "danger"
	default:
		return "secondary"
	}
}
