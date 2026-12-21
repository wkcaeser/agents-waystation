package internal

import (
	"context"
	"reflect"
	"testing"

	"github.com/google/uuid"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

type blankCatalogFixture struct {
	store          *Store
	userID, hostID string
	dshID, codexID string
}

func newBlankCatalogFixture(t *testing.T) blankCatalogFixture {
	t.Helper()
	store := NewStore(testStorePool(t))
	user, err := store.CreateUser(context.Background(), "blank-catalog-"+uuid.NewString()+"@example.com", "hash", "Blank Catalog")
	if err != nil {
		t.Fatal(err)
	}
	host := pairTestHost(t, store, user.ID, "Host", "host")
	return blankCatalogFixture{
		store: store, userID: user.ID, hostID: host.ID,
		dshID:   upsertTestHarness(t, store, user.ID, host.ID, "dsh", "DeepSeek Harness", true),
		codexID: upsertTestHarness(t, store, user.ID, host.ID, "codex", "Codex", true),
	}
}

func (f blankCatalogFixture) snapshot(t *testing.T, harnessID, id, title, state string, updatedAtMS int64) {
	t.Helper()
	if err := f.store.UpsertSessions(context.Background(), f.userID, f.hostID, map[string]string{harnessID: harnessID}, []*waystationv2.SessionSummary{{
		SessionId: id, HarnessId: harnessID, NativeSessionId: "native-" + id, Origin: "scanned",
		Title: title, SourceState: state, UpdatedAtUnixMs: updatedAtMS,
	}}); err != nil {
		t.Fatal(err)
	}
}

func TestDSHBlankSessionCatalogTransition(t *testing.T) {
	ctx := context.Background()
	f := newBlankCatalogFixture(t)
	const draft = "catalog-draft"
	const title = "catalog shared title"
	f.snapshot(t, f.dshID, draft, title, "available", 4)
	if got := sessionIDs(t, f.store, f.userID, f.hostID, draft); !reflect.DeepEqual(got, []string{draft}) {
		t.Fatalf("preexisting row search = %v, want %s", got, draft)
	}
	// Two blank DSH rows sort before and between the visible rows. Neither
	// consumes a page slot. The same source marker on a non-DSH row is inert.
	f.snapshot(t, f.dshID, draft, title, "dsh_blank", 4)
	f.snapshot(t, f.dshID, "catalog-other-draft", title, "dsh_blank", 2)
	f.snapshot(t, f.dshID, "catalog-history", title, "available", 3)
	f.snapshot(t, f.codexID, "catalog-codex", title, "dsh_blank", 1)
	for _, search := range []string{"", title} {
		page, next, err := f.store.ListSessions(ctx, f.userID, f.hostID, search, 1, "")
		if err != nil || len(page) != 1 || page[0].ID != "catalog-history" || next == "" {
			t.Fatalf("first page search=%q: %+v cursor=%q err=%v", search, page, next, err)
		}
		page, next, err = f.store.ListSessions(ctx, f.userID, f.hostID, search, 1, next)
		if err != nil || len(page) != 1 || page[0].ID != "catalog-codex" || next != "" {
			t.Fatalf("last page search=%q: %+v cursor=%q err=%v", search, page, next, err)
		}
	}
	if got := sessionIDs(t, f.store, f.userID, f.hostID, draft); len(got) != 0 {
		t.Fatalf("explicit native ID search found hidden row: %v", got)
	}
	session, err := f.store.GetSession(ctx, f.userID, draft)
	if err != nil || session.ID != draft || session.ArchivedAt != nil || session.SourceState != "dsh_blank" {
		t.Fatalf("direct lookup of hidden row: %+v err=%v", session, err)
	}
	f.snapshot(t, f.dshID, draft, "first prompt title", "available", 5)
	if got := sessionIDs(t, f.store, f.userID, f.hostID, "first prompt"); !reflect.DeepEqual(got, []string{draft}) {
		t.Fatalf("first native activity should restore the same row, got %v", got)
	}
}

func TestDSHBlankCatalogPreservesHistoryAndOutstandingQueue(t *testing.T) {
	ctx := context.Background()
	f := newBlankCatalogFixture(t)
	const history = "catalog-retained-history"
	const draft = "catalog-queued-draft"
	f.snapshot(t, f.dshID, history, "Real AW transcript", "available", 1)
	ev2Ingest(t, f.store, f.hostID, history, ev2TurnEvents(1, 1_700_000_000_000, true), true)
	f.snapshot(t, f.dshID, history, "Native log reset", "dsh_blank", 2)
	if got := sessionIDs(t, f.store, f.userID, f.hostID, history); !reflect.DeepEqual(got, []string{history}) {
		t.Fatalf("retained real history should remain visible after native reset, got %v", got)
	}

	f.snapshot(t, f.dshID, draft, "Empty AW transcript", "dsh_blank", 3)
	// A replayable state event increments latest_seq, but is not history.
	if _, _, err := f.store.AppendServerSessionEvent(ctx, draft, sessionMetaEvent(draft, "selection", "model", "", "")); err != nil {
		t.Fatal(err)
	}
	if got := sessionIDs(t, f.store, f.userID, f.hostID, draft); len(got) != 0 {
		t.Fatalf("selection metadata should not make a blank session visible, got %v", got)
	}
	queue, err := f.store.QueueAdd(ctx, f.userID, draft, "awaiting-first-prompt", queueTextContent(t, "First queued prompt"), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"queued", "dispatching", "dispatched", "failed", "cancelled"} {
		if _, err := f.store.pool.Exec(ctx, `UPDATE session_queue SET state=$2 WHERE id=$1`, queue.Item.ID, state); err != nil {
			t.Fatal(err)
		}
		got := sessionIDs(t, f.store, f.userID, f.hostID, draft)
		if state == "cancelled" {
			if len(got) != 0 {
				t.Fatalf("cancelled work should not make a blank session visible, got %v", got)
			}
		} else if !reflect.DeepEqual(got, []string{draft}) {
			t.Fatalf("session with %s work should stay visible, got %v", state, got)
		}
	}
}
