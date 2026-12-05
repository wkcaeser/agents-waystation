-- Drop the retired v1 timeline storage.
--
-- Conversation Event Protocol v2 is the single timeline source: session_events
-- (append-only, server-assigned seq), session_event_coverage and
-- session_turn_index replace timeline_items/timeline_changes and the
-- materialization state machine. The server no longer reads or writes either
-- table, so keeping them only risks drift and wastes storage.
--
-- DESTRUCTIVE MIGRATION: DROP TABLE is irreversible and this migration is not
-- reversible by rolling the binary back. Take a PostgreSQL backup (or at least
-- pg_dump timeline_items/timeline_changes) before deploying the release that
-- runs 018. Rolling the server binary back alone cannot restore the rows.
--
-- agent_sessions.materialization / materialized_at and their index are left in
-- place: the columns are dead state now, but dropping columns rewrites the
-- table and is deferred to a later additive cleanup.
DROP TABLE IF EXISTS timeline_changes;
DROP TABLE IF EXISTS timeline_items;
