package internal

import (
	"strings"
	"testing"
	"time"
)

func TestTicketStoreIsSingleUseAndHostBound(t *testing.T) {
	store := newTicketStore()
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return now }

	ticket, expiresAt, err := store.issue("user-1", "device-1", "host-1", 60*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(ticket) != 64 || !expiresAt.Equal(now.Add(60*time.Second)) {
		t.Fatalf("ticket shape is wrong: len=%d expires=%s", len(ticket), expiresAt)
	}
	if store.size() != 1 {
		t.Fatalf("expected one ticket, got %d", store.size())
	}

	entry, ok := store.consume(ticket, "host-1")
	if !ok || entry.UserID != "user-1" || entry.HostID != "host-1" {
		t.Fatalf("unexpected consume result %+v ok=%v", entry, ok)
	}
	if _, ok := store.consume(ticket, "host-1"); ok {
		t.Fatal("a ticket must be single use")
	}
	if store.size() != 0 {
		t.Fatalf("consumed ticket must be removed, size=%d", store.size())
	}
}

func TestTicketStoreRejectsOtherHost(t *testing.T) {
	store := newTicketStore()
	store.now = func() time.Time { return time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC) }
	ticket, _, err := store.issue("user-1", "", "host-1", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := store.consume(ticket, "host-2"); ok {
		t.Fatal("a ticket minted for host-1 must not authorize host-2")
	}
	if _, ok := store.consume(ticket, ""); ok {
		t.Fatal("a ticket must not authorize an auth frame without a host id")
	}
	// The rejected attempts must not burn the ticket for its real host.
	if _, ok := store.consume(ticket, "host-1"); !ok {
		t.Fatal("a rejected host must not consume the ticket")
	}
}

func TestTicketStoreExpires(t *testing.T) {
	store := newTicketStore()
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return now }
	ticket, _, err := store.issue("user-1", "", "host-1", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(61 * time.Second)
	if _, ok := store.consume(ticket, "host-1"); ok {
		t.Fatal("expired ticket must be rejected")
	}
}

func TestTicketStoreNeverLogsRawTickets(t *testing.T) {
	// The store keeps only SHA-256 hashes, so a heap/log dump of the store
	// cannot replay a ticket. Assert the raw value is not a key.
	store := newTicketStore()
	ticket, _, err := store.issue("user-1", "", "host-1", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	_, rawKeyPresent := store.entries[ticket]
	_, hashedKeyPresent := store.entries[HashToken(ticket)]
	store.mu.Unlock()
	if rawKeyPresent || !hashedKeyPresent {
		t.Fatalf("tickets must be stored hashed (raw=%v hashed=%v)", rawKeyPresent, hashedKeyPresent)
	}
	if strings.Contains(ticket, "user-1") || strings.Contains(ticket, "host-1") {
		t.Fatal("ticket value must be opaque")
	}
}
