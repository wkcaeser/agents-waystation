package internal

import (
	"strings"
)

type claudeControlSelection struct {
	Model           string
	ReasoningEffort string
	PermissionMode  string
}

func (r *Runtime) rememberClaudeControl(nativeSessionID, model, reasoningEffort, permissionMode string) {
	if strings.TrimSpace(nativeSessionID) == "" {
		return
	}
	r.mu.Lock()
	r.claudeControls[nativeSessionID] = claudeControlSelection{
		Model: strings.TrimSpace(model), ReasoningEffort: strings.TrimSpace(reasoningEffort),
		PermissionMode: strings.TrimSpace(permissionMode),
	}
	r.mu.Unlock()
}

func (r *Runtime) applyClaudeControlSelections(scan *ScanResult) {
	r.mu.Lock()
	controls := make(map[string]claudeControlSelection, len(r.claudeControls))
	for id, control := range r.claudeControls {
		controls[id] = control
	}
	r.mu.Unlock()
	for index, session := range scan.Sessions {
		if session.HarnessKind != "claude" {
			continue
		}
		control, ok := controls[session.NativeSessionID]
		if !ok {
			continue
		}
		if session.Model != "" && session.ReasoningEffort != "" && session.PermissionMode != "" {
			continue
		}
		updated := cloneParsedSession(session)
		if updated.Model == "" {
			updated.Model = control.Model
		}
		if updated.ReasoningEffort == "" {
			updated.ReasoningEffort = control.ReasoningEffort
		}
		if updated.PermissionMode == "" {
			updated.PermissionMode = control.PermissionMode
		}
		scan.Sessions[index] = updated
		if scan.ByID != nil && scan.ByID[updated.SessionID] == session {
			scan.ByID[updated.SessionID] = updated
		}
	}
}
