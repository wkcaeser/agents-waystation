-- Latest host resource snapshot only. Monitoring intentionally keeps no history.
CREATE TABLE IF NOT EXISTS host_metrics_latest (
    host_id        text PRIMARY KEY REFERENCES devices(id) ON DELETE CASCADE,
    sampled_at     timestamptz NOT NULL,
    received_at    timestamptz NOT NULL DEFAULT now(),
    schema_version integer NOT NULL DEFAULT 1,
    payload        jsonb NOT NULL
);
CREATE INDEX IF NOT EXISTS host_metrics_latest_received_idx ON host_metrics_latest (received_at);
