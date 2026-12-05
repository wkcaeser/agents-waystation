package internal

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestWatchNetworkChangesNotifiesOnSignatureChange(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	signature := "wifi"
	initialRead := make(chan struct{})
	releaseFirstRead := make(chan struct{})
	first := true
	changes := watchNetworkChanges(ctx, 2*time.Millisecond, func() string {
		mu.Lock()
		value := signature
		mu.Unlock()
		if first {
			first = false
			close(initialRead)
			<-releaseFirstRead
		}
		return value
	})
	<-initialRead
	mu.Lock()
	signature = "ethernet"
	mu.Unlock()
	close(releaseFirstRead)
	select {
	case <-changes:
	case <-time.After(2 * time.Second):
		t.Fatal("network change did not wake the connector")
	}
}

func TestWatchNetworkChangesIgnoresStableSignature(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	changes := watchNetworkChanges(ctx, time.Millisecond, func() string { return "stable" })
	select {
	case <-changes:
		t.Fatal("stable interfaces must not trigger reconnect")
	case <-time.After(20 * time.Millisecond):
	}
}
