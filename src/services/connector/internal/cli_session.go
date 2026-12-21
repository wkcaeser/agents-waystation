package internal

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var errIndexNotInitialized = errors.New("connector index is not initialized")

type sessionSummary struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Cwd         string `json:"cwd"`
	Harness     string `json:"harness"`
	UpdatedAt   string `json:"updatedAt"`
	UpdatedAtMS int64  `json:"updatedAtMs"`
}

type sessionListData struct {
	StateDir string           `json:"stateDir"`
	Limit    int              `json:"limit"`
	Sessions []sessionSummary `json:"sessions"`
}

func (c *CLI) runSessionList(ctx context.Context, args []string) int {
	const command = "session list"
	fs, values := newConfigFlagSet("waystation-connector session list", c.err())
	jsonOut := fs.Bool("json", false, "output JSON envelope")
	limit := fs.Int("limit", 20, "maximum number of sessions to list")
	harness := fs.String("harness", "", "only list sessions for this harness kind")
	fs.Usage = func() {
		fmt.Fprintln(c.err(), "Usage: waystation-connector session list [--limit N] [--harness kind] [--json] [flags]")
		fs.PrintDefaults()
	}
	jsonRequested := wantsJSON(args)
	if code := c.parseFlags(fs, args, command, jsonRequested); code >= 0 {
		return code
	}
	cfg, err := values.finalize()
	if err != nil {
		return c.configError(command, *jsonOut, err)
	}
	if *limit < 1 || *limit > 1000 {
		return c.finish(command, *jsonOut, nil, nil, &cliError{
			Code: "usage", Message: "--limit must be between 1 and 1000",
		}, exitUsage)
	}
	sessions, err := listSessionsReadOnly(cfg.StateDir, *limit, *harness)
	if err != nil {
		code := exitInternal
		errorCode := "index_error"
		if errors.Is(err, errIndexNotInitialized) {
			code = exitPrereq
			errorCode = "not_initialized"
		}
		return c.finish(command, *jsonOut, nil, nil, &cliError{Code: errorCode, Message: err.Error()}, code)
	}
	data := sessionListData{StateDir: cfg.StateDir, Limit: *limit, Sessions: sessions}
	if !*jsonOut {
		if len(sessions) == 0 {
			fmt.Fprintln(c.out(), "no sessions")
		} else {
			for _, session := range sessions {
				fmt.Fprintf(c.out(), "%s\t%s\t%s\t%s\t%s\n",
					session.UpdatedAt, emptyDash(session.Harness), session.ID, emptyDash(session.Title), emptyDash(session.Cwd))
			}
		}
	}
	return c.finish(command, *jsonOut, data, nil, nil, exitOK)
}

// openIndexReadOnly opens index.db with SQLite's read-only VFS flag. It never
// creates the state directory or runs migrations; callers that need a
// writable index must use OpenIndex instead.
func openIndexReadOnly(stateDir string) (*sql.DB, error) {
	path := filepath.Join(stateDir, "index.db")
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, fmt.Errorf("%s is a directory", path)
	}
	// immutable=1 prevents SQLite from creating -wal/-shm side files in the
	// state directory. The connector checkpoints and removes the WAL on clean
	// shutdown, so a stopped index is fully readable. A live connector may
	// hold newer frames in its WAL; status reports those as pending rather
	// than mutating the database.
	dsn := (&url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "mode=ro&immutable=1"}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`PRAGMA query_only=ON`); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func ensureSessionsTable(db *sql.DB) error {
	rows, err := db.Query(`PRAGMA table_info(sessions)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	columns := map[string]struct{}{}
	for rows.Next() {
		var cid int
		var name, kind string
		var notNull, pk int
		var defaultValue any
		if err := rows.Scan(&cid, &name, &kind, &notNull, &defaultValue, &pk); err != nil {
			return err
		}
		columns[name] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(columns) == 0 {
		return fmt.Errorf("%w: sessions table is missing", errIndexNotInitialized)
	}
	for _, required := range []string{"session_id", "title", "cwd", "harness_kind", "updated_at_ms"} {
		if _, ok := columns[required]; !ok {
			return fmt.Errorf("%w: sessions.%s column is missing", errIndexNotInitialized, required)
		}
	}
	return nil
}

func listSessionsReadOnly(stateDir string, limit int, harness string) ([]sessionSummary, error) {
	db, err := openIndexReadOnly(stateDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s does not exist; run the connector once to create it", errIndexNotInitialized, filepath.Join(stateDir, "index.db"))
		}
		return nil, err
	}
	defer db.Close()
	if err := ensureSessionsTable(db); err != nil {
		return nil, err
	}
	query := `SELECT session_id,title,cwd,harness_kind,updated_at_ms FROM sessions`
	args := make([]any, 0, 2)
	if strings.TrimSpace(harness) != "" {
		query += ` WHERE harness_kind=?`
		args = append(args, strings.TrimSpace(harness))
	}
	query += ` ORDER BY updated_at_ms DESC, session_id ASC LIMIT ?`
	args = append(args, limit)
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	sessions := make([]sessionSummary, 0)
	for rows.Next() {
		var session sessionSummary
		var updatedAtMS int64
		if err := rows.Scan(&session.ID, &session.Title, &session.Cwd, &session.Harness, &updatedAtMS); err != nil {
			return nil, err
		}
		session.UpdatedAtMS = updatedAtMS
		session.UpdatedAt = time.UnixMilli(updatedAtMS).UTC().Format(time.RFC3339)
		sessions = append(sessions, session)
	}
	return sessions, rows.Err()
}

func readOutboxCount(stateDir string) (int, bool) {
	count, _, ok := readOutboxCounts(stateDir)
	return count, ok
}

func readOutboxCounts(stateDir string) (active, quarantined int, ok bool) {
	db, err := openIndexReadOnly(stateDir)
	if err != nil {
		return 0, 0, false
	}
	defer db.Close()
	hasColumn, err := outboxHasColumn(db, "quarantined")
	if err != nil {
		return 0, 0, false
	}
	if !hasColumn {
		if err := db.QueryRow(`SELECT COUNT(*) FROM outbox`).Scan(&active); err != nil {
			return 0, 0, false
		}
		return active, 0, true
	}
	if err := db.QueryRow(`SELECT
		COALESCE(SUM(CASE WHEN quarantined=0 THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN quarantined=1 THEN 1 ELSE 0 END),0) FROM outbox`).Scan(&active, &quarantined); err != nil {
		return 0, 0, false
	}
	return active, quarantined, true
}

// indexReadOnlyCheck runs doctor's SQLite checks without creating or
// migrating anything.
func indexReadOnlyCheck(stateDir string) (outbox int, warnings []string, err error) {
	db, err := openIndexReadOnly(stateDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil, fmt.Errorf("%w: index.db does not exist", errIndexNotInitialized)
		}
		return 0, nil, err
	}
	defer db.Close()
	if err := ensureSessionsTable(db); err != nil {
		return 0, nil, err
	}
	var quickCheck string
	if err := db.QueryRow(`PRAGMA quick_check`).Scan(&quickCheck); err != nil {
		return 0, nil, err
	}
	if strings.TrimSpace(quickCheck) != "ok" {
		return 0, nil, fmt.Errorf("SQLite quick_check failed: %s", quickCheck)
	}
	if active, quarantined, ok := countOutboxRows(db); ok {
		outbox = active
		if active > 0 {
			warnings = append(warnings, fmt.Sprintf("outbox has %d pending frame(s)", active))
		}
		if quarantined > 0 {
			warnings = append(warnings, fmt.Sprintf("outbox has %d quarantined permanently rejected frame(s)", quarantined))
		}
	}
	return outbox, warnings, nil
}

// outboxStatsReadOnly returns the active/quarantined counts and oldest active time
// without creating or writing the index.
func outboxStatsReadOnly(stateDir string) (count, quarantined int, oldestCreatedAtMS int64, ok bool) {
	db, err := openIndexReadOnly(stateDir)
	if err != nil {
		return 0, 0, 0, false
	}
	defer db.Close()
	hasColumn, err := outboxHasColumn(db, "quarantined")
	if err != nil {
		return 0, 0, 0, false
	}
	if !hasColumn {
		if err := db.QueryRow(`SELECT COUNT(*), COALESCE(MIN(created_at_ms),0) FROM outbox`).Scan(&count, &oldestCreatedAtMS); err != nil {
			return 0, 0, 0, false
		}
		return count, 0, oldestCreatedAtMS, true
	}
	if err := db.QueryRow(`SELECT
		COALESCE(SUM(CASE WHEN quarantined=0 THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN quarantined=1 THEN 1 ELSE 0 END),0),
		COALESCE(MIN(CASE WHEN quarantined=0 THEN created_at_ms END),0) FROM outbox`).Scan(&count, &quarantined, &oldestCreatedAtMS); err != nil {
		return 0, 0, 0, false
	}
	return count, quarantined, oldestCreatedAtMS, true
}

func countOutboxRows(db *sql.DB) (active, quarantined int, ok bool) {
	hasColumn, err := outboxHasColumn(db, "quarantined")
	if err != nil {
		return 0, 0, false
	}
	if !hasColumn {
		if err := db.QueryRow(`SELECT COUNT(*) FROM outbox`).Scan(&active); err != nil {
			return 0, 0, false
		}
		return active, 0, true
	}
	if err := db.QueryRow(`SELECT
		COALESCE(SUM(CASE WHEN quarantined=0 THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN quarantined=1 THEN 1 ELSE 0 END),0) FROM outbox`).Scan(&active, &quarantined); err != nil {
		return 0, 0, false
	}
	return active, quarantined, true
}

// outboxHasColumn tolerates read-only status/doctor runs against an older
// index.db that predates a schema migration (for example the additive
// quarantined column).
func outboxHasColumn(db *sql.DB, column string) (bool, error) {
	rows, err := db.Query(`PRAGMA table_info(outbox)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, typ string
		var defaultValue sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &primaryKey); err != nil {
			return false, err
		}
		if strings.EqualFold(strings.TrimSpace(name), column) {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return false, nil
}

// verifyIndexReadOnly is a small helper used by tests to assert that the
// database is opened read-only (a write must fail).
func verifyIndexReadOnly(db *sql.DB) error {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS cli_readonly_probe (id INTEGER)`)
	return err
}
