package internal

import (
	"context"
	"crypto/subtle"
	"net/http"
	"strings"
	"time"
)

const metricsContentType = "text/plain; version=0.0.4; charset=utf-8"

// handleMetrics exposes the Prometheus text exposition. Authorization is
// deliberately conservative: a configured WAYSTATION_METRICS_TOKEN is always
// required; without it only development exposes metrics. Unauthorized
// requests receive 404 so the endpoint is not discoverable in production.
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if s.metrics == nil || !s.metricsAuthorized(r) {
		http.NotFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	redisUp := 0.0
	if s.cache.Enabled() && s.cache.Health(ctx) == nil {
		redisUp = 1
	}
	s.metrics.RedisUp.Set(redisUp)
	if s.store != nil && s.store.Pool() != nil {
		stats := s.store.Pool().Stat()
		s.metrics.PGPoolAcquiredConns.Set(float64(stats.AcquiredConns()))
		s.metrics.PGPoolIdleConns.Set(float64(stats.IdleConns()))
		s.metrics.PGPoolTotalConns.Set(float64(stats.TotalConns()))
		s.metrics.PGPoolMaxConns.Set(float64(stats.MaxConns()))
	} else {
		s.metrics.PGPoolAcquiredConns.Set(0)
		s.metrics.PGPoolIdleConns.Set(0)
		s.metrics.PGPoolTotalConns.Set(0)
		s.metrics.PGPoolMaxConns.Set(0)
	}
	w.Header().Set("Content-Type", metricsContentType)
	w.Header().Set("Cache-Control", "no-store")
	s.metrics.Write(w)
}

func (s *Server) metricsAuthorized(r *http.Request) bool {
	token := strings.TrimSpace(s.cfg.MetricsToken)
	if token == "" {
		return s.cfg.Env == "development"
	}
	const prefix = "Bearer "
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, prefix) {
		return false
	}
	provided := strings.TrimSpace(strings.TrimPrefix(auth, prefix))
	return subtle.ConstantTimeCompare([]byte(provided), []byte(token)) == 1
}

func (s *Server) observeCommandState(kind, state string) {
	if s.metrics == nil || kind == "" || state == "" {
		return
	}
	s.metrics.CommandTransitions.WithLabelValues(kind, state).Inc()
}
