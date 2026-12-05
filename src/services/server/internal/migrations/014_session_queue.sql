-- Durable host queue. Additive only. Old Server binaries ignore these
-- tables/columns and client-side queues keep working.
ALTER TABLE agent_sessions ADD COLUMN IF NOT EXISTS queue_revision bigint NOT NULL DEFAULT 0;

CREATE TABLE IF NOT EXISTS session_queue (
    id text PRIMARY KEY,
    session_id text NOT NULL REFERENCES agent_sessions(id) ON DELETE CASCADE,
    user_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    host_id text NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    position bigint NOT NULL,
    placement text NOT NULL DEFAULT 'next-turn',
    state text NOT NULL DEFAULT 'queued',
    content jsonb NOT NULL,
    client_item_id text NOT NULL,
    revision bigint NOT NULL DEFAULT 1,
    dispatch_command_id text,
    dispatch_attempts integer NOT NULL DEFAULT 0,
    lease_expires_at timestamptz,
    last_error jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT session_queue_state_check CHECK (state IN ('queued','dispatching','dispatched','done','failed','cancelled')),
    CONSTRAINT session_queue_placement_check CHECK (placement IN ('next-turn','next-step')),
    UNIQUE (session_id, client_item_id)
);

CREATE INDEX IF NOT EXISTS session_queue_inbox_idx
  ON session_queue (session_id, state, position);
CREATE INDEX IF NOT EXISTS session_queue_dispatch_idx
  ON session_queue (state, lease_expires_at)
  WHERE state = 'dispatching';
CREATE INDEX IF NOT EXISTS session_queue_queued_idx
  ON session_queue (session_id)
  WHERE state = 'queued';
CREATE UNIQUE INDEX IF NOT EXISTS session_queue_command_idx
  ON session_queue (dispatch_command_id)
  WHERE dispatch_command_id IS NOT NULL;
-- Invariant 1: at most one dispatching/dispatched item per
-- session. Enforced in PostgreSQL so a multi-instance server cannot double
-- dispatch even if its in-memory triggers race.
CREATE UNIQUE INDEX IF NOT EXISTS session_queue_active_uniq
  ON session_queue (session_id)
  WHERE state IN ('dispatching','dispatched');

CREATE TABLE IF NOT EXISTS session_queue_assets (
    queue_item_id text NOT NULL REFERENCES session_queue(id) ON DELETE CASCADE,
    attachment_id text NOT NULL REFERENCES attachments(id) ON DELETE RESTRICT,
    PRIMARY KEY (queue_item_id, attachment_id)
);
CREATE INDEX IF NOT EXISTS session_queue_assets_attachment_idx
  ON session_queue_assets (attachment_id);
