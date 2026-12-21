package internal

import (
	"context"
	"errors"
	"strings"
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
	turns, err := tx.Exec(ctx, `DELETE FROM session_turn_index WHERE session_id=$1 AND start_seq < $2`, sessionID, keepFrom)
	if err != nil {
		return 0, err
	}
	// Exactly filling the window can trim a bookkeeping prelude without
	// removing a native turn. The first turn still proves the native start.
	if _, err := tx.Exec(ctx, `UPDATE session_event_coverage
		SET hot_from_seq=$2, earliest_seq=$2, history_floor_turn_id=$3,
		    history_known_to_start=history_known_to_start AND NOT $4,
		    backfill_complete=backfill_complete AND NOT $4, updated_at=now()
		WHERE session_id=$1`, sessionID, keepFrom, keepTurnID, turns.RowsAffected() > 0); err != nil {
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
	unlock := s.LockSessionWrite(sessionID)
	defer unlock()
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
		    history_floor_turn_id='', history_known_to_start=false, backfill_complete=false,
		    backfill_requested_at=NULL, needs_repair=false, updated_at=now()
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

// SessionWindowNeedsRepair detects a damaged live window: events exist without
// any turn metadata (a partial replay got in first), or the open turn has no
// retained immediate predecessor. The latter happens when a late full-snapshot
// replay re-appended older turns above the live window and turn retention then
// evicted the actual newest complete turns.
func (s *Store) SessionWindowNeedsRepair(ctx context.Context, sessionID string) (bool, error) {
	var repairRequested bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM session_event_coverage WHERE session_id=$1 AND needs_repair
	)`, sessionID).Scan(&repairRequested); err != nil {
		return false, err
	}
	if repairRequested {
		return true, nil
	}
	var hasEvents bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM session_events WHERE session_id=$1)`, sessionID).Scan(&hasEvents); err != nil {
		return false, err
	}
	if !hasEvents {
		return false, nil
	}
	var hasTurns bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM session_turn_index WHERE session_id=$1)`, sessionID).Scan(&hasTurns); err != nil {
		return false, err
	}
	if !hasTurns {
		return true, nil
	}
	// A history-replay chunk carrying only assistant/tool events can reference
	// turns that have no row in the retained turn index (they were already
	// evicted). Those orphan events pollute the window and can displace the
	// user prompt under the frame byte budget.
	var hasOrphans bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM session_events e
		WHERE e.session_id=$1 AND e.turn_id<>''
		  AND NOT EXISTS (SELECT 1 FROM session_turn_index t
		                  WHERE t.session_id=e.session_id AND t.turn_id=e.turn_id)
	)`, sessionID).Scan(&hasOrphans); err != nil {
		return false, err
	}
	if hasOrphans {
		return true, nil
	}
	// A terminal boundary without its start (for example a step/end or
	// turn/end left behind when a connector identity migration's new start
	// boundary was rejected) materializes as an empty completed turn in the
	// client. Rebuild the window from the native session.
	var hasOrphanEnds bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM session_events e
		WHERE e.session_id=$1 AND (
			(e.type=$2 AND e.turn_id<>'' AND NOT EXISTS (
				SELECT 1 FROM session_events st
				WHERE st.session_id=e.session_id AND st.type=$3 AND st.turn_id=e.turn_id))
			OR
			(e.type=$4 AND e.step_id<>'' AND NOT EXISTS (
				SELECT 1 FROM session_events st
				WHERE st.session_id=e.session_id AND st.type=$5 AND st.step_id=e.step_id))
		)
	)`, sessionID, eventTurnEnd, eventTurnStart, eventStepEnd, eventStepStart).Scan(&hasOrphanEnds); err != nil {
		return false, err
	}
	if hasOrphanEnds {
		return true, nil
	}
	// A closed turn that still receives events after its turn/end is a damaged
	// window: the Connector folded a synthetic continuation turn (no human user
	// message) into the previous turn. The client stops rendering at turn/end,
	// so those events are invisible until the window is re-materialized with
	// proper turn boundaries.
	var hasClosedTurnTail bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM session_events e
		JOIN session_turn_index t ON t.session_id=e.session_id AND t.turn_id=e.turn_id
		WHERE e.session_id=$1 AND t.status<>'open' AND t.end_seq>0 AND e.seq>t.end_seq
	)`, sessionID).Scan(&hasClosedTurnTail); err != nil {
		return false, err
	}
	if hasClosedTurnTail {
		return true, nil
	}
	var openIndex int64
	err := s.pool.QueryRow(ctx, `SELECT turn_index FROM session_turn_index
		WHERE session_id=$1 AND status='open' ORDER BY turn_index DESC LIMIT 1`, sessionID).Scan(&openIndex)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var maxComplete int64
	err = s.pool.QueryRow(ctx, `SELECT COALESCE(MAX(turn_index), -1) FROM session_turn_index
		WHERE session_id=$1 AND status<>'open'`, sessionID).Scan(&maxComplete)
	if err != nil {
		return false, err
	}
	if maxComplete < 0 {
		return false, nil
	}
	// An open turn older than a complete turn means the connector opened a
	// later turn without closing the earlier one (for example after an identity
	// migration). The client would render the newer complete turn before an
	// open older turn, or hide the open turn's events after its stale position.
	if maxComplete > openIndex {
		return true, nil
	}
	if openIndex <= 0 {
		return false, nil
	}
	// A normal window keeps the newest complete turns immediately before the
	// open turn. A gap means those newest turns were evicted by the late replay
	// bug; if the native session genuinely has no earlier turns, leave it alone.
	return maxComplete < openIndex-1, nil
}

// ResetSessionWindow clears one damaged live window so the next subscribe can
// re-materialize the newest complete turns plus the open turn from the native
// session. latest_seq is never rolled back; new events continue above it.
func (s *Store) ResetSessionWindow(ctx context.Context, sessionID string) error {
	unlock := s.LockSessionWrite(sessionID)
	defer unlock()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var latestSeq int64
	if err := tx.QueryRow(ctx, `SELECT latest_seq FROM agent_sessions WHERE id=$1 FOR UPDATE`, sessionID).Scan(&latestSeq); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM session_events WHERE session_id=$1`, sessionID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM session_turn_index WHERE session_id=$1`, sessionID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO session_event_coverage(session_id) VALUES($1) ON CONFLICT (session_id) DO NOTHING`, sessionID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE session_event_coverage
		SET earliest_seq=$2, hot_from_seq=$2, backfill_complete=false,
		    native_first_ordinal='', native_last_ordinal='', backfill_requested_at=NULL,
		    history_floor_turn_id='', history_known_to_start=false,
		    history_lost_before_turn_id='', needs_repair=false, updated_at=now()
		WHERE session_id=$1`, sessionID, latestSeq+1); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE agent_sessions SET earliest_seq=$2, updated_at=now() WHERE id=$1`, sessionID, latestSeq+1); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// SessionWindowRepairCandidate identifies one damaged session window that can
// be rebuilt from its native source when the connector comes online.
type SessionWindowRepairCandidate struct {
	SessionID string
	UserID    string
}

// SessionsNeedingWindowRepair lists a host's visibly damaged windows: events
// without turn metadata, or an open turn whose newest retained complete
// predecessor is missing.
func (s *Store) SessionsNeedingWindowRepair(ctx context.Context, hostID string) ([]SessionWindowRepairCandidate, error) {
	rows, err := s.pool.Query(ctx, `SELECT s.id, s.user_id
		FROM agent_sessions s
		WHERE s.host_id=$1
		  AND (
		    EXISTS (SELECT 1 FROM session_events e WHERE e.session_id=s.id)
		    OR EXISTS (SELECT 1 FROM session_event_coverage c WHERE c.session_id=s.id AND c.needs_repair)
		  )
		  AND (
		    NOT EXISTS (SELECT 1 FROM session_turn_index t WHERE t.session_id=s.id)
		    OR EXISTS (
		      SELECT 1 FROM session_events e
		      WHERE e.session_id=s.id AND e.turn_id<>''
		        AND NOT EXISTS (SELECT 1 FROM session_turn_index t
		                        WHERE t.session_id=e.session_id AND t.turn_id=e.turn_id)
		    )
		    OR EXISTS (
		      SELECT 1 FROM session_events e
		      JOIN session_turn_index t ON t.session_id=e.session_id AND t.turn_id=e.turn_id
		      WHERE e.session_id=s.id AND t.status<>'open' AND t.end_seq>0 AND e.seq>t.end_seq
		    )
		    OR EXISTS (
		      SELECT 1 FROM session_events e
		      WHERE e.session_id=s.id AND (
		        (e.type='turn/end' AND e.turn_id<>'' AND NOT EXISTS (
		          SELECT 1 FROM session_events st
		          WHERE st.session_id=e.session_id AND st.type='turn/start' AND st.turn_id=e.turn_id))
		        OR
		        (e.type='step/end' AND e.step_id<>'' AND NOT EXISTS (
		          SELECT 1 FROM session_events st
		          WHERE st.session_id=e.session_id AND st.type='step/start' AND st.step_id=e.step_id))
		      )
		    )
		    OR EXISTS (
		      SELECT 1 FROM session_turn_index o
		      WHERE o.session_id=s.id AND o.status='open' AND o.turn_index>0
		        AND COALESCE((SELECT MAX(t.turn_index) FROM session_turn_index t
		                      WHERE t.session_id=s.id AND t.status<>'open'), -1) >= 0
		        AND COALESCE((SELECT MAX(t.turn_index) FROM session_turn_index t
		                      WHERE t.session_id=s.id AND t.status<>'open'), -1) < o.turn_index-1
		    )
		    OR EXISTS (
		      SELECT 1 FROM session_turn_index o
		      WHERE o.session_id=s.id AND o.status='open'
		        AND COALESCE((SELECT MAX(t.turn_index) FROM session_turn_index t
		                      WHERE t.session_id=s.id AND t.status<>'open'), -1) > o.turn_index
		    )
		    OR EXISTS (
		      SELECT 1 FROM session_event_coverage c
		      WHERE c.session_id=s.id AND c.needs_repair
		    )
		  )
		LIMIT 100`, hostID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SessionWindowRepairCandidate, 0, 4)
	for rows.Next() {
		var candidate SessionWindowRepairCandidate
		if err := rows.Scan(&candidate.SessionID, &candidate.UserID); err != nil {
			return nil, err
		}
		out = append(out, candidate)
	}
	return out, rows.Err()
}

// MarkSessionWindowNeedsRepair records a repair request without deleting the
// retained window. Used when a reset succeeded but the follow-up materialization
// request could not be delivered, so the next reconnect/subscribe retries.
func (s *Store) MarkSessionWindowNeedsRepair(ctx context.Context, sessionID string) error {
	if s == nil || s.pool == nil || strings.TrimSpace(sessionID) == "" {
		return ErrNotFound
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO session_event_coverage(session_id) VALUES($1)
		ON CONFLICT (session_id) DO NOTHING`, sessionID); err != nil {
		return err
	}
	_, err := s.pool.Exec(ctx, `UPDATE session_event_coverage
		SET needs_repair=true, updated_at=now() WHERE session_id=$1`, sessionID)
	return err
}

// ClearSessionWindowNeedsRepair clears the damage flag after a complete
// materialization rebuilt the window.
func (s *Store) ClearSessionWindowNeedsRepair(ctx context.Context, sessionID string) error {
	if s == nil || s.pool == nil || strings.TrimSpace(sessionID) == "" {
		return ErrNotFound
	}
	_, err := s.pool.Exec(ctx, `UPDATE session_event_coverage
		SET needs_repair=false, updated_at=now() WHERE session_id=$1`, sessionID)
	return err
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
