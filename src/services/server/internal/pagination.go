package internal

import (
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

const (
	defaultSessionListLimit = 100
	maxSessionListLimit     = 200
	defaultAuditListLimit   = 50
	maxAuditListLimit       = 200
)

// clampListLimit applies the list endpoints' default and maximum page size.
// Non-positive values mean "use the default"; oversized values clamp to max.
func clampListLimit(limit, fallback, max int) int {
	if limit <= 0 {
		return fallback
	}
	if limit > max {
		return max
	}
	return limit
}

// parseListLimit parses a query-string limit with the same semantics as
// clampListLimit. Missing, malformed and non-positive values fall back to the
// default instead of failing the request.
func parseListLimit(raw string, fallback, max int) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return fallback
	}
	return clampListLimit(value, fallback, max)
}

// sessionCursor is the opaque keyset position for GET /api/v1/sessions. The
// sort order is native_updated_at DESC NULLS LAST, updated_at DESC, id DESC,
// so the cursor carries all three boundary values (microseconds preserve the
// PostgreSQL timestamptz precision around which NULLS LAST switches sections).
type sessionCursor struct {
	NativeUpdatedAtMicros *int64 `json:"n,omitempty"`
	UpdatedAtMicros       int64  `json:"u"`
	ID                    string `json:"i"`
}

func encodeSessionCursor(nativeUpdatedAt *time.Time, updatedAt time.Time, id string) string {
	cursor := sessionCursor{UpdatedAtMicros: updatedAt.UTC().UnixMicro(), ID: id}
	if nativeUpdatedAt != nil {
		micros := nativeUpdatedAt.UTC().UnixMicro()
		cursor.NativeUpdatedAtMicros = &micros
	}
	raw, _ := json.Marshal(cursor)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeSessionCursor(encoded string) (sessionCursor, error) {
	var cursor sessionCursor
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return sessionCursor{}, ErrInvalidCursor
	}
	if err := json.Unmarshal(raw, &cursor); err != nil {
		return sessionCursor{}, ErrInvalidCursor
	}
	if strings.TrimSpace(cursor.ID) == "" {
		return sessionCursor{}, ErrInvalidCursor
	}
	return cursor, nil
}

// auditCursor is the opaque keyset position for GET /api/v1/audit. Events are
// ordered created_at DESC, id DESC.
type auditCursor struct {
	CreatedAtMicros int64  `json:"t"`
	ID              string `json:"i"`
}

func encodeAuditCursor(createdAt time.Time, id string) string {
	raw, _ := json.Marshal(auditCursor{CreatedAtMicros: createdAt.UTC().UnixMicro(), ID: id})
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeAuditCursor(encoded string) (auditCursor, error) {
	var cursor auditCursor
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return auditCursor{}, ErrInvalidCursor
	}
	if err := json.Unmarshal(raw, &cursor); err != nil {
		return auditCursor{}, ErrInvalidCursor
	}
	if strings.TrimSpace(cursor.ID) == "" {
		return auditCursor{}, ErrInvalidCursor
	}
	return cursor, nil
}

var likePatternEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// escapeLikePattern escapes LIKE/ILIKE metacharacters so a search query is
// matched literally. Use together with ESCAPE '\' (a backslash escape).
func escapeLikePattern(value string) string {
	return likePatternEscaper.Replace(value)
}
