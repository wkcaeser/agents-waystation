package internal

import (
	"testing"
	"time"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func TestRuntimeStatusStoreIsCopiedAndExposed(t *testing.T) {
	server := &Server{runtime: map[string]*waystationv2.RuntimeStatusFrame{}}
	server.setRuntimeStatus(&waystationv2.RuntimeStatusFrame{
		SessionId: "session-1", State: "waiting_approval", Reason: "notice_open_approval",
	})
	status := server.runtimeStatus("session-1")
	if status == nil || status.GetState() != "waiting_approval" || status.GetUpdatedAtUnixMs() == 0 {
		t.Fatalf("runtime status = %+v", status)
	}
	status.State = "mutated"
	if stored := server.runtimeStatus("session-1"); stored.GetState() != "waiting_approval" {
		t.Fatalf("runtime map was mutated through a reader: %+v", stored)
	}
	view := server.runtimeStatusView("session-1")
	if view == nil || view.State != "waiting_approval" || view.Source != "connector" {
		t.Fatalf("runtime view = %+v", view)
	}
	if _, err := time.Parse(time.RFC3339Nano, view.UpdatedAt); err != nil {
		t.Fatalf("runtime updatedAt = %q: %v", view.UpdatedAt, err)
	}
}

func TestRuntimeStatusViewMissing(t *testing.T) {
	server := &Server{runtime: map[string]*waystationv2.RuntimeStatusFrame{}}
	if server.runtimeStatus("missing") != nil || server.runtimeStatusView("missing") != nil {
		t.Fatal("missing runtime status must be nil")
	}
}
