package internal

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"
)

// Audit actions are stable, structured names. metadata carries only small
// scalar identifiers/counts/names; audit never stores prompt bodies, tokens,
// passwords, email addresses or other credentials.
const (
	auditActionRegister          = "auth.register"
	auditActionLogin             = "auth.login"
	auditActionLoginFailed       = "auth.login_failed"
	auditActionLogout            = "auth.logout"
	auditActionEmailVerified     = "auth.email_verified"
	auditActionGoogleLink        = "auth.google_link"
	auditActionPairingCodeCreate = "device.pairing_code.create"
	auditActionConnectorPair     = "connector.pair"
	auditActionHostRename        = "host.rename"
	auditActionHostDelete        = "host.delete"
	auditActionSessionArchive    = "session.archive"
	auditActionSessionUnarchive  = "session.unarchive"
	auditActionQueueAdd          = "queue.add"
	auditActionQueueUpdate       = "queue.update"
	auditActionQueueRemove       = "queue.remove"
	auditActionQueueRetry        = "queue.retry"
	auditActionQueueSteer        = "queue.steer"
	auditActionAssetUpload       = "asset.upload"
	auditActionAssetDelete       = "asset.delete"
	auditActionHostFileDownload  = "file.download"
	auditActionPushSubscribe     = "push.subscribe"
	auditActionPushUnsubscribe   = "push.unsubscribe"
	auditActionCommandCreate     = "command.create_session"
	auditActionCommandSend       = "command.send_message"
	auditActionCommandInterrupt  = "command.interrupt_session"
	auditActionCommandTakeover   = "command.take_over_session"
	auditActionCommandNotice     = "command.respond_notice"
	auditActionCommandSelection  = "command.update_selection"
)

const (
	auditWriteTimeout       = 2 * time.Second
	auditMaxActionLen       = 128
	auditMaxResourceTypeLen = 64
	auditMaxResourceIDLen   = 256
	auditMaxIPLen           = 64
	auditMaxUserAgentLen    = 512
	auditMaxMetadataKeys    = 24
	auditMaxMetadataValue   = 256
	auditMaxMetadataBytes   = 16 * 1024
)

// AuditEvent is one append-only audit record. UserID is empty for
// unauthenticated or failed events (stored as SQL NULL); it is never exposed
// through the list API, which is scoped to the authenticated user.
type AuditEvent struct {
	ID           string         `json:"id"`
	UserID       string         `json:"-"`
	Action       string         `json:"action"`
	ResourceType string         `json:"resourceType"`
	ResourceID   string         `json:"resourceId"`
	Metadata     map[string]any `json:"metadata"`
	IP           string         `json:"-"`
	UserAgent    string         `json:"-"`
	CreatedAt    time.Time      `json:"createdAt"`
}

// audit records a best-effort event for an HTTP request. It must never change
// the business response: write failures are logged at warn level and dropped,
// and a nil/closed store is a no-op.
func (s *Server) audit(ctx context.Context, userID, action, resourceType, resourceID string, metadata map[string]any, r *http.Request) {
	if s == nil {
		return
	}
	ip, userAgent := "", ""
	if r != nil {
		ip = truncateAuditText(s.clientIP(r), auditMaxIPLen)
		userAgent = truncateAuditText(strings.TrimSpace(r.UserAgent()), auditMaxUserAgentLen)
	}
	s.auditEvent(ctx, userID, action, resourceType, resourceID, metadata, ip, userAgent)
}

// auditConn records a command audit from a realtime connection, using the
// connection's captured peer address/user agent when available.
func (s *Server) auditConn(ctx context.Context, c *clientConnV2, userID, action, resourceType, resourceID string, metadata map[string]any) {
	ip, userAgent := "", ""
	if c != nil {
		ip, userAgent = c.remoteIP, c.userAgent
	}
	s.auditEvent(ctx, userID, action, resourceType, resourceID, metadata, ip, userAgent)
}

func (s *Server) auditEvent(ctx context.Context, userID, action, resourceType, resourceID string, metadata map[string]any, ip, userAgent string) {
	if s == nil {
		return
	}
	action = strings.TrimSpace(action)
	if action == "" {
		return
	}
	writer := s.auditSink
	if writer == nil {
		if s.store == nil || s.store.pool == nil {
			return
		}
		writer = s.store.AppendAuditEvent
	}
	event := AuditEvent{
		UserID:       strings.TrimSpace(userID),
		Action:       truncateAuditText(action, auditMaxActionLen),
		ResourceType: truncateAuditText(resourceType, auditMaxResourceTypeLen),
		ResourceID:   truncateAuditText(resourceID, auditMaxResourceIDLen),
		Metadata:     sanitizeAuditMetadata(metadata),
		IP:           truncateAuditText(ip, auditMaxIPLen),
		UserAgent:    truncateAuditText(userAgent, auditMaxUserAgentLen),
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// The audit write is bounded and independent of client disconnect: a slow
	// audit table must not turn a successful mutation into a timeout, and a
	// canceled request must not silently skip the event.
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), auditWriteTimeout)
	defer cancel()
	if err := writer(writeCtx, event); err != nil {
		s.requestLogger(ctx).Warn("append audit event", "action", event.Action, "error", err)
	}
}

// auditUserIDFromRequest extracts a verified user id from the access token
// without touching the database. Used by logout, whose refresh token identifies
// the session but not the account in the handler's signature.
func (s *Server) auditUserIDFromRequest(r *http.Request) string {
	if s == nil || s.auth == nil || r == nil {
		return ""
	}
	token := ""
	if cookie, err := r.Cookie("ws_session"); err == nil {
		token = cookie.Value
	}
	if token == "" {
		if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
			token = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		}
	}
	if token == "" {
		return ""
	}
	claims, err := s.auth.Parse(token)
	if err != nil {
		return ""
	}
	return claims.UserID
}

// auditLogoutUserID resolves the account for a logout event. The access token
// is preferred; when it is already expired or absent the refresh token row is
// looked up so the logout still lands in the owner's timeline. Best effort:
// returns "" when neither identifies a user.
func (s *Server) auditLogoutUserID(ctx context.Context, r *http.Request) string {
	if userID := s.auditUserIDFromRequest(r); userID != "" {
		return userID
	}
	if s == nil || s.store == nil || s.store.pool == nil || r == nil {
		return ""
	}
	refresh := refreshTokenFromRequest(r)
	if refresh == "" {
		return ""
	}
	userID, err := s.store.RefreshTokenOwner(ctx, refresh)
	if err != nil {
		return ""
	}
	return userID
}

// auditActionForCommand maps the client command kinds accepted by the WS
// command handler to their audit actions.
func auditActionForCommand(kind string) string {
	switch kind {
	case "session.create":
		return auditActionCommandCreate
	case "session.send":
		return auditActionCommandSend
	case "session.interrupt":
		return auditActionCommandInterrupt
	case "session.takeover":
		return auditActionCommandTakeover
	case "notice.respond":
		return auditActionCommandNotice
	case "selection.update":
		return auditActionCommandSelection
	default:
		return ""
	}
}

// sanitizeAuditMetadata keeps only small scalar metadata and drops keys that
// conventionally carry secrets or user content. This is defense in depth:
// call sites already pass explicit safe metadata only.
func sanitizeAuditMetadata(metadata map[string]any) map[string]any {
	out := make(map[string]any, len(metadata))
	if len(metadata) == 0 {
		return out
	}
	for key, value := range metadata {
		if len(out) >= auditMaxMetadataKeys {
			break
		}
		key = strings.TrimSpace(key)
		if key == "" || len(key) > 64 || auditMetadataKeyBlocked(strings.ToLower(key)) {
			continue
		}
		switch typed := value.(type) {
		case string:
			out[key] = truncateAuditText(typed, auditMaxMetadataValue)
		case bool:
			out[key] = typed
		case int:
			out[key] = typed
		case int32:
			out[key] = int64(typed)
		case int64:
			out[key] = typed
		case uint:
			out[key] = int64(typed)
		case uint32:
			out[key] = int64(typed)
		case uint64:
			out[key] = typed
		case float32:
			out[key] = float64(typed)
		case float64:
			out[key] = typed
		default:
			// Nested structures, byte slices and arbitrary objects could carry
			// message bodies; omit them rather than guessing.
		}
	}
	return out
}

func auditMetadataKeyBlocked(lower string) bool {
	switch lower {
	case "code", "invite", "invitecode", "pairingcode", "key", "p256dh", "auth":
		return true
	}
	for _, fragment := range []string{
		"password", "passwd", "token", "secret", "authorization", "cookie",
		"email", "prompt", "content", "text", "message", "endpoint", "credential",
	} {
		if strings.Contains(lower, fragment) {
			return true
		}
	}
	return false
}

func truncateAuditText(value string, max int) string {
	if max <= 0 || len(value) <= max {
		return value
	}
	runes := []rune(value)
	if len(runes) <= max {
		return value
	}
	return string(runes[:max])
}

// handleAuditList serves GET /api/v1/audit. The result is always scoped to the
// authenticated user; there is no admin view and no way to select another
// user's rows.
func (s *Server) handleAuditList(w http.ResponseWriter, r *http.Request, user User) {
	if s.store == nil {
		writeError(w, http.StatusInternalServerError, "internal", "could not load audit events", true, "")
		return
	}
	query := r.URL.Query()
	limit := parseListLimit(query.Get("limit"), defaultAuditListLimit, maxAuditListLimit)
	events, nextCursor, err := s.store.ListAuditEvents(r.Context(), user.ID, query.Get("action"), limit, query.Get("cursor"))
	if errors.Is(err, ErrInvalidCursor) {
		writeError(w, http.StatusBadRequest, "invalid_request", "cursor is invalid", false, "")
		return
	}
	if err != nil {
		s.requestLogger(r.Context()).Error("list audit events", "user_id", user.ID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not load audit events", true, "")
		return
	}
	body := map[string]any{"events": events}
	if nextCursor != "" {
		body["nextCursor"] = nextCursor
	}
	writeJSON(w, http.StatusOK, body)
}
