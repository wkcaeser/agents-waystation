package internal

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// migrationAdvisoryLockKey serializes Migrate across concurrent server starts
// (and test processes) that share one database. It is a fixed, database-wide
// key rather than one derived from search_path, so every migrator queues on
// the same session-level PostgreSQL advisory lock.
const migrationAdvisoryLockKey int64 = 0x7761797374617469

const migrationLockReleaseTimeout = 5 * time.Second

func OpenDB(ctx context.Context, url string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	cfg.MaxConns = 10
	cfg.MinConns = 1
	cfg.MaxConnLifetime = 30 * time.Minute
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect database: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}
	return pool, nil
}

// Migrate applies the embedded migrations under a PostgreSQL advisory lock.
// The lock is held on a dedicated connection for the whole call so two server
// starts cannot race the same migration. Every applied migration records a
// SHA-256 checksum of its embedded file; on startup the checksum of each
// already-applied migration is verified before any new migration runs, so an
// edited history is refused instead of silently diverging. Rows that predate
// checksums (empty/NULL checksum) are backfilled from the embedded file.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	if pool == nil {
		return errors.New("migrate: nil connection pool")
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire migration connection: %w", err)
	}
	// The session-level advisory lock must be released on the same connection.
	// If the unlock itself fails (for example the context is already dead), the
	// connection is destroyed instead of returning a lock-holding session to
	// the pool.
	defer releaseMigrationLock(conn)
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, migrationAdvisoryLockKey); err != nil {
		return fmt.Errorf("acquire migration lock: %w", err)
	}
	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, `ALTER TABLE schema_migrations ADD COLUMN IF NOT EXISTS checksum text`); err != nil {
		return fmt.Errorf("add schema_migrations.checksum: %w", err)
	}
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		return err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })

	type pendingMigration struct {
		name     string
		body     []byte
		checksum string
	}
	var pending []pendingMigration
	// Verify/backfill every already-applied migration before applying any new
	// one, so a checksum mismatch never leaves the database half-upgraded.
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		body, err := migrationsFS.ReadFile("migrations/" + entry.Name())
		if err != nil {
			return err
		}
		checksum := migrationChecksum(body)
		var recorded string
		err = conn.QueryRow(ctx, `SELECT COALESCE(checksum,'') FROM schema_migrations WHERE version=$1`, entry.Name()).Scan(&recorded)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			pending = append(pending, pendingMigration{name: entry.Name(), body: body, checksum: checksum})
		case err != nil:
			return fmt.Errorf("read migration %s checksum: %w", entry.Name(), err)
		case recorded == "":
			// Legacy row created before checksums were recorded. Only rows for
			// files in this embedded set reach this branch; unknown versions in
			// schema_migrations are left untouched.
			if _, err := conn.Exec(ctx, `UPDATE schema_migrations SET checksum=$2 WHERE version=$1 AND (checksum IS NULL OR checksum='')`, entry.Name(), checksum); err != nil {
				return fmt.Errorf("backfill migration %s checksum: %w", entry.Name(), err)
			}
			slog.Info("backfilled migration checksum", "version", entry.Name())
		case recorded != checksum:
			return fmt.Errorf("migration %s checksum mismatch: database has %s, embedded file is %s; refusing to start with edited migration history", entry.Name(), recorded, checksum)
		}
	}
	for _, migration := range pending {
		tx, err := conn.Begin(ctx)
		if err != nil {
			return err
		}
		for _, stmt := range splitSQL(string(migration.body)) {
			if _, err := tx.Exec(ctx, stmt); err != nil {
				_ = tx.Rollback(ctx)
				return fmt.Errorf("migration %s: %w", migration.name, err)
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations(version,checksum) VALUES($1,$2)`, migration.name, migration.checksum); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		slog.Info("applied migration", "version", migration.name)
	}
	return nil
}

// releaseMigrationLock unlocks the migration advisory lock and returns the
// connection to the pool. If the unlock cannot be confirmed the connection is
// hijacked and closed so the session lock dies with it; a pool connection that
// still holds the lock would block every later migration.
func releaseMigrationLock(conn *pgxpool.Conn) {
	if conn == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), migrationLockReleaseTimeout)
	defer cancel()
	var unlocked bool
	err := conn.QueryRow(ctx, `SELECT pg_advisory_unlock($1)`, migrationAdvisoryLockKey).Scan(&unlocked)
	if err != nil || !unlocked {
		slog.Warn("release migration lock; discarding connection", "error", err, "unlocked", unlocked)
		if raw := conn.Hijack(); raw != nil {
			_ = raw.Close(context.Background())
		}
		return
	}
	conn.Release()
}

func migrationChecksum(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// splitSQL splits a migration script into individual PostgreSQL statements.
// Unlike a naive strings.Split(script, ";"), semicolons inside single-quoted
// strings, double-quoted identifiers, line comments, (nested) block comments
// and dollar-quoted blocks (for example PL/pgSQL function bodies) do not end a
// statement. Comment-only chunks between delimiters are omitted.
func splitSQL(script string) []string {
	out := []string{}
	start := 0
	i := 0
	n := len(script)
	for i < n {
		switch c := script[i]; {
		case c == '\'':
			// Detect PostgreSQL escape strings (E'...') so backslash-escaped
			// quotes do not terminate the literal early.
			escaped := false
			if i > 0 && (script[i-1] == 'e' || script[i-1] == 'E') && (i == 1 || !isSQLWordByte(script[i-2])) {
				escaped = true
			}
			i++
			for i < n {
				if escaped && script[i] == '\\' {
					i += 2
					continue
				}
				if script[i] == '\'' {
					if i+1 < n && script[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
		case c == '"':
			i++
			for i < n {
				if script[i] == '"' {
					if i+1 < n && script[i+1] == '"' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
		case c == '-' && i+1 < n && script[i+1] == '-':
			i += 2
			for i < n && script[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < n && script[i+1] == '*':
			// PostgreSQL block comments nest.
			depth := 1
			i += 2
			for i < n && depth > 0 {
				switch {
				case script[i] == '/' && i+1 < n && script[i+1] == '*':
					depth++
					i += 2
				case script[i] == '*' && i+1 < n && script[i+1] == '/':
					depth--
					i += 2
				default:
					i++
				}
			}
		case c == '$':
			if tag, ok := dollarQuoteTag(script[i:]); ok {
				if end := strings.Index(script[i+len(tag):], tag); end >= 0 {
					i = i + len(tag) + end + len(tag)
				} else {
					// Unterminated dollar quote: keep the remainder together so
					// PostgreSQL reports the syntax error instead of a truncated
					// statement.
					i = n
				}
			} else {
				i++
			}
		case c == ';':
			if stmt := strings.TrimSpace(script[start:i]); hasSQLCode(stmt) {
				out = append(out, stmt)
			}
			i++
			start = i
		default:
			i++
		}
	}
	if stmt := strings.TrimSpace(script[start:]); hasSQLCode(stmt) {
		out = append(out, stmt)
	}
	return out
}

func isSQLWordByte(b byte) bool {
	return b == '_' || b == '$' || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// dollarQuoteTag reports whether s starts with a PostgreSQL dollar-quote
// delimiter ($$ or $tag$) and returns it. Positional parameters such as $1 and
// identifiers such as $foo (without a closing $) are not dollar quotes.
func dollarQuoteTag(s string) (string, bool) {
	if len(s) < 2 || s[0] != '$' {
		return "", false
	}
	if s[1] == '$' {
		return "$$", true
	}
	first := s[1]
	if !(first == '_' || (first >= 'a' && first <= 'z') || (first >= 'A' && first <= 'Z')) {
		return "", false
	}
	j := 2
	for j < len(s) {
		c := s[j]
		if c == '$' {
			return s[:j+1], true
		}
		if !(c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
			return "", false
		}
		j++
	}
	return "", false
}

// hasSQLCode reports whether a chunk contains anything other than whitespace
// and SQL comments.
func hasSQLCode(chunk string) bool {
	i := 0
	n := len(chunk)
	for i < n {
		switch c := chunk[i]; {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v':
			i++
		case c == '-' && i+1 < n && chunk[i+1] == '-':
			i += 2
			for i < n && chunk[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < n && chunk[i+1] == '*':
			depth := 1
			i += 2
			for i < n && depth > 0 {
				switch {
				case chunk[i] == '/' && i+1 < n && chunk[i+1] == '*':
					depth++
					i += 2
				case chunk[i] == '*' && i+1 < n && chunk[i+1] == '/':
					depth--
					i += 2
				default:
					i++
				}
			}
		default:
			return true
		}
	}
	return false
}
