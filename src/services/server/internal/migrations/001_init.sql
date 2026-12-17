CREATE TABLE IF NOT EXISTS users (
    id text PRIMARY KEY,
    email text NOT NULL,
    password_hash text,
    display_name text NOT NULL,
    email_verified_at timestamptz,
    status text NOT NULL DEFAULT 'active',
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX IF NOT EXISTS users_email_lower_idx ON users (lower(email));

CREATE TABLE IF NOT EXISTS oauth_identities (
    id text PRIMARY KEY,
    user_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    provider text NOT NULL,
    subject text NOT NULL,
    email text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (provider, subject)
);

CREATE TABLE IF NOT EXISTS devices (
    id text PRIMARY KEY,
    user_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name text NOT NULL,
    hostname text NOT NULL DEFAULT '',
    platform text NOT NULL,
    role text NOT NULL DEFAULT 'viewer',
    host_kind text NOT NULL DEFAULT '',
    last_seen_at timestamptz,
    revoked_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS devices_user_idx ON devices (user_id, revoked_at);
CREATE INDEX IF NOT EXISTS devices_hostname_idx ON devices (user_id, hostname);

CREATE TABLE IF NOT EXISTS connectors (
    id text PRIMARY KEY,
    device_id text NOT NULL UNIQUE REFERENCES devices(id) ON DELETE CASCADE,
    token_hash text NOT NULL UNIQUE,
    version text NOT NULL DEFAULT '',
    platform text NOT NULL DEFAULT '',
    host_kind text NOT NULL DEFAULT 'desktop',
    last_connected_at timestamptz,
    revoked_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS pairing_codes (
    code_hash text PRIMARY KEY,
    user_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    expires_at timestamptz NOT NULL,
    consumed_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS pairing_codes_user_idx ON pairing_codes (user_id, expires_at);

CREATE TABLE IF NOT EXISTS harnesses (
    id text PRIMARY KEY,
    user_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    host_id text NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    kind text NOT NULL,
    display_name text NOT NULL,
    version text NOT NULL DEFAULT '',
    enabled boolean NOT NULL DEFAULT true,
    sync_policy text NOT NULL DEFAULT 'on_open',
    root_hint text NOT NULL DEFAULT '',
    capabilities jsonb NOT NULL DEFAULT '[]'::jsonb,
    config_revision text NOT NULL DEFAULT '',
    last_seen_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (host_id, kind, root_hint)
);
CREATE INDEX IF NOT EXISTS harnesses_user_idx ON harnesses (user_id, enabled);

CREATE TABLE IF NOT EXISTS agent_sessions (
    id text PRIMARY KEY,
    user_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    host_id text NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    harness_id text NOT NULL REFERENCES harnesses(id) ON DELETE CASCADE,
    native_session_id text NOT NULL,
    origin text NOT NULL DEFAULT 'scanned',
    title text NOT NULL DEFAULT '',
    cwd text NOT NULL DEFAULT '',
    native_created_at timestamptz,
    native_updated_at timestamptz,
    latest_native_msg_id text,
    latest_seq bigint NOT NULL DEFAULT 0,
    materialization text NOT NULL DEFAULT 'metadata_only',
    materialized_at timestamptz,
    archived_at timestamptz,
    source_state text NOT NULL DEFAULT 'available',
    source_error text,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (host_id, harness_id, native_session_id)
);
CREATE INDEX IF NOT EXISTS agent_sessions_user_idx ON agent_sessions (user_id, archived_at, native_updated_at DESC);
CREATE INDEX IF NOT EXISTS agent_sessions_host_idx ON agent_sessions (host_id, source_state, native_updated_at DESC);
CREATE INDEX IF NOT EXISTS agent_sessions_materialization_idx ON agent_sessions (user_id, materialization, updated_at DESC);

CREATE TABLE IF NOT EXISTS timeline_items (
    session_id text NOT NULL REFERENCES agent_sessions(id) ON DELETE CASCADE,
    item_id text NOT NULL,
    kind text NOT NULL,
    revision bigint NOT NULL,
    head_seq bigint NOT NULL,
    content_hash text NOT NULL,
    payload jsonb NOT NULL,
    hidden boolean NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (session_id, item_id)
);
CREATE INDEX IF NOT EXISTS timeline_items_seq_idx ON timeline_items (session_id, head_seq);

CREATE TABLE IF NOT EXISTS timeline_changes (
    session_id text NOT NULL REFERENCES agent_sessions(id) ON DELETE CASCADE,
    seq bigint NOT NULL,
    change_id text NOT NULL,
    item_id text NOT NULL,
    revision bigint NOT NULL,
    op text NOT NULL DEFAULT 'upsert',
    payload jsonb NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (session_id, seq),
    UNIQUE (session_id, change_id)
);
CREATE INDEX IF NOT EXISTS timeline_changes_session_idx ON timeline_changes (session_id, seq);

CREATE TABLE IF NOT EXISTS session_view_sync (
    viewer_device_id text NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    session_id text NOT NULL REFERENCES agent_sessions(id) ON DELETE CASCADE,
    acked_seq bigint NOT NULL DEFAULT 0,
    acked_msg_id text,
    cache_epoch text NOT NULL DEFAULT '',
    last_opened_at timestamptz NOT NULL DEFAULT now(),
    last_delivered_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (viewer_device_id, session_id)
);
CREATE INDEX IF NOT EXISTS session_view_sync_session_idx ON session_view_sync (session_id, last_opened_at DESC);

CREATE TABLE IF NOT EXISTS commands (
    id text PRIMARY KEY,
    user_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    host_id text NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    session_id text REFERENCES agent_sessions(id) ON DELETE SET NULL,
    kind text NOT NULL,
    payload jsonb NOT NULL DEFAULT '{}'::jsonb,
    idempotency_key text NOT NULL,
    state text NOT NULL DEFAULT 'queued',
    attempts integer NOT NULL DEFAULT 0,
    expires_at timestamptz NOT NULL,
    result jsonb,
    last_error jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (user_id, idempotency_key)
);
CREATE INDEX IF NOT EXISTS commands_host_idx ON commands (host_id, state, created_at);
CREATE INDEX IF NOT EXISTS commands_session_idx ON commands (session_id, created_at DESC);

CREATE TABLE IF NOT EXISTS attachments (
    id text PRIMARY KEY,
    user_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    session_id text REFERENCES agent_sessions(id) ON DELETE SET NULL,
    sha256 text NOT NULL,
    name text NOT NULL,
    mime text NOT NULL,
    size bigint NOT NULL,
    storage_key text NOT NULL,
    thumb_key text,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS attachments_session_idx ON attachments (session_id, created_at);
