package internal

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// AgentView is the additive, capability-driven agent summary exposed by
// GET /api/v1/hosts. It deliberately carries no harness-specific behaviour:
// state is derived from the descriptor's enabled flag and capabilities.
type AgentView struct {
	Harness        string   `json:"harness"`
	State          string   `json:"state"`
	Version        string   `json:"version"`
	Capabilities   []string `json:"capabilities"`
	DisabledReason string   `json:"disabledReason,omitempty"`
}

type hostWithAgents struct {
	HostView
	Agents  []AgentView     `json:"agents"`
	Metrics json.RawMessage `json:"metrics,omitempty"`
}

// --agents is additive: existing fields stay untouched and old clients ignore
// the new array. Disabled harness rows are included so a client can show
// "offline/unavailable + reason" instead of silently hiding the agent.
func (s *Server) handleHostsV1(w http.ResponseWriter, r *http.Request, user User) {
	hosts, err := s.store.ListHosts(r.Context(), user.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "could not load hosts", false, "")
		return
	}
	agents, err := s.loadAgentViews(r.Context(), user.ID)
	if err != nil {
		s.requestLogger(r.Context()).Warn("load agent views", "error", err)
	}
	metricsByHost, err := s.store.HostMetricsLatest(r.Context(), user.ID)
	if err != nil {
		s.requestLogger(r.Context()).Warn("load host metrics", "error", err)
	}
	views := make([]hostWithAgents, len(hosts))
	for i := range hosts {
		hosts[i].Online = s.hostOnline(hosts[i].ID)
		list := agents[hosts[i].ID]
		if list == nil {
			list = []AgentView{}
		}
		var metrics json.RawMessage
		if row, ok := metricsByHost[hosts[i].ID]; ok {
			metrics = row.Payload
		}
		views[i] = hostWithAgents{HostView: hosts[i], Agents: list, Metrics: metrics}
	}
	writeJSON(w, http.StatusOK, map[string]any{"hosts": views})
}

type agentRow struct {
	hostID  string
	kind    string
	version string
	enabled bool
	caps    []string
	reason  string
}

func (s *Server) loadAgentViews(ctx context.Context, userID string) (map[string][]AgentView, error) {
	rows, err := s.store.pool.Query(ctx,
		`SELECT host_id,kind,version,enabled,capabilities,catalog FROM harnesses WHERE user_id=$1 ORDER BY kind`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]AgentView{}
	for rows.Next() {
		var row agentRow
		var capsJSON, catalogJSON []byte
		if err := rows.Scan(&row.hostID, &row.kind, &row.version, &row.enabled, &capsJSON, &catalogJSON); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(capsJSON, &row.caps)
		row.reason = catalogDisabledReason(catalogJSON)
		state, reason := agentState(row.enabled, row.caps)
		if row.reason != "" {
			reason = row.reason
		}
		out[row.hostID] = append(out[row.hostID], AgentView{
			Harness: row.kind, State: state, Version: row.version,
			Capabilities: row.caps, DisabledReason: reason,
		})
	}
	return out, rows.Err()
}

// agentState derives the agent state only from declared capability. No harness
// name is inspected anywhere in the Server.
func agentState(enabled bool, capabilities []string) (string, string) {
	if !enabled {
		return "unavailable", "harness is disabled by the connector"
	}
	if !containsCapability(capabilities, "send") {
		return "read_only", "send capability is not declared by the connector"
	}
	return "ready", ""
}

func containsCapability(capabilities []string, want string) bool {
	for _, capability := range capabilities {
		if capability == want {
			return true
		}
	}
	return false
}

func catalogDisabledReason(raw []byte) string {
	if len(raw) == 0 || !json.Valid(raw) {
		return ""
	}
	var catalog struct {
		DisabledReason string `json:"disabledReason"`
	}
	if err := json.Unmarshal(raw, &catalog); err != nil {
		return ""
	}
	return strings.TrimSpace(catalog.DisabledReason)
}

// handleRenameHost changes a host's display name.
func (s *Server) handleRenameHost(w http.ResponseWriter, r *http.Request, user User) {
	hostID := strings.TrimSpace(r.PathValue("id"))
	if hostID == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "host id is required", false, "")
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error(), false, "")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "name is required", false, "")
		return
	}
	if len([]rune(name)) > 64 {
		writeError(w, http.StatusBadRequest, "invalid_request", "name must be at most 64 characters", false, "")
		return
	}
	if err := s.store.RenameHost(r.Context(), user.ID, hostID, name); errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, "host_not_found", "host does not exist", false, "")
		return
	} else if err != nil {
		s.requestLogger(r.Context()).Error("rename host", "host_id", hostID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not rename host", true, "")
		return
	}
	s.requestLogger(r.Context()).Info("host renamed", "host_id", hostID, "name", name)
	s.audit(r.Context(), user.ID, auditActionHostRename, "host", hostID, map[string]any{"name": name}, r)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "host": map[string]any{"id": hostID, "name": name}})
}

// uninstallAckTimeout bounds how long host removal waits for the Connector to
// accept a self-uninstall request. A variable so tests can shorten it.
var uninstallAckTimeout = 3 * time.Second

// requestConnectorUninstall asks an online Connector to remove itself from the
// host and reports whether it accepted. The Connector acks before acting, so a
// timeout means "offline or unsupported", not "uninstall failed".
func (s *Server) requestConnectorUninstall(ctx context.Context, connector *connectorConnV2, hostID string) bool {
	if connector == nil {
		return false
	}
	if !containsString(s.hostCapabilities(hostID), "uninstall.v1") {
		s.requestLogger(ctx).Info("connector does not support self-uninstall", "host_id", hostID)
		return false
	}
	requestID := newID()
	waiter := make(chan bool, 1)
	s.uninstallMu.Lock()
	s.uninstallWaiters[requestID] = waiter
	s.uninstallMu.Unlock()
	defer func() {
		s.uninstallMu.Lock()
		delete(s.uninstallWaiters, requestID)
		s.uninstallMu.Unlock()
	}()
	connector.enqueue(&waystationv2.ServerToConnectorFrame{RequestId: requestID,
		Body: &waystationv2.ServerToConnectorFrame_Uninstall{Uninstall: &waystationv2.ConnectorUninstallRequest{
			Reason: "host removed from account",
		}}})
	timer := time.NewTimer(uninstallAckTimeout)
	defer timer.Stop()
	select {
	case accepted := <-waiter:
		return accepted
	case <-ctx.Done():
		return false
	case <-timer.C:
		s.requestLogger(ctx).Info("connector did not ack self-uninstall in time", "host_id", hostID)
		return false
	}
}

// signalUninstallWaiter completes a pending self-uninstall request.
func (s *Server) signalUninstallWaiter(requestID string, accepted bool) {
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return
	}
	s.uninstallMu.Lock()
	waiter := s.uninstallWaiters[requestID]
	s.uninstallMu.Unlock()
	if waiter == nil {
		return
	}
	select {
	case waiter <- accepted:
	default:
	}
}

// handleDeleteHost removes a host, its connector token and every row derived
// from it (harnesses, sessions, events, queue items, commands). The live
// connector socket is closed after the transaction so the next reconnect is
// rejected by the missing token.
func (s *Server) handleDeleteHost(w http.ResponseWriter, r *http.Request, user User) {
	hostID := strings.TrimSpace(r.PathValue("id"))
	if hostID == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "host id is required", false, "")
		return
	}
	// Ownership must be proven before any uninstall request leaves the server:
	// a request for someone else's Host must not be able to uninstall it.
	if _, err := s.store.GetDevice(r.Context(), user.ID, hostID); errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, "host_not_found", "host does not exist", false, "")
		return
	} else if err != nil {
		s.requestLogger(r.Context()).Error("load host", "host_id", hostID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not load host", true, "")
		return
	}
	connector := s.hubV2.Connector(hostID)
	// Ask an online Connector to remove itself before the server forgets the
	// host, so it still has a live socket to receive the request. Offline hosts
	// keep their Connector; the response tells the client that.
	uninstalled := s.requestConnectorUninstall(r.Context(), connector, hostID)
	if err := s.store.DeleteHost(r.Context(), user.ID, hostID); errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, "host_not_found", "host does not exist", false, "")
		return
	} else if err != nil {
		s.requestLogger(r.Context()).Error("delete host", "host_id", hostID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not delete host", true, "")
		return
	}
	if connector != nil {
		s.hubV2.RemoveConnector(connector)
	}
	s.requestLogger(r.Context()).Info("host removed", "host_id", hostID, "connector_uninstall_requested", uninstalled)
	s.audit(r.Context(), user.ID, auditActionHostDelete, "host", hostID, map[string]any{"uninstalled": uninstalled}, r)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uninstalled": uninstalled})
}
