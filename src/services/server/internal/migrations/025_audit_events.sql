-- 025: append-only, user-scoped audit log.
--
-- Rows are scoped by user_id for reads; failed/unauthenticated actions (for
-- example a rejected password login) have a NULL user_id and are not returned
-- by the user-scoped list API. Metadata is a small JSON object of identifiers,
-- counts and safe names; secrets, tokens and message/prompt bodies are never
-- written here. The table is additive and independent of existing rows.
CREATE TABLE IF NOT EXISTS audit_events (
    id text PRIMARY KEY,
    user_id text REFERENCES users(id) ON DELETE SET NULL,
    action text NOT NULL,
    resource_type text NOT NULL DEFAULT '',
    resource_id text NOT NULL DEFAULT '',
    metadata jsonb NOT NULL DEFAULT '{}'::jsonb,
    ip text NOT NULL DEFAULT '',
    user_agent text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS audit_events_user_created_idx
    ON audit_events (user_id, created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS audit_events_user_action_created_idx
    ON audit_events (user_id, action, created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS audit_events_created_idx
    ON audit_events (created_at);
