-- 024: canonical Harness migration aliases.
--
-- When a native Harness absorbs an ACP driver that previously owned the same
-- native session, the Server moves the existing history onto the canonical
-- native session row and archives the old ACP row. Old session ids (bookmarks,
-- open tabs, queued links) remain resolvable through this alias table.
CREATE TABLE IF NOT EXISTS session_aliases (
    old_session_id text PRIMARY KEY,
    user_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    canonical_session_id text NOT NULL REFERENCES agent_sessions(id) ON DELETE CASCADE,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS session_aliases_canonical_idx
    ON session_aliases (canonical_session_id);
CREATE INDEX IF NOT EXISTS session_aliases_user_idx
    ON session_aliases (user_id, old_session_id);
