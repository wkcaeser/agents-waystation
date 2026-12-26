package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// appServerApprovalPolicy maps the product permission modes onto Codex's
// approval policy. The sandbox alone does not decide whether Codex asks for
// confirmation: "untrusted" asks before nearly every command, so a session
// explicitly set to Full access still showed an approval card for every tool
// call. Full access therefore runs with approvals disabled. The sandboxed
// modes keep the explicit-approval behavior they had before; their label is
// about file scope, not about skipping the approval prompt.
func appServerApprovalPolicy(permissionMode string) string {
	switch strings.TrimSpace(permissionMode) {
	case permissionFullAccess:
		return "never"
	default:
		return "untrusted"
	}
}

// appServerNotice is a provider mapping for one incoming app-server request.
// The NoticeOpen carries the public contract; decide maps a validated option to
// the exact JSON-RPC response body.
type appServerNotice struct {
	open   NoticeOpen
	decide func(NoticeDecision) (any, error)
}

func buildAppServerNotice(method string, params json.RawMessage) (appServerNotice, bool, error) {
	switch method {
	case "item/commandExecution/requestApproval":
		notice, err := commandApprovalNotice(params)
		return notice, true, err
	case "item/fileChange/requestApproval":
		notice, err := fileChangeApprovalNotice(params)
		return notice, true, err
	case "item/permissions/requestApproval":
		notice, err := permissionsApprovalNotice(params)
		return notice, true, err
	case "item/tool/requestUserInput":
		notice, err := userInputNotice(params)
		return notice, true, err
	default:
		return appServerNotice{}, false, nil
	}
}

type appServerCommandApprovalParams struct {
	Kind                        string            `json:"kind"`
	ThreadID                    string            `json:"threadId"`
	TurnID                      string            `json:"turnId"`
	ItemID                      string            `json:"itemId"`
	ApprovalID                  string            `json:"approvalId"`
	Command                     string            `json:"command"`
	Cwd                         string            `json:"cwd"`
	Reason                      string            `json:"reason"`
	StartedAtMS                 int64             `json:"startedAtMs"`
	CommandActions              json.RawMessage   `json:"commandActions"`
	AvailableDecisions          []json.RawMessage `json:"availableDecisions"`
	ProposedExecpolicyAmendment []string          `json:"proposedExecpolicyAmendment"`
}

func commandApprovalNotice(params json.RawMessage) (appServerNotice, error) {
	var value appServerCommandApprovalParams
	if err := json.Unmarshal(params, &value); err != nil {
		return appServerNotice{}, fmt.Errorf("decode command approval request: %w", err)
	}
	options, decisionByOption := approvalOptions(value.AvailableDecisions)
	title := "Run command?"
	body := strings.TrimSpace(value.Command)
	if body == "" {
		body = strings.TrimSpace(value.Reason)
	}
	details := map[string]any{
		"itemId": value.ItemID, "turnId": value.TurnID, "threadId": value.ThreadID,
		"command": value.Command, "cwd": value.Cwd, "reason": value.Reason,
		"kind": value.Kind, "startedAtMs": value.StartedAtMS,
	}
	if len(value.CommandActions) > 0 {
		details["commandActions"] = value.CommandActions
	}
	if len(value.ProposedExecpolicyAmendment) > 0 {
		details["proposedExecpolicyAmendment"] = value.ProposedExecpolicyAmendment
	}
	dedupeKey := fmt.Sprintf("command|%s|%s|%s|%s", value.ThreadID, value.TurnID, value.ItemID, value.ApprovalID)
	return appServerNotice{
		open: NoticeOpen{
			Kind: NoticeKindCommandApproval, Title: title, Body: body, Options: options,
			Details: details, DedupeKey: dedupeKey, TTL: NoNoticeTTL,
		},
		decide: func(decision NoticeDecision) (any, error) {
			return approvalDecision(decision, decisionByOption)
		},
	}, nil
}

type appServerFileChangeApprovalParams struct {
	ItemID      string `json:"itemId"`
	ThreadID    string `json:"threadId"`
	TurnID      string `json:"turnId"`
	Reason      string `json:"reason"`
	GrantRoot   string `json:"grantRoot"`
	StartedAtMS int64  `json:"startedAtMs"`
}

func fileChangeApprovalNotice(params json.RawMessage) (appServerNotice, error) {
	var value appServerFileChangeApprovalParams
	if err := json.Unmarshal(params, &value); err != nil {
		return appServerNotice{}, fmt.Errorf("decode file change approval request: %w", err)
	}
	decisionByOption := map[string]json.RawMessage{
		"accept":           json.RawMessage(`"accept"`),
		"acceptForSession": json.RawMessage(`"acceptForSession"`),
		"deny":             json.RawMessage(`"decline"`),
		"cancel":           json.RawMessage(`"cancel"`),
	}
	body := strings.TrimSpace(value.Reason)
	if body == "" {
		body = "Codex wants to apply file changes."
	}
	details := map[string]any{
		"itemId": value.ItemID, "turnId": value.TurnID, "threadId": value.ThreadID,
		"reason": value.Reason, "grantRoot": value.GrantRoot, "startedAtMs": value.StartedAtMS,
	}
	return appServerNotice{
		open: NoticeOpen{
			Kind: NoticeKindFileChangeApproval, Title: "Apply file changes?", Body: body,
			Options:   []NoticeOption{{ID: "accept", Label: "Allow once", Style: "primary"}, {ID: "acceptForSession", Label: "Allow for session", Style: "secondary"}, {ID: "deny", Label: "Deny", Style: "danger"}, {ID: "cancel", Label: "Cancel", Style: "danger"}},
			Details:   details,
			DedupeKey: fmt.Sprintf("file|%s|%s|%s", value.ThreadID, value.TurnID, value.ItemID),
			TTL:       NoNoticeTTL,
		},
		decide: func(decision NoticeDecision) (any, error) {
			return approvalDecision(decision, decisionByOption)
		},
	}, nil
}

type appServerPermissionsApprovalParams struct {
	Cwd         string          `json:"cwd"`
	ItemID      string          `json:"itemId"`
	ThreadID    string          `json:"threadId"`
	TurnID      string          `json:"turnId"`
	Reason      string          `json:"reason"`
	Permissions json.RawMessage `json:"permissions"`
	StartedAtMS int64           `json:"startedAtMs"`
}

func permissionsApprovalNotice(params json.RawMessage) (appServerNotice, error) {
	var value appServerPermissionsApprovalParams
	if err := json.Unmarshal(params, &value); err != nil {
		return appServerNotice{}, fmt.Errorf("decode permissions approval request: %w", err)
	}
	permissions := value.Permissions
	if len(permissions) == 0 || string(permissions) == "null" {
		permissions = json.RawMessage(`{}`)
	}
	body := strings.TrimSpace(value.Reason)
	if body == "" {
		body = "Codex requests additional permissions."
	}
	details := map[string]any{
		"itemId": value.ItemID, "turnId": value.TurnID, "threadId": value.ThreadID,
		"cwd": value.Cwd, "reason": value.Reason, "permissions": permissions, "startedAtMs": value.StartedAtMS,
	}
	return appServerNotice{
		open: NoticeOpen{
			Kind: NoticeKindPermissions, Title: "Grant additional permissions?", Body: body,
			Options:   []NoticeOption{{ID: "accept", Label: "Allow", Style: "primary"}, {ID: "deny", Label: "Deny", Style: "danger"}},
			Details:   details,
			DedupeKey: fmt.Sprintf("permissions|%s|%s|%s", value.ThreadID, value.TurnID, value.ItemID),
			TTL:       NoNoticeTTL,
		},
		decide: func(decision NoticeDecision) (any, error) {
			if decision.TimedOut || decision.Cancelled || decision.OptionID == "deny" {
				return map[string]any{"permissions": map[string]any{}, "scope": "turn"}, nil
			}
			if decision.OptionID != "accept" {
				return nil, noticeCommandError("invalid_option", "permissions notice only supports accept or deny")
			}
			return map[string]any{"permissions": permissions, "scope": "turn"}, nil
		},
	}, nil
}

type appServerUserInputParams struct {
	ItemID     string            `json:"itemId"`
	ThreadID   string            `json:"threadId"`
	TurnID     string            `json:"turnId"`
	IsBlocking bool              `json:"isBlocking"`
	Questions  []json.RawMessage `json:"questions"`
}

type appServerUserInputOption struct {
	Label       string `json:"label"`
	Description string `json:"description"`
}

type appServerUserInputQuestion struct {
	ID       string                     `json:"id"`
	Header   string                     `json:"header"`
	Question string                     `json:"question"`
	IsOther  bool                       `json:"isOther"`
	IsSecret bool                       `json:"isSecret"`
	Options  []appServerUserInputOption `json:"options"`
}

func userInputNotice(params json.RawMessage) (appServerNotice, error) {
	var value appServerUserInputParams
	if err := json.Unmarshal(params, &value); err != nil {
		return appServerNotice{}, fmt.Errorf("decode user input request: %w", err)
	}
	questions := make([]any, 0, len(value.Questions))
	fields := make([]any, 0, len(value.Questions))
	questionIDs := make(map[string]struct{}, len(value.Questions))
	title := "Input requested"
	body := ""
	for _, raw := range value.Questions {
		var question map[string]any
		if json.Unmarshal(raw, &question) != nil {
			question = map[string]any{"raw": json.RawMessage(raw)}
		}
		questions = append(questions, question)

		var typed appServerUserInputQuestion
		if err := json.Unmarshal(raw, &typed); err != nil || typed.ID == "" {
			continue
		}
		questionIDs[typed.ID] = struct{}{}
		label := strings.TrimSpace(typed.Header)
		if label == "" {
			label = strings.TrimSpace(typed.Question)
		}
		field := map[string]any{"name": typed.ID, "label": label, "type": "input", "required": true}
		if len(typed.Options) > 0 {
			options := make([]any, 0, len(typed.Options))
			for _, option := range typed.Options {
				options = append(options, map[string]any{
					"value": option.Label, "label": option.Label, "description": option.Description,
				})
			}
			field["type"] = "select"
			field["options"] = options
		}
		fields = append(fields, field)
		if body == "" {
			body = strings.TrimSpace(typed.Question)
		}
		if title == "Input requested" && strings.TrimSpace(typed.Header) != "" {
			title = strings.TrimSpace(typed.Header)
		}
	}
	details := map[string]any{
		"itemId": value.ItemID, "turnId": value.TurnID, "threadId": value.ThreadID,
		"isBlocking": value.IsBlocking, "questions": questions, "fields": fields,
	}
	return appServerNotice{
		open: NoticeOpen{
			Kind: NoticeKindQuestion, Title: title, Body: body,
			// The client-side contract is a single synthetic submit option; the
			// responseJson object is the adapter-defined answer payload.
			Options:   []NoticeOption{{ID: "submit", Label: "提交", Style: "primary"}},
			Details:   details,
			DedupeKey: fmt.Sprintf("question|%s|%s|%s", value.ThreadID, value.TurnID, value.ItemID),
			TTL:       NoNoticeTTL,
		},
		decide: func(decision NoticeDecision) (any, error) {
			if decision.TimedOut || decision.Cancelled {
				return map[string]any{"answers": map[string]any{}}, nil
			}
			switch decision.OptionID {
			case "submit":
				// The client sends provider-neutral {fieldName: value}. Codex
				// expects {"answers": {<questionId>: {"answers": [<string>...]}}},
				// so the adapter owns this translation.
				var response map[string]json.RawMessage
				if err := json.Unmarshal([]byte(decision.ResponseJSON), &response); err != nil || response == nil {
					return nil, noticeCommandError("invalid_payload", "question responseJson must be a JSON object")
				}
				answers := make(map[string]any, len(response))
				for id, raw := range response {
					if _, ok := questionIDs[id]; !ok {
						return nil, noticeCommandError("invalid_payload", "question response contains an unknown question id")
					}
					var single string
					if err := json.Unmarshal(raw, &single); err == nil {
						answers[id] = map[string]any{"answers": []string{single}}
						continue
					}
					var values []string
					if err := json.Unmarshal(raw, &values); err == nil {
						answers[id] = map[string]any{"answers": values}
						continue
					}
					return nil, noticeCommandError("invalid_payload", "question answers must be strings or arrays of strings")
				}
				return map[string]any{"answers": answers}, nil
			default:
				return nil, noticeCommandError("invalid_option", "question notice only supports submit")
			}
		},
	}, nil
}

// approvalOptionID maps the native decision vocabulary to the provider-neutral
// Notice option ids. Deny is spelled "decline" on the wire; Cancel is the abort
// decision and is deliberately a different option.
func approvalOptionID(decision string) string {
	if decision == "decline" {
		return "deny"
	}
	return decision
}

func approvalOptions(decisions []json.RawMessage) ([]NoticeOption, map[string]json.RawMessage) {
	options := make([]NoticeOption, 0, len(decisions)+1)
	byOption := map[string]json.RawMessage{}
	for _, raw := range decisions {
		var value string
		if err := json.Unmarshal(raw, &value); err == nil {
			if value == "timed_out" {
				continue
			}
			id := approvalOptionID(value)
			if _, ok := byOption[id]; ok {
				continue
			}
			byOption[id] = raw
			options = append(options, approvalOption(id))
			continue
		}
		var object map[string]json.RawMessage
		if err := json.Unmarshal(raw, &object); err != nil || len(object) != 1 {
			continue
		}
		for key := range object {
			id := approvalOptionID(key)
			if _, ok := byOption[id]; ok {
				continue
			}
			byOption[id] = raw
			options = append(options, NoticeOption{ID: id, Label: approvalLabel(id), Style: optionStyle(id)})
		}
	}
	if len(options) == 0 {
		for _, value := range []string{"accept", "decline", "cancel"} {
			id := approvalOptionID(value)
			raw, _ := json.Marshal(value)
			byOption[id] = raw
			options = append(options, approvalOption(id))
		}
	}
	// Codex 0.167.0's availableDecisions lists the approval variants and the
	// abort decision but omits decline even though the protocol's response
	// vocabulary accepts it ("User denied the command. The agent will continue
	// the turn."). Deny is therefore always offered and sent as "decline".
	if _, ok := byOption["deny"]; !ok {
		byOption["deny"] = json.RawMessage(`"decline"`)
		deny := approvalOption("deny")
		inserted := false
		for index, option := range options {
			if option.ID == "cancel" {
				options = append(options[:index], append([]NoticeOption{deny}, options[index:]...)...)
				inserted = true
				break
			}
		}
		if !inserted {
			options = append(options, deny)
		}
	}
	return options, byOption
}

func approvalOption(value string) NoticeOption {
	return NoticeOption{ID: value, Label: approvalLabel(value), Style: optionStyle(value)}
}

func approvalLabel(value string) string {
	switch value {
	case "accept":
		return "Allow once"
	case "acceptForSession":
		return "Allow for session"
	case "acceptWithExecpolicyAmendment":
		return "Allow and remember"
	case "applyNetworkPolicyAmendment":
		return "Allow host"
	case "deny", "decline":
		return "Deny"
	case "cancel":
		return "Cancel"
	default:
		return titleCase(value)
	}
}

func optionStyle(value string) string {
	switch value {
	case "accept", "acceptForSession", "acceptWithExecpolicyAmendment", "applyNetworkPolicyAmendment":
		return "primary"
	case "deny", "decline", "cancel":
		return "danger"
	default:
		return "secondary"
	}
}

func approvalDecision(decision NoticeDecision, byOption map[string]json.RawMessage) (any, error) {
	if decision.TimedOut || decision.Cancelled {
		if raw, ok := byOption["cancel"]; ok {
			return map[string]any{"decision": raw}, nil
		}
		if raw, ok := byOption["decline"]; ok {
			return map[string]any{"decision": raw}, nil
		}
		return map[string]any{"decision": json.RawMessage(`"cancel"`)}, nil
	}
	raw, ok := byOption[decision.OptionID]
	if !ok {
		return nil, noticeCommandError("invalid_option", "option is not available for this approval")
	}
	return map[string]any{"decision": raw}, nil
}

// appServerTurn consumes notifications for one thread/turn and publishes
// incoming approval requests through the NoticeManager.
type appServerTurn struct {
	client    *appServerClient
	manager   *NoticeManager
	sessionID string

	mu          sync.Mutex
	threadID    string
	turnID      string
	status      string
	turnError   string
	lastMessage string
	lastItemID  string
	delta       string
	deltaItemID string
	closedErr   error
	done        chan struct{}
	finishOnce  sync.Once
	// onDelta publishes incremental assistant text. final is true when the
	// turn/completed item carries the complete message.
	onDelta func(itemID, text string, final bool)
}

func newAppServerTurn(client *appServerClient, manager *NoticeManager, sessionID string) *appServerTurn {
	return &appServerTurn{client: client, manager: manager, sessionID: sessionID, done: make(chan struct{})}
}

func (t *appServerTurn) setThreadID(threadID string) {
	t.mu.Lock()
	t.threadID = threadID
	t.mu.Unlock()
}

func (t *appServerTurn) setSessionID(sessionID string) {
	t.mu.Lock()
	t.sessionID = sessionID
	t.mu.Unlock()
}

func (t *appServerTurn) currentSessionID() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.sessionID
}

func (t *appServerTurn) setTurnID(turnID string) {
	t.mu.Lock()
	if t.turnID == "" {
		t.turnID = turnID
	}
	t.mu.Unlock()
}

func (t *appServerTurn) matchesLocked(threadID, turnID string) bool {
	if threadID != "" && t.threadID != "" && threadID != t.threadID {
		return false
	}
	if turnID != "" {
		if t.turnID != "" && turnID != t.turnID {
			return false
		}
		t.turnID = turnID
	}
	return true
}

func (t *appServerTurn) onNotification(method string, params json.RawMessage) {
	switch method {
	case "turn/completed":
		var value struct {
			ThreadID string `json:"threadId"`
			Turn     struct {
				ID     string `json:"id"`
				Status string `json:"status"`
				Error  *struct {
					Message string `json:"message"`
				} `json:"error"`
				Items []struct {
					Type string `json:"type"`
					ID   string `json:"id"`
					Text string `json:"text"`
				} `json:"items"`
			} `json:"turn"`
		}
		if json.Unmarshal(params, &value) != nil {
			return
		}
		t.mu.Lock()
		if !t.matchesLocked(value.ThreadID, value.Turn.ID) {
			t.mu.Unlock()
			return
		}
		t.status = value.Turn.Status
		if value.Turn.Error != nil {
			t.turnError = value.Turn.Error.Message
		}
		var finalItemID, finalText string
		for _, item := range value.Turn.Items {
			if item.Type == "agentMessage" && item.Text != "" {
				t.lastMessage = item.Text
				t.lastItemID = item.ID
				finalItemID, finalText = item.ID, item.Text
			}
		}
		onDelta := t.onDelta
		t.mu.Unlock()
		if onDelta != nil && finalItemID != "" && finalText != "" {
			onDelta(finalItemID, finalText, true)
		}
		t.finish()
	case "item/completed":
		var value struct {
			ThreadID string `json:"threadId"`
			TurnID   string `json:"turnId"`
			Item     struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"item"`
		}
		if json.Unmarshal(params, &value) != nil {
			return
		}
		t.mu.Lock()
		if !t.matchesLocked(value.ThreadID, value.TurnID) {
			t.mu.Unlock()
			return
		}
		if value.Item.Type == "agentMessage" && value.Item.Text != "" {
			t.lastMessage = value.Item.Text
		}
		t.mu.Unlock()
	case "item/agentMessage/delta":
		var value struct {
			ThreadID string `json:"threadId"`
			TurnID   string `json:"turnId"`
			ItemID   string `json:"itemId"`
			Delta    string `json:"delta"`
		}
		if json.Unmarshal(params, &value) != nil {
			return
		}
		t.mu.Lock()
		if t.matchesLocked(value.ThreadID, value.TurnID) {
			t.delta += value.Delta
			if value.ItemID != "" {
				t.deltaItemID = value.ItemID
			}
			itemID, text := t.deltaItemID, t.delta
			onDelta := t.onDelta
			t.mu.Unlock()
			if onDelta != nil && itemID != "" && text != "" {
				onDelta(itemID, text, false)
			}
			return
		}
		t.mu.Unlock()
	case "error":
		var value struct {
			ThreadID string `json:"threadId"`
			TurnID   string `json:"turnId"`
			Error    struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(params, &value) != nil {
			return
		}
		t.mu.Lock()
		if value.Error.Message != "" && t.matchesLocked(value.ThreadID, value.TurnID) {
			t.turnError = value.Error.Message
		}
		t.mu.Unlock()
	}
}

func (t *appServerTurn) onRequest(id json.RawMessage, method string, params json.RawMessage) {
	notice, supported, err := buildAppServerNotice(method, params)
	if !supported {
		_ = t.client.ReplyError(id, -32601, "method is not supported by this connector")
		return
	}
	if err != nil {
		_ = t.client.ReplyError(id, -32602, err.Error())
		return
	}
	if t.manager == nil {
		_ = t.client.ReplyError(id, -32601, "interactive approvals are unavailable")
		return
	}
	t.mu.Lock()
	sessionID := t.sessionID
	t.mu.Unlock()
	notice.open.SessionID = sessionID
	// The JSON-RPC request id disambiguates two approvals for the same item
	// (for example a retried command) so each callback can be settled.
	notice.open.DedupeKey += "|rpc:" + string(id)
	notice.open.Respond = func(_ context.Context, decision NoticeDecision) error {
		result, err := notice.decide(decision)
		if err != nil {
			return err
		}
		return t.client.Reply(id, result)
	}
	snapshot, err := t.manager.Open(notice.open)
	if err != nil {
		_ = t.client.ReplyError(id, -32603, err.Error())
		return
	}
	if snapshot.Status != NoticeStatusOpen {
		// A duplicate request for an already terminal notice: settle the
		// harness callback immediately instead of leaving it hanging.
		if err := notice.open.Respond(context.Background(), NoticeDecision{Cancelled: true}); err != nil {
			_ = t.client.ReplyError(id, -32603, err.Error())
		}
	}
}

func (t *appServerTurn) onClose(err error) {
	t.mu.Lock()
	if err != nil {
		t.closedErr = err
	}
	t.mu.Unlock()
	t.finish()
}

func (t *appServerTurn) finish() {
	t.finishOnce.Do(func() { close(t.done) })
}

func (t *appServerTurn) wait(ctx context.Context) error {
	select {
	case <-t.done:
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.closedErr != nil && t.status == "" {
			return fmt.Errorf("codex app-server closed during the turn: %w", t.closedErr)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// steerCommandError carries the wire error code for one failed steer.
type steerCommandError struct {
	Code string
	Err  error
}

func (e *steerCommandError) Error() string { return e.Err.Error() }
func (e *steerCommandError) Unwrap() error { return e.Err }

// steer injects text into the active app-server turn. The RPC error is mapped
// to the wire error codes so the Server/client can fall back to the queue:
//   - no active thread/turn: session/not-running
//   - review/compact/activeTurnNotSteerable: session/steer-unavailable
//   - expectedTurnId mismatch: session/steer-stale
func (t *appServerTurn) steer(ctx context.Context, text string, _ string) error {
	t.mu.Lock()
	threadID, turnID := t.threadID, t.turnID
	t.mu.Unlock()
	if threadID == "" || turnID == "" {
		return &steerCommandError{Code: "session/not-running", Err: fmt.Errorf("codex turn is not active")}
	}
	if strings.TrimSpace(text) == "" {
		return &steerCommandError{Code: "invalid_payload", Err: fmt.Errorf("steer text is empty")}
	}
	err := t.client.Call(ctx, "turn/steer", map[string]any{
		"threadId":       threadID,
		"expectedTurnId": turnID,
		"input":          []any{map[string]any{"type": "text", "text": text}},
	}, nil)
	if err == nil {
		return nil
	}
	code := "session/steer-unavailable"
	var rpc *appServerRPCError
	if errors.As(err, &rpc) {
		message := strings.ToLower(rpc.Message)
		switch {
		case strings.Contains(message, "activeturnnotsteerable"),
			strings.Contains(message, "not steerable"),
			strings.Contains(message, "cannot steer"),
			strings.Contains(message, "review"),
			strings.Contains(message, "compact"):
			code = "session/steer-unavailable"
		case strings.Contains(message, "expectedturnid"),
			strings.Contains(message, "turn id") && strings.Contains(message, "mismatch"),
			strings.Contains(message, "stale"),
			strings.Contains(message, "already ended"):
			code = "session/steer-stale"
		}
	}
	return &steerCommandError{Code: code, Err: err}
}

func (t *appServerTurn) interrupt(ctx context.Context) error {
	t.mu.Lock()
	threadID, turnID := t.threadID, t.turnID
	t.mu.Unlock()
	if threadID == "" || turnID == "" {
		return fmt.Errorf("codex turn is not active")
	}
	return t.client.Call(ctx, "turn/interrupt", map[string]any{"threadId": threadID, "turnId": turnID}, nil)
}

func (t *appServerTurn) result() (status, message, turnError string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	message = t.lastMessage
	if message == "" {
		message = t.delta
	}
	return t.status, message, t.turnError
}

// runCodexAppServerTurn runs one turn over `codex app-server`. The returned
// bool reports whether turn/start succeeded; a false value means the caller may
// safely fall back to `codex exec` because no turn and no approval was started.
func (r *Runtime) runCodexAppServerTurn(ctx context.Context, opts appServerTurnOptions) (codexRunResult, bool, error) {
	client, err := r.startAppServer(ctx)
	if err != nil {
		return codexRunResult{}, false, fmt.Errorf("start codex app-server: %w", err)
	}
	defer client.Close()

	turn := newAppServerTurn(client, r.notices, opts.SessionID)
	var streamMu sync.Mutex
	var lastEmit time.Time
	turn.onDelta = func(itemID, text string, final bool) {
		sessionID := turn.currentSessionID()
		if sessionID == "" || itemID == "" || text == "" {
			return
		}
		streamMu.Lock()
		if !final && time.Since(lastEmit) < 80*time.Millisecond {
			streamMu.Unlock()
			return
		}
		lastEmit = time.Now()
		streamMu.Unlock()
		r.publishStreamingAssistant(sessionID, "codex_"+itemID, text)
	}
	client.SetHandlers(turn.onRequest, turn.onNotification)
	client.SetOnClose(turn.onClose)

	initCtx, cancel := context.WithTimeout(ctx, appServerInitTimeout)
	err = client.Initialize(initCtx)
	cancel()
	if err != nil {
		return codexRunResult{}, false, fmt.Errorf("initialize codex app-server: %w", err)
	}

	sandbox := strings.TrimSpace(opts.PermissionMode)
	if sandbox == "" {
		sandbox = permissionWorkspaceWrite
	}
	approvalPolicy := appServerApprovalPolicy(sandbox)
	threadCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	var thread struct {
		ID string `json:"id"`
	}
	if opts.NewSession {
		params := map[string]any{"cwd": opts.Cwd, "approvalPolicy": approvalPolicy, "sandbox": sandbox}
		if opts.Model != "" {
			params["model"] = opts.Model
		}
		var response struct {
			Thread struct {
				ID string `json:"id"`
			} `json:"thread"`
		}
		err = client.Call(threadCtx, "thread/start", params, &response)
		thread.ID = response.Thread.ID
	} else {
		params := map[string]any{"threadId": opts.NativeSessionID, "approvalPolicy": approvalPolicy, "sandbox": sandbox}
		if opts.Cwd != "" {
			params["cwd"] = opts.Cwd
		}
		if opts.Model != "" {
			params["model"] = opts.Model
		}
		var response struct {
			Thread struct {
				ID string `json:"id"`
			} `json:"thread"`
		}
		err = client.Call(threadCtx, "thread/resume", params, &response)
		thread.ID = response.Thread.ID
		if thread.ID == "" {
			thread.ID = opts.NativeSessionID
		}
	}
	cancel()
	if err != nil {
		if !opts.NewSession {
			if conflict := codexWriterConflictError(opts.NativeSessionID, err.Error()); conflict != nil {
				return codexRunResult{}, false, conflict
			}
		}
		return codexRunResult{}, false, fmt.Errorf("open Codex thread: %w", err)
	}
	if thread.ID == "" {
		return codexRunResult{}, false, fmt.Errorf("codex app-server returned an empty thread id")
	}
	sessionID := opts.SessionID
	if opts.NewSession {
		sessionID = SessionID(r.state.DeviceID, HarnessID(r.state.DeviceID, "codex", codexHarnessRoot(r.cfg.CodexHome)), thread.ID)
	}
	// A newly created Codex session has no session id until thread/start
	// returns, so runCodexCreate cannot register the run beforehand. Register it
	// here, before turn/start, so a reconcile scan cannot publish the first
	// reasoning item as a completed turn while the turn is still running.
	if run := opts.Run; run != nil && sessionID != "" && opts.NewSession {
		r.mu.Lock()
		r.running[sessionID] = run
		r.mu.Unlock()
		defer func() {
			_ = client.Close() // Release the writer before removing the active run.
			r.mu.Lock()
			if r.running[sessionID] == run {
				delete(r.running, sessionID)
			}
			r.mu.Unlock()
		}()
	}
	turn.setThreadID(thread.ID)
	turn.setSessionID(sessionID)

	result := codexRunResult{NativeSessionID: thread.ID, SessionID: sessionID, Runtime: "codex_app_server"}
	r.mu.Lock()
	if active := r.running[sessionID]; active != nil {
		active.interrupt = turn.interrupt
	}
	r.mu.Unlock()

	turnCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	inputs := make([]any, 0, 1+len(opts.ImagePaths))
	inputs = append(inputs, map[string]any{"type": "text", "text": opts.Prompt})
	for _, imagePath := range opts.ImagePaths {
		if strings.TrimSpace(imagePath) == "" {
			continue
		}
		inputs = append(inputs, map[string]any{"type": "localImage", "path": imagePath})
	}
	params := map[string]any{
		"threadId": thread.ID,
		"input":    inputs,
	}
	if opts.Model != "" {
		params["model"] = opts.Model
	}
	if opts.ReasoningEffort != "" {
		params["effort"] = opts.ReasoningEffort
	}
	if opts.Cwd != "" {
		params["cwd"] = opts.Cwd
	}
	var turnResponse struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	err = client.Call(turnCtx, "turn/start", params, &turnResponse)
	cancel()
	if err != nil {
		return result, false, fmt.Errorf("start Codex turn: %w", err)
	}
	if turnResponse.Turn.ID != "" {
		turn.setTurnID(turnResponse.Turn.ID)
	}
	r.mu.Lock()
	if active := r.running[sessionID]; active != nil {
		active.steer = func(ctx context.Context, text, clientMessageID, _ string, attachments []attachmentDescriptor) error {
			if len(attachments) > 0 {
				return &steerCommandError{Code: "session/steer-unavailable", Err: errors.New("Codex steering does not accept attachments")}
			}
			return turn.steer(ctx, text, clientMessageID)
		}
	}
	r.mu.Unlock()
	defer r.notices.CancelSession(sessionID, "harness turn finished")

	if err := turn.wait(ctx); err != nil {
		return result, true, err
	}
	status, message, turnError := turn.result()
	result.LastMessage = message
	switch status {
	case "failed":
		result.ExitCode = 1
		if turnError == "" {
			turnError = "turn failed"
		}
		return result, true, fmt.Errorf("codex turn failed: %s", turnError)
	case "interrupted":
		result.Status = "interrupted"
	}
	return result, true, nil
}

type appServerTurnOptions struct {
	SessionID       string
	NativeSessionID string
	Cwd             string
	Model           string
	ReasoningEffort string
	PermissionMode  string
	Prompt          string
	NewSession      bool
	ImagePaths      []string
	// Run, when set, is registered as the session's active run as soon as the
	// thread id is known (required for a new session, whose id does not exist
	// at command start).
	Run *activeRun
}
