package internal

import (
	"database/sql"
	"errors"
	"time"
)

// Published event bookkeeping for the v2 event pipeline. The connector keeps
// one row per session event it has enqueued durably, so a rescan (which rebuilds
// the parsed session from the native file) only publishes genuinely new
// events. The native file remains the source of truth; these rows are a
// connector-local de-duplication index.

// EventCoverage is the connector-side view of what has been published for one
// session.
type EventCoverage struct {
	SessionID        string
	EarliestOrdinal  string
	HighestOrdinal   string
	BackfillComplete bool
}

// PublishedEventIDs returns every event id already enqueued for a session.
func (i *Index) PublishedEventIDs(sessionID string) (map[string]struct{}, error) {
	rows, err := i.db.Query(`SELECT event_id FROM published_events WHERE session_id=?`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := map[string]struct{}{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids[id] = struct{}{}
	}
	return ids, rows.Err()
}

// HighestPublishedSourceOrdinal returns the greatest source ordinal already
// enqueued for one session ("" when nothing was published yet). Source ordinals
// are zero-padded, so lexical order equals numeric order.
func (i *Index) HighestPublishedSourceOrdinal(sessionID string) (string, error) {
	var ordinal string
	err := i.db.QueryRow(`SELECT source_ordinal FROM published_events
		WHERE session_id=? AND source_ordinal<>'' ORDER BY source_ordinal DESC LIMIT 1`, sessionID).Scan(&ordinal)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return ordinal, err
}

// CountPublishedEvents is used by tests and diagnostics.
func (i *Index) CountPublishedEvents(sessionID string) (int, error) {
	var count int
	err := i.db.QueryRow(`SELECT COUNT(*) FROM published_events WHERE session_id=?`, sessionID).Scan(&count)
	return count, err
}

// MarkPublishedEvents records event ids as durably enqueued. Duplicate ids are
// ignored, so retries after a crash are safe.
func (i *Index) MarkPublishedEvents(sessionID string, events []PublishedEvent) error {
	if len(events) == 0 {
		return nil
	}
	tx, err := i.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	statement, err := tx.Prepare(`INSERT INTO published_events(session_id,event_id,source_ordinal,created_at_ms)
		VALUES(?,?,?,?) ON CONFLICT(session_id,event_id) DO NOTHING`)
	if err != nil {
		return err
	}
	defer statement.Close()
	now := time.Now().UnixMilli()
	for _, event := range events {
		if event.EventID == "" {
			continue
		}
		if _, err := statement.Exec(sessionID, event.EventID, event.SourceOrdinal, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// PublishedEvent is the minimal record needed to advance the de-duplication
// index and the coverage cursor.
type PublishedEvent struct {
	EventID       string
	SourceOrdinal string
}

// SaveEventCoverage advances the published range for a session.
func (i *Index) SaveEventCoverage(coverage EventCoverage) error {
	backfill := 0
	if coverage.BackfillComplete {
		backfill = 1
	}
	_, err := i.db.Exec(`INSERT INTO event_coverage(session_id,earliest_ordinal,highest_ordinal,backfill_complete,updated_at_ms)
		VALUES(?,?,?,?,?)
		ON CONFLICT(session_id) DO UPDATE SET
			earliest_ordinal=CASE
				WHEN event_coverage.earliest_ordinal='' THEN EXCLUDED.earliest_ordinal
				WHEN EXCLUDED.earliest_ordinal='' THEN event_coverage.earliest_ordinal
				WHEN EXCLUDED.earliest_ordinal < event_coverage.earliest_ordinal THEN EXCLUDED.earliest_ordinal
				ELSE event_coverage.earliest_ordinal END,
			highest_ordinal=CASE
				WHEN EXCLUDED.highest_ordinal > event_coverage.highest_ordinal THEN EXCLUDED.highest_ordinal
				ELSE event_coverage.highest_ordinal END,
			backfill_complete=MAX(event_coverage.backfill_complete, EXCLUDED.backfill_complete),
			updated_at_ms=EXCLUDED.updated_at_ms`,
		coverage.SessionID, coverage.EarliestOrdinal, coverage.HighestOrdinal, backfill, time.Now().UnixMilli())
	return err
}

// EventCoverageFor loads the coverage row for a session.
func (i *Index) EventCoverageFor(sessionID string) (EventCoverage, bool, error) {
	coverage := EventCoverage{SessionID: sessionID}
	var backfill int
	err := i.db.QueryRow(`SELECT earliest_ordinal,highest_ordinal,backfill_complete FROM event_coverage WHERE session_id=?`, sessionID).
		Scan(&coverage.EarliestOrdinal, &coverage.HighestOrdinal, &backfill)
	if errors.Is(err, sql.ErrNoRows) {
		return coverage, false, nil
	}
	if err != nil {
		return coverage, false, err
	}
	coverage.BackfillComplete = backfill == 1
	return coverage, true, nil
}
