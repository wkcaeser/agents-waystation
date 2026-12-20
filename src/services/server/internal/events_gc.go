package internal

import (
	"context"
	"time"
)

// startEventGCLoop runs the windowed-log gates:
//
//	gate A  turn retention is enforced inside ingest, no timer needed;
//	gate B  idle sessions lose their whole log after EventIdleRetention;
//	gate C  the global event budget reclaims the oldest non-subscribed logs.
//
// The loop is best-effort: a failure only means the next tick retries.
func (s *Server) startEventGCLoop() {
	if s == nil || s.store == nil || s.cfg.EventGCTick <= 0 {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.eventGCCancel = cancel
	go func() {
		// Run one pass shortly after startup so a restarted server reclaims
		// whatever accumulated while it was down.
		timer := time.NewTimer(30 * time.Second)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			s.runEventGC(ctx)
		}
		ticker := time.NewTicker(s.cfg.EventGCTick)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.runEventGC(ctx)
			}
		}
	}()
}

// runAttachmentGC deletes unreferenced attachment metadata and objects at most
// once per hour. It runs after the event GC so a log dropped in this pass is
// already gone and its assets become reclaimable on the next hour.
func (s *Server) runAttachmentGC(ctx context.Context) {
	if s == nil || s.assets == nil || s.cfg.AttachmentRetention <= 0 {
		return
	}
	s.eventGCMu.Lock()
	if !s.lastAttachmentGC.IsZero() && time.Since(s.lastAttachmentGC) < time.Hour {
		s.eventGCMu.Unlock()
		return
	}
	s.lastAttachmentGC = time.Now()
	s.eventGCMu.Unlock()

	cutoff := time.Now().UTC().Add(-s.cfg.AttachmentRetention)
	orphans, err := s.store.OrphanAttachments(ctx, cutoff, 100)
	if err != nil {
		s.logger.Warn("attachment gc query", "error", err)
		return
	}
	deleted := 0
	for _, candidate := range orphans {
		attachment, remaining, err := s.store.DeleteAttachment(ctx, candidate.UserID, candidate.ID)
		if err != nil {
			s.logger.Warn("attachment gc delete", "attachment_id", candidate.ID, "error", err)
			continue
		}
		if remaining == 0 {
			if err := s.assets.store.Delete(ctx, attachment.StorageKey); err != nil {
				s.logger.Warn("attachment gc object", "storage_key", attachment.StorageKey, "error", err)
			}
		}
		deleted++
	}
	if deleted > 0 {
		if s.metrics != nil {
			s.metrics.AttachmentsCleaned.Add(float64(deleted))
		}
		s.logger.Info("attachment gc deleted unreferenced assets", "attachments", deleted)
	}
}

// runAuditGC deletes audit rows older than the configured retention at most
// once per hour. It runs on the event-GC ticker so no separate lifecycle is
// needed; a zero retention disables it.
func (s *Server) runAuditGC(ctx context.Context) {
	if s == nil || s.store == nil || s.cfg.AuditRetention <= 0 {
		return
	}
	s.eventGCMu.Lock()
	if !s.lastAuditGC.IsZero() && time.Since(s.lastAuditGC) < time.Hour {
		s.eventGCMu.Unlock()
		return
	}
	s.lastAuditGC = time.Now()
	s.eventGCMu.Unlock()

	cutoff := time.Now().UTC().Add(-s.cfg.AuditRetention)
	var total int64
	for batch := 0; batch < 10; batch++ {
		deleted, err := s.store.DeleteAuditEventsBefore(ctx, cutoff, 1000)
		if err != nil {
			s.requestLogger(ctx).Warn("audit gc delete", "error", err)
			break
		}
		total += deleted
		if deleted < 1000 {
			break
		}
	}
	if total > 0 && s.logger != nil {
		s.logger.Info("audit gc deleted expired events", "events", total)
	}
}

// runEventGC executes one idle pass and, when the payload budget is exceeded,
// one budget pass. Sessions with a live subscription are never touched: a
// subscriber is reading that exact window.
func (s *Server) runEventGC(ctx context.Context) {
	if s == nil || s.store == nil {
		return
	}
	s.eventGCMu.Lock()
	s.lastEventGC = time.Now().UTC()
	s.eventGCMu.Unlock()

	subscribed := make(map[string]struct{})
	for _, id := range s.hubV2.SubscribedSessionIDs() {
		subscribed[id] = struct{}{}
	}
	idleRetention := s.cfg.EventIdleRetention
	dropped := 0
	if idleRetention > 0 {
		cutoff := time.Now().UTC().Add(-idleRetention)
		candidates, err := s.store.EventGCCandidates(ctx, cutoff, 200)
		if err != nil {
			s.logger.Warn("event gc candidates", "error", err)
		}
		for _, sessionID := range candidates {
			if _, live := subscribed[sessionID]; live {
				continue
			}
			ok, err := s.store.DropSessionDetails(ctx, sessionID, cutoff)
			if err != nil {
				s.logger.Warn("event gc drop", "session_id", sessionID, "error", err)
				continue
			}
			if ok {
				dropped++
			}
		}
		if dropped > 0 {
			if s.metrics != nil {
				s.metrics.SessionLogsDropped.Add(float64(dropped))
			}
			s.logger.Info("event gc dropped idle session logs", "sessions", dropped)
		}
	}
	if s.metrics != nil {
		if bytes, err := s.store.EventBytes(ctx); err == nil {
			s.metrics.EventWindowBytes.Set(float64(bytes))
		}
	}

	s.runAttachmentGC(ctx)
	s.runAuditGC(ctx)

	if s.cfg.EventGlobalBytes > 0 {
		bytes, err := s.store.EventBytes(ctx)
		if err != nil {
			s.logger.Warn("event gc size", "error", err)
			return
		}
		if bytes <= s.cfg.EventGlobalBytes {
			return
		}
		target := s.cfg.EventGlobalBytes * 8 / 10
		candidates, err := s.store.EventGCCandidates(ctx, time.Now().UTC(), 200)
		if err != nil {
			s.logger.Warn("event gc budget candidates", "error", err)
			return
		}
		budgetDropped := 0
		for _, sessionID := range candidates {
			if _, live := subscribed[sessionID]; live {
				continue
			}
			ok, err := s.store.DropSessionDetails(ctx, sessionID, time.Now().UTC())
			if err != nil || !ok {
				continue
			}
			budgetDropped++
			if budgetDropped%10 == 0 {
				if bytes, err = s.store.EventBytes(ctx); err == nil && bytes <= target {
					break
				}
			}
		}
		if bytes, err = s.store.EventBytes(ctx); err == nil && bytes > target {
			s.logger.Warn("event gc budget still above target", "bytes", bytes, "target", target)
		}
		if budgetDropped > 0 {
			if s.metrics != nil {
				s.metrics.SessionLogsDropped.Add(float64(budgetDropped))
			}
			s.logger.Info("event gc reclaimed budget", "sessions", budgetDropped)
		}
	}
}
