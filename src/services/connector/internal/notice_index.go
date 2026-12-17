package internal

import (
	"database/sql"
	"errors"
	"time"
)

// Notice revision persistence. Adapter dedupe keys make notice ids stable
// across Connector restarts; without persisting the revision the next process
// re-opens the same notice id at revision 1, which the server de-duplicates as
// an old event and the client never sees the new notice. Persisting the last
// revision keeps the notice lifecycle monotonic across restarts.

// NoticeRevision returns the highest revision persisted for one notice id.
func (i *Index) NoticeRevision(noticeID string) (int64, bool, error) {
	var revision int64
	err := i.db.QueryRow(`SELECT revision FROM notice_revisions WHERE notice_id=?`, noticeID).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return revision, true, nil
}

// SaveNoticeRevision records the newest revision for a notice id.
func (i *Index) SaveNoticeRevision(noticeID string, revision int64) error {
	_, err := i.db.Exec(`INSERT INTO notice_revisions(notice_id,revision,updated_at_ms)
		VALUES(?,?,?)
		ON CONFLICT(notice_id) DO UPDATE SET
			revision=MAX(notice_revisions.revision,EXCLUDED.revision),
			updated_at_ms=EXCLUDED.updated_at_ms`,
		noticeID, revision, time.Now().UnixMilli())
	return err
}
