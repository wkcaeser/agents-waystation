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
	for _, session := range scan.Sessions {
		if session.HarnessKind != "claude" {
			continue
		}
		control, ok := controls[session.NativeSessionID]
		if !ok {
			continue
		}
		if session.Model == "" {
			session.Model = control.Model
		}
		if session.ReasoningEffort == "" {
			session.ReasoningEffort = control.ReasoningEffort
		}
		if session.PermissionMode == "" {
			session.PermissionMode = control.PermissionMode
		}
	}
}
