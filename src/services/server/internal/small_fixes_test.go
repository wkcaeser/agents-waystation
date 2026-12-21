package internal

import (
	"context"
	"errors"
	"testing"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func TestStatHostFilesCleansWaiterOnCancel(t *testing.T) {
	server := &Server{hubV2: newV2Hub(), hostFile: newHostFileService()}
	connector := newConnectorConnV2(nil, "host-1", "user-1", "host-1")
	connector.setCapabilities([]string{capabilityHostFile})
	server.hubV2.AddConnector(connector)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := server.statHostFiles(ctx, "host-1", []string{"/tmp/file"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("stat error = %v, want context.Canceled", err)
	}
	server.hostFile.mu.Lock()
	pending := len(server.hostFile.statPending)
	server.hostFile.mu.Unlock()
	if pending != 0 {
		t.Fatalf("stat waiter map leaked %d entries after cancel", pending)
	}
}

func TestRequestHostFileChunkCleansWaiterWhenEnqueueFails(t *testing.T) {
	server := &Server{hubV2: newV2Hub(), hostFile: newHostFileService()}
	connector := newConnectorConnV2(nil, "host-1", "user-1", "host-1")
	connector.send = make(chan []byte) // full: enqueue fails
	server.hubV2.AddConnector(connector)
	if _, err := server.requestHostFileChunk(context.Background(), "host-1", "/tmp/file", "", 0); err == nil {
		t.Fatal("requestHostFileChunk succeeded on a full connector queue")
	}
	server.hostFile.mu.Lock()
	pending := len(server.hostFile.pending)
	server.hostFile.mu.Unlock()
	if pending != 0 {
		t.Fatalf("file waiter map leaked %d entries after enqueue failure", pending)
	}
}

func TestSubscribeFailureReleasesPrimingGate(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	server := newV2TestServer(t, store)
	viewer, err := store.UpsertViewerDevice(ctx, userID, uuid.NewString(), "Viewer", "web")
	if err != nil {
		t.Fatal(err)
	}
	connector := newConnectorConnV2(nil, hostID, userID, hostID)
	server.hubV2.AddConnector(connector)
	client := newClientConnV2(nil, userID, viewer.ID)
	client.close(websocket.StatusGoingAway, "test")
	server.handleV2Subscribe(ctx, client, &waystationv2.SubscribeFrame{SessionId: sessionID})
	if server.isPriming(sessionID) {
		t.Fatal("priming gate leaked after failed subscribe")
	}
	if ids := server.hubV2.SubscribedSessionIDs(); len(ids) != 0 {
		t.Fatalf("failed subscribe left subscriptions registered: %v", ids)
	}
}
