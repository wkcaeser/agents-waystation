-- 021: windowed session log.
--
-- PostgreSQL keeps only the newest complete turns (plus the open turn) of a
-- session. Older history is served on demand by the Connector from the native
-- session, so server-side logs are not migrated. This is an initial-development
-- reset: the Host keeps the system-of-record copy.
ALTER TABLE agent_sessions
    ADD COLUMN IF NOT EXISTS seq_base bigint NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS last_event_at timestamptz,
    ADD COLUMN IF NOT EXISTS last_read_at timestamptz;

ALTER TABLE session_event_coverage
    ADD COLUMN IF NOT EXISTS hot_from_seq bigint NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS history_floor_turn_id text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS history_known_to_start boolean NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS history_lost_before_turn_id text NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS agent_sessions_last_event_idx
    ON agent_sessions (last_event_at);

-- Destructive on purpose: the windowed model re-materializes from the Host.
DELETE FROM session_events;
DELETE FROM session_turn_index;
DELETE FROM session_runtime;

UPDATE session_event_coverage
   SET earliest_seq = 0,
       latest_seq = 0,
       hot_from_seq = 0,
       backfill_complete = false,
       backfill_requested_at = NULL,
       native_first_ordinal = '',
       native_last_ordinal = '',
       history_floor_turn_id = '',
       history_known_to_start = false,
       history_lost_before_turn_id = '',
       updated_at = now();

UPDATE agent_sessions
   SET latest_seq = 0,
       earliest_seq = 0,
       last_read_seq = 0,
       seq_base = 1000000000000,
       last_event_at = NULL,
       last_read_at = NULL,
       updated_at = now();

UPDATE session_view_sync SET acked_seq = 0, updated_at = now();
