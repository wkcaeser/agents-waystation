package internal

import (
	"context"
	"testing"
	"time"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// TestOrphanAttachmentsRespectsReferences covers the attachment GC probe: an
// old asset referenced by an event is kept, an unreferenced one is listed.
func TestOrphanAttachmentsRespectsReferences(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	old := time.Now().UTC().Add(-40 * 24 * time.Hour)
	referenced, err := store.CreateAttachment(ctx, Attachment{
		UserID: userID, SHA256: "sha-ref", Name: "ref.txt", Mime: "text/plain", Size: 3, StorageKey: "assets/ref",
	})
	if err != nil {
		t.Fatal(err)
	}
	orphan, err := store.CreateAttachment(ctx, Attachment{
		UserID: userID, SHA256: "sha-orphan", Name: "orphan.txt", Mime: "text/plain", Size: 3, StorageKey: "assets/orphan",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE attachments SET created_at=$2 WHERE id = ANY($1)`,
		[]string{referenced.ID, orphan.ID}, old); err != nil {
		t.Fatal(err)
	}
	// Any retained event that mentions the id keeps the asset alive.
	events := ev2TurnEvents(1, 1_700_000_000_000, true)
	events = append(events, &waystationv2.ConversationEvent{
		EventId: "ev-asset-ref", Type: eventToolResult, TsUnixMs: 1_700_000_000_000, CallId: "call-asset", TurnId: "turn-1",
		Body: &waystationv2.EventBody{Event: &waystationv2.EventBody_ToolResult{ToolResult: &waystationv2.ToolResult{
			Content: []*waystationv2.ContentBlock{{Block: &waystationv2.ContentBlock_Image{Image: &waystationv2.ImageBlock{
				Asset: &waystationv2.AssetRef{AssetId: referenced.ID},
			}}}},
		}}},
	})
	ev2Ingest(t, store, hostID, sessionID, events, true)

	orphans, err := store.OrphanAttachments(ctx, time.Now().UTC().Add(-30*24*time.Hour), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(orphans) != 1 || orphans[0].ID != orphan.ID {
		t.Fatalf("orphans = %+v, want only %s", orphans, orphan.ID)
	}
}
