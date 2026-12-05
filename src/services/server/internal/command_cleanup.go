package internal

import (
	"context"
	"time"
)

const (
	// commandCleanupBatchSize bounds each DELETE so cleanup never holds one
	// huge transaction. The loop continues until a batch is not full.
	commandCleanupBatchSize = 500
	commandCleanupInterval  = time.Hour
)

var commandCleanupStates = []string{commandSucceeded, commandFailed, commandExpired}

// CleanupCommands deletes terminal commands older than retention. Retention is
// measured from updated_at, the last state transition, because succeeded,
// failed, and expired are normally written there when the command becomes
// terminal. Non-terminal commands are never selected: they may still have
// effects or remain queryable (result_unknown).
func (s *Store) CleanupCommands(ctx context.Context, retention time.Duration) (int64, error) {
	if retention < 0 {
		retention = 0
	}
	interval := durationInterval(retention)
	var total int64
	for {
		tag, err := s.pool.Exec(ctx, `WITH doomed AS (
				SELECT ctid FROM commands
				WHERE state = ANY($1)
				  AND updated_at < now() - $2::interval
				ORDER BY updated_at
				LIMIT $3
				FOR UPDATE SKIP LOCKED
			)
			DELETE FROM commands WHERE ctid IN (SELECT ctid FROM doomed)`,
			commandCleanupStates, interval, commandCleanupBatchSize)
		if err != nil {
			return total, err
		}
		deleted := tag.RowsAffected()
		total += deleted
		if deleted < commandCleanupBatchSize {
			break
		}
		if err := ctx.Err(); err != nil {
			return total, err
		}
	}
	return total, nil
}

// triggerCommandCleanup runs retention cleanup asynchronously at most once per
// commandCleanupInterval per process. It is called after command creation and
// after terminal results; retention <= 0 disables the timed trigger while the
// Store method remains available for explicit operational cleanup.
func (s *Server) triggerCommandCleanup() {
	if s == nil || s.store == nil || s.cfg.CommandRetention <= 0 {
		return
	}
	now := time.Now()
	s.commandCleanupMu.Lock()
	if !s.lastCommandCleanup.IsZero() && now.Sub(s.lastCommandCleanup) < commandCleanupInterval {
		s.commandCleanupMu.Unlock()
		return
	}
	s.lastCommandCleanup = now
	s.commandCleanupMu.Unlock()

	retention := s.cfg.CommandRetention
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		deleted, err := s.store.CleanupCommands(ctx, retention)
		if s.metrics != nil && deleted > 0 {
			s.metrics.CommandsCleaned.Add(float64(deleted))
		}
		if err != nil {
			s.requestLogger(ctx).Warn("command retention cleanup failed", "deleted", deleted, "error", err)
			return
		}
		if deleted > 0 {
			s.requestLogger(ctx).Info("command retention cleanup", "deleted", deleted)
		}
	}()
}
