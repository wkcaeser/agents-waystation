package internal

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// Windowed session log.
//
// PostgreSQL keeps the newest complete turns plus the open turn. Older history
// is served by the Connector from the native session and never enters this log.
// Two gates reclaim space:
//
//   - gate A (this file, evictRetainedTurnsTx) runs inside the turn/end ingest
//     transaction and drops every complete turn older than the window;
//   - gate B (EventGCCandidates / DropSessionDetails) drops the whole log of a
//     session that has been idle for the configured retention window.

// evictRetainedTurnsTx deletes all events older than the keepFrom boundary,
// where keepFrom is the start_seq of the RETAIN_TURNS-th newest complete turn.
// With RETAIN_TURNS=2 the two newest complete turns and the open turn survive.
func (s *Store) evictRetainedTurnsTx(ctx context.Context, tx pgx.Tx, sessionID string) (int64, error) {
	if s.eventRetainTurns <= 0 {
		return 0, nil
	}
	var keepFrom int64
	var keepTurnID string
	err := tx.QueryRow(ctx, `SELECT start_seq, turn_id FROM session_turn_index
		WHERE session_id=$1 AND start_seq>0 AND end_seq>=start_seq
		ORDER BY start_seq DESC OFFSET $2 LIMIT 1`,
		sessionID, s.eventRetainTurns-1).Scan(&keepFrom, &keepTurnID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if keepFrom <= 0 {
		return 0, nil
	}
	tag, err := tx.Exec(ctx, `DELETE FROM session_events WHERE session_id=$1 AND seq < $2`, sessionID, keepFrom)
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM session_turn_index WHERE session_id=$1 AND start_seq < $2`, sessionID, keepFrom); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `UPDATE session_event_coverage
		SET hot_from_seq=$2, earliest_seq=$2, history_floor_turn_id=$3, updated_at=now()
		WHERE session_id=$1`, sessionID, keepFrom, keepTurnID); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `UPDATE agent_sessions SET earliest_seq=$2 WHERE id=$1`, sessionID, keepFrom); err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// EventGCCandidates returns session ids whose stored log may be dropped. A
// candidate must have a non-empty window, no recent activity (idle cutoff), no
// recent open, no active queue item and no recently busy runtime.
func (s *Store) EventGCCandidates(ctx context.Context, cutoff time.Time, limit int) ([]string, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	rows, err := s.pool.Query(ctx, `SELECT s.id
		FROM agent_sessions s
		JOIN session_event_coverage c ON c.session_id = s.id
		WHERE c.latest_seq > 0
		  AND c.hot_from_seq <= c.latest_seq
		  AND COALESCE(GREATEST(s.last_event_at, s.last_read_at, s.native_updated_at), s.created_at) < $1
		  AND NOT EXISTS (SELECT 1 FROM session_view_sync v
		                   WHERE v.session_id=s.id AND v.last_opened_at >= $1)
		  AND NOT EXISTS (SELECT 1 FROM session_queue q
		                   WHERE q.session_id=s.id AND q.state IN ('queued','dispatching'))
		  AND NOT EXISTS (SELECT 1 FROM session_runtime r
		                   WHERE r.session_id=s.id
		                     AND r.state IN ('running','waiting_approval','waiting_input')
		                     AND r.updated_at > now() - interval '30 minutes')
		ORDER BY COALESCE(GREATEST(s.last_event_at, s.last_read_at, s.native_updated_at), s.created_at)
		LIMIT $2`, cutoff, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := make([]string, 0, limit)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// DropSessionDetails removes every event of one session while keeping the
// catalog row and the read cursors. latest_seq is never rolled back: the next
// materialization continues above it so clients keep a monotonic log.
func (s *Store) DropSessionDetails(ctx context.Context, sessionID string, cutoff time.Time) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)

	var id string
	err = tx.QueryRow(ctx, `SELECT s.id
		FROM agent_sessions s
		JOIN session_event_coverage c ON c.session_id = s.id
		WHERE s.id=$1
		  AND c.latest_seq > 0
		  AND c.hot_from_seq <= c.latest_seq
		  AND COALESCE(GREATEST(s.last_event_at, s.last_read_at, s.native_updated_at), s.created_at) < $2
		  AND NOT EXISTS (SELECT 1 FROM session_view_sync v
		                   WHERE v.session_id=s.id AND v.last_opened_at >= $2)
		  AND NOT EXISTS (SELECT 1 FROM session_queue q
		                   WHERE q.session_id=s.id AND q.state IN ('queued','dispatching'))
		FOR UPDATE OF s`, sessionID, cutoff).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	if _, err := tx.Exec(ctx, `DELETE FROM session_events WHERE session_id=$1`, sessionID); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM session_turn_index WHERE session_id=$1`, sessionID); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM session_files WHERE session_id=$1`, sessionID); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM session_runtime
		WHERE session_id=$1 AND state NOT IN ('running','waiting_approval','waiting_input')`, sessionID); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE session_event_coverage
		SET hot_from_seq=latest_seq+1, earliest_seq=latest_seq+1,
		    history_floor_turn_id='', backfill_requested_at=NULL, updated_at=now()
		WHERE session_id=$1`, sessionID); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE agent_sessions
		SET earliest_seq=latest_seq+1, updated_at=now()
		WHERE id=$1`, sessionID); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// EventBytes reports the approximate size of the retained event payload. It is
// used by the global budget gate, not by billing.
func (s *Store) EventBytes(ctx context.Context) (int64, error) {
	var n int64
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(SUM(pg_column_size(data)),0) FROM session_events`).Scan(&n)
	return n, err
}

// SessionWindowStats returns retained window counters for diagnostics.
func (s *Store) SessionWindowStats(ctx context.Context, sessionID string) (events int64, bytes int64, err error) {
	err = s.pool.QueryRow(ctx, `SELECT count(*), COALESCE(SUM(pg_column_size(data)),0)
		FROM session_events WHERE session_id=$1`, sessionID).Scan(&events, &bytes)
	return events, bytes, err
}
