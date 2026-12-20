-- Shifted-identity replay detection looks up retained events by their stable
-- native identity (turn/step/message/call id) inside ingest transactions.
-- Composite indexes keep those checks cheap for live batches instead of
-- scanning the session/type index for every incoming identity.
CREATE INDEX IF NOT EXISTS session_events_session_type_turn_idx
  ON session_events (session_id, type, turn_id);
CREATE INDEX IF NOT EXISTS session_events_session_type_step_idx
  ON session_events (session_id, type, step_id);
CREATE INDEX IF NOT EXISTS session_events_session_type_message_idx
  ON session_events (session_id, type, message_id);
CREATE INDEX IF NOT EXISTS session_events_session_type_call_idx
  ON session_events (session_id, type, call_id);
