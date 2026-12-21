package internal

import (
	"context"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestSplitSQLStatements(t *testing.T) {
	tests := []struct {
		name   string
		script string
		want   []string
	}{
		{
			name:   "empty script",
			script: " \n\t ",
			want:   []string{},
		},
		{
			name:   "simple semicolon separated statements",
			script: "CREATE TABLE a (id int);\nCREATE TABLE b (id int);\n",
			want:   []string{"CREATE TABLE a (id int)", "CREATE TABLE b (id int)"},
		},
		{
			name:   "single quoted strings keep semicolons and doubled quotes",
			script: "INSERT INTO t VALUES ('semi;colon'); UPDATE t SET x='it''s;fine';",
			want: []string{
				"INSERT INTO t VALUES ('semi;colon')",
				"UPDATE t SET x='it''s;fine'",
			},
		},
		{
			name:   "escape strings keep escaped quotes and semicolons",
			script: `SELECT E'it\'s; fine'; SELECT 2;`,
			want:   []string{`SELECT E'it\'s; fine'`, "SELECT 2"},
		},
		{
			name:   "double quoted identifiers keep semicolons and doubled quotes",
			script: `CREATE TABLE "weird;name" (id int); SELECT "a;""b";`,
			want: []string{
				`CREATE TABLE "weird;name" (id int)`,
				`SELECT "a;""b"`,
			},
		},
		{
			name:   "line comments hide semicolons",
			script: "-- comment; with semicolon\nSELECT 1; -- trailing; comment\nSELECT 2;",
			want: []string{
				"-- comment; with semicolon\nSELECT 1",
				"-- trailing; comment\nSELECT 2",
			},
		},
		{
			name:   "block comments nest and hide semicolons",
			script: "CREATE TABLE a (id int); /* semicolon; /* nested; */ still; */ SELECT 1;",
			want: []string{
				"CREATE TABLE a (id int)",
				"/* semicolon; /* nested; */ still; */ SELECT 1",
			},
		},
		{
			name:   "dollar quoted function body",
			script: "CREATE FUNCTION f() RETURNS int AS $$\nBEGIN\n  RETURN 1; -- ; inside\nEND;\n$$ LANGUAGE plpgsql;\nSELECT f();",
			want: []string{
				"CREATE FUNCTION f() RETURNS int AS $$\nBEGIN\n  RETURN 1; -- ; inside\nEND;\n$$ LANGUAGE plpgsql",
				"SELECT f()",
			},
		},
		{
			name:   "tagged dollar quote and positional parameters",
			script: "DO $body$ BEGIN PERFORM 1; END $body$; PREPARE p AS SELECT $1;",
			want: []string{
				"DO $body$ BEGIN PERFORM 1; END $body$",
				"PREPARE p AS SELECT $1",
			},
		},
		{
			name:   "comment only chunks are dropped",
			script: "-- just a comment\n; /* another; */ ;",
			want:   []string{},
		},
		{
			name:   "trailing statement without semicolon",
			script: "SELECT 1",
			want:   []string{"SELECT 1"},
		},
		{
			name:   "comments before a statement are kept with it",
			script: "-- 001: description\nCREATE TABLE a (id int); -- next\nCREATE TABLE b (id int);",
			want: []string{
				"-- 001: description\nCREATE TABLE a (id int)",
				"-- next\nCREATE TABLE b (id int)",
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := splitSQL(test.script)
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("splitSQL(%q) = %#v, want %#v", test.script, got, test.want)
			}
		})
	}
}

// newUnmigratedTestPool creates a fresh, isolated schema without running any
// migration. Tests that need to inspect or tamper with the migration history
// before Migrate use it; the schema is dropped on cleanup.
func newUnmigratedTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dbURL := strings.TrimSpace(os.Getenv("WAYSTATION_TEST_DB_URL"))
	if dbURL == "" {
		t.Skip("WAYSTATION_TEST_DB_URL is not set; skipping PostgreSQL migration test")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	schema := "waystation_migrate_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+quoted); err != nil {
		admin.Close()
		t.Fatalf("create test schema: %v", err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+quoted+" CASCADE")
		admin.Close()
	})
	cfg, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		t.Fatalf("parse test database URL: %v", err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("open schema-scoped test database: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func embeddedMigrations(t *testing.T) map[string]string {
	t.Helper()
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		body, err := migrationsFS.ReadFile("migrations/" + entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		out[entry.Name()] = migrationChecksum(body)
	}
	return out
}

func TestMigrateRecordsChecksumsBackfillsLegacyRowsAndRejectsMismatch(t *testing.T) {
	pool := testStorePool(t)
	ctx := context.Background()
	embedded := embeddedMigrations(t)

	// Every applied migration records the checksum of its embedded file.
	for name, want := range embedded {
		var recorded string
		if err := pool.QueryRow(ctx, `SELECT COALESCE(checksum,'') FROM schema_migrations WHERE version=$1`, name).Scan(&recorded); err != nil {
			t.Fatalf("read checksum for %s: %v", name, err)
		}
		if recorded != want {
			t.Fatalf("checksum for %s = %q, want %q", name, recorded, want)
		}
	}

	// Legacy rows without a checksum are backfilled from the embedded file.
	if _, err := pool.Exec(ctx, `UPDATE schema_migrations SET checksum=NULL WHERE version IN ('001_init.sql','024_session_aliases.sql')`); err != nil {
		t.Fatal(err)
	}
	// A version that is not part of this embedded set is left untouched.
	if _, err := pool.Exec(ctx, `INSERT INTO schema_migrations(version,checksum) VALUES('999_not_embedded.sql',NULL)`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("Migrate with legacy checksum rows: %v", err)
	}
	for _, name := range []string{"001_init.sql", "024_session_aliases.sql"} {
		var recorded string
		if err := pool.QueryRow(ctx, `SELECT COALESCE(checksum,'') FROM schema_migrations WHERE version=$1`, name).Scan(&recorded); err != nil {
			t.Fatal(err)
		}
		if recorded != embedded[name] {
			t.Fatalf("backfilled checksum for %s = %q, want %q", name, recorded, embedded[name])
		}
	}
	var unknown string
	if err := pool.QueryRow(ctx, `SELECT COALESCE(checksum,'') FROM schema_migrations WHERE version='999_not_embedded.sql'`).Scan(&unknown); err != nil {
		t.Fatal(err)
	}
	if unknown != "" {
		t.Fatalf("unknown migration row was modified: checksum = %q", unknown)
	}

	// A non-empty checksum that no longer matches the embedded file refuses
	// to start with a clear error naming the migration.
	if _, err := pool.Exec(ctx, `UPDATE schema_migrations SET checksum='deadbeef' WHERE version='002_auth_refresh_tokens.sql'`); err != nil {
		t.Fatal(err)
	}
	err := Migrate(ctx, pool)
	if err == nil {
		t.Fatal("Migrate accepted a tampered migration checksum")
	}
	if !strings.Contains(err.Error(), "checksum mismatch") || !strings.Contains(err.Error(), "002_auth_refresh_tokens.sql") {
		t.Fatalf("mismatch error = %v, want checksum mismatch naming 002_auth_refresh_tokens.sql", err)
	}
}

func TestMigrateRefusesTamperedHistoryBeforeApplyingNewMigrations(t *testing.T) {
	pool := newUnmigratedTestPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `CREATE TABLE schema_migrations (version text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now(), checksum text)`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO schema_migrations(version,checksum) VALUES('001_init.sql','tampered')`); err != nil {
		t.Fatal(err)
	}
	err := Migrate(ctx, pool)
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("Migrate error = %v, want checksum mismatch", err)
	}
	var usersExist bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('users') IS NOT NULL`).Scan(&usersExist); err != nil {
		t.Fatal(err)
	}
	if usersExist {
		t.Fatal("Migrate applied new migrations despite the checksum mismatch")
	}
}

func TestMigrateSerializesOnAdvisoryLock(t *testing.T) {
	pool := newUnmigratedTestPool(t)
	dbURL := strings.TrimSpace(os.Getenv("WAYSTATION_TEST_DB_URL"))
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	lockConn, err := admin.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	locked := false
	defer func() {
		if locked {
			_, _ = lockConn.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, migrationAdvisoryLockKey)
		}
		lockConn.Release()
	}()
	if _, err := lockConn.Exec(ctx, `SELECT pg_advisory_lock($1)`, migrationAdvisoryLockKey); err != nil {
		t.Fatal(err)
	}
	locked = true

	done := make(chan error, 1)
	go func() { done <- Migrate(context.Background(), pool) }()
	// Wait until the migrator is actually queued on the advisory lock, then
	// prove it has not finished while the lock is held.
	waiting := false
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var waitingLocks int
		if err := admin.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND NOT granted`).Scan(&waitingLocks); err != nil {
			t.Fatal(err)
		}
		if waitingLocks > 0 {
			waiting = true
			break
		}
		select {
		case err := <-done:
			t.Fatalf("Migrate finished while the advisory lock was held: %v", err)
		default:
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !waiting {
		t.Fatal("Migrate never queued on the migration advisory lock")
	}
	select {
	case err := <-done:
		t.Fatalf("Migrate finished while the advisory lock was held: %v", err)
	default:
	}
	if _, err := lockConn.Exec(ctx, `SELECT pg_advisory_unlock($1)`, migrationAdvisoryLockKey); err != nil {
		t.Fatal(err)
	}
	locked = false
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Migrate after releasing the lock: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Migrate did not finish after the advisory lock was released")
	}
}

func TestConcurrentMigrateAppliesEachMigrationOnce(t *testing.T) {
	pool := newUnmigratedTestPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() { results <- Migrate(ctx, pool) }()
	}
	for i := 0; i < 2; i++ {
		if err := <-results; err != nil {
			t.Fatalf("concurrent Migrate: %v", err)
		}
	}
	embedded := embeddedMigrations(t)
	var applied int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&applied); err != nil {
		t.Fatal(err)
	}
	if applied != len(embedded) {
		t.Fatalf("schema_migrations rows = %d, want %d", applied, len(embedded))
	}
	for name, want := range embedded {
		var recorded string
		if err := pool.QueryRow(ctx, `SELECT COALESCE(checksum,'') FROM schema_migrations WHERE version=$1`, name).Scan(&recorded); err != nil {
			t.Fatalf("read checksum for %s: %v", name, err)
		}
		if recorded != want {
			t.Fatalf("checksum for %s = %q, want %q", name, recorded, want)
		}
	}
}
