-- 023: invite-only registration codes.
--
-- Operators mint codes with `waystation-server registration-code create`.
-- Only the hash is stored. A code is single-use and can carry an
-- optional expiry and note for bookkeeping.
CREATE TABLE IF NOT EXISTS registration_codes (
    id         text PRIMARY KEY,
    code_hash  text NOT NULL UNIQUE,
    note       text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz,
    used_at    timestamptz,
    used_by    text
);
CREATE INDEX IF NOT EXISTS registration_codes_used_idx
    ON registration_codes (used_at);
