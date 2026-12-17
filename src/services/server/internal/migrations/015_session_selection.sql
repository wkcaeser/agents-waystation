-- Current harness-native model/reasoning/permission selection for a session.
-- Additive and nullable-by-default. Old Servers ignore these columns.
ALTER TABLE agent_sessions ADD COLUMN IF NOT EXISTS model text NOT NULL DEFAULT '';
ALTER TABLE agent_sessions ADD COLUMN IF NOT EXISTS reasoning_effort text NOT NULL DEFAULT '';
ALTER TABLE agent_sessions ADD COLUMN IF NOT EXISTS permission_mode text NOT NULL DEFAULT '';
