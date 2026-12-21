package internal

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	_ "modernc.org/sqlite"
	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

const (
	defaultOutboxMaxRows  = 10000
	defaultOutboxMaxBytes = 128 << 20
)

type Index struct {
	db             *sql.DB
	outboxMaxRows  int
	outboxMaxBytes int64
}

type FileFingerprint struct {
	Path        string
	SessionID   string
	Size        int64
	MTimeNS     int64
	LatestMsgID string
	UpdatedAtMS int64
}

// FileOffsetRecord is the durable tail cursor for one Codex JSONL file.
// Offset always points just after a complete newline that has been committed
// together with the corresponding session items.
type FileOffsetRecord struct {
	Path         string
	SessionID    string
	FileIdentity string
	Size         int64
	MTimeNS      int64
	Offset       int64
	LineCount    int64
	PrefixHash   string
	TailHash     string
	UpdatedAtMS  int64
}

func OpenIndex(stateDir string) (*Index, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", filepath.Join(stateDir, "index.db"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	statements := []string{
		`PRAGMA journal_mode=WAL`,
		`CREATE TABLE IF NOT EXISTS files (
			path TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			size INTEGER NOT NULL,
			mtime_ns INTEGER NOT NULL,
			latest_msg_id TEXT NOT NULL DEFAULT '',
			updated_at_ms INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS command_results (
			command_id TEXT PRIMARY KEY,
			state TEXT NOT NULL,
			result_json TEXT NOT NULL DEFAULT '',
			error_code TEXT NOT NULL DEFAULT '',
			error_message TEXT NOT NULL DEFAULT '',
			updated_at_ms INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS outbox (
			seq INTEGER PRIMARY KEY AUTOINCREMENT,
			id TEXT NOT NULL UNIQUE,
			kind TEXT NOT NULL,
			session_id TEXT NOT NULL DEFAULT '',
			payload BLOB NOT NULL,
			created_at_ms INTEGER NOT NULL,
			quarantined INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS outbox_resync (
			session_id TEXT PRIMARY KEY,
			created_at_ms INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS sessions (
			session_id TEXT PRIMARY KEY,
			native_session_id TEXT NOT NULL,
			harness_kind TEXT NOT NULL,
			path TEXT NOT NULL,
			title TEXT NOT NULL DEFAULT '',
			cwd TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL DEFAULT '',
			reasoning_effort TEXT NOT NULL DEFAULT '',
			permission_mode TEXT NOT NULL DEFAULT '',
			latest_native_msg_id TEXT NOT NULL DEFAULT '',
			updated_at_ms INTEGER NOT NULL,
			source_state TEXT NOT NULL DEFAULT 'available',
			native_turn_open TEXT NOT NULL DEFAULT '',
			native_turns_json TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE TABLE IF NOT EXISTS file_offsets (
			path TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			file_identity TEXT NOT NULL DEFAULT '',
			size INTEGER NOT NULL,
			mtime_ns INTEGER NOT NULL,
			offset INTEGER NOT NULL,
			line_count INTEGER NOT NULL DEFAULT 0,
			prefix_hash TEXT NOT NULL DEFAULT '',
			tail_hash TEXT NOT NULL DEFAULT '',
			updated_at_ms INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS file_offsets_session_idx ON file_offsets(session_id)`,
		`CREATE TABLE IF NOT EXISTS session_items (
			session_id TEXT NOT NULL,
			item_id TEXT NOT NULL,
			kind TEXT NOT NULL,
			revision INTEGER NOT NULL,
			content_hash TEXT NOT NULL,
			payload_json BLOB NOT NULL,
			ordinal INTEGER NOT NULL,
			turn_id TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (session_id, item_id)
		)`,
		`CREATE INDEX IF NOT EXISTS session_items_ordinal_idx ON session_items(session_id, ordinal)`,
		`CREATE TABLE IF NOT EXISTS attachment_provenance (
			path TEXT PRIMARY KEY,
			asset_id TEXT NOT NULL,
			name TEXT NOT NULL,
			mime TEXT NOT NULL,
			size INTEGER NOT NULL,
			sha256 TEXT NOT NULL,
			width INTEGER NOT NULL DEFAULT 0,
			height INTEGER NOT NULL DEFAULT 0,
			file_size INTEGER NOT NULL DEFAULT 0,
			file_mtime_ns INTEGER NOT NULL DEFAULT 0,
			updated_at_ms INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS index_meta (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS session_selections (
			session_id TEXT PRIMARY KEY,
			model TEXT NOT NULL DEFAULT '',
			reasoning_effort TEXT NOT NULL DEFAULT '',
			permission_mode TEXT NOT NULL DEFAULT '',
			web_owned INTEGER NOT NULL DEFAULT 0,
			updated_at_ms INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS bridge_pending_runs (
			session_id TEXT PRIMARY KEY,
			native_session_id TEXT NOT NULL,
			platform_session_id TEXT NOT NULL,
			baseline_updated_at_ms INTEGER NOT NULL DEFAULT 0,
			baseline_native_msg_id TEXT NOT NULL DEFAULT '',
			open_seen INTEGER NOT NULL DEFAULT 0,
			started_at_ms INTEGER NOT NULL,
			updated_at_ms INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS published_events (
			session_id TEXT NOT NULL,
			event_id TEXT NOT NULL,
			source_ordinal TEXT NOT NULL DEFAULT '',
			created_at_ms INTEGER NOT NULL,
			PRIMARY KEY (session_id, event_id)
		)`,
		`CREATE INDEX IF NOT EXISTS published_events_ordinal_idx ON published_events(session_id, source_ordinal)`,
		`CREATE TABLE IF NOT EXISTS notice_revisions (
			notice_id TEXT PRIMARY KEY,
			revision INTEGER NOT NULL,
			updated_at_ms INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS event_coverage (
			session_id TEXT PRIMARY KEY,
			earliest_ordinal TEXT NOT NULL DEFAULT '',
			highest_ordinal TEXT NOT NULL DEFAULT '',
			backfill_complete INTEGER NOT NULL DEFAULT 0,
			updated_at_ms INTEGER NOT NULL
		)`,
	}
	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	// The per-session owner table belonged to the old two-Harness Claude/ACP
	// dedupe workaround. Harness resolution now folds ACP drivers into their
	// Native Store, so drop the obsolete index table on upgrade.
	if _, err := db.Exec(`DROP TABLE IF EXISTS native_session_owners`); err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := db.Exec(`ALTER TABLE session_selections ADD COLUMN web_owned INTEGER NOT NULL DEFAULT 0`); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
		_ = db.Close()
		return nil, err
	}
	if _, err := db.Exec(`ALTER TABLE outbox ADD COLUMN quarantined INTEGER NOT NULL DEFAULT 0`); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
		_ = db.Close()
		return nil, err
	}
	if err := migrateOutboxResync(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	for _, column := range []string{"width", "height"} {
		if _, err := db.Exec(`ALTER TABLE attachment_provenance ADD COLUMN ` + column + ` INTEGER NOT NULL DEFAULT 0`); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
			_ = db.Close()
			return nil, err
		}
	}
	if err := ensureSessionControlColumns(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := db.Exec(`ALTER TABLE session_items ADD COLUMN turn_id TEXT NOT NULL DEFAULT ''`); err != nil && !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
		_ = db.Close()
		return nil, err
	}
	// Payload normalization changed with additive timestamps and native-image
	// paths. Existing offsets/session items contain old payloads; clear only
	// those caches so the next scan performs one full native rebuild. Sessions,
	// outbox, attachment provenance, and commands remain intact.
	const payloadNormalizationVersion = "createdat-image-v1"
	var storedVersion string
	err = db.QueryRow(`SELECT value FROM index_meta WHERE key='payload_normalization'`).Scan(&storedVersion)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		_ = db.Close()
		return nil, err
	}
	if storedVersion != payloadNormalizationVersion {
		tx, txErr := db.Begin()
		if txErr != nil {
			_ = db.Close()
			return nil, txErr
		}
		if _, txErr = tx.Exec(`DELETE FROM file_offsets`); txErr == nil {
			_, txErr = tx.Exec(`DELETE FROM session_items`)
		}
		if txErr == nil {
			_, txErr = tx.Exec(`INSERT INTO index_meta(key,value) VALUES('payload_normalization',?)
				ON CONFLICT(key) DO UPDATE SET value=excluded.value`, payloadNormalizationVersion)
		}
		if txErr != nil {
			_ = tx.Rollback()
			_ = db.Close()
			return nil, txErr
		}
		if txErr = tx.Commit(); txErr != nil {
			_ = db.Close()
			return nil, txErr
		}
	}
	// Claude Code stores generated titles in ai-title/custom-title lines. Older
	// Connector versions cached only the first user text, so force one full
	// Claude reparse to pick up the native generated title for existing files.
	const claudeTitleNormalizationVersion = "ai-title-v1"
	var claudeTitleVersion string
	err = db.QueryRow(`SELECT value FROM index_meta WHERE key='claude_title_normalization'`).Scan(&claudeTitleVersion)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		_ = db.Close()
		return nil, err
	}
	if claudeTitleVersion != claudeTitleNormalizationVersion {
		tx, txErr := db.Begin()
		if txErr != nil {
			_ = db.Close()
			return nil, txErr
		}
		if _, txErr = tx.Exec(`DELETE FROM file_offsets WHERE session_id IN (SELECT session_id FROM sessions WHERE harness_kind='claude')`); txErr == nil {
			_, txErr = tx.Exec(`DELETE FROM session_items WHERE session_id IN (SELECT session_id FROM sessions WHERE harness_kind='claude')`)
		}
		if txErr == nil {
			_, txErr = tx.Exec(`INSERT INTO index_meta(key,value) VALUES('claude_title_normalization',?)
				ON CONFLICT(key) DO UPDATE SET value=excluded.value`, claudeTitleNormalizationVersion)
		}
		if txErr != nil {
			_ = tx.Rollback()
			_ = db.Close()
			return nil, txErr
		}
		if txErr = tx.Commit(); txErr != nil {
			_ = db.Close()
			return nil, txErr
		}
	}
	// Codex native turn boundaries, item turn ids and display titles require a
	// full rollout reparse; older cached offsets/items predate those fields.
	const codexTurnNormalizationVersion = "native-turns-titles-automation-v2"
	var codexTurnVersion string
	err = db.QueryRow(`SELECT value FROM index_meta WHERE key='codex_turn_normalization'`).Scan(&codexTurnVersion)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		_ = db.Close()
		return nil, err
	}
	if codexTurnVersion != codexTurnNormalizationVersion {
		tx, txErr := db.Begin()
		if txErr != nil {
			_ = db.Close()
			return nil, txErr
		}
		if _, txErr = tx.Exec(`DELETE FROM file_offsets WHERE session_id IN (SELECT session_id FROM sessions WHERE harness_kind='codex')`); txErr == nil {
			_, txErr = tx.Exec(`DELETE FROM session_items WHERE session_id IN (SELECT session_id FROM sessions WHERE harness_kind='codex')`)
		}
		if txErr == nil {
			_, txErr = tx.Exec(`INSERT INTO index_meta(key,value) VALUES('codex_turn_normalization',?)
				ON CONFLICT(key) DO UPDATE SET value=excluded.value`, codexTurnNormalizationVersion)
		}
		if txErr != nil {
			_ = tx.Rollback()
			_ = db.Close()
			return nil, txErr
		}
		if txErr = tx.Commit(); txErr != nil {
			_ = db.Close()
			return nil, txErr
		}
	}
	return &Index{db: db, outboxMaxRows: defaultOutboxMaxRows, outboxMaxBytes: defaultOutboxMaxBytes}, nil
}

// ensureSessionControlColumns upgrades indexes created before Codex session
// runtime settings were persisted. New databases already have the columns.
func ensureSessionControlColumns(db *sql.DB) error {
	rows, err := db.Query(`PRAGMA table_info(sessions)`)
	if err != nil {
		return err
	}
	existing := map[string]struct{}{}
	for rows.Next() {
		var cid int
		var name, kind string
		var notNull, pk int
		var defaultValue any
		if err := rows.Scan(&cid, &name, &kind, &notNull, &defaultValue, &pk); err != nil {
			rows.Close()
			return err
		}
		existing[name] = struct{}{}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, column := range []string{"model", "reasoning_effort", "permission_mode", "native_turn_open", "native_turns_json"} {
		if _, ok := existing[column]; ok {
			continue
		}
		if _, err := db.Exec(`ALTER TABLE sessions ADD COLUMN ` + column + ` TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	return nil
}

func (i *Index) Close() error {
	if i == nil || i.db == nil {
		return nil
	}
	return i.db.Close()
}

func (i *Index) SaveFile(fp FileFingerprint) error {
	_, err := i.db.Exec(`INSERT INTO files(path,session_id,size,mtime_ns,latest_msg_id,updated_at_ms)
		VALUES(?,?,?,?,?,?)
		ON CONFLICT(path) DO UPDATE SET session_id=excluded.session_id,size=excluded.size,mtime_ns=excluded.mtime_ns,latest_msg_id=excluded.latest_msg_id,updated_at_ms=excluded.updated_at_ms`,
		fp.Path, fp.SessionID, fp.Size, fp.MTimeNS, fp.LatestMsgID, fp.UpdatedAtMS)
	return err
}

func (i *Index) FileOffset(path string) (FileOffsetRecord, bool, error) {
	var record FileOffsetRecord
	err := i.db.QueryRow(`SELECT path,session_id,file_identity,size,mtime_ns,offset,line_count,prefix_hash,tail_hash,updated_at_ms
		FROM file_offsets WHERE path=?`, path).
		Scan(&record.Path, &record.SessionID, &record.FileIdentity, &record.Size, &record.MTimeNS, &record.Offset, &record.LineCount, &record.PrefixHash, &record.TailHash, &record.UpdatedAtMS)
	if err == sql.ErrNoRows {
		return FileOffsetRecord{}, false, nil
	}
	if err != nil {
		return FileOffsetRecord{}, false, err
	}
	return record, true, nil
}

// SaveSessionSnapshot replaces all cached items for a session and commits the
// new file offset in the same transaction. Used after a full rebuild.
func (i *Index) SaveSessionSnapshot(session *ParsedSession, offset FileOffsetRecord) error {
	tx, err := i.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := upsertSessionTx(tx, session); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM session_items WHERE session_id=?`, session.SessionID); err != nil {
		return err
	}
	for _, item := range session.Items {
		if err := upsertSessionItemTx(tx, session.SessionID, item); err != nil {
			return err
		}
	}
	if err := upsertFileOffsetTx(tx, offset); err != nil {
		return err
	}
	return tx.Commit()
}

// SaveSessionIncrement appends new items and advances the offset atomically.
// If this returns an error, neither the items nor the offset are visible.
func (i *Index) SaveSessionIncrement(session *ParsedSession, items []ParsedItem, offset FileOffsetRecord) error {
	tx, err := i.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := upsertSessionTx(tx, session); err != nil {
		return err
	}
	for _, item := range items {
		if err := upsertSessionItemTx(tx, session.SessionID, item); err != nil {
			return err
		}
	}
	if err := upsertFileOffsetTx(tx, offset); err != nil {
		return err
	}
	return tx.Commit()
}

// SaveAttachmentProvenance records that a local image path belongs to an
// already-uploaded asset. Codex records only the materialized temp path for a
// Waystation-uploaded image, and that temp directory is cleaned at command end;
// this mapping lets a later scan restore the original assetId without faking
// bytes or uploading a second copy.
func (i *Index) SaveAttachmentProvenance(rawPath string, descriptor attachmentDescriptor, fileSize, fileMTimeNS int64) error {
	key, ok := attachmentProvenancePath(rawPath)
	if !ok || strings.TrimSpace(descriptor.ID) == "" {
		return errors.New("attachment provenance is invalid")
	}
	_, err := i.db.Exec(`INSERT INTO attachment_provenance(path,asset_id,name,mime,size,sha256,width,height,file_size,file_mtime_ns,updated_at_ms)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(path) DO UPDATE SET asset_id=excluded.asset_id,name=excluded.name,mime=excluded.mime,size=excluded.size,sha256=excluded.sha256,width=excluded.width,height=excluded.height,file_size=excluded.file_size,file_mtime_ns=excluded.file_mtime_ns,updated_at_ms=excluded.updated_at_ms`,
		key, descriptor.ID, descriptor.Name, descriptor.MIME, descriptor.Size, descriptor.SHA256, descriptor.Width, descriptor.Height, fileSize, fileMTimeNS, nowMS())
	return err
}

// AttachmentProvenance returns a mapping only while the path still describes
// the same file. A missing path is the normal case after the connector cleans a
// materialized command directory, so the mapping remains valid; an existing
// path whose size/mtime changed is treated as a different image.
func (i *Index) AttachmentProvenance(rawPath string) (attachmentDescriptor, bool) {
	key, ok := attachmentProvenancePath(rawPath)
	if !ok {
		return attachmentDescriptor{}, false
	}
	descriptor := attachmentDescriptor{}
	var fileSize, fileMTimeNS int64
	var updatedAtMS int64
	err := i.db.QueryRow(`SELECT asset_id,name,mime,size,sha256,width,height,file_size,file_mtime_ns,updated_at_ms
		FROM attachment_provenance WHERE path=?`, key).
		Scan(&descriptor.ID, &descriptor.Name, &descriptor.MIME, &descriptor.Size, &descriptor.SHA256, &descriptor.Width, &descriptor.Height, &fileSize, &fileMTimeNS, &updatedAtMS)
	if err != nil || descriptor.ID == "" {
		return attachmentDescriptor{}, false
	}
	if info, statErr := os.Stat(key); statErr == nil {
		if fileSize > 0 && (info.Size() != fileSize || info.ModTime().UnixNano() != fileMTimeNS) {
			return attachmentDescriptor{}, false
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return attachmentDescriptor{}, false
	}
	return descriptor, true
}

func attachmentProvenancePath(rawPath string) (string, bool) {
	value := strings.TrimSpace(fileURLToPath(rawPath))
	if value == "" {
		return "", false
	}
	absolute, err := filepath.Abs(value)
	if err != nil {
		return "", false
	}
	return filepath.Clean(absolute), true
}

func upsertSessionTx(tx *sql.Tx, session *ParsedSession) error {
	nativeTurnOpen := ""
	if session.NativeTurnOpen {
		nativeTurnOpen = "1"
	}
	nativeTurnsJSON := ""
	if len(session.NativeTurns) > 0 {
		if encoded, err := json.Marshal(session.NativeTurns); err == nil {
			nativeTurnsJSON = string(encoded)
		}
	}
	_, err := tx.Exec(`INSERT INTO sessions(session_id,native_session_id,harness_kind,path,title,cwd,model,reasoning_effort,permission_mode,latest_native_msg_id,updated_at_ms,source_state,native_turn_open,native_turns_json)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(session_id) DO UPDATE SET native_session_id=excluded.native_session_id,harness_kind=excluded.harness_kind,path=excluded.path,title=excluded.title,cwd=excluded.cwd,model=excluded.model,reasoning_effort=excluded.reasoning_effort,permission_mode=excluded.permission_mode,latest_native_msg_id=excluded.latest_native_msg_id,updated_at_ms=excluded.updated_at_ms,source_state=excluded.source_state,native_turn_open=excluded.native_turn_open,native_turns_json=excluded.native_turns_json`,
		session.SessionID, session.NativeSessionID, session.HarnessKind, session.Path, session.Title, session.Cwd, session.Model, session.ReasoningEffort, session.PermissionMode, session.LatestNativeMsgID, session.UpdatedAtMS, session.SourceState, nativeTurnOpen, nativeTurnsJSON)
	return err
}

func upsertSessionItemTx(tx *sql.Tx, sessionID string, item ParsedItem) error {
	_, err := tx.Exec(`INSERT INTO session_items(session_id,item_id,kind,revision,content_hash,payload_json,ordinal,turn_id)
		VALUES(?,?,?,?,?,?,?,?)
		ON CONFLICT(session_id,item_id) DO UPDATE SET kind=excluded.kind,revision=excluded.revision,content_hash=excluded.content_hash,payload_json=excluded.payload_json,ordinal=excluded.ordinal,turn_id=excluded.turn_id`,
		sessionID, item.ItemID, item.Kind, item.Revision, item.ContentHash, item.PayloadJSON, item.Ordinal, item.TurnID)
	return err
}

func upsertFileOffsetTx(tx *sql.Tx, record FileOffsetRecord) error {
	// A session can move between sessions/ and archived_sessions/. Keep only
	// the offset row for its current path.
	if _, err := tx.Exec(`DELETE FROM file_offsets WHERE session_id=? AND path<>?`, record.SessionID, record.Path); err != nil {
		return err
	}
	_, err := tx.Exec(`INSERT INTO file_offsets(path,session_id,file_identity,size,mtime_ns,offset,line_count,prefix_hash,tail_hash,updated_at_ms)
		VALUES(?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(path) DO UPDATE SET session_id=excluded.session_id,file_identity=excluded.file_identity,size=excluded.size,mtime_ns=excluded.mtime_ns,offset=excluded.offset,line_count=excluded.line_count,prefix_hash=excluded.prefix_hash,tail_hash=excluded.tail_hash,updated_at_ms=excluded.updated_at_ms`,
		record.Path, record.SessionID, record.FileIdentity, record.Size, record.MTimeNS, record.Offset, record.LineCount, record.PrefixHash, record.TailHash, record.UpdatedAtMS)
	return err
}

// LoadSessions reconstructs the cached sessions and items after a Connector
// restart. The caller fills in HarnessID from its current Codex root.
func (i *Index) LoadSessions() ([]*ParsedSession, error) {
	rows, err := i.db.Query(`SELECT session_id,native_session_id,harness_kind,path,title,cwd,model,reasoning_effort,permission_mode,latest_native_msg_id,updated_at_ms,source_state,native_turn_open,native_turns_json FROM sessions`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byID := map[string]*ParsedSession{}
	order := []string{}
	for rows.Next() {
		session := &ParsedSession{}
		var nativeTurnOpen string
		var nativeTurnsJSON string
		if err := rows.Scan(&session.SessionID, &session.NativeSessionID, &session.HarnessKind, &session.Path, &session.Title, &session.Cwd, &session.Model, &session.ReasoningEffort, &session.PermissionMode, &session.LatestNativeMsgID, &session.UpdatedAtMS, &session.SourceState, &nativeTurnOpen, &nativeTurnsJSON); err != nil {
			return nil, err
		}
		session.NativeTurnOpen = nativeTurnOpen == "1"
		if strings.TrimSpace(nativeTurnsJSON) != "" {
			_ = json.Unmarshal([]byte(nativeTurnsJSON), &session.NativeTurns)
		}
		byID[session.SessionID] = session
		order = append(order, session.SessionID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	itemRows, err := i.db.Query(`SELECT session_id,item_id,kind,revision,content_hash,payload_json,ordinal,turn_id FROM session_items ORDER BY session_id,ordinal ASC`)
	if err != nil {
		return nil, err
	}
	defer itemRows.Close()
	for itemRows.Next() {
		var sessionID string
		var item ParsedItem
		if err := itemRows.Scan(&sessionID, &item.ItemID, &item.Kind, &item.Revision, &item.ContentHash, &item.PayloadJSON, &item.Ordinal, &item.TurnID); err != nil {
			return nil, err
		}
		if session := byID[sessionID]; session != nil {
			session.Items = append(session.Items, item)
		}
	}
	if err := itemRows.Err(); err != nil {
		return nil, err
	}
	out := make([]*ParsedSession, 0, len(order))
	for _, id := range order {
		session := byID[id]
		sort.SliceStable(session.Items, func(a, b int) bool { return session.Items[a].Ordinal < session.Items[b].Ordinal })
		out = append(out, session)
	}
	return out, nil
}

func (i *Index) MarkSessionMissing(sessionID string) error {
	_, err := i.db.Exec(`UPDATE sessions SET source_state='missing' WHERE session_id=? AND source_state<>'missing'`, sessionID)
	return err
}

func (i *Index) SaveSession(session *ParsedSession) error {
	nativeTurnsJSON := ""
	if len(session.NativeTurns) > 0 {
		if encoded, err := json.Marshal(session.NativeTurns); err == nil {
			nativeTurnsJSON = string(encoded)
		}
	}
	_, err := i.db.Exec(`INSERT INTO sessions(session_id,native_session_id,harness_kind,path,title,cwd,model,reasoning_effort,permission_mode,latest_native_msg_id,updated_at_ms,source_state,native_turns_json)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(session_id) DO UPDATE SET native_session_id=excluded.native_session_id,harness_kind=excluded.harness_kind,path=excluded.path,title=excluded.title,cwd=excluded.cwd,model=excluded.model,reasoning_effort=excluded.reasoning_effort,permission_mode=excluded.permission_mode,latest_native_msg_id=excluded.latest_native_msg_id,updated_at_ms=excluded.updated_at_ms,source_state=excluded.source_state,native_turns_json=excluded.native_turns_json`,
		session.SessionID, session.NativeSessionID, session.HarnessKind, session.Path, session.Title, session.Cwd, session.Model, session.ReasoningEffort, session.PermissionMode, session.LatestNativeMsgID, session.UpdatedAtMS, session.SourceState, nativeTurnsJSON)
	return err
}

// UpdateSessionCwd corrects the stable project workspace of an already cached
// session without rewriting its metadata or item rows.
func (i *Index) UpdateSessionCwd(sessionID, cwd string) error {
	_, err := i.db.Exec(`UPDATE sessions SET cwd=? WHERE session_id=?`, cwd, sessionID)
	return err
}

type CommandResultRecord struct {
	State        string
	ResultJSON   string
	ErrorCode    string
	ErrorMessage string
}

type OutboxRecord struct {
	ID          string
	Kind        string
	SessionID   string
	Payload     []byte
	CreatedAtMS int64
	// ResyncFinalID identifies the replay generation by its terminal batch id.
	// Ordinary window materializations never carry this value.
	ResyncFinalID string
}

// LoadSessionSelections returns the durable model/effort/permission overrides
// keyed by WTP session id.
func (i *Index) LoadSessionSelections() (map[string]SessionSelection, error) {
	rows, err := i.db.Query(`SELECT session_id,model,reasoning_effort,permission_mode,web_owned FROM session_selections`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]SessionSelection{}
	for rows.Next() {
		var sessionID string
		var selection SessionSelection
		var webOwned int
		if err := rows.Scan(&sessionID, &selection.Model, &selection.ReasoningEffort, &selection.PermissionMode, &webOwned); err != nil {
			return nil, err
		}
		selection.Web = webOwned != 0
		out[sessionID] = selection
	}
	return out, rows.Err()
}

func (i *Index) SaveSessionSelection(sessionID string, selection SessionSelection) error {
	webOwned := 0
	if selection.Web {
		webOwned = 1
	}
	_, err := i.db.Exec(`INSERT INTO session_selections(session_id,model,reasoning_effort,permission_mode,web_owned,updated_at_ms)
		VALUES(?,?,?,?,?,?)
		ON CONFLICT(session_id) DO UPDATE SET model=excluded.model,reasoning_effort=excluded.reasoning_effort,permission_mode=excluded.permission_mode,web_owned=excluded.web_owned,updated_at_ms=excluded.updated_at_ms`,
		sessionID, selection.Model, selection.ReasoningEffort, selection.PermissionMode, webOwned, time.Now().UnixMilli())
	return err
}

// BridgePendingRunRecord is the durable identity needed to stop a DSH Desktop
// Bridge turn after a Connector restart. The Bridge exposes no run listing, so
// without this record Stop could only report already_stopped while the native
// DSH turn kept running.
type BridgePendingRunRecord struct {
	SessionID           string
	NativeSessionID     string
	PlatformSessionID   string
	BaselineUpdatedAtMS int64
	BaselineNativeMsgID string
	OpenSeen            bool
	StartedAtMS         int64
}

func (i *Index) SaveBridgePendingRun(record BridgePendingRunRecord) error {
	if strings.TrimSpace(record.SessionID) == "" || strings.TrimSpace(record.NativeSessionID) == "" ||
		strings.TrimSpace(record.PlatformSessionID) == "" {
		return errors.New("bridge pending run identity is incomplete")
	}
	openSeen := 0
	if record.OpenSeen {
		openSeen = 1
	}
	startedAt := record.StartedAtMS
	if startedAt <= 0 {
		startedAt = nowMS()
	}
	_, err := i.db.Exec(`INSERT INTO bridge_pending_runs(session_id,native_session_id,platform_session_id,baseline_updated_at_ms,baseline_native_msg_id,open_seen,started_at_ms,updated_at_ms)
		VALUES(?,?,?,?,?,?,?,?)
		ON CONFLICT(session_id) DO UPDATE SET native_session_id=excluded.native_session_id,platform_session_id=excluded.platform_session_id,baseline_updated_at_ms=excluded.baseline_updated_at_ms,baseline_native_msg_id=excluded.baseline_native_msg_id,open_seen=excluded.open_seen,started_at_ms=excluded.started_at_ms,updated_at_ms=excluded.updated_at_ms`,
		record.SessionID, record.NativeSessionID, record.PlatformSessionID, record.BaselineUpdatedAtMS,
		record.BaselineNativeMsgID, openSeen, startedAt, nowMS())
	return err
}

func (i *Index) DeleteBridgePendingRun(sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return nil
	}
	_, err := i.db.Exec(`DELETE FROM bridge_pending_runs WHERE session_id=?`, sessionID)
	return err
}

func (i *Index) LoadBridgePendingRuns() ([]BridgePendingRunRecord, error) {
	rows, err := i.db.Query(`SELECT session_id,native_session_id,platform_session_id,baseline_updated_at_ms,baseline_native_msg_id,open_seen,started_at_ms
		FROM bridge_pending_runs ORDER BY started_at_ms ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]BridgePendingRunRecord, 0, 4)
	for rows.Next() {
		var record BridgePendingRunRecord
		var openSeen int
		if err := rows.Scan(&record.SessionID, &record.NativeSessionID, &record.PlatformSessionID,
			&record.BaselineUpdatedAtMS, &record.BaselineNativeMsgID, &openSeen, &record.StartedAtMS); err != nil {
			return nil, err
		}
		record.OpenSeen = openSeen != 0
		out = append(out, record)
	}
	return out, rows.Err()
}

func (i *Index) CommandResult(commandID string) (CommandResultRecord, bool) {
	var record CommandResultRecord
	err := i.db.QueryRow(`SELECT state,result_json,error_code,error_message FROM command_results WHERE command_id=?`, commandID).
		Scan(&record.State, &record.ResultJSON, &record.ErrorCode, &record.ErrorMessage)
	return record, err == nil
}

func (i *Index) SaveCommandResult(commandID string, record CommandResultRecord) error {
	_, err := i.db.Exec(`INSERT INTO command_results(command_id,state,result_json,error_code,error_message,updated_at_ms)
		VALUES(?,?,?,?,?,?)
		ON CONFLICT(command_id) DO UPDATE SET state=excluded.state,result_json=excluded.result_json,error_code=excluded.error_code,error_message=excluded.error_message,updated_at_ms=excluded.updated_at_ms`,
		commandID, record.State, record.ResultJSON, record.ErrorCode, record.ErrorMessage, nowMS())
	return err
}

// MarkCommandInterrupted converts a persisted running attempt into an explicitly
// uncertain result. The conditional update cannot overwrite a terminal result
// written concurrently by the original execution.
func (i *Index) MarkCommandInterrupted(commandID, message string) (CommandResultRecord, error) {
	if _, err := i.db.Exec(`UPDATE command_results
		SET state='result_unknown',error_code='result_unknown',error_message=?,updated_at_ms=?
		WHERE command_id=? AND state='running'`, message, nowMS(), commandID); err != nil {
		return CommandResultRecord{}, err
	}
	record, _ := i.CommandResult(commandID)
	return record, nil
}

// EnqueueOutbox persists a fully encoded connector frame before it is sent.
// Re-enqueuing the same id is idempotent so callers can safely retry a local
// write after an uncertain crash.
func (i *Index) EnqueueOutbox(record OutboxRecord) error {
	tx, err := i.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if record.ResyncFinalID != "" {
		var finalID string
		if err := tx.QueryRow(`SELECT final_batch_id FROM outbox_resync WHERE session_id=?`, record.SessionID).Scan(&finalID); err != nil {
			return err
		}
		if finalID != record.ResyncFinalID {
			return errors.New("outbox resync replay is no longer current")
		}
	}
	if _, err := tx.Exec(`INSERT INTO outbox(id,kind,session_id,payload,created_at_ms,resync_final_id)
		VALUES(?,?,?,?,?,?)
		ON CONFLICT(id) DO NOTHING`,
		record.ID, record.Kind, record.SessionID, record.Payload, record.CreatedAtMS, record.ResyncFinalID); err != nil {
		return err
	}
	if err := i.trimOutbox(tx); err != nil {
		return err
	}
	if record.ResyncFinalID != "" {
		var finalID string
		if err := tx.QueryRow(`SELECT final_batch_id FROM outbox_resync WHERE session_id=?`, record.SessionID).Scan(&finalID); err != nil {
			return err
		}
		if finalID != record.ResyncFinalID {
			// This generation cannot fit in the durable queue; roll back the
			// append rather than sending a chunk whose row was just trimmed.
			return errors.New("outbox resync replay exceeds outbox limits")
		}
	}
	return tx.Commit()
}

// SetOutboxLimits configures bounded retention. Values <=0 keep the defaults.
func (i *Index) SetOutboxLimits(maxRows int, maxBytes int64) {
	if maxRows > 0 {
		i.outboxMaxRows = maxRows
	}
	if maxBytes > 0 {
		i.outboxMaxBytes = maxBytes
	}
}

// trimOutbox bounds the durable queue. Coalescible metadata frames are reduced
// first; if the byte/row budget is still exceeded, the oldest reconstructible
// conversation frames (legacy timeline batches and event batches) are dropped and
// their sessions are recorded for a full re-materialization on the next
// connection. Conversation history is reconstructible from the native Harness
// source, so evicting it is safer than unbounded disk growth, and the session
// marker (outbox_resync) is what prevents the dropped delta from becoming a
// silent data-loss gap.
func (i *Index) trimOutbox(tx *sql.Tx) error {
	var rows int
	var bytes int64
	if err := tx.QueryRow(`SELECT count(*),COALESCE(sum(length(payload)),0) FROM outbox WHERE quarantined=0`).Scan(&rows, &bytes); err != nil {
		return err
	}
	if rows <= i.outboxMaxRows && bytes <= i.outboxMaxBytes {
		return nil
	}
	// Keep only the newest metadata snapshot per kind.
	if _, err := tx.Exec(`DELETE FROM outbox WHERE quarantined=0 AND kind IN ('harnesses','sessions')
		AND seq NOT IN (SELECT max(seq) FROM outbox WHERE quarantined=0 AND kind IN ('harnesses','sessions') GROUP BY kind)`); err != nil {
		return err
	}
	if err := tx.QueryRow(`SELECT count(*),COALESCE(sum(length(payload)),0) FROM outbox WHERE quarantined=0`).Scan(&rows, &bytes); err != nil {
		return err
	}
	for rows > i.outboxMaxRows || bytes > i.outboxMaxBytes {
		var seq int64
		var sessionID, finalID string
		var size int64
		err := tx.QueryRow(`SELECT seq,session_id,resync_final_id,length(payload) FROM outbox
			WHERE quarantined=0 AND kind IN ('timeline','event_batch') ORDER BY seq ASC LIMIT 1`).Scan(&seq, &sessionID, &finalID, &size)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM outbox WHERE seq=?`, seq); err != nil {
			return err
		}
		if err := recordOutboxResync(tx, sessionID, finalID, seq); err != nil {
			return err
		}
		rows--
		bytes -= size
	}
	// Extreme override: if only non-reconstructible frames remain (command
	// results, stale metadata), evict the oldest rows so the queue still
	// respects the hard cap. A dropped command result is recoverable from the
	// command_results table when the command is retried; a dropped conversation
	// frame still records its session for resync.
	for rows > i.outboxMaxRows || bytes > i.outboxMaxBytes {
		var seq int64
		var kind, sessionID, finalID string
		var size int64
		err := tx.QueryRow(`SELECT seq,kind,session_id,resync_final_id,length(payload) FROM outbox WHERE quarantined=0 ORDER BY seq ASC LIMIT 1`).Scan(&seq, &kind, &sessionID, &finalID, &size)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM outbox WHERE seq=?`, seq); err != nil {
			return err
		}
		if kind == "timeline" || kind == "event_batch" {
			if err := recordOutboxResync(tx, sessionID, finalID, seq); err != nil {
				return err
			}
		}
		rows--
		bytes -= size
	}
	return nil
}

// recordOutboxResync durably marks one session as needing a fresh
// snapshot/backfill because a queued conversation frame was evicted.
func recordOutboxResync(tx *sql.Tx, sessionID, lostFinalID string, lostSeq int64) error {
	if strings.TrimSpace(sessionID) == "" {
		return nil
	}
	_, err := tx.Exec(`INSERT INTO outbox_resync(session_id,created_at_ms) VALUES(?,?)
		ON CONFLICT(session_id) DO UPDATE SET created_at_ms=excluded.created_at_ms,
		final_batch_id=CASE WHEN final_batch_id=? OR (?='' AND ?>start_seq) THEN '' ELSE final_batch_id END`,
		sessionID, nowMS(), lostFinalID, lostFinalID, lostSeq)
	return err
}

// ResyncSessions lists sessions whose queued conversation frames were evicted.
func (i *Index) ResyncSessions(limit int) ([]string, error) {
	if limit <= 0 {
		limit = 1000
	}
	rows, err := i.db.Query(`SELECT session_id FROM outbox_resync ORDER BY created_at_ms ASC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (i *Index) ClearResyncSessions(ids []string) error {
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, err := i.db.Exec(`DELETE FROM outbox_resync WHERE session_id=?`, id); err != nil {
			return err
		}
	}
	return nil
}

// migrateOutboxResync upgrades the two tables atomically. Older builds gave
// repair chunks and requested window chunks the same shape on disk. For a
// marked session neither is enough to prove repair; drop those ambiguous rows
// and rebuild from native history, without touching its queued live frames.
func migrateOutboxResync(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`ALTER TABLE outbox ADD COLUMN resync_final_id TEXT NOT NULL DEFAULT ''`); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
			return nil // Both columns and legacy cleanup were committed together.
		}
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE outbox_resync ADD COLUMN final_batch_id TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE outbox_resync ADD COLUMN start_seq INTEGER NOT NULL DEFAULT 0`); err != nil {
		return err
	}
	rows, err := tx.Query(`SELECT o.id,o.payload FROM outbox o JOIN outbox_resync r ON r.session_id=o.session_id
		WHERE o.quarantined=0 AND o.kind='event_batch'`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ambiguous []string
	for rows.Next() {
		var id string
		var payload []byte
		if err := rows.Scan(&id, &payload); err != nil {
			return err
		}
		var frame waystationv2.ConnectorFrame
		if proto.Unmarshal(payload, &frame) == nil && frame.GetEvents().GetMaterialization() {
			ambiguous = append(ambiguous, id)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, id := range ambiguous {
		if _, err := tx.Exec(`DELETE FROM outbox WHERE id=?`, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// BeginOutboxResync starts a new generation of an existing durable repair.
// Its sequence watermark precedes the native snapshot: a live row enqueued
// afterward may contain work the generation did not capture. Losing such a
// row invalidates the generation, while trimming old backlog does not.
func (i *Index) BeginOutboxResync(sessionID, finalID string) error {
	tx, err := i.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.Exec(`UPDATE outbox_resync SET final_batch_id=?, start_seq=(SELECT COALESCE(MAX(seq),0) FROM outbox)
		WHERE session_id=?`, finalID, sessionID)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed == 0 {
		return sql.ErrNoRows
	}
	if _, err := tx.Exec(`DELETE FROM outbox WHERE session_id=? AND quarantined=0 AND resync_final_id<>''`, sessionID); err != nil {
		return err
	}
	return tx.Commit()
}

// RecoverOutboxResync discards incomplete or invalidated generations before
// the first flush. An existing final row proves the producer reached the end;
// earlier rows may already have been accepted, but none can have been evicted
// without invalidating the generation in the same SQLite transaction.
func (i *Index) RecoverOutboxResync() (pending map[string]bool, batches map[string]string, err error) {
	tx, err := i.db.Begin()
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE outbox_resync AS r SET final_batch_id='' WHERE final_batch_id<>'' AND NOT EXISTS (
		SELECT 1 FROM outbox o WHERE o.id=r.final_batch_id AND o.session_id=r.session_id
		AND o.resync_final_id=r.final_batch_id AND o.quarantined=0)`); err != nil {
		return nil, nil, err
	}
	if _, err := tx.Exec(`DELETE FROM outbox AS o WHERE quarantined=0 AND resync_final_id<>'' AND NOT EXISTS (
		SELECT 1 FROM outbox_resync r WHERE r.session_id=o.session_id AND r.final_batch_id=o.resync_final_id)`); err != nil {
		return nil, nil, err
	}
	rows, err := tx.Query(`SELECT r.session_id,COALESCE(o.id,'') FROM outbox_resync r
		LEFT JOIN outbox o ON o.session_id=r.session_id AND o.resync_final_id=r.final_batch_id
		AND o.resync_final_id<>'' AND o.quarantined=0`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	pending, batches = map[string]bool{}, map[string]string{}
	for rows.Next() {
		var sessionID, id string
		if err := rows.Scan(&sessionID, &id); err != nil {
			return nil, nil, err
		}
		pending[sessionID] = true
		if id != "" {
			batches[id] = sessionID
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, nil, err
	}
	return pending, batches, tx.Commit()
}

func (i *Index) OutboxResyncChunkCurrent(id string) (bool, error) {
	var current bool
	err := i.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM outbox o JOIN outbox_resync r
		ON r.session_id=o.session_id AND r.final_batch_id=o.resync_final_id
		WHERE o.id=? AND o.resync_final_id<>'' AND o.quarantined=0)`, id).Scan(&current)
	return current, err
}

// AcceptOutbox atomically removes the accepted row and (only for an accepted
// final chunk of the current, fully acknowledged generation) its repair marker.
func (i *Index) AcceptOutbox(id string) (completedSession string, err error) {
	tx, err := i.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var sessionID, finalID string
	err = tx.QueryRow(`SELECT session_id,resync_final_id FROM outbox WHERE id=? AND quarantined=0`, id).Scan(&sessionID, &finalID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if _, err := tx.Exec(`DELETE FROM outbox WHERE id=?`, id); err != nil {
		return "", err
	}
	if finalID != "" && id == finalID {
		result, err := tx.Exec(`DELETE FROM outbox_resync WHERE session_id=? AND final_batch_id=? AND NOT EXISTS (
			SELECT 1 FROM outbox WHERE session_id=? AND resync_final_id=? AND quarantined=0)`, sessionID, finalID, sessionID, finalID)
		if err != nil {
			return "", err
		}
		deleted, err := result.RowsAffected()
		if err != nil {
			return "", err
		}
		if deleted != 0 {
			completedSession = sessionID
		}
	}
	return completedSession, tx.Commit()
}

func (i *Index) PendingOutbox(limit int) ([]OutboxRecord, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	// A repair must not sit beyond the read limit behind the live rows it holds.
	rows, err := i.db.Query(`SELECT o.id,o.kind,o.session_id,o.payload,o.created_at_ms,o.resync_final_id FROM outbox o
		LEFT JOIN outbox_resync r ON r.session_id=o.session_id AND r.final_batch_id=o.resync_final_id AND o.resync_final_id<>''
		WHERE o.quarantined=0 ORDER BY (r.session_id IS NULL),o.seq LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []OutboxRecord{}
	for rows.Next() {
		var record OutboxRecord
		if err := rows.Scan(&record.ID, &record.Kind, &record.SessionID, &record.Payload, &record.CreatedAtMS, &record.ResyncFinalID); err != nil {
			return nil, err
		}
		out = append(out, record)
	}
	return out, rows.Err()
}

func (i *Index) DeleteOutbox(outboxID string) error {
	if outboxID == "" {
		return nil
	}
	tx, err := i.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE outbox_resync SET final_batch_id='' WHERE final_batch_id=(
		SELECT resync_final_id FROM outbox WHERE id=? AND session_id=outbox_resync.session_id AND resync_final_id<>'')`, outboxID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM outbox WHERE id=?`, outboxID); err != nil {
		return err
	}
	return tx.Commit()
}

// CountOutboxForSession returns how many durable frames exist for one session.
// flushOutbox uses it to know whether the loaded window covered the whole
// backlog before clearing the session's in-memory ordering barrier.
func (i *Index) CountOutboxForSession(sessionID string) (int, error) {
	if strings.TrimSpace(sessionID) == "" {
		return 0, nil
	}
	var count int
	err := i.db.QueryRow(`SELECT COUNT(*) FROM outbox WHERE session_id=? AND quarantined=0`, sessionID).Scan(&count)
	return count, err
}

// OutboxRecordInfo returns the session and kind for a durable row.
func (i *Index) OutboxRecordInfo(outboxID string) (sessionID, kind string, exists bool, err error) {
	if strings.TrimSpace(outboxID) == "" {
		return "", "", false, nil
	}
	err = i.db.QueryRow(`SELECT session_id,kind FROM outbox WHERE id=? AND quarantined=0`, outboxID).Scan(&sessionID, &kind)
	if err == sql.ErrNoRows {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	return sessionID, kind, true, nil
}

// MarkOutboxResync records that a session needs a full re-materialization
// because a durable event frame was quarantined/dropped.
func (i *Index) MarkOutboxResync(sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return nil
	}
	_, err := i.db.Exec(`INSERT INTO outbox_resync(session_id,created_at_ms) VALUES(?,?)
		ON CONFLICT(session_id) DO UPDATE SET created_at_ms=excluded.created_at_ms`, sessionID, nowMS())
	return err
}

// QuarantineOutbox keeps a permanently rejected durable frame for diagnostics
// and manual recovery while removing it from the active ordering queue, so one
// bad head cannot wedge every later frame for the session.
func (i *Index) QuarantineOutbox(outboxID string) error {
	if strings.TrimSpace(outboxID) == "" {
		return nil
	}
	tx, err := i.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var sessionID, kind, finalID string
	var seq int64
	err = tx.QueryRow(`SELECT session_id,kind,resync_final_id,seq FROM outbox WHERE id=? AND quarantined=0`, outboxID).Scan(&sessionID, &kind, &finalID, &seq)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE outbox SET quarantined=1 WHERE id=?`, outboxID); err != nil {
		return err
	}
	if kind == "event_batch" || kind == "timeline" {
		if err := recordOutboxResync(tx, sessionID, finalID, seq); err != nil {
			return err
		}
	}
	// Quarantined rows are excluded from the active queue and its trim budget,
	// but keep a bounded diagnostic history so they cannot grow without limit.
	if _, err := tx.Exec(`DELETE FROM outbox WHERE quarantined=1 AND seq NOT IN (
		SELECT seq FROM outbox WHERE quarantined=1 ORDER BY seq DESC LIMIT 1000)`); err != nil {
		return err
	}
	return tx.Commit()
}

// OutboxCounts returns active and quarantined row counts plus the oldest active
// timestamp (0 when the active queue is empty).
func (i *Index) OutboxCounts() (active, quarantined int, oldestCreatedAtMS int64, err error) {
	err = i.db.QueryRow(`SELECT
		COALESCE(SUM(CASE WHEN quarantined=0 THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN quarantined=1 THEN 1 ELSE 0 END),0),
		COALESCE(MIN(CASE WHEN quarantined=0 THEN created_at_ms END),0)
		FROM outbox`).Scan(&active, &quarantined, &oldestCreatedAtMS)
	return active, quarantined, oldestCreatedAtMS, err
}

// OutboxStats returns the active outbox row count and the timestamp of the
// oldest one. Kept for callers that only need the active queue.
func (i *Index) OutboxStats() (count int, oldestCreatedAtMS int64, err error) {
	count, _, oldestCreatedAtMS, err = i.OutboxCounts()
	return count, oldestCreatedAtMS, err
}

// RetentionPolicy bounds local SQLite growth. Durations are evaluated against
// NowMS so tests can advance time deterministically.
type RetentionPolicy struct {
	NowMS                     int64
	CommandResultTTLMS        int64
	NoticeRevisionTTLMS       int64
	PublishedEventTTLMS       int64
	AttachmentTTLMS           int64
	MissingSessionTTLMS       int64
	PublishedEventsPerSession int
}

// DefaultRetentionPolicy returns the production retention limits anchored at
// nowMS. Outbox rows and session selections are never pruned by Prune: they are
// required for delivery ordering and resume correctness.
func DefaultRetentionPolicy(nowMS int64) RetentionPolicy {
	return RetentionPolicy{
		NowMS:                     nowMS,
		CommandResultTTLMS:        int64((30 * 24 * time.Hour).Milliseconds()),
		NoticeRevisionTTLMS:       int64((7 * 24 * time.Hour).Milliseconds()),
		PublishedEventTTLMS:       int64((30 * 24 * time.Hour).Milliseconds()),
		AttachmentTTLMS:           int64((30 * 24 * time.Hour).Milliseconds()),
		MissingSessionTTLMS:       int64((7 * 24 * time.Hour).Milliseconds()),
		PublishedEventsPerSession: 5000,
	}
}

// PruneStats reports the rows removed by one Prune pass.
type PruneStats struct {
	CommandResults  int64
	NoticeRevisions int64
	PublishedEvents int64
	Attachments     int64
	Sessions        int64
	SessionItems    int64
	FileOffsets     int64
	EventCoverage   int64
}

// Empty reports whether the pass removed nothing.
func (s PruneStats) Empty() bool {
	return s.CommandResults == 0 && s.NoticeRevisions == 0 && s.PublishedEvents == 0 &&
		s.Attachments == 0 && s.Sessions == 0 && s.SessionItems == 0 && s.FileOffsets == 0 && s.EventCoverage == 0
}

// Prune applies bounded retention to the local cache tables. It keeps durable
// outbox rows, session selections and active session caches; old terminal
// command results, notice revisions, published-event dedupe rows, attachment
// provenance, and caches of long-missing sessions are removed. Dropped
// published-event ids are safe: native files remain the source of truth and the
// server de-duplicates any replayed event by event_id.
func (i *Index) Prune(policy RetentionPolicy) (PruneStats, error) {
	stats := PruneStats{}
	if policy.NowMS <= 0 {
		policy.NowMS = nowMS()
	}
	if policy.CommandResultTTLMS <= 0 {
		policy.CommandResultTTLMS = int64((30 * 24 * time.Hour).Milliseconds())
	}
	if policy.NoticeRevisionTTLMS <= 0 {
		policy.NoticeRevisionTTLMS = int64((7 * 24 * time.Hour).Milliseconds())
	}
	if policy.PublishedEventTTLMS <= 0 {
		policy.PublishedEventTTLMS = int64((30 * 24 * time.Hour).Milliseconds())
	}
	if policy.AttachmentTTLMS <= 0 {
		policy.AttachmentTTLMS = int64((30 * 24 * time.Hour).Milliseconds())
	}
	if policy.MissingSessionTTLMS <= 0 {
		policy.MissingSessionTTLMS = int64((7 * 24 * time.Hour).Milliseconds())
	}
	if policy.PublishedEventsPerSession <= 0 {
		policy.PublishedEventsPerSession = 5000
	}
	tx, err := i.db.Begin()
	if err != nil {
		return stats, err
	}
	defer func() { _ = tx.Rollback() }()
	execDelete := func(query string, args ...any) (int64, error) {
		result, err := tx.Exec(query, args...)
		if err != nil {
			return 0, err
		}
		return result.RowsAffected()
	}
	if stats.CommandResults, err = execDelete(`DELETE FROM command_results WHERE state<>'running' AND updated_at_ms < ?`,
		policy.NowMS-policy.CommandResultTTLMS); err != nil {
		return PruneStats{}, err
	}
	if stats.NoticeRevisions, err = execDelete(`DELETE FROM notice_revisions WHERE updated_at_ms < ?`,
		policy.NowMS-policy.NoticeRevisionTTLMS); err != nil {
		return PruneStats{}, err
	}
	if stats.Attachments, err = execDelete(`DELETE FROM attachment_provenance WHERE updated_at_ms < ?`,
		policy.NowMS-policy.AttachmentTTLMS); err != nil {
		return PruneStats{}, err
	}
	// Drop caches for sessions that have been missing longer than the grace
	// window. Native files stay authoritative; if such a session reappears it
	// is rebuilt by the next scan.
	rows, err := tx.Query(`SELECT session_id FROM sessions WHERE source_state='missing' AND updated_at_ms < ?`,
		policy.NowMS-policy.MissingSessionTTLMS)
	if err != nil {
		return PruneStats{}, err
	}
	var staleSessions []string
	for rows.Next() {
		var sessionID string
		if err := rows.Scan(&sessionID); err != nil {
			rows.Close()
			return PruneStats{}, err
		}
		staleSessions = append(staleSessions, sessionID)
	}
	if err := rows.Close(); err != nil {
		return PruneStats{}, err
	}
	if err := rows.Err(); err != nil {
		return PruneStats{}, err
	}
	for _, sessionID := range staleSessions {
		for _, statement := range []struct {
			query string
			count *int64
		}{
			{`DELETE FROM session_items WHERE session_id=?`, &stats.SessionItems},
			{`DELETE FROM file_offsets WHERE session_id=?`, &stats.FileOffsets},
			{`DELETE FROM event_coverage WHERE session_id=?`, &stats.EventCoverage},
			{`DELETE FROM published_events WHERE session_id=?`, &stats.PublishedEvents},
		} {
			removed, err := execDelete(statement.query, sessionID)
			if err != nil {
				return PruneStats{}, err
			}
			*statement.count += removed
		}
		removed, err := execDelete(`DELETE FROM sessions WHERE session_id=?`, sessionID)
		if err != nil {
			return PruneStats{}, err
		}
		stats.Sessions += removed
	}
	// TTL for published-event dedupe rows across all sessions.
	removed, err := execDelete(`DELETE FROM published_events WHERE created_at_ms < ?`,
		policy.NowMS-policy.PublishedEventTTLMS)
	if err != nil {
		return PruneStats{}, err
	}
	stats.PublishedEvents += removed
	// Hard per-session cap keeps a large running session bounded even inside
	// the TTL. Keep the newest rows by creation time and native ordinal.
	countRows, err := tx.Query(`SELECT session_id, COUNT(*) FROM published_events GROUP BY session_id HAVING COUNT(*) > ?`,
		policy.PublishedEventsPerSession)
	if err != nil {
		return PruneStats{}, err
	}
	type sessionCount struct {
		id    string
		count int
	}
	var overCap []sessionCount
	for countRows.Next() {
		var item sessionCount
		if err := countRows.Scan(&item.id, &item.count); err != nil {
			countRows.Close()
			return PruneStats{}, err
		}
		overCap = append(overCap, item)
	}
	if err := countRows.Close(); err != nil {
		return PruneStats{}, err
	}
	if err := countRows.Err(); err != nil {
		return PruneStats{}, err
	}
	for _, item := range overCap {
		removed, err := execDelete(`DELETE FROM published_events WHERE session_id=? AND rowid NOT IN (
			SELECT rowid FROM published_events WHERE session_id=? ORDER BY created_at_ms DESC, source_ordinal DESC LIMIT ?)`,
			item.id, item.id, policy.PublishedEventsPerSession)
		if err != nil {
			return PruneStats{}, err
		}
		stats.PublishedEvents += removed
	}
	if err := tx.Commit(); err != nil {
		return PruneStats{}, err
	}
	return stats, nil
}

// OutboxSession returns the session id stored with one durable outbox record.
func (i *Index) OutboxSession(outboxID string) (string, bool, error) {
	if outboxID == "" {
		return "", false, nil
	}
	var sessionID string
	err := i.db.QueryRow(`SELECT session_id FROM outbox WHERE id=?`, outboxID).Scan(&sessionID)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return sessionID, true, nil
}

func fileMTime(path string) (size, mtimeNS int64, err error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, 0, err
	}
	return info.Size(), info.ModTime().UnixNano(), nil
}

func nowMS() int64 { return time.Now().UTC().UnixMilli() }
