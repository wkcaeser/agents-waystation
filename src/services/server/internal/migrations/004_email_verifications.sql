CREATE TABLE IF NOT EXISTS email_verifications (
    id text PRIMARY KEY,
    user_id text NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    token_hash text NOT NULL UNIQUE,
    expires_at timestamptz NOT NULL,
    consumed_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS email_verifications_user_created_idx ON email_verifications (user_id, created_at DESC);
CREATE UNIQUE INDEX IF NOT EXISTS email_verifications_user_active_idx ON email_verifications (user_id) WHERE consumed_at IS NULL;
