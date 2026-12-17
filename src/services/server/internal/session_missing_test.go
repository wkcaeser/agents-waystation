package internal

import (
	"context"
	"testing"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func TestMarkHostSessionsMissingNotIn(t *testing.T) {
	store := NewStore(testStorePool(t))
	fixture := setupCommandFixture(t, store)
	ctx := context.Background()
	second := &waystationv2.SessionSummary{
		SessionId: "sess-missing", HarnessId: fixture.harness, NativeSessionId: "native-missing",
		Title: "missing", UpdatedAtUnixMs: 1_700_000_000_000, SourceState: "available",
	}
	harnessByKey := map[string]string{fixture.harness: fixture.harness}
	if err := store.UpsertSessions(ctx, fixture.user.ID, fixture.host.ID, harnessByKey, []*waystationv2.SessionSummary{second}); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkHostSessionsMissingNotIn(ctx, fixture.user.ID, fixture.host.ID, []string{fixture.session}); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := store.pool.QueryRow(ctx, `SELECT source_state FROM agent_sessions WHERE id='sess-missing'`).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "missing" {
		t.Fatalf("source_state = %q, want missing", state)
	}
	// A later full snapshot that contains the session restores availability.
	if err := store.UpsertSessions(ctx, fixture.user.ID, fixture.host.ID, harnessByKey, []*waystationv2.SessionSummary{second}); err != nil {
		t.Fatal(err)
	}
	if err := store.pool.QueryRow(ctx, `SELECT source_state FROM agent_sessions WHERE id='sess-missing'`).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "available" {
		t.Fatalf("restored source_state = %q, want available", state)
	}
	// The kept session is untouched.
	if err := store.pool.QueryRow(ctx, `SELECT source_state FROM agent_sessions WHERE id=$1`, fixture.session).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "available" {
		t.Fatalf("kept session source_state = %q, want available", state)
	}
}
