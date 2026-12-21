package internal

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type queueAddRequest struct {
	ClientItemID string          `json:"clientItemId"`
	Content      json.RawMessage `json:"content"`
	Prepend      bool            `json:"prepend"`
}

type queueRevisionRequest struct {
	Revision int64           `json:"revision"`
	Content  json.RawMessage `json:"content"`
}

// queueWriteAllowed enforces both the per-session and per-user mutation
// budgets.
func (s *Server) queueWriteAllowed(w http.ResponseWriter, r *http.Request, userID, sessionID string) bool {
	if !s.allowHTTPRateLimit(w, r, rateLimitScopeQueueUser, "user:"+userID, s.rateLimits.QueueUser) {
		return false
	}
	return s.allowHTTPRateLimit(w, r, rateLimitScopeQueueSession, "session:"+sessionID, s.rateLimits.QueueSession)
}

func (s *Server) writeQueueError(w http.ResponseWriter, err error) {
	if qe, ok := asQueueError(err); ok {
		if qe.Code == "queue_revision_conflict" && s.metrics != nil {
			s.metrics.QueueConflictTotal.Inc()
		}
		writeError(w, qe.Status, qe.Code, qe.Message, qe.Status >= 500, "")
		return
	}
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, "session_not_found", "session does not exist", false, "")
		return
	}
	writeError(w, http.StatusInternalServerError, "internal", "could not process the queue request", true, "")
}

func (s *Server) queueDisabled(w http.ResponseWriter) {
	qe := errQueueDisabled
	writeError(w, qe.Status, qe.Code, qe.Message, false, "")
}

func (s *Server) handleQueueList(w http.ResponseWriter, r *http.Request, user User) {
	if !s.queueFeatureEnabled() {
		s.queueDisabled(w)
		return
	}
	sessionID := r.PathValue("id")
	sessionID = s.canonicalSessionID(r.Context(), user.ID, sessionID)
	snapshot, err := s.store.QueueSnapshot(r.Context(), user.ID, sessionID)
	if err != nil {
		s.writeQueueError(w, err)
		return
	}
	s.recordQueueDepth(sessionID, len(snapshot.Items))
	writeJSON(w, http.StatusOK, queueSnapshotView(snapshot))
}

func (s *Server) handleQueueAdd(w http.ResponseWriter, r *http.Request, user User) {
	if !s.queueFeatureEnabled() {
		s.queueDisabled(w)
		return
	}
	sessionID := r.PathValue("id")
	sessionID = s.canonicalSessionID(r.Context(), user.ID, sessionID)
	if !s.queueWriteAllowed(w, r, user.ID, sessionID) {
		return
	}
	var body queueAddRequest
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "could not decode queue request", false, "")
		return
	}
	clientItemID := strings.TrimSpace(body.ClientItemID)
	if clientItemID == "" {
		clientItemID = strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	}
	if clientItemID == "" || len(clientItemID) > 200 {
		writeError(w, errQueuePayloadInvalid.Status, errQueuePayloadInvalid.Code, "clientItemId is required", false, "")
		return
	}
	parsed, qerr := parseQueueContent(body.Content)
	if qerr != nil {
		writeError(w, qerr.Status, qerr.Code, qerr.Message, false, "")
		return
	}
	normalized, qerr := normalizeQueueContent(parsed)
	if qerr != nil {
		writeError(w, qerr.Status, qerr.Code, qerr.Message, false, "")
		return
	}
	if err := s.store.ValidateQueueAssets(r.Context(), user.ID, parsed.AssetIDs); err != nil {
		s.writeQueueError(w, err)
		return
	}
	result, err := s.store.QueueAdd(r.Context(), user.ID, sessionID, clientItemID, normalized, parsed.AssetIDs, body.Prepend)
	if err != nil {
		s.writeQueueError(w, err)
		return
	}
	status := http.StatusCreated
	if !result.Created {
		status = http.StatusOK
	}
	if result.Created {
		s.broadcastQueueSnapshot(r.Context(), sessionID, "enqueue")
		s.kickQueue(sessionID)
	}
	s.audit(r.Context(), user.ID, auditActionQueueAdd, "session", sessionID, map[string]any{
		"itemId": result.Item.ID, "revision": result.Revision, "prepend": body.Prepend, "created": result.Created,
	}, r)
	writeJSON(w, status, map[string]any{"item": queueItemView(result.Item), "revision": result.Revision})
}

func (s *Server) handleQueueUpdate(w http.ResponseWriter, r *http.Request, user User) {
	if !s.queueFeatureEnabled() {
		s.queueDisabled(w)
		return
	}
	sessionID, itemID := r.PathValue("id"), r.PathValue("itemId")
	sessionID = s.canonicalSessionID(r.Context(), user.ID, sessionID)
	if !s.queueWriteAllowed(w, r, user.ID, sessionID) {
		return
	}
	var body queueRevisionRequest
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "could not decode queue request", false, "")
		return
	}
	if body.Revision <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "revision is required", false, "")
		return
	}
	parsed, qerr := parseQueueContent(body.Content)
	if qerr != nil {
		writeError(w, qerr.Status, qerr.Code, qerr.Message, false, "")
		return
	}
	normalized, qerr := normalizeQueueContent(parsed)
	if qerr != nil {
		writeError(w, qerr.Status, qerr.Code, qerr.Message, false, "")
		return
	}
	if err := s.store.ValidateQueueAssets(r.Context(), user.ID, parsed.AssetIDs); err != nil {
		s.writeQueueError(w, err)
		return
	}
	result, err := s.store.QueueUpdate(r.Context(), user.ID, sessionID, itemID, body.Revision, normalized, parsed.AssetIDs)
	if err != nil {
		s.writeQueueError(w, err)
		return
	}
	s.audit(r.Context(), user.ID, auditActionQueueUpdate, "session", sessionID, map[string]any{
		"itemId": result.Item.ID, "revision": result.Revision,
	}, r)
	s.broadcastQueueSnapshot(r.Context(), sessionID, "edit")
	s.kickQueue(sessionID)
	writeJSON(w, http.StatusOK, map[string]any{"item": queueItemView(result.Item), "revision": result.Revision})
}

func (s *Server) handleQueueRemove(w http.ResponseWriter, r *http.Request, user User) {
	if !s.queueFeatureEnabled() {
		s.queueDisabled(w)
		return
	}
	sessionID, itemID := r.PathValue("id"), r.PathValue("itemId")
	sessionID = s.canonicalSessionID(r.Context(), user.ID, sessionID)
	if !s.queueWriteAllowed(w, r, user.ID, sessionID) {
		return
	}
	all := strings.EqualFold(r.URL.Query().Get("all"), "true") || r.URL.Query().Get("all") == "1"
	var revision int64
	if value := strings.TrimSpace(r.URL.Query().Get("revision")); value != "" {
		parsed, err := parseInt64(value)
		if err != nil || parsed <= 0 {
			writeError(w, http.StatusBadRequest, "invalid_request", "revision must be a positive integer", false, "")
			return
		}
		revision = parsed
	}
	if !all && revision <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "revision is required", false, "")
		return
	}
	if all && itemID != "" && itemID != "all" {
		writeError(w, http.StatusBadRequest, "invalid_request", "?all=true cannot target one item", false, "")
		return
	}
	newRevision, err := s.store.QueueRemove(r.Context(), user.ID, sessionID, itemID, revision, all)
	if err != nil {
		s.writeQueueError(w, err)
		return
	}
	s.audit(r.Context(), user.ID, auditActionQueueRemove, "session", sessionID, map[string]any{
		"itemId": itemID, "revision": newRevision, "all": all,
	}, r)
	s.broadcastQueueSnapshot(r.Context(), sessionID, "remove")
	s.kickQueue(sessionID)
	writeJSON(w, http.StatusOK, map[string]any{"revision": newRevision})
}

func (s *Server) handleQueueRetry(w http.ResponseWriter, r *http.Request, user User) {
	if !s.queueFeatureEnabled() {
		s.queueDisabled(w)
		return
	}
	sessionID, itemID := r.PathValue("id"), r.PathValue("itemId")
	sessionID = s.canonicalSessionID(r.Context(), user.ID, sessionID)
	if !s.queueWriteAllowed(w, r, user.ID, sessionID) {
		return
	}
	var body queueRevisionRequest
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "could not decode queue request", false, "")
		return
	}
	if body.Revision <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "revision is required", false, "")
		return
	}
	result, err := s.store.QueueRetry(r.Context(), user.ID, sessionID, itemID, body.Revision)
	if err != nil {
		s.writeQueueError(w, err)
		return
	}
	s.audit(r.Context(), user.ID, auditActionQueueRetry, "session", sessionID, map[string]any{
		"itemId": result.Item.ID, "revision": result.Revision,
	}, r)
	s.broadcastQueueSnapshot(r.Context(), sessionID, "retry")
	s.kickQueue(sessionID)
	writeJSON(w, http.StatusOK, map[string]any{"item": queueItemView(result.Item), "revision": result.Revision})
}

// handleQueueSteer implements POST /sessions/{id}/queue/{itemId}/steer:
// atomically claim the item, send one WTP steer command, wait up to 10s for
// acceptance, and return 202 or the exact failure code.
func (s *Server) handleQueueSteer(w http.ResponseWriter, r *http.Request, user User) {
	if !s.queueFeatureEnabled() {
		s.queueDisabled(w)
		return
	}
	sessionID, itemID := r.PathValue("id"), r.PathValue("itemId")
	sessionID = s.canonicalSessionID(r.Context(), user.ID, sessionID)
	if !s.queueWriteAllowed(w, r, user.ID, sessionID) {
		return
	}
	var body queueRevisionRequest
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "could not decode queue request", false, "")
		return
	}
	if body.Revision <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "revision is required", false, "")
		return
	}
	owner, hostID, err := s.store.SessionOwner(r.Context(), sessionID)
	if err != nil || owner != user.ID {
		writeError(w, http.StatusNotFound, "session_not_found", "session does not exist", false, "")
		return
	}
	if !s.hostOnline(hostID) {
		qe := errQueueHostOffline
		writeError(w, qe.Status, qe.Code, qe.Message, true, "")
		return
	}
	if !s.queueRuntimeActive(r.Context(), sessionID) {
		qe := errQueueNotRunning
		writeError(w, qe.Status, qe.Code, qe.Message, false, "")
		return
	}
	capabilities, err := s.store.SessionHarnessCapabilities(r.Context(), user.ID, sessionID)
	if err != nil {
		s.writeQueueError(w, err)
		return
	}
	if !containsString(capabilities, "steer") || !containsString(s.hostCapabilities(hostID), "steer") {
		qe := errQueueSteerUnavailable
		if s.metrics != nil {
			s.metrics.SteerTotal.WithLabelValues("unknown", "unavailable").Inc()
		}
		writeError(w, qe.Status, qe.Code, qe.Message, false, "")
		return
	}
	item, err := s.store.GetQueueItem(r.Context(), user.ID, sessionID, itemID)
	if err != nil {
		s.writeQueueError(w, err)
		return
	}
	payload, _, buildErr := queueSteerPayload(item.Content)
	if buildErr != nil {
		writeError(w, errQueuePayloadInvalid.Status, errQueuePayloadInvalid.Code, buildErr.Error(), false, "")
		return
	}
	commandID := "queue-steer:" + newID()
	claimed, command, _, err := s.store.QueueSteerClaim(r.Context(), user.ID, sessionID, itemID, body.Revision, commandID, payload, 0)
	if err != nil {
		s.writeQueueError(w, err)
		return
	}
	s.audit(r.Context(), user.ID, auditActionQueueSteer, "session", sessionID, map[string]any{
		"itemId": itemID, "commandId": command.ID, "revision": claimed.Revision,
	}, r)
	s.broadcastQueueSnapshot(r.Context(), sessionID, "steer")
	waiter := s.registerQueueWaiter(command.ID)
	defer s.dropQueueWaiter(command.ID)
	connectorCommand, err := s.connectorCommandFor(r.Context(), user.ID, command)
	if err != nil {
		s.applyQueueCommandResult(r.Context(), command, "steer")
		s.writeQueueError(w, err)
		return
	}
	if !s.sendCommandToConnector(r.Context(), hostID, connectorCommand) {
		_, _ = s.store.RevertQueueDispatch(r.Context(), sessionID, claimed.ID, command.ID, "host_offline", "the host went offline before the steer was delivered")
		s.broadcastQueueSnapshot(r.Context(), sessionID, "host-offline")
		qe := errQueueHostOffline
		writeError(w, qe.Status, qe.Code, qe.Message, true, "")
		return
	}
	updated, markErr := s.store.MarkCommandDispatched(r.Context(), command.ID)
	if markErr == nil {
		s.observeCommandState(updated.Kind, updated.State)
	}
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	select {
	case result := <-waiter:
		switch result.State {
		case commandSucceeded, commandRunning, commandAccepted:
			if s.metrics != nil {
				s.metrics.SteerTotal.WithLabelValues("harness", "accepted").Inc()
			}
			writeJSON(w, http.StatusAccepted, map[string]any{"commandId": result.ID, "itemId": itemID})
			return
		case commandFailed:
			code, message := commandErrorFields(result.ErrorJSON)
			if code == "" {
				code = "session/steer-unavailable"
			}
			if s.metrics != nil {
				s.metrics.SteerTotal.WithLabelValues("harness", code).Inc()
			}
			status := http.StatusConflict
			if code == "host_offline" {
				status = http.StatusServiceUnavailable
			}
			writeError(w, status, code, message, status >= 500, "")
			return
		default:
			writeJSON(w, http.StatusAccepted, map[string]any{"commandId": result.ID, "itemId": itemID})
			return
		}
	case <-timer.C:
		// Acceptance timed out; the item stays dispatching until the command
		// result or lease recovery arrives.
		writeJSON(w, http.StatusAccepted, map[string]any{"commandId": command.ID, "itemId": itemID})
		return
	case <-r.Context().Done():
		writeJSON(w, http.StatusAccepted, map[string]any{"commandId": command.ID, "itemId": itemID})
		return
	}
}

// handleSessionDetail is the additive GET /api/v1/sessions/{id} that also
// returns the durable queue, which travels with the session.
func (s *Server) handleSessionDetail(w http.ResponseWriter, r *http.Request, user User) {
	sessionID := r.PathValue("id")
	session, err := s.store.GetSession(r.Context(), user.ID, sessionID)
	if err != nil {
		writeError(w, http.StatusNotFound, "session_not_found", "session does not exist", false, "")
		return
	}
	sessionID = session.ID
	var queue any
	if s.queueFeatureEnabled() {
		snapshot, snapshotErr := s.store.QueueSnapshot(r.Context(), user.ID, sessionID)
		if snapshotErr == nil {
			queue = queueSnapshotView(snapshot)
		}
	}
	body := map[string]any{
		"id": session.ID, "hostId": session.HostID, "harnessId": session.HarnessID,
		"harnessKind": session.HarnessKind, "nativeSessionId": session.NativeSessionID,
		"title": session.Title, "cwd": session.Cwd, "latestSeq": session.LatestSeq,
		"model": session.Model, "reasoningEffort": session.ReasoningEffort,
		"permissionMode": session.PermissionMode,
		"archived":       session.ArchivedAt != nil,
	}
	if runtime := s.runtimeStatusView(sessionID); runtime != nil {
		body["runtime"] = runtime
	}
	if queue != nil {
		body["queue"] = queue
	}
	writeJSON(w, http.StatusOK, body)
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if strings.EqualFold(strings.TrimSpace(value), target) {
			return true
		}
	}
	return false
}

func parseInt64(raw string) (int64, error) {
	return strconv.ParseInt(raw, 10, 64)
}

// queueSteerPayload converts stored blocks into a steer payload. The Connector
// decides whether the active harness can consume attachments for steering;
// text-only harnesses reject them with session/steer-unavailable and the queue
// row falls back to waiting for the next normal dispatch.
func queueSteerPayload(content []byte) ([]byte, []string, error) {
	var blocks []queueContentBlock
	if err := json.Unmarshal(content, &blocks); err != nil {
		return nil, nil, err
	}
	var texts []string
	assetIDs := []string{}
	for _, block := range blocks {
		switch block.Type {
		case "text":
			if block.Text != "" {
				texts = append(texts, block.Text)
			}
		case "image", "file":
			assetIDs = append(assetIDs, block.AssetID)
		}
	}
	if len(texts) == 0 && len(assetIDs) == 0 {
		return nil, assetIDs, errors.New("steer requires message content")
	}
	payload, err := json.Marshal(map[string]any{"text": strings.Join(texts, "\n\n"), "attachmentIds": assetIDs, "mode": "steer"})
	return payload, assetIDs, err
}

// handleQueueRemoveAll clears every non-terminal item (DELETE .../queue?all=true).
func (s *Server) handleQueueRemoveAll(w http.ResponseWriter, r *http.Request, user User) {
	if !s.queueFeatureEnabled() {
		s.queueDisabled(w)
		return
	}
	sessionID := r.PathValue("id")
	sessionID = s.canonicalSessionID(r.Context(), user.ID, sessionID)
	if !s.queueWriteAllowed(w, r, user.ID, sessionID) {
		return
	}
	newRevision, err := s.store.QueueRemove(r.Context(), user.ID, sessionID, "", 0, true)
	if err != nil {
		s.writeQueueError(w, err)
		return
	}
	s.audit(r.Context(), user.ID, auditActionQueueRemove, "session", sessionID, map[string]any{
		"all": true, "revision": newRevision,
	}, r)
	s.broadcastQueueSnapshot(r.Context(), sessionID, "remove")
	writeJSON(w, http.StatusOK, map[string]any{"revision": newRevision})
}
