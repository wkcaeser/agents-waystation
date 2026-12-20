package internal

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestNoticeMaxWaitExpiresNoTTLNoticeWithReasonAndTimesOutResponder(t *testing.T) {
	manager := NewNoticeManager()
	defer manager.Close()
	manager.SetMaxWait(10 * time.Millisecond)
	decisions := make(chan NoticeDecision, 1)
	snapshot, err := manager.Open(NoticeOpen{
		SessionID: "session-1", Kind: NoticeKindCommandApproval, Title: "Run?",
		Options: []NoticeOption{{ID: "allow", Label: "Allow"}, {ID: "deny", Label: "Deny"}},
		TTL:     NoNoticeTTL,
		Respond: func(_ context.Context, decision NoticeDecision) error {
			decisions <- decision
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.ExpiresAt == "" {
		t.Fatal("configured max wait did not expose an ExpiresAt")
	}
	select {
	case decision := <-decisions:
		if !decision.TimedOut {
			t.Fatalf("expiry responder decision = %+v, want TimedOut", decision)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("configured notice max wait did not expire")
	}
	expired, ok := manager.Snapshot(snapshot.NoticeID)
	if !ok {
		t.Fatal("expired notice disappeared")
	}
	if expired.Status != NoticeStatusExpired {
		t.Fatalf("expired status = %q", expired.Status)
	}
	if !strings.Contains(expired.Body, "expired after") || expired.Details["expiryReason"] == nil {
		t.Fatalf("expiry reason missing: body=%q details=%v", expired.Body, expired.Details)
	}
}

func TestNoticeNoTTLStaysOpenWithoutConfiguredMaxWait(t *testing.T) {
	manager := NewNoticeManager()
	defer manager.Close()
	snapshot, err := manager.Open(NoticeOpen{
		SessionID: "session-1", Kind: NoticeKindQuestion, Title: "Question?",
		Options: []NoticeOption{{ID: "submit", Label: "Submit"}}, TTL: NoNoticeTTL,
	})
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.ExpiresAt != "" {
		t.Fatalf("default NoNoticeTTL exposed ExpiresAt %q", snapshot.ExpiresAt)
	}
	time.Sleep(20 * time.Millisecond)
	current, ok := manager.Snapshot(snapshot.NoticeID)
	if !ok || current.Status != NoticeStatusOpen {
		t.Fatalf("default NoNoticeTTL notice did not stay open: %+v", current)
	}
}

func TestNoticeManagerPrunesTerminalEntriesAndKeepsOpenOnes(t *testing.T) {
	manager := NewNoticeManager()
	defer manager.Close()
	manager.maxEntries = 4
	for index := 0; index < 10; index++ {
		snapshot, err := manager.Open(NoticeOpen{
			SessionID: "session-resolved", Kind: NoticeKindCommandApproval, Title: "Run?",
			Options: []NoticeOption{{ID: "allow", Label: "Allow"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := manager.Respond(context.Background(), "session-resolved", snapshot.NoticeID, snapshot.Revision, "allow", ""); err != nil {
			t.Fatal(err)
		}
	}
	manager.mu.Lock()
	resolvedCount := len(manager.entries)
	manager.mu.Unlock()
	if resolvedCount > 4 {
		t.Fatalf("terminal notice entries = %d, want <= 4", resolvedCount)
	}
	var openIDs []string
	for index := 0; index < 3; index++ {
		snapshot, err := manager.Open(NoticeOpen{
			SessionID: "session-open", Kind: NoticeKindQuestion, Title: "Open?",
			Options: []NoticeOption{{ID: "submit", Label: "Submit"}}, TTL: NoNoticeTTL,
		})
		if err != nil {
			t.Fatal(err)
		}
		openIDs = append(openIDs, snapshot.NoticeID)
	}
	manager.mu.Lock()
	total := len(manager.entries)
	manager.mu.Unlock()
	if total > 4 {
		t.Fatalf("notice entries after prune = %d, want <= 4", total)
	}
	for _, id := range openIDs {
		snapshot, ok := manager.Snapshot(id)
		if !ok || snapshot.Status != NoticeStatusOpen {
			t.Fatalf("open notice %s was pruned: %+v ok=%v", id, snapshot, ok)
		}
	}
}

func TestRuntimeWiresNoticeMaxWaitConfig(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntimeWithConfig(t, index, func(cfg *Config) {
		cfg.NoticeMaxWait = 3 * time.Second
	})
	if got := runtime.notices.maxWait; got != 3*time.Second {
		t.Fatalf("notice maxWait = %v, want 3s", got)
	}
	runtime.Close()
}
