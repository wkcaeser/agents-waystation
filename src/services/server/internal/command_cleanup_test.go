package internal

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

func commandCleanupFixture(t *testing.T, store *Store) (User, Device) {
	t.Helper()
	ctx := context.Background()
	user, err := store.CreateUser(ctx, "cmd-cleanup-"+newID()+"@example.com", "hash", "Cleanup")
	if err != nil {
		t.Fatal(err)
	}
	device, err := store.UpsertViewerDevice(ctx, user.ID, "", "Web", "web")
	if err != nil {
		t.Fatal(err)
	}
	return user, device
}

func insertCommandRow(t *testing.T, store *Store, id, userID, hostID, state string, createdAt, updatedAt time.Time) {
	t.Helper()
	_, err := store.Pool().Exec(context.Background(), `INSERT INTO commands
		(id,user_id,host_id,kind,payload,idempotency_key,state,expires_at,created_at,updated_at)
		VALUES($1,$2,$3,'session.send','{}'::jsonb,$1,$4,now(),$5,$6)`,
		id, userID, hostID, state, createdAt, updatedAt)
	if err != nil {
		t.Fatal(err)
	}
}

func commandExists(t *testing.T, store *Store, id string) bool {
	t.Helper()
	var exists bool
	if err := store.Pool().QueryRow(context.Background(), `SELECT EXISTS(SELECT 1 FROM commands WHERE id=$1)`, id).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	return exists
}

func TestCleanupCommandsRetentionStatesAndUpdatedAt(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	ctx := context.Background()
	user, device := commandCleanupFixture(t, store)
	otherUser, otherDevice := commandCleanupFixture(t, store)
	now := time.Now().UTC()
	old := now.Add(-31 * 24 * time.Hour)
	recent := now.Add(-time.Hour)

	rows := []struct {
		id, userID, hostID, state string
		createdAt, updatedAt      time.Time
	}{
		{newID(), user.ID, device.ID, commandSucceeded, old, old},
		{newID(), user.ID, device.ID, commandFailed, old, old},
		{newID(), user.ID, device.ID, commandExpired, old, old},
		{newID(), user.ID, device.ID, commandSucceeded, recent, recent},
		{newID(), user.ID, device.ID, commandQueued, old, old},
		{newID(), user.ID, device.ID, commandDispatched, old, old},
		{newID(), user.ID, device.ID, commandRunning, old, old},
		{newID(), user.ID, device.ID, commandAccepted, old, old},
		{newID(), user.ID, device.ID, commandResultUnknown, old, old},
		// updated_at, not created_at, is the retention clock.
		{newID(), user.ID, device.ID, commandSucceeded, old, recent},
		{newID(), user.ID, device.ID, commandSucceeded, recent, old},
		{newID(), otherUser.ID, otherDevice.ID, commandSucceeded, old, old},
		{newID(), otherUser.ID, otherDevice.ID, commandFailed, recent, recent},
	}
	for _, row := range rows {
		insertCommandRow(t, store, row.id, row.userID, row.hostID, row.state, row.createdAt, row.updatedAt)
	}

	deleted, err := store.CleanupCommands(ctx, 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if deleted != 5 {
		t.Fatalf("deleted = %d, want 5", deleted)
	}
	kept := []int{3, 4, 5, 6, 7, 8, 9, 12} // recent terminal, non-terminal states, recent other user
	for _, index := range kept {
		if !commandExists(t, store, rows[index].id) {
			t.Fatalf("command %s (%s) was deleted", rows[index].id, rows[index].state)
		}
	}
	for _, index := range []int{0, 1, 2, 10, 11} {
		if commandExists(t, store, rows[index].id) {
			t.Fatalf("terminal command %s was not deleted", rows[index].id)
		}
	}
	if deleted, err := store.CleanupCommands(ctx, 30*24*time.Hour); err != nil || deleted != 0 {
		t.Fatalf("second cleanup = %d, %v", deleted, err)
	}
}

func TestCleanupCommandsExplicitZeroRetention(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	ctx := context.Background()
	user, device := commandCleanupFixture(t, store)
	now := time.Now().UTC()
	terminal := newID()
	nonTerminal := newID()
	insertCommandRow(t, store, terminal, user.ID, device.ID, commandSucceeded, now.Add(-time.Hour), now.Add(-time.Hour))
	insertCommandRow(t, store, nonTerminal, user.ID, device.ID, commandResultUnknown, now.Add(-48*time.Hour), now.Add(-48*time.Hour))

	deleted, err := store.CleanupCommands(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if deleted != 1 {
		t.Fatalf("explicit retention 0 deleted = %d, want 1", deleted)
	}
	if commandExists(t, store, terminal) {
		t.Fatal("terminal row survived explicit retention 0 cleanup")
	}
	if !commandExists(t, store, nonTerminal) {
		t.Fatal("non-terminal row was deleted by cleanup")
	}
}

func TestCommandCleanupTriggerDisabledAtZeroRetention(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	user, device := commandCleanupFixture(t, store)
	old := time.Now().UTC().Add(-31 * 24 * time.Hour)
	id := newID()
	insertCommandRow(t, store, id, user.ID, device.ID, commandSucceeded, old, old)
	server := &Server{
		store: store, cfg: Config{CommandRetention: 0}, metrics: NewMetrics(),
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	server.triggerCommandCleanup()
	time.Sleep(20 * time.Millisecond)
	if !commandExists(t, store, id) {
		t.Fatal("zero retention trigger deleted a command")
	}
}

func TestCommandCleanupTriggerRunsAndCountsMetric(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	user, device := commandCleanupFixture(t, store)
	old := time.Now().UTC().Add(-31 * 24 * time.Hour)
	id := newID()
	insertCommandRow(t, store, id, user.ID, device.ID, commandSucceeded, old, old)
	server := &Server{
		store: store, cfg: Config{CommandRetention: 30 * 24 * time.Hour}, metrics: NewMetrics(),
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	server.triggerCommandCleanup()
	deadline := time.Now().Add(3 * time.Second)
	for commandExists(t, store, id) {
		if time.Now().After(deadline) {
			t.Fatal("async command cleanup did not delete the terminal row")
		}
		time.Sleep(10 * time.Millisecond)
	}
	var output bytes.Buffer
	server.metrics.Write(&output)
	if !strings.Contains(output.String(), "waystation_commands_cleaned_total 1") {
		t.Fatalf("cleanup metric missing:\n%s", output.String())
	}
}

func TestCleanupCommandsBatches(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	ctx := context.Background()
	user, device := commandCleanupFixture(t, store)
	count := commandCleanupBatchSize + 3
	if _, err := pool.Exec(ctx, `INSERT INTO commands
		(id,user_id,host_id,kind,payload,idempotency_key,state,expires_at,created_at,updated_at)
		SELECT 'batch-'||g, $1, $2, 'session.send', '{}'::jsonb, 'batch-'||g, 'succeeded',
		       now(), now()-interval '31 days', now()-interval '31 days'
		FROM generate_series(1,$3) AS g`, user.ID, device.ID, count); err != nil {
		t.Fatal(err)
	}
	deleted, err := store.CleanupCommands(ctx, 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if deleted != int64(count) {
		t.Fatalf("batched cleanup deleted = %d, want %d", deleted, count)
	}
	var remaining int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM commands WHERE id LIKE 'batch-%'`).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("batched cleanup left %d rows", remaining)
	}
}

func TestCleanupCommandsConcurrentIdempotent(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	user, device := commandCleanupFixture(t, store)
	count := 2 * commandCleanupBatchSize
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO commands
		(id,user_id,host_id,kind,payload,idempotency_key,state,expires_at,created_at,updated_at)
		SELECT 'conc-'||g, $1, $2, 'session.send', '{}'::jsonb, 'conc-'||g, 'failed',
		       now(), now()-interval '31 days', now()-interval '31 days'
		FROM generate_series(1,$3) AS g`, user.ID, device.ID, count); err != nil {
		t.Fatal(err)
	}

	type result struct {
		deleted int64
		err     error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			deleted, err := store.CleanupCommands(context.Background(), 30*24*time.Hour)
			results <- result{deleted: deleted, err: err}
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	var total int64
	for result := range results {
		if result.err != nil {
			t.Fatalf("concurrent cleanup failed: %v", result.err)
		}
		total += result.deleted
	}
	if total != int64(count) {
		t.Fatalf("concurrent cleanup deleted %d, want %d", total, count)
	}
	var remaining int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM commands WHERE id LIKE 'conc-%'`).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("concurrent cleanup left %d rows", remaining)
	}
}
