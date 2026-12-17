package internal

import (
	"context"
	"testing"
	"time"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func ev2FileToolCall(eventID, turnID, callID, name, args string) *waystationv2.ConversationEvent {
	return &waystationv2.ConversationEvent{
		EventId: eventID, Type: eventToolCall, TsUnixMs: 1_700_000_000_500, TurnId: turnID, CallId: callID,
		Body: &waystationv2.EventBody{Event: &waystationv2.EventBody_ToolCall{ToolCall: &waystationv2.ToolCall{
			Name: name, ArgumentsJson: args,
		}}},
	}
}

// TestIngestIndexesSessionFiles covers the derived index that keeps the Files
// panel working after turn eviction.
func TestIngestIndexesSessionFiles(t *testing.T) {
	store, _, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	events := ev2TurnEvents(1, 1_700_000_000_000, true)
	events = append(events[:2], append([]*waystationv2.ConversationEvent{
		ev2FileToolCall("ev-file-1", "turn-1", "call-1", "write", `{"file_path":"/tmp/report.txt","content":"hello"}`),
	}, events[2:]...)...)
	ev2Ingest(t, store, hostID, sessionID, events, true)

	files, err := store.SessionFiles(ctx, sessionID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Path != "/tmp/report.txt" || files[0].TurnID != "turn-1" {
		t.Fatalf("session files = %+v, want /tmp/report.txt on turn-1", files)
	}

	// Turn eviction keeps the derived index.
	store.SetEventRetainTurns(1)
	ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(2, 1_700_000_000_000, true), false)
	files, err = store.SessionFiles(ctx, sessionID, 10)
	if err != nil || len(files) != 1 {
		t.Fatalf("files after turn eviction = %+v (%v), want the derived row kept", files, err)
	}

	// Reclaiming the whole log drops the index too.
	if _, err := store.pool.Exec(ctx, `UPDATE agent_sessions SET last_event_at=$2 WHERE id=$1`,
		sessionID, time.Now().UTC().Add(-100*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.DropSessionDetails(ctx, sessionID, time.Now().UTC().Add(-72*time.Hour)); err != nil || !ok {
		t.Fatalf("drop = %v, %v", ok, err)
	}
	if files, err = store.SessionFiles(ctx, sessionID, 10); err != nil || len(files) != 0 {
		t.Fatalf("files after drop = %+v (%v), want none", files, err)
	}
}
