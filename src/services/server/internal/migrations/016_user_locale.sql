-- Account-level UI language preference. Empty means "not chosen yet", the
-- Server derives a default from the request region and stores it on first read.
ALTER TABLE users ADD COLUMN IF NOT EXISTS locale text NOT NULL DEFAULT '';
