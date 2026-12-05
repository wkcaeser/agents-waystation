package internal

import (
	"context"
	"time"
)

const refreshCleanupInterval = time.Hour

// triggerRefreshTokenCleanup opportunistically deletes long-expired refresh
// rows at most once per refreshCleanupInterval. It is invoked after successful
// login/refresh, runs in a short-lived background goroutine so it never blocks
// authentication, and logs only aggregate counts/errors (no token material).
func (s *Server) triggerRefreshTokenCleanup() {
	if s == nil || s.store == nil || s.cfg.RefreshCleanupRetention <= 0 {
		return
	}
	now := time.Now()
	s.refreshCleanupMu.Lock()
	if !s.lastRefreshCleanup.IsZero() && now.Sub(s.lastRefreshCleanup) < refreshCleanupInterval {
		s.refreshCleanupMu.Unlock()
		return
	}
	s.lastRefreshCleanup = now
	s.refreshCleanupMu.Unlock()

	retention := s.cfg.RefreshCleanupRetention
	grace := s.cfg.RefreshGrace
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		deleted, err := s.store.CleanupExpiredRefreshTokens(ctx, retention, grace)
		if err != nil {
			s.requestLogger(ctx).Warn("refresh token cleanup failed", "error", err)
			return
		}
		if deleted > 0 {
			s.requestLogger(ctx).Info("refresh token cleanup", "deleted", deleted)
		}
	}()
}
