-- 022: derived session file index.
--
-- The windowed log no longer keeps every tool/call event, so the Files panel
-- needs a small derived index that survives turn eviction and is only removed
-- when the whole session log is reclaimed.
CREATE TABLE IF NOT EXISTS session_files (
    session_id text NOT NULL REFERENCES agent_sessions(id) ON DELETE CASCADE,
    path       text NOT NULL,
    turn_id    text NOT NULL DEFAULT '',
    turn_index integer NOT NULL DEFAULT 0,
    tool       text NOT NULL DEFAULT '',
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (session_id, path)
);
CREATE INDEX IF NOT EXISTS session_files_recent_idx
    ON session_files (session_id, turn_index DESC, updated_at DESC);
