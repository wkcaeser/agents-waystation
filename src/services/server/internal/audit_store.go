package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// AppendAuditEvent inserts one append-only audit event. UserID may be empty
// (stored as NULL) for failed or unauthenticated actions; metadata is encoded
// as a small JSON object. The server's audit helper already sanitizes metadata;
// the store additionally bounds its size so a direct caller cannot bloat rows.
func (s *Store) AppendAuditEvent(ctx context.Context, event AuditEvent) error {
	if s == nil || s.pool == nil {
		return errors.New("audit store unavailable")
	}
	action := strings.TrimSpace(event.Action)
	if action == "" {
		return errors.New("audit action is required")
	}
	if event.ID == "" {
		event.ID = newID()
	}
	metadata := event.Metadata
	if metadata == nil {
		metadata = map[string]any{}
	}
	encoded, err := json.Marshal(metadata)
	if err != nil {
		return fmt.Errorf("encode audit metadata: %w", err)
	}
	if len(encoded) > auditMaxMetadataBytes {
		return fmt.Errorf("audit metadata exceeds %d bytes", auditMaxMetadataBytes)
	}
	createdAt := event.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	_, err = s.pool.Exec(ctx, `INSERT INTO audit_events(id,user_id,action,resource_type,resource_id,metadata,ip,user_agent,created_at)
		VALUES($1,NULLIF($2,''),$3,$4,$5,$6::jsonb,$7,$8,$9)`,
		event.ID, strings.TrimSpace(event.UserID), truncateAuditText(action, auditMaxActionLen),
		truncateAuditText(event.ResourceType, auditMaxResourceTypeLen), truncateAuditText(event.ResourceID, auditMaxResourceIDLen),
		string(encoded), truncateAuditText(event.IP, auditMaxIPLen), truncateAuditText(event.UserAgent, auditMaxUserAgentLen), createdAt)
	return err
}

// ListAuditEvents returns one page of the given user's audit timeline, newest
// first (created_at DESC, id DESC), optionally filtered by exact action. It
// only ever selects rows whose user_id equals userID; rows with a NULL user_id
// (failed/unauthenticated events) are never exposed through this user-scoped
// API. The returned cursor is empty on the last page.
func (s *Store) ListAuditEvents(ctx context.Context, userID, action string, limit int, cursor string) ([]AuditEvent, string, error) {
	if s == nil || s.pool == nil {
		return nil, "", errors.New("audit store unavailable")
	}
	limit = clampListLimit(limit, defaultAuditListLimit, maxAuditListLimit)
	var cursorValue *auditCursor
	if strings.TrimSpace(cursor) != "" {
		decoded, err := decodeAuditCursor(cursor)
		if err != nil {
			return nil, "", err
		}
		cursorValue = &decoded
	}
	where := []string{"user_id=$1"}
	args := []any{userID}
	if action = strings.TrimSpace(action); action != "" {
		args = append(args, action)
		where = append(where, fmt.Sprintf("action=$%d", len(args)))
	}
	if cursorValue != nil {
		args = append(args, time.UnixMicro(cursorValue.CreatedAtMicros).UTC(), cursorValue.ID)
		where = append(where, fmt.Sprintf("(created_at, id) < ($%d, $%d)", len(args)-1, len(args)))
	}
	args = append(args, limit+1)
	query := `SELECT id,COALESCE(user_id,''),action,resource_type,resource_id,metadata,ip,user_agent,created_at
		FROM audit_events WHERE ` + strings.Join(where, " AND ") + `
		ORDER BY created_at DESC, id DESC LIMIT $` + strconv.Itoa(len(args))
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	out := []AuditEvent{}
	var boundaryCreatedAt time.Time
	var boundaryID string
	for rows.Next() {
		var event AuditEvent
		var metadataRaw []byte
		if err := rows.Scan(&event.ID, &event.UserID, &event.Action, &event.ResourceType, &event.ResourceID,
			&metadataRaw, &event.IP, &event.UserAgent, &event.CreatedAt); err != nil {
			return nil, "", err
		}
		event.Metadata = map[string]any{}
		if len(metadataRaw) > 0 {
			var decoded map[string]any
			if err := json.Unmarshal(metadataRaw, &decoded); err == nil && decoded != nil {
				event.Metadata = decoded
			}
		}
		if len(out) < limit {
			boundaryCreatedAt, boundaryID = event.CreatedAt, event.ID
		}
		out = append(out, event)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	nextCursor := ""
	if len(out) > limit {
		out = out[:limit]
		nextCursor = encodeAuditCursor(boundaryCreatedAt, boundaryID)
	}
	return out, nextCursor, nil
}

// DeleteAuditEventsBefore removes at most limit audit rows older than cutoff.
// Callers loop until the batch is smaller than limit. The table is append-only
// for request paths; this is the only retention deletion.
func (s *Store) DeleteAuditEventsBefore(ctx context.Context, cutoff time.Time, limit int) (int64, error) {
	if s == nil || s.pool == nil {
		return 0, errors.New("audit store unavailable")
	}
	if limit <= 0 || limit > 10000 {
		limit = 1000
	}
	tag, err := s.pool.Exec(ctx, `DELETE FROM audit_events WHERE id IN (
		SELECT id FROM audit_events WHERE created_at < $1 ORDER BY created_at ASC LIMIT $2
	)`, cutoff, limit)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
