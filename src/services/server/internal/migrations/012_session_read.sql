ALTER TABLE agent_sessions
    ADD COLUMN IF NOT EXISTS last_read_seq bigint NOT NULL DEFAULT 0;
