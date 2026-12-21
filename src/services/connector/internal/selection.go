package internal

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// SessionSelection is the harness-native model/effort/permission selection a
// user picked for one open session. It is persisted in the Connector index so
// the choice survives a Connector restart, and it is applied to every scan
// result before the SessionSnapshot is reported.
type SessionSelection struct {
	Model           string
	ReasoningEffort string
	PermissionMode  string
	// Web marks a DSH session opened by the DSH Web session controller. Such a
	// session's write handle belongs to DSH Web, so prompts must go through
	// session/prompt instead of the headless CLI.
	Web bool
}

func (s SessionSelection) empty() bool {
	return strings.TrimSpace(s.Model) == "" && strings.TrimSpace(s.ReasoningEffort) == "" && strings.TrimSpace(s.PermissionMode) == ""
}

func (s SessionSelection) normalized() SessionSelection {
	return SessionSelection{
		Model:           strings.TrimSpace(s.Model),
		ReasoningEffort: strings.TrimSpace(s.ReasoningEffort),
		PermissionMode:  strings.TrimSpace(s.PermissionMode),
		Web:             s.Web,
	}
}

func (r *Runtime) loadSelectionOverrides() {
	if r.index == nil {
		return
	}
	overrides, err := r.index.LoadSessionSelections()
	if err != nil {
		r.logger.Warn("load session selections", "error", err)
		return
	}
	r.mu.Lock()
	for sessionID, selection := range overrides {
		r.selectionOverrides[sessionID] = selection
	}
	r.mu.Unlock()
}

// applySelectionOverrides runs after all adapters have been merged so a
// selection.update is never lost to a scanner that cannot read the model from
// the native session file.
func (r *Runtime) applySelectionOverrides(scan *ScanResult) {
	r.mu.Lock()
	overrides := make(map[string]SessionSelection, len(r.selectionOverrides))
	for sessionID, selection := range r.selectionOverrides {
		overrides[sessionID] = selection
	}
	r.mu.Unlock()
	for index, session := range scan.Sessions {
		selection, ok := overrides[session.SessionID]
		if !ok {
			continue
		}
		updated := cloneParsedSession(session)
		if selection.Model != "" {
			updated.Model = selection.Model
		}
		if selection.ReasoningEffort != "" {
			updated.ReasoningEffort = selection.ReasoningEffort
		}
		if selection.PermissionMode != "" {
			updated.PermissionMode = selection.PermissionMode
		}
		scan.Sessions[index] = updated
		if scan.ByID != nil && scan.ByID[updated.SessionID] == session {
			scan.ByID[updated.SessionID] = updated
		}
	}
}

func (r *Runtime) selectionForSession(sessionID string) (SessionSelection, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	selection, ok := r.selectionOverrides[sessionID]
	return selection, ok
}

func (r *Runtime) selectionCatalogForSession(session *ParsedSession) (*harnessCatalog, bool) {
	r.mu.Lock()
	harnesses := append([]*HarnessDescriptor(nil), r.scan.Harnesses...)
	r.mu.Unlock()
	for _, harness := range harnesses {
		if harness.GetHarnessId() != session.HarnessID && harness.GetKind() != session.HarnessKind {
			continue
		}
		if !harnessHasCapability(harness, "selection") {
			return nil, false
		}
		var catalog harnessCatalog
		if err := json.Unmarshal([]byte(harness.GetCatalogJson()), &catalog); err != nil {
			return nil, false
		}
		return &catalog, true
	}
	return nil, false
}

func selectionOptionValues(options []catalogOption) map[string]struct{} {
	values := make(map[string]struct{}, len(options))
	for _, option := range options {
		values[strings.TrimSpace(option.Value)] = struct{}{}
	}
	return values
}

// validateSelection rejects a selection that the current catalog cannot serve,
// so a typo never reaches the harness on the next turn.
func validateSelection(catalog *harnessCatalog, revision string, selection SessionSelection) *commandError {
	if catalog == nil {
		return &commandError{Code: "unsupported_capability", Err: errors.New("this harness does not support online selection")}
	}
	if strings.TrimSpace(revision) != "" && strings.TrimSpace(catalog.Revision) != "" && strings.TrimSpace(revision) != strings.TrimSpace(catalog.Revision) {
		return &commandError{Code: "catalog_revision_conflict", Err: errors.New("the harness catalog changed; refresh and retry")}
	}
	selection = selection.normalized()
	if selection.empty() {
		return &commandError{Code: "invalid_selection", Err: errors.New("at least one of model, reasoningEffort, or permissionMode is required")}
	}
	modelField, hasModelField := catalog.Fields["model"]
	modelOptions := selectionOptionValues(modelField.Options)
	selectedModel := selection.Model
	if selectedModel != "" {
		if len(modelOptions) > 0 {
			if _, ok := modelOptions[selectedModel]; !ok {
				return &commandError{Code: "invalid_selection", Err: errors.New("model is not in the harness catalog")}
			}
		} else if !codexModelPattern.MatchString(selectedModel) || len(selectedModel) > 120 {
			return &commandError{Code: "invalid_selection", Err: errors.New("model is not a valid model id")}
		}
	} else if hasModelField && len(modelField.Options) > 0 {
		selectedModel = strings.TrimSpace(catalog.Defaults["model"])
		if selectedModel == "" {
			selectedModel = strings.TrimSpace(modelField.Options[0].Value)
		}
	}
	if selection.ReasoningEffort != "" {
		allowed := map[string]struct{}{}
		if option := findCatalogOption(modelField.Options, selectedModel); option != nil {
			for _, effort := range option.ReasoningEfforts {
				allowed[strings.TrimSpace(effort)] = struct{}{}
			}
		}
		if len(allowed) == 0 {
			if field, ok := catalog.Fields["reasoningEffort"]; ok {
				allowed = selectionOptionValues(field.Options)
			}
		}
		if len(allowed) > 0 {
			if _, ok := allowed[selection.ReasoningEffort]; !ok {
				return &commandError{Code: "invalid_selection", Err: errors.New("reasoningEffort is not supported by the selected model")}
			}
		} else if !reasoningEffortPattern.MatchString(selection.ReasoningEffort) {
			return &commandError{Code: "invalid_selection", Err: errors.New("reasoningEffort is not a valid effort id")}
		}
	}
	if selection.PermissionMode != "" {
		if field, ok := catalog.Fields["permissionMode"]; ok && len(field.Options) > 0 {
			if _, found := selectionOptionValues(field.Options)[selection.PermissionMode]; !found {
				return &commandError{Code: "invalid_selection", Err: errors.New("permissionMode is not supported by this harness")}
			}
		}
	}
	return nil
}

func findCatalogOption(options []catalogOption, value string) *catalogOption {
	for index := range options {
		if strings.TrimSpace(options[index].Value) == value {
			return &options[index]
		}
	}
	return nil
}

// applyDSHWebSelection applies a DSH model/effort/permission choice through
// the live DSH Web session controller. Any successful call makes DSH Web the
// session's writer, so the override is marked Web and later prompts must use
// session/prompt rather than the headless CLI.
func (r *Runtime) applyDSHWebSelection(ctx context.Context, session *ParsedSession, selection SessionSelection) (SessionSelection, error) {
	modelRequested := strings.TrimSpace(selection.Model) != "" || strings.TrimSpace(selection.ReasoningEffort) != ""
	permissionRequested := strings.TrimSpace(selection.PermissionMode) != ""
	if !modelRequested && !permissionRequested {
		return selection, &commandError{Code: "invalid_selection", Err: errors.New("at least one selection is required")}
	}
	if r.dshWeb == nil {
		return selection, &commandError{Code: "unsupported_capability", Err: errors.New("DSH Web is not configured")}
	}
	catalog, err := r.dshWebCatalog(ctx, false)
	if err != nil {
		if modelRequested {
			return selection, &commandError{Code: "dsh_web_unavailable", Err: err}
		}
		// A permission-only change can still use the headless CLI.
		return selection, nil
	}
	webTouched := false
	if permissionRequested {
		callCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		err = r.dshWeb.executePermission(callCtx, session.NativeSessionID, selection.PermissionMode)
		cancel()
		if err != nil {
			if webTouched {
				selection.Web = true
				r.persistSelection(session.SessionID, selection)
			}
			return selection, &commandError{Code: "dsh_web_selection_failed", Err: err}
		}
		webTouched = true
	}
	if modelRequested {
		resolved, resolveErr := resolveDSHWebSelection(catalog, selection.Model, selection.ReasoningEffort)
		if resolveErr != nil {
			if webTouched {
				selection.Web = true
				r.persistSelection(session.SessionID, selection)
			}
			return selection, &commandError{Code: "invalid_selection", Err: resolveErr}
		}
		callCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		selected, selectErr := r.dshWeb.selectModel(callCtx, session.NativeSessionID, resolved)
		cancel()
		if selectErr != nil {
			if webTouched {
				selection.Web = true
				r.persistSelection(session.SessionID, selection)
			}
			return selection, &commandError{Code: "dsh_web_selection_failed", Err: selectErr}
		}
		selection.Model = selected.Model
		selection.ReasoningEffort = selected.ReasoningEffort
		webTouched = true
	}
	if webTouched {
		selection.Web = true
	}
	return selection, nil
}

func (r *Runtime) persistSelection(sessionID string, selection SessionSelection) {
	r.mu.Lock()
	if r.selectionOverrides == nil {
		r.selectionOverrides = map[string]SessionSelection{}
	}
	r.selectionOverrides[sessionID] = selection
	r.mu.Unlock()
	if r.index != nil {
		if err := r.index.SaveSessionSelection(sessionID, selection); err != nil {
			r.logger.Warn("persist session selection", "sessionId", sessionID, "error", err)
		}
	}
}

// updateSelection implements the selection.update command. It updates the
// Connector's durable override and the in-memory session, then reports the new
// SessionSnapshot so the Server and other viewers converge.
func (r *Runtime) updateSelection(ctx context.Context, cmd *Command) (string, []byte, error) {
	var payload struct {
		CatalogRevision string `json:"catalogRevision"`
		SelectionJSON   string `json:"selectionJson"`
	}
	if err := json.Unmarshal([]byte(cmd.GetPayloadJson()), &payload); err != nil {
		return "failed", nil, &commandError{Code: "invalid_payload", Err: err}
	}
	var selection SessionSelection
	if strings.TrimSpace(payload.SelectionJSON) != "" {
		var raw struct {
			Model           string `json:"model"`
			ReasoningEffort string `json:"reasoningEffort"`
			PermissionMode  string `json:"permissionMode"`
		}
		if err := json.Unmarshal([]byte(payload.SelectionJSON), &raw); err != nil {
			return "failed", nil, &commandError{Code: "invalid_payload", Err: err}
		}
		selection = SessionSelection{Model: raw.Model, ReasoningEffort: raw.ReasoningEffort, PermissionMode: raw.PermissionMode}
	}
	r.mu.Lock()
	session := r.scan.ByID[cmd.GetSessionId()]
	r.mu.Unlock()
	if session == nil {
		return "failed", nil, &commandError{Code: "session_not_found", Err: errors.New("session not found")}
	}
	if acp := r.boundACPAdapterForSession(session.HarnessKind, session); acp != nil && r.shouldUseACPDriverForSession(session, acp) {
		return "failed", nil, &commandError{Code: "unsupported_capability", Err: errors.New("this session is driven by ACP and cannot change model selection")}
	}
	catalog, ok := r.selectionCatalogForSession(session)
	if !ok {
		return "failed", nil, &commandError{Code: "unsupported_capability", Err: errors.New("this harness does not support online selection")}
	}
	if selectionErr := validateSelection(catalog, payload.CatalogRevision, selection); selectionErr != nil {
		return "failed", nil, selectionErr
	}
	selection = selection.normalized()
	if session.HarnessKind == "dsh" {
		// Single-writer ownership is sticky: a selection update (even one that
		// only changes permissionMode) must never clear the Web ownership flag
		// persisted by an earlier DSH Web send/create.
		if existing, ok := r.selectionForSession(session.SessionID); ok && existing.Web {
			selection.Web = true
		}
		var applyErr error
		selection, applyErr = r.applyDSHWebSelection(ctx, session, selection)
		if applyErr != nil {
			return "failed", nil, applyErr
		}
	}
	r.mu.Lock()
	if r.selectionOverrides == nil {
		r.selectionOverrides = map[string]SessionSelection{}
	}
	r.selectionOverrides[session.SessionID] = selection
	if current := r.scan.ByID[session.SessionID]; current != nil {
		updated := cloneParsedSession(current)
		if selection.Model != "" {
			updated.Model = selection.Model
		}
		if selection.ReasoningEffort != "" {
			updated.ReasoningEffort = selection.ReasoningEffort
		}
		if selection.PermissionMode != "" {
			updated.PermissionMode = selection.PermissionMode
		}
		replaceSessionLocked(&r.scan, updated)
	}
	peer := r.peer
	r.mu.Unlock()
	if r.index != nil {
		if err := r.index.SaveSessionSelection(session.SessionID, selection); err != nil {
			r.logger.Warn("persist session selection", "sessionId", session.SessionID, "error", err)
		}
	}
	if peer != nil {
		r.sendMetadata(ctx, peer)
	}
	result, err := json.Marshal(map[string]any{
		"model":           selection.Model,
		"reasoningEffort": selection.ReasoningEffort,
		"permissionMode":  selection.PermissionMode,
		"catalogRevision": catalog.Revision,
		"updatedAt":       time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		return "failed", nil, &commandError{Code: "internal", Err: err}
	}
	return "succeeded", result, nil
}
