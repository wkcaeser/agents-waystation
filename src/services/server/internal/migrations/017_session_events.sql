-- Conversation Event Protocol v2: append-only session event log.
--
-- Additive migration. The v1 timeline tables stay in place until the protocol
-- switch. This migration only adds the new tables and the newest/earliest seq
-- summary columns required by the v2 sync path.

ALTER TABLE agent_sessions
    ADD COLUMN IF NOT EXISTS earliest_seq bigint NOT NULL DEFAULT 0;

CREATE TABLE IF NOT EXISTS session_events (
    session_id text NOT NULL REFERENCES agent_sessions(id) ON DELETE CASCADE,
    seq bigint NOT NULL,
    event_id text NOT NULL,
    type text NOT NULL,
    ts timestamptz NOT NULL,
    turn_id text NOT NULL DEFAULT '',
    step_id text NOT NULL DEFAULT '',
    message_id text NOT NULL DEFAULT '',
    attempt_id text NOT NULL DEFAULT '',
    call_id text NOT NULL DEFAULT '',
    -- Full ConversationEvent encoded with protojson. The identity columns above
    -- duplicate the fields used for queries. seq is always taken from the
    -- primary key on read, never from this payload.
    data jsonb NOT NULL,
    ignorable boolean NOT NULL DEFAULT false,
    source_ordinal text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (session_id, seq),
    UNIQUE (session_id, event_id)
);
CREATE INDEX IF NOT EXISTS session_events_type_idx ON session_events (session_id, type);
CREATE INDEX IF NOT EXISTS session_events_ts_idx ON session_events (session_id, ts);

-- Coverage replaces the v1 materialization state machine: it describes the
-- contiguous seq range the server currently holds and whether a backfill has
-- reached the beginning of the native session history.
CREATE TABLE IF NOT EXISTS session_event_coverage (
    session_id text PRIMARY KEY REFERENCES agent_sessions(id) ON DELETE CASCADE,
    earliest_seq bigint NOT NULL DEFAULT 0,
    latest_seq bigint NOT NULL DEFAULT 0,
    backfill_complete boolean NOT NULL DEFAULT false,
    native_first_ordinal text NOT NULL DEFAULT '',
    native_last_ordinal text NOT NULL DEFAULT '',
    -- Set when the server asks the connector for an older page, so a following
    -- batch can be recognized as a backfill response and announced to clients.
    backfill_requested_at timestamptz,
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS session_event_coverage_backfill_idx
    ON session_event_coverage (backfill_complete, backfill_requested_at);

-- Turn boundaries make the client window O(1) and keep it aligned to complete
-- turns instead of message counts. start_seq/end_seq are server seq values.
CREATE TABLE IF NOT EXISTS session_turn_index (
    session_id text NOT NULL REFERENCES agent_sessions(id) ON DELETE CASCADE,
    turn_id text NOT NULL,
    turn_index integer NOT NULL DEFAULT 0,
    start_seq bigint NOT NULL DEFAULT 0,
    end_seq bigint NOT NULL DEFAULT 0,
    status text NOT NULL DEFAULT '',
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (session_id, turn_id)
);
CREATE INDEX IF NOT EXISTS session_turn_index_seq_idx
    ON session_turn_index (session_id, start_seq);

-- Authoritative turn state. It is persisted so a server restart or a connector
-- disconnect cannot leave a session "running" forever. Readers apply a TTL.
CREATE TABLE IF NOT EXISTS session_runtime (
    session_id text PRIMARY KEY REFERENCES agent_sessions(id) ON DELETE CASCADE,
    turn_id text NOT NULL DEFAULT '',
    state text NOT NULL,
    reason text NOT NULL DEFAULT '',
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS session_runtime_updated_idx ON session_runtime (updated_at);
