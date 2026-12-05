CREATE INDEX IF NOT EXISTS attachments_user_created_idx ON attachments (user_id, created_at DESC);
CREATE INDEX IF NOT EXISTS attachments_storage_key_idx ON attachments (storage_key);
