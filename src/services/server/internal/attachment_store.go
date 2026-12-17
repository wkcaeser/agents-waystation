package internal

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

const attachmentSelectColumns = `id,user_id,COALESCE(session_id,''),sha256,name,mime,size,storage_key,COALESCE(thumb_key,''),created_at`

func scanAttachment(row pgx.Row) (Attachment, error) {
	var a Attachment
	err := row.Scan(&a.ID, &a.UserID, &a.SessionID, &a.SHA256, &a.Name, &a.Mime, &a.Size, &a.StorageKey, &a.ThumbKey, &a.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Attachment{}, ErrNotFound
	}
	return a, err
}

func (s *Store) CreateAttachment(ctx context.Context, a Attachment) (Attachment, error) {
	if a.ID == "" {
		a.ID = newID()
	}
	if a.CreatedAt.IsZero() {
		a.CreatedAt = time.Now().UTC()
	}
	err := s.pool.QueryRow(ctx, `INSERT INTO attachments(id,user_id,session_id,sha256,name,mime,size,storage_key,thumb_key)
		VALUES($1,$2,NULLIF($3,'')::text,$4,$5,$6,$7,$8,NULLIF($9,'')::text)
		RETURNING created_at`,
		a.ID, a.UserID, a.SessionID, a.SHA256, a.Name, a.Mime, a.Size, a.StorageKey, a.ThumbKey).
		Scan(&a.CreatedAt)
	if err != nil {
		return Attachment{}, err
	}
	return a, nil
}

func (s *Store) GetAttachment(ctx context.Context, userID, attachmentID string) (Attachment, error) {
	return scanAttachment(s.pool.QueryRow(ctx, `SELECT `+attachmentSelectColumns+` FROM attachments WHERE id=$1 AND user_id=$2`, attachmentID, userID))
}

// GetAttachmentByID is only used by the signed content endpoint, which has
// already proven authorization through the HMAC URL.
func (s *Store) GetAttachmentByID(ctx context.Context, attachmentID string) (Attachment, error) {
	return scanAttachment(s.pool.QueryRow(ctx, `SELECT `+attachmentSelectColumns+` FROM attachments WHERE id=$1`, attachmentID))
}

// GetAttachments returns the subset of ids owned by userID. Missing ids and
// ids owned by another account are simply absent, so callers cannot probe
// other users' asset ids.
func (s *Store) GetAttachments(ctx context.Context, userID string, ids []string) (map[string]Attachment, error) {
	out := make(map[string]Attachment, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT `+attachmentSelectColumns+` FROM attachments WHERE user_id=$1 AND id=ANY($2)`, userID, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		attachment, err := scanAttachment(rows)
		if err != nil {
			return nil, err
		}
		out[attachment.ID] = attachment
	}
	return out, rows.Err()
}

// DeleteAttachment removes one owner's metadata row and reports how many other
// rows still reference the same content-addressed object. The caller deletes
// the object only when the reference count reaches zero.
func (s *Store) DeleteAttachment(ctx context.Context, userID, attachmentID string) (Attachment, int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Attachment{}, 0, err
	}
	defer tx.Rollback(ctx)

	attachment, err := scanAttachment(tx.QueryRow(ctx, `DELETE FROM attachments WHERE id=$1 AND user_id=$2
		RETURNING `+attachmentSelectColumns, attachmentID, userID))
	if err != nil {
		return Attachment{}, 0, err
	}
	var remaining int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM attachments WHERE storage_key=$1`, attachment.StorageKey).Scan(&remaining); err != nil {
		return Attachment{}, 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Attachment{}, 0, err
	}
	return attachment, remaining, nil
}

// CountAttachmentsByStorageKey is used only for best-effort cleanup when the
// metadata insert fails after the object write.
func (s *Store) CountAttachmentsByStorageKey(ctx context.Context, storageKey string) (int, error) {
	var count int
	err := s.pool.QueryRow(ctx, `SELECT count(*) FROM attachments WHERE storage_key=$1`, storageKey).Scan(&count)
	return count, err
}

// OrphanAttachments lists attachments older than cutoff that no event, queued
// prompt or command references any more. The window is small, so a text probe
// per candidate is cheaper than a JSONB GIN index for this scale; the LIKE is
// anchored on the asset id which only appears as a JSON value.
func (s *Store) OrphanAttachments(ctx context.Context, cutoff time.Time, limit int) ([]Attachment, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `SELECT `+attachmentSelectColumns+`
		FROM attachments a
		WHERE a.created_at < $1
		  AND NOT EXISTS (SELECT 1 FROM session_events e WHERE e.data::text LIKE '%' || a.id || '%')
		  AND NOT EXISTS (SELECT 1 FROM session_queue q WHERE q.content::text LIKE '%' || a.id || '%')
		  AND NOT EXISTS (SELECT 1 FROM commands c
		                   WHERE c.payload::text LIKE '%' || a.id || '%'
		                      OR COALESCE(c.result::text,'') LIKE '%' || a.id || '%')
		ORDER BY a.created_at
		LIMIT $2`, cutoff, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Attachment, 0, limit)
	for rows.Next() {
		attachment, err := scanAttachment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, attachment)
	}
	return out, rows.Err()
}
