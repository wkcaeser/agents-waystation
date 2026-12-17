package internal

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func noticeTestOptions() []NoticeOption {
	return []NoticeOption{
		{ID: "accept", Label: "Allow once", Style: "primary"},
		{ID: "decline", Label: "Deny", Style: "danger"},
	}
}

func openTestNotice(t *testing.T, manager *NoticeManager, key string, respond NoticeResponder) NoticeSnapshot {
	t.Helper()
	snapshot, err := manager.Open(NoticeOpen{
		SessionID: "ses-1", Kind: NoticeKindCommandApproval, Title: "Run command?",
		Body: "ls", Options: noticeTestOptions(), TTL: 5 * time.Minute,
		DedupeKey: key, Respond: respond,
	})
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func TestNoticeOpenRespondAndIdempotentDuplicate(t *testing.T) {
	manager := NewNoticeManager()
	defer manager.Close()
	var emitted []NoticeSnapshot
	manager.SetEmitter(func(snapshot NoticeSnapshot) { emitted = append(emitted, snapshot) })
	var decisions []NoticeDecision
	snapshot := openTestNotice(t, manager, "request-1", func(_ context.Context, decision NoticeDecision) error {
		decisions = append(decisions, decision)
		return nil
	})
	if snapshot.Status != NoticeStatusOpen || snapshot.Revision != 1 {
		t.Fatalf("opened notice = %+v", snapshot)
	}
	if snapshot.NoticeID == "" || snapshot.CreatedAt == "" || snapshot.ExpiresAt == "" {
		t.Fatalf("opened notice lacks identity/timestamps: %+v", snapshot)
	}
	if len(emitted) != 1 || emitted[0].Revision != 1 {
		t.Fatalf("open emission = %+v", emitted)
	}

	// Re-opening the same harness request is idempotent and does not bump the
	// revision or emit a second item.
	again := openTestNotice(t, manager, "request-1", nil)
	if again.NoticeID != snapshot.NoticeID || again.Revision != 1 || len(emitted) != 1 {
		t.Fatalf("deduplicated open = %+v emitted=%d", again, len(emitted))
	}

	resolved, idempotent, err := manager.Respond(context.Background(), "ses-1", snapshot.NoticeID, 1, "accept", "")
	if err != nil || idempotent {
		t.Fatalf("respond = %+v idempotent=%v err=%v", resolved, idempotent, err)
	}
	if resolved.Status != NoticeStatusResolved || resolved.Revision != 2 || resolved.ResolvedOptionID != "accept" || resolved.ResolvedAt == "" {
		t.Fatalf("resolved notice = %+v", resolved)
	}
	if len(decisions) != 1 || decisions[0].OptionID != "accept" {
		t.Fatalf("adapter decisions = %+v", decisions)
	}
	if len(emitted) != 2 || emitted[1].Status != NoticeStatusResolved || emitted[1].Revision != 2 {
		t.Fatalf("resolved emission = %+v", emitted)
	}

	// The same terminal option is idempotent even with the old revision.
	duplicate, idempotent, err := manager.Respond(context.Background(), "ses-1", snapshot.NoticeID, 1, "accept", "")
	if err != nil || !idempotent || duplicate.Revision != 2 || duplicate.ResolvedOptionID != "accept" {
		t.Fatalf("idempotent duplicate = %+v idempotent=%v err=%v", duplicate, idempotent, err)
	}
	// A different terminal option is a conflict.
	if _, _, err := manager.Respond(context.Background(), "ses-1", snapshot.NoticeID, 2, "decline", ""); commandFailureCode(err) != "notice_not_open" {
		t.Fatalf("different option error = %v", err)
	}
	if len(decisions) != 1 || len(emitted) != 2 {
		t.Fatalf("duplicate response executed again: decisions=%d emitted=%d", len(decisions), len(emitted))
	}
}

func TestNoticeWithoutTTLNeverExpires(t *testing.T) {
	manager := NewNoticeManager()
	defer manager.Close()
	emitted := make(chan NoticeSnapshot, 2)
	manager.SetEmitter(func(snapshot NoticeSnapshot) { emitted <- snapshot })
	snapshot, err := manager.Open(NoticeOpen{
		SessionID: "ses-1", Kind: NoticeKindCommandApproval, Title: "Run command?",
		Options: noticeTestOptions(), TTL: NoNoticeTTL, DedupeKey: "no-ttl",
	})
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Status != NoticeStatusOpen || snapshot.ExpiresAt != "" {
		t.Fatalf("no-TTL notice = %+v, want open without expiresAt", snapshot)
	}
	if first := <-emitted; first.ExpiresAt != "" {
		t.Fatalf("no-TTL emission = %+v", first)
	}
	manager.mu.Lock()
	entry := manager.entries[snapshot.NoticeID]
	hasTimer := entry != nil && entry.timer != nil
	manager.mu.Unlock()
	if hasTimer {
		t.Fatal("no-TTL notice must not schedule an expiry timer")
	}
}

func TestNoticeRejectsStaleRevisionInvalidOptionAndUnknownNotice(t *testing.T) {
	manager := NewNoticeManager()
	defer manager.Close()
	calls := 0
	snapshot := openTestNotice(t, manager, "request-2", func(context.Context, NoticeDecision) error {
		calls++
		return nil
	})
	cases := []struct {
		name     string
		session  string
		noticeID string
		revision int64
		option   string
		code     string
	}{
		{name: "stale revision", session: "ses-1", noticeID: snapshot.NoticeID, revision: 0, option: "accept", code: "notice_not_open"},
		{name: "invalid option", session: "ses-1", noticeID: snapshot.NoticeID, revision: 1, option: "nope", code: "invalid_option"},
		{name: "unknown notice", session: "ses-1", noticeID: "missing", revision: 1, option: "accept", code: "notice_not_found"},
		{name: "wrong session", session: "ses-2", noticeID: snapshot.NoticeID, revision: 1, option: "accept", code: "notice_not_found"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := manager.Respond(context.Background(), tc.session, tc.noticeID, tc.revision, tc.option, ""); commandFailureCode(err) != tc.code {
				t.Fatalf("error = %v, want code %q", err, tc.code)
			}
		})
	}
	if calls != 0 {
		t.Fatalf("adapter was called for rejected responses: %d", calls)
	}
	stored, ok := manager.Snapshot(snapshot.NoticeID)
	if !ok || stored.Status != NoticeStatusOpen || stored.Revision != 1 {
		t.Fatalf("stored notice mutated: %+v ok=%v", stored, ok)
	}
}

func TestNoticeQuestionSubmitRequiresJSONObject(t *testing.T) {
	manager := NewNoticeManager()
	defer manager.Close()
	snapshot, err := manager.Open(NoticeOpen{
		SessionID: "ses-1", Kind: NoticeKindQuestion, Title: "Pick one",
		Options: []NoticeOption{{ID: "submit", Label: "Submit", Style: "primary"}, {ID: "cancel", Label: "Cancel", Style: "danger"}},
		TTL:     time.Minute, DedupeKey: "question-1",
		Respond: func(context.Context, NoticeDecision) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := manager.Respond(context.Background(), "ses-1", snapshot.NoticeID, 1, "submit", "not-json"); commandFailureCode(err) != "invalid_payload" {
		t.Fatalf("invalid responseJson error = %v", err)
	}
	if _, _, err := manager.Respond(context.Background(), "ses-1", snapshot.NoticeID, 1, "submit", `["no"]`); commandFailureCode(err) != "invalid_payload" {
		t.Fatalf("non-object responseJson error = %v", err)
	}
	resolved, _, err := manager.Respond(context.Background(), "ses-1", snapshot.NoticeID, 1, "submit", `{"answers":{"q1":{"answers":["yes"]}}}`)
	if err != nil || resolved.Status != NoticeStatusResolved {
		t.Fatalf("valid question response = %+v err=%v", resolved, err)
	}
}

func TestNoticeExpiryIsTerminalAndNotifiesHarness(t *testing.T) {
	manager := NewNoticeManager()
	defer manager.Close()
	emitted := make(chan NoticeSnapshot, 4)
	manager.SetEmitter(func(snapshot NoticeSnapshot) { emitted <- snapshot })
	decisions := make(chan NoticeDecision, 1)
	snapshot, err := manager.Open(NoticeOpen{
		SessionID: "ses-1", Kind: NoticeKindCommandApproval, Title: "Run command?",
		Options: noticeTestOptions(), TTL: 20 * time.Millisecond,
		Respond: func(_ context.Context, decision NoticeDecision) error {
			decisions <- decision
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	<-emitted // open
	var expired NoticeSnapshot
	select {
	case expired = <-emitted:
	case <-time.After(2 * time.Second):
		t.Fatal("notice did not expire")
	}
	if expired.Status != NoticeStatusExpired || expired.Revision != 2 {
		t.Fatalf("expired notice = %+v", expired)
	}
	select {
	case decision := <-decisions:
		if !decision.TimedOut {
			t.Fatalf("expiry decision = %+v", decision)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("harness was not notified about expiry")
	}
	if _, _, err := manager.Respond(context.Background(), "ses-1", snapshot.NoticeID, 1, "accept", ""); commandFailureCode(err) != "notice_not_open" {
		t.Fatalf("respond after expiry error = %v", err)
	}
}

func TestNoticeCancelSessionCancelsOnlyThatSession(t *testing.T) {
	manager := NewNoticeManager()
	defer manager.Close()
	first := openTestNotice(t, manager, "session-a-1", nil)
	second, err := manager.Open(NoticeOpen{
		SessionID: "ses-1", Kind: NoticeKindQuestion, Title: "Input", Options: noticeTestOptions(),
		TTL: time.Minute, DedupeKey: "session-a-2",
	})
	if err != nil {
		t.Fatal(err)
	}
	other, err := manager.Open(NoticeOpen{
		SessionID: "ses-2", Kind: NoticeKindPermissions, Title: "Permissions", Options: noticeTestOptions(),
		TTL: time.Minute, DedupeKey: "session-b-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	manager.CancelSession("ses-1", "turn finished")
	for _, id := range []string{first.NoticeID, second.NoticeID} {
		snapshot, ok := manager.Snapshot(id)
		if !ok || snapshot.Status != NoticeStatusCancelled || snapshot.Revision != 2 {
			t.Fatalf("cancelled notice %s = %+v ok=%v", id, snapshot, ok)
		}
	}
	if snapshot, _ := manager.Snapshot(other.NoticeID); snapshot.Status != NoticeStatusOpen {
		t.Fatalf("other session notice = %+v", snapshot)
	}
}

func TestNoticeSessionSnapshotsExposePublishFields(t *testing.T) {
	manager := NewNoticeManager()
	defer manager.Close()
	opened := openTestNotice(t, manager, "payload-1", nil)
	snapshots := manager.SessionSnapshots("ses-1")
	if len(snapshots) != 1 {
		t.Fatalf("snapshots = %d", len(snapshots))
	}
	snapshot := snapshots[0]
	if snapshot.NoticeID != opened.NoticeID || snapshot.SessionID != "ses-1" || snapshot.Status != NoticeStatusOpen || snapshot.Revision != 1 {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	if snapshot.Kind == "" || snapshot.Title == "" || len(snapshot.Options) == 0 || snapshot.CreatedAt == "" || snapshot.ExpiresAt == "" {
		t.Fatalf("snapshot is missing fields needed to build the notice event: %+v", snapshot)
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	if err := json.Unmarshal(encoded, &payload); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"noticeId", "revision", "status", "kind", "title", "options", "createdAt", "expiresAt", "resolvedOptionId", "resolvedAt", "resolvedByDeviceId"} {
		if _, ok := payload[field]; !ok {
			t.Fatalf("payload is missing %q: %s", field, encoded)
		}
	}
}

func TestNoticeResponseFailureLeavesNoticeOpen(t *testing.T) {
	manager := NewNoticeManager()
	defer manager.Close()
	snapshot := openTestNotice(t, manager, "failure-1", func(context.Context, NoticeDecision) error {
		return errors.New("pipe closed")
	})
	if _, _, err := manager.Respond(context.Background(), "ses-1", snapshot.NoticeID, 1, "accept", ""); commandFailureCode(err) != "command_failed" {
		t.Fatalf("respond error = %v", err)
	}
	stored, _ := manager.Snapshot(snapshot.NoticeID)
	if stored.Status != NoticeStatusOpen || stored.Revision != 1 {
		t.Fatalf("notice after failed response = %+v", stored)
	}
}
