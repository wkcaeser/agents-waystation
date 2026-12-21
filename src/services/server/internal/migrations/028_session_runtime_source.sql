-- Track who authored the persisted runtime row so a live connector runtime
-- frame can replace a server-authored disconnect downgrade even when the
-- connector's clock lags behind the server clock.
ALTER TABLE session_runtime
  ADD COLUMN IF NOT EXISTS source text NOT NULL DEFAULT 'connector';
UPDATE session_runtime
  SET source = 'server'
  WHERE state = 'interrupted' AND reason = 'connector_disconnected';
