-- Exact native-position conflict lookups use
-- (session_id, type, source_ordinal); the same index also accelerates
-- split-family prefix checks on source_ordinal. Kept as a separate migration
-- so migration 027's already-applied checksum stays unchanged.
CREATE INDEX IF NOT EXISTS session_events_session_type_source_ordinal_idx
  ON session_events (session_id, type, source_ordinal);
