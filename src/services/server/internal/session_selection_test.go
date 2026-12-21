package internal

import (
	"context"
	"testing"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func TestSessionSelectionRoundTripAndUpdate(t *testing.T) {
	store := NewStore(testStorePool(t))
	fx := setupCommandFixture(t, store)
	ctx := context.Background()
	harnessByKey, err := store.UpsertHarnesses(ctx, fx.user.ID, fx.host.ID, []*waystationv2.HarnessDescriptor{{
		HarnessId: fx.harness, Kind: "codex", DisplayName: "Codex", Enabled: true, SyncPolicy: "on_open",
		Capabilities: []string{"catalog", "send", "selection"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	sessionID := newID()
	nativeID := "native-selection-" + newID()
	if err := store.UpsertSessions(ctx, fx.user.ID, fx.host.ID, harnessByKey, []*waystationv2.SessionSummary{{
		SessionId: sessionID, HarnessId: fx.harness, NativeSessionId: nativeID,
		Title: "Selection", UpdatedAtUnixMs: 1, SourceState: "available",
		Model: "model-a", ReasoningEffort: "low", PermissionMode: "workspace-write",
	}}); err != nil {
		t.Fatal(err)
	}
	session, err := store.GetSession(ctx, fx.user.ID, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if session.Model != "model-a" || session.ReasoningEffort != "low" || session.PermissionMode != "workspace-write" {
		t.Fatalf("session selection = %+v", session)
	}
	views, _, err := store.ListSessions(ctx, fx.user.ID, "", "", 10, "")
	if err != nil {
		t.Fatal(err)
	}
	var found *SessionView
	for index := range views {
		if views[index].ID == sessionID {
			found = &views[index]
		}
	}
	if found == nil || found.Model != "model-a" || found.ReasoningEffort != "low" {
		t.Fatalf("list selection = %+v", found)
	}
	if err := store.UpdateSessionSelection(ctx, fx.user.ID, sessionID, "model-b", "high", "danger-full-access"); err != nil {
		t.Fatal(err)
	}
	session, err = store.GetSession(ctx, fx.user.ID, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if session.Model != "model-b" || session.ReasoningEffort != "high" || session.PermissionMode != "danger-full-access" {
		t.Fatalf("updated selection = %+v", session)
	}
	if err := store.UpdateSessionSelection(ctx, "other-user", sessionID, "model-c", "", ""); err != ErrNotFound {
		t.Fatalf("foreign update error = %v", err)
	}
	// An empty scan value must not erase a known selection.
	if err := store.UpsertSessions(ctx, fx.user.ID, fx.host.ID, harnessByKey, []*waystationv2.SessionSummary{{
		SessionId: sessionID, HarnessId: fx.harness, NativeSessionId: nativeID,
		Title: "Selection", UpdatedAtUnixMs: 2, SourceState: "available",
	}}); err != nil {
		t.Fatal(err)
	}
	session, err = store.GetSession(ctx, fx.user.ID, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if session.Model != "model-b" || session.ReasoningEffort != "high" {
		t.Fatalf("selection erased by scan = %+v", session)
	}
}
