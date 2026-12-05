package internal

import (
	"context"
	"encoding/json"
	"time"
)

type HostMetricsLatestRow struct {
	HostID    string
	SampledAt time.Time
	Payload   json.RawMessage
}

func (s *Store) UpsertHostMetrics(ctx context.Context, hostID string, sampledAt time.Time, schemaVersion int, payload []byte) error {
	if schemaVersion <= 0 {
		schemaVersion = 1
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO host_metrics_latest (host_id, sampled_at, received_at, schema_version, payload)
		VALUES ($1,$2,now(),$3,$4)
		ON CONFLICT (host_id) DO UPDATE SET
			sampled_at=EXCLUDED.sampled_at,
			received_at=now(),
			schema_version=EXCLUDED.schema_version,
			payload=EXCLUDED.payload`,
		hostID, sampledAt.UTC(), schemaVersion, payload)
	return err
}

func (s *Store) HostMetricsLatest(ctx context.Context, userID string) (map[string]HostMetricsLatestRow, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT m.host_id,m.sampled_at,m.payload
		FROM host_metrics_latest m
		JOIN devices d ON d.id=m.host_id
		WHERE d.user_id=$1 AND d.revoked_at IS NULL`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]HostMetricsLatestRow{}
	for rows.Next() {
		var row HostMetricsLatestRow
		if err := rows.Scan(&row.HostID, &row.SampledAt, &row.Payload); err != nil {
			return nil, err
		}
		out[row.HostID] = row
	}
	return out, rows.Err()
}
