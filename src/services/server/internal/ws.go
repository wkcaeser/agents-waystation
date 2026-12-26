package internal

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/coder/websocket"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// serveClientWS accepts the browser realtime socket. WTP v2 is the only wire
// version the server speaks; the subprotocol is negotiated so a stale v1 client
// fails the handshake instead of silently decoding garbage.
func (s *Server) serveClientWS(w http.ResponseWriter, r *http.Request) {
	if !s.allowHTTPRateLimit(w, r, rateLimitScopeWSConnect, "client:ip:"+s.clientIP(r), s.rateLimits.WSConnect) {
		return
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: s.cfg.Env == "development",
		OriginPatterns:     originPatterns(s.cfg.AllowedOrigins),
		Subprotocols:       []string{"waystation.v2"},
	})
	if err != nil {
		return
	}
	ws.SetReadLimit(int64(s.cfg.MaxFrameBytes))
	s.serveClientWSV2(r.Context(), ws, r)
}

func readBinary(ctx context.Context, ws *websocket.Conn) ([]byte, error) {
	typ, data, err := ws.Read(ctx)
	if err != nil {
		return nil, err
	}
	if typ != websocket.MessageBinary {
		return nil, errors.New("binary protobuf frame required")
	}
	return data, nil
}

// serveConnectorWS authenticates the connector socket and hands it to the v2
// handler. The v1 connector wire protocol is deleted; a connector that does not
// negotiate waystation.v2 is rejected by the frame decoder.
func (s *Server) serveConnectorWS(w http.ResponseWriter, r *http.Request) {
	if !s.allowHTTPRateLimit(w, r, rateLimitScopeWSConnect, "connector:ip:"+s.clientIP(r), s.rateLimits.WSConnect) {
		return
	}
	token := ""
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		token = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	}
	if token == "" {
		writeError(w, http.StatusUnauthorized, "unauthenticated", "connector token required", false, "")
		return
	}
	connector, device, err := s.store.ConnectorByToken(r.Context(), token)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "unauthenticated", "connector token is invalid", false, "")
		return
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: s.cfg.Env == "development",
		OriginPatterns:     originPatterns(s.cfg.AllowedOrigins),
		Subprotocols:       []string{"waystation.v2"},
	})
	if err != nil {
		return
	}
	ws.SetReadLimit(int64(s.cfg.MaxFrameBytes))
	// serveConnectorWSV2 closes the socket asynchronously through the connector
	// connection's RemoveConnector path, or synchronously on a handshake error
	// before a connection is registered. A second outer defer Close would wait
	// for the async close handshake and keep this handler blocked.
	s.serveConnectorWSV2(r.Context(), ws, connector, device)
}

func (s *Server) handleClientCommand(ctx context.Context, c *clientConnV2, cmd *waystationv2.CommandFrame, requestID string) {
	ctx = frameContext(ctx, requestID)
	if err := s.revalidateClientAuth(ctx, c, true); err != nil {
		c.enqueueError(requestID, "unauthorized", "authentication expired", false)
		c.close(websocket.StatusPolicyViolation, "authentication expired")
		return
	}
	if !s.allowCommandRateLimit(ctx, c, requestID) {
		return
	}
	if cmd.GetCommandId() == "" {
		c.enqueueError(requestID, "invalid_command", "commandId is required", false)
		return
	}
	hostID := cmd.GetHostId()
	sessionID := cmd.GetSessionId()
	if sessionID != "" {
		if resolved, err := s.store.ResolveSessionID(ctx, c.userID, sessionID); err == nil {
			sessionID = resolved
		}
	}
	if hostID == "" && sessionID != "" {
		_, h, err := s.store.SessionOwner(ctx, sessionID)
		if err != nil {
			c.enqueueError(requestID, "session_not_found", "session does not exist", false)
			return
		}
		hostID = h
	}
	if hostID == "" {
		c.enqueueError(requestID, "invalid_command", "hostId or sessionId is required", false)
		return
	}
	owner, err := s.store.HostOwner(ctx, hostID)
	if err != nil || owner != c.userID {
		c.enqueueError(requestID, "forbidden", "host does not belong to this account", false)
		return
	}
	if sessionID != "" {
		sessionOwner, sessionHost, err := s.store.SessionOwner(ctx, sessionID)
		if err != nil || sessionOwner != c.userID || sessionHost != hostID {
			c.enqueueError(requestID, "session_not_found", "session does not exist", false)
			return
		}
	}
	if cmd.GetCommand() != nil {
		if _, ok := cmd.GetCommand().(*waystationv2.CommandFrame_CreateSession); ok {
			if _, err := s.store.HarnessForHost(ctx, c.userID, hostID, cmd.GetHarnessId()); err != nil {
				c.enqueueError(requestID, "harness_not_found", "harness does not belong to this host", false)
				return
			}
		}
	}
	kind, payload, err := commandToConnector(cmd)
	if err != nil {
		c.enqueueError(requestID, "invalid_command", err.Error(), false)
		return
	}
	if kind == "session.access" || kind == "session.takeover" {
		if sessionID == "" {
			c.enqueueError(requestID, "invalid_command", "sessionId is required", false)
			return
		}
		if !s.hostOnline(hostID) {
			c.enqueueError(requestID, "host_offline", "the session host is offline; try again when it reconnects", true)
			return
		}
	}
	if err := s.validateCommandAttachmentsForRequest(ctx, c.userID, hostID, sessionID, kind, payload, cmd.GetCommandId(), cmd.GetClientMessageId()); err != nil {
		var attachmentErr *attachmentCommandError
		if errors.As(err, &attachmentErr) {
			c.enqueueError(requestID, attachmentErr.code, attachmentErr.message, false)
			return
		}
		s.requestLogger(ctx).Warn("validate command attachments", "command_id", cmd.GetCommandId(), "session_id", sessionID, "host_id", hostID, "error", err)
		c.enqueueError(requestID, "internal", "could not validate attachments", true)
		return
	}
	record, created, err := s.store.CreateCommand(ctx, c.userID, hostID, sessionID, kind, payload, cmd.GetCommandId(), cmd.GetClientMessageId(), s.cfg.CommandTTL)
	if errors.Is(err, ErrConflict) {
		c.enqueueError(requestID, "command_id_conflict", "commandId is already used by another command", false)
		return
	}
	if err != nil {
		c.enqueueError(requestID, "internal", "could not persist command", true)
		return
	}
	if !created {
		s.handleExistingCommand(ctx, c, record, hostID, sessionID, kind, payload, cmd.GetClientMessageId(), requestID)
		return
	}
	// Audit the accepted command from its metadata only; payloads may contain
	// prompt text or attachments and are never copied into the audit log.
	if action := auditActionForCommand(kind); action != "" {
		s.auditConn(ctx, c, c.userID, action, "command", record.ID, map[string]any{
			"commandId": record.ID, "kind": kind, "hostId": hostID, "sessionId": sessionID,
		})
	}
	if s.metrics != nil {
		s.metrics.CommandsCreated.WithLabelValues(kind).Inc()
	}
	s.requestLogger(ctx).Debug("command accepted", "command_id", record.ID, "session_id", sessionID, "host_id", hostID, "kind", kind)
	s.triggerCommandCleanup()
	s.dispatchOrQueueCommand(ctx, c, record)
}

func (s *Server) handleExistingCommand(ctx context.Context, c *clientConnV2, command Command, hostID, sessionID, kind string, payload []byte, clientMessageID, requestID string) {
	if !commandRequestMatches(command, hostID, sessionID, kind, payload, clientMessageID) {
		c.enqueueError(requestID, "command_id_conflict", "commandId is already used by a different request", false)
		return
	}
	if commandStateCanExpire(command.State) {
		expired, err := s.store.ExpireCommand(ctx, c.userID, command.ID)
		if err != nil {
			c.enqueueError(requestID, "internal", "could not expire command", true)
			return
		}
		if expired.State != command.State {
			s.observeCommandState(expired.Kind, expired.State)
			if commandStateTerminal(expired.State) {
				s.triggerCommandCleanup()
			}
		}
		command = expired
	}
	switch command.State {
	case commandSucceeded, commandFailed, commandExpired:
		c.enqueueCommandResult(commandResultFrame(command))
	case commandQueued, commandDispatched, commandResultUnknown:
		// Reuse the same command id. The Connector's durable dedupe record
		// turns this into a result query or a safe at-least-once redelivery.
		s.dispatchOrQueueCommand(ctx, c, command)
	case commandAccepted, commandRunning:
		c.enqueueCommandResult(commandResultFrame(command))
	default:
		c.enqueueError(requestID, "internal", "command is in an unsupported state", false)
	}
}

func (s *Server) dispatchOrQueueCommand(ctx context.Context, c *clientConnV2, command Command) {
	connectorCommand, err := s.connectorCommandFor(ctx, c.userID, command)
	if err != nil {
		updated, failErr := s.failCommandForAttachments(ctx, command, err)
		if failErr != nil {
			s.requestLogger(ctx).Warn("persist unresolved attachment failure", "command_id", command.ID, "session_id", command.SessionID, "error", failErr)
			c.enqueueError("", "internal", "could not resolve attachments", true)
			return
		}
		c.enqueueCommandResult(commandResultFrame(updated))
		return
	}
	if !s.sendCommandToConnector(ctx, command.HostID, connectorCommand) {
		result := commandResultFrame(command)
		if command.State == commandQueued || command.State == commandDispatched {
			result.ErrorCode = "host_offline"
			result.ErrorMessage = "host is offline; command queued"
		}
		c.enqueueCommandResult(result)
		return
	}
	updated, err := s.store.MarkCommandDispatched(ctx, command.ID)
	if err != nil {
		s.requestLogger(ctx).Warn("mark command dispatched", "command_id", command.ID, "session_id", command.SessionID, "error", err)
		updated = command
	} else {
		s.observeCommandState(updated.Kind, updated.State)
	}
	c.enqueueCommandResult(commandResultFrame(updated))
}

func commandResultFrame(command Command) *waystationv2.CommandResultFrame {
	code, message := commandErrorFields(command.ErrorJSON)
	return &waystationv2.CommandResultFrame{
		CommandId: command.ID, State: command.State, ErrorCode: code, ErrorMessage: message,
		ResultJson: string(command.ResultJSON), ClientMessageId: command.ClientMessageID,
	}
}

func commandErrorFields(raw []byte) (code, message string) {
	if len(raw) == 0 {
		return "", ""
	}
	var value struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", ""
	}
	return value.Code, value.Message
}

func commandRequestMatches(command Command, hostID, sessionID, kind string, payload []byte, clientMessageID string) bool {
	return command.HostID == hostID && command.SessionID == sessionID && command.Kind == kind &&
		command.ClientMessageID == clientMessageID && canonicalJSON(command.PayloadJSON) == canonicalJSON(payload)
}

func canonicalJSON(raw []byte) string {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return string(raw)
	}
	canonical, err := json.Marshal(value)
	if err != nil {
		return string(raw)
	}
	return string(canonical)
}

func commandToConnector(cmd *waystationv2.CommandFrame) (string, []byte, error) {
	switch value := cmd.GetCommand().(type) {
	case *waystationv2.CommandFrame_CreateSession:
		v := value.CreateSession
		payload, _ := json.Marshal(map[string]any{"cwd": v.GetCwd(), "initialText": v.GetInitialText(), "model": v.GetModel(), "reasoningEffort": v.GetReasoningEffort(), "permissionMode": v.GetPermissionMode(), "attachmentIds": v.GetAttachmentIds(), "harnessId": cmd.GetHarnessId()})
		return "session.create", payload, nil
	case *waystationv2.CommandFrame_SendMessage:
		payload, _ := json.Marshal(map[string]any{"text": value.SendMessage.GetText(), "attachmentIds": value.SendMessage.GetAttachmentIds(), "mode": value.SendMessage.GetMode()})
		return "session.send", payload, nil
	case *waystationv2.CommandFrame_InterruptSession:
		return "session.interrupt", []byte(`{}`), nil
	case *waystationv2.CommandFrame_SessionAccess:
		token := value.SessionAccess.GetTakeoverToken()
		if token == "" {
			return "session.access", []byte(`{}`), nil
		}
		if len(token) != 36 {
			return "", nil, errors.New("invalid session access token")
		}
		payload, _ := json.Marshal(map[string]string{"takeoverToken": token})
		return "session.takeover", payload, nil
	case *waystationv2.CommandFrame_RespondNotice:
		payload, _ := json.Marshal(map[string]any{"noticeId": value.RespondNotice.GetNoticeId(), "noticeRevision": value.RespondNotice.GetNoticeRevision(), "optionId": value.RespondNotice.GetOptionId(), "responseJson": value.RespondNotice.GetResponseJson()})
		return "notice.respond", payload, nil
	case *waystationv2.CommandFrame_UpdateSelection:
		payload, _ := json.Marshal(map[string]any{"catalogRevision": value.UpdateSelection.GetCatalogRevision(), "selectionJson": value.UpdateSelection.GetSelectionJson()})
		return "selection.update", payload, nil
	default:
		return "", nil, errors.New("unsupported command")
	}
}

// pushCommandResult notifies an offline account about a terminal command. It
// uses the account-scoped v2 presence signal: if any browser is online the
// realtime command result is enough.
func (s *Server) pushCommandResult(ctx context.Context, userID string, command Command) {
	if s.push == nil || command.Kind == "session.access" || s.hubV2.UserOnline(userID) {
		return
	}
	if command.State == commandSucceeded && command.Kind != "interruptSession" {
		return
	}
	title := "Agent 命令已结束"
	body := "命令 " + command.Kind + " 状态：" + command.State
	if command.SessionID != "" {
		if session, err := s.store.GetSession(ctx, userID, command.SessionID); err == nil && strings.TrimSpace(session.Title) != "" {
			body = session.Title + " · " + body
		}
	}
	s.push.notifyAsync(userID, title, body, "command:"+command.ID, "/?session="+url.QueryEscape(command.SessionID))
}

func originPatterns(origins []string) []string {
	patterns := []string{}
	seen := map[string]struct{}{}
	for _, raw := range origins {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			continue
		}
		for _, candidate := range []string{u.Host, u.Hostname()} {
			if candidate == "" {
				continue
			}
			if _, ok := seen[candidate]; ok {
				continue
			}
			seen[candidate] = struct{}{}
			patterns = append(patterns, candidate)
		}
	}
	return patterns
}
