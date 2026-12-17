package internal

import (
	"context"
	"testing"
)

// TestNoticeRevisionSurvivesRestart proves a stable notice id does not restart
// at revision 1 after a Connector process restart: the next open of the same
// dedupe key must publish a higher revision so the server accepts the event
// instead of de-duplicating it as an old one.
func TestNoticeRevisionSurvivesRestart(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatalf("open index: %v", err)
	}
	defer index.Close()

	open := NoticeOpen{
		SessionID: "session-1", Kind: NoticeKindCommandApproval, Title: "run?",
		Options: []NoticeOption{{ID: "allow", Label: "Allow"}}, DedupeKey: "mock|command-1",
	}
	first := NewNoticeManager()
	first.SetRevisionStore(index)
	snapshot, err := first.Open(open)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if snapshot.Revision != 1 {
		t.Fatalf("first revision = %d, want 1", snapshot.Revision)
	}
	resolved, duplicate, err := first.Respond(context.Background(), "session-1", snapshot.NoticeID, snapshot.Revision, "allow", "")
	if err != nil || duplicate {
		t.Fatalf("respond: err=%v duplicate=%v", err, duplicate)
	}
	if resolved.Revision != 2 {
		t.Fatalf("resolved revision = %d, want 2", resolved.Revision)
	}

	// A new process (fresh manager) with the same durable index must continue
	// above the persisted revision.
	second := NewNoticeManager()
	second.SetRevisionStore(index)
	reopened, err := second.Open(open)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if reopened.NoticeID != snapshot.NoticeID {
		t.Fatalf("notice id changed: %q vs %q", reopened.NoticeID, snapshot.NoticeID)
	}
	if reopened.Revision <= resolved.Revision {
		t.Fatalf("reopened revision = %d, want > %d", reopened.Revision, resolved.Revision)
	}
}

// TestNoticeRevisionWithoutStoreKeepsInProcessBehavior keeps the unit-test and
// adapter path that does not wire an index deterministic.
func TestNoticeRevisionWithoutStoreKeepsInProcessBehavior(t *testing.T) {
	manager := NewNoticeManager()
	open := NoticeOpen{
		SessionID: "s", Kind: NoticeKindCommandApproval, Title: "t",
		Options: []NoticeOption{{ID: "allow"}}, DedupeKey: "k",
	}
	first, err := manager.Open(open)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if first.Revision != 1 {
		t.Fatalf("revision = %d, want 1", first.Revision)
	}
	again, err := manager.Open(open)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if again.Revision != 1 {
		t.Fatalf("same-process reopen revision = %d, want 1", again.Revision)
	}
}
