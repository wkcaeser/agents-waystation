package internal

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

const capabilityHostMetricsDetails = "host.metrics.details.v1"

const (
	hostMetricsMaxSummaryBytes = 128 << 10
	hostMetricsMaxDetailsBytes = 512 << 10
	hostMetricsDetailsTTL      = 5 * time.Second
	hostMetricsDetailsTimeout  = 15 * time.Second
)

var errHostMetricsUnavailable = errors.New("host metrics are not available")

type hostDetailsResult struct {
	payload   json.RawMessage
	sampledAt time.Time
	errCode   string
	errMsg    string
}

type cachedHostDetails struct {
	result  hostDetailsResult
	expires time.Time
}

// hostMetricsService coordinates connector metric frames and on-demand details
// requests. Summaries are durable (latest row in PostgreSQL); details are
// ephemeral and cached briefly in memory.
type hostMetricsService struct {
	server *Server

	mu       sync.Mutex
	pending  map[string]chan hostDetailsResult
	cache    map[string]cachedHostDetails
	inflight map[string]chan struct{}
}

func newHostMetricsService(server *Server) *hostMetricsService {
	return &hostMetricsService{
		server: server, pending: map[string]chan hostDetailsResult{},
		cache: map[string]cachedHostDetails{}, inflight: map[string]chan struct{}{},
	}
}

func (s *Server) handleConnectorHostMetrics(ctx context.Context, c *connectorConnV2, frame *waystationv2.ConnectorFrame, metrics *waystationv2.HostMetricsFrame) {
	if c == nil || metrics == nil {
		return
	}
	hostID := strings.TrimSpace(metrics.GetHostId())
	if hostID != "" && hostID != c.hostID {
		s.requestLogger(ctx).Warn("connector host metrics host mismatch", "host", c.hostID, "reported_host", hostID)
		return
	}
	payload := []byte(strings.TrimSpace(metrics.GetSummaryJson()))
	if len(payload) == 0 || len(payload) > hostMetricsMaxSummaryBytes || !json.Valid(payload) {
		s.requestLogger(ctx).Warn("connector host metrics invalid payload", "host", c.hostID, "bytes", len(payload))
		return
	}
	sampledAt := time.UnixMilli(metrics.GetSampledAtUnixMs()).UTC()
	if metrics.GetSampledAtUnixMs() <= 0 {
		sampledAt = time.Now().UTC()
	}
	schemaVersion := 1
	// Keep the metric frame's schema string out of SQL; it is informational for
	// clients and already echoed in the payload.
	_ = schemaVersion
	if err := s.store.UpsertHostMetrics(ctx, c.hostID, sampledAt, 1, payload); err != nil {
		s.requestLogger(ctx).Warn("persist host metrics", "host", c.hostID, "error", err)
	}
}

func (s *Server) handleConnectorHostDetails(ctx context.Context, c *connectorConnV2, frame *waystationv2.ConnectorFrame, result *waystationv2.HostDetailsResult) {
	if c == nil || result == nil || frame.GetRequestId() == "" || s.hostMetrics == nil {
		return
	}
	payload := json.RawMessage(strings.TrimSpace(result.GetDetailsJson()))
	if len(payload) > hostMetricsMaxDetailsBytes {
		payload = nil
	}
	out := hostDetailsResult{
		payload: payload, sampledAt: time.UnixMilli(result.GetSampledAtUnixMs()).UTC(),
		errCode: result.GetErrorCode(), errMsg: result.GetErrorMessage(),
	}
	if result.GetSampledAtUnixMs() <= 0 {
		out.sampledAt = time.Now().UTC()
	}
	s.hostMetrics.resolve(frame.GetRequestId(), out)
}

func (s *hostMetricsService) resolve(requestID string, result hostDetailsResult) {
	if s == nil || requestID == "" {
		return
	}
	s.mu.Lock()
	ch := s.pending[requestID]
	delete(s.pending, requestID)
	s.mu.Unlock()
	if ch != nil {
		select {
		case ch <- result:
		default:
		}
	}
}

// hostDetails fetches the full resource view from the host's connector. The
// request is correlated by a server-generated request id over the existing
// authenticated WebSocket; a short cache avoids re-running process/Docker
// collection when the UI reopens the same host.
func (s *Server) hostDetails(ctx context.Context, userID, hostID string) (hostDetailsResult, error) {
	if s.hostMetrics == nil {
		return hostDetailsResult{}, errHostMetricsUnavailable
	}
	var owner, role string
	var revoked *time.Time
	err := s.store.pool.QueryRow(ctx, `SELECT user_id,role,revoked_at FROM devices WHERE id=$1`, hostID).Scan(&owner, &role, &revoked)
	if errors.Is(err, pgx.ErrNoRows) {
		return hostDetailsResult{}, ErrHostNotFound
	}
	if err != nil {
		return hostDetailsResult{}, err
	}
	if owner != userID {
		return hostDetailsResult{}, ErrHostForbidden
	}
	if revoked != nil || (role != "host" && role != "both") {
		return hostDetailsResult{}, ErrHostNotFound
	}
	connector := s.hubV2.Connector(hostID)
	if connector == nil {
		return hostDetailsResult{}, errHostMetricsUnavailable
	}
	if !containsCapability(s.hubV2.ConnectorCapabilities(hostID), capabilityHostMetricsDetails) {
		return hostDetailsResult{}, errHostMetricsUnavailable
	}
	s.hostMetrics.mu.Lock()
	if cached, ok := s.hostMetrics.cache[hostID]; ok && time.Now().Before(cached.expires) {
		s.hostMetrics.mu.Unlock()
		return cached.result, nil
	}
	s.hostMetrics.mu.Unlock()

	requestID := uuid.NewString()
	ch := make(chan hostDetailsResult, 1)
	s.hostMetrics.mu.Lock()
	s.hostMetrics.pending[requestID] = ch
	s.hostMetrics.mu.Unlock()
	connector.enqueue(&waystationv2.ServerToConnectorFrame{RequestId: requestID,
		Body: &waystationv2.ServerToConnectorFrame_HostDetails{HostDetails: &waystationv2.HostDetailsRequest{
			Sections: []string{"overview", "processes", "accelerators", "docker"}, MaxItems: 200,
		}}})
	timer := time.NewTimer(hostMetricsDetailsTimeout)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		s.hostMetrics.dropPending(requestID)
		return hostDetailsResult{}, ctx.Err()
	case result := <-ch:
		if result.errCode != "" {
			return hostDetailsResult{}, errors.New(strings.TrimSpace(result.errMsg))
		}
		if len(result.payload) == 0 {
			return hostDetailsResult{}, errHostMetricsUnavailable
		}
		s.hostMetrics.mu.Lock()
		s.hostMetrics.cache[hostID] = cachedHostDetails{result: result, expires: time.Now().Add(hostMetricsDetailsTTL)}
		s.hostMetrics.mu.Unlock()
		return result, nil
	case <-timer.C:
		s.hostMetrics.dropPending(requestID)
		return hostDetailsResult{}, context.DeadlineExceeded
	}
}

func (s *hostMetricsService) dropPending(requestID string) {
	s.mu.Lock()
	delete(s.pending, requestID)
	s.mu.Unlock()
}

func (s *Server) handleHostMetricsAll(w http.ResponseWriter, r *http.Request, user User) {
	rows, err := s.store.HostMetricsLatest(r.Context(), user.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "could not load host metrics", false, "")
		return
	}
	out := make(map[string]json.RawMessage, len(rows))
	for hostID, row := range rows {
		out[hostID] = row.Payload
	}
	writeJSON(w, http.StatusOK, map[string]any{"metrics": out})
}

func (s *Server) handleHostDetails(w http.ResponseWriter, r *http.Request, user User) {
	hostID := strings.TrimSpace(r.PathValue("id"))
	if hostID == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "host id is required", false, "")
		return
	}
	result, err := s.hostDetails(r.Context(), user.ID, hostID)
	switch {
	case errors.Is(err, ErrHostNotFound):
		writeError(w, http.StatusNotFound, "not_found", "host not found", false, "")
	case errors.Is(err, ErrHostForbidden):
		writeError(w, http.StatusForbidden, "forbidden", "host access denied", false, "")
	case errors.Is(err, errHostMetricsUnavailable):
		writeError(w, http.StatusServiceUnavailable, "host_metrics_unavailable", "host monitoring is offline or not supported", true, "")
	case errors.Is(err, context.DeadlineExceeded):
		writeError(w, http.StatusGatewayTimeout, "host_metrics_timeout", "host monitoring request timed out", true, "")
	case err != nil:
		writeError(w, http.StatusBadGateway, "host_metrics_failed", err.Error(), true, "")
	default:
		writeJSON(w, http.StatusOK, map[string]any{
			"details":   result.payload,
			"sampledAt": result.sampledAt.UTC().Format(time.RFC3339Nano),
		})
	}
}
