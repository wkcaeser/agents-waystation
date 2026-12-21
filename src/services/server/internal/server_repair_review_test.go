package internal

import (
	"context"
	"testing"
	"time"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func reviewStepStart(eventID, turnID, stepID string, turnIndex, stepIndex uint32, ts int64) *waystationv2.ConversationEvent {
	event := ev2Event(eventID, eventStepStart, ts, &waystationv2.EventBody{
		Event: &waystationv2.EventBody_StepStart{StepStart: &waystationv2.StepStart{TurnIndex: turnIndex, StepIndex: stepIndex}},
	})
	event.TurnId = turnID
	event.StepId = stepID
	return event
}

func reviewStepEnd(eventID, turnID, stepID string, turnIndex, stepIndex uint32, ts int64) *waystationv2.ConversationEvent {
	event := ev2Event(eventID, eventStepEnd, ts, &waystationv2.EventBody{
		Event: &waystationv2.EventBody_StepEnd{StepEnd: &waystationv2.StepEnd{TurnIndex: turnIndex, StepIndex: stepIndex}},
	})
	event.TurnId = turnID
	event.StepId = stepID
	return event
}

// TestSubscribedSessionRepairsOpenStepIdentityConflict covers the cross-upgrade
// positional -> turn-scoped step identity conflict on an open step and the
// immediate repair path: the conflict marks needs_repair, the server resets and
// requests materialization for the already-subscribed session without a
// resubscribe, and the new scoped identities then materialize cleanly.
func TestSubscribedSessionRepairsOpenStepIdentityConflict(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	const ts = 1_700_000_000_000

	oldTurn := ev2TurnStart("old-turn-start", "turn-1", 0, ts)
	oldTurn.SourceOrdinal = "10:10"
	oldStep := reviewStepStart("old-step-start", "turn-1", "turn-1.step:1", 0, 1, ts)
	oldStep.SourceOrdinal = "10:20"
	if result := ev2Ingest(t, store, hostID, sessionID, []*waystationv2.ConversationEvent{oldTurn, oldStep}, true); len(result.Written) != 2 {
		t.Fatalf("old open step ingest = %d written, want 2", len(result.Written))
	}
	if needs, err := store.SessionWindowNeedsRepair(ctx, sessionID); err != nil || needs {
		t.Fatalf("healthy open step needs repair = %v, %v; want false", needs, err)
	}

	server := newV2TestServer(t, store)
	host := reviewConnector(server, hostID, userID, hostID, "history.relay.v1")
	client := reviewSubscriber(t, store, server, userID)
	server.handleV2Subscribe(ctx, client, &waystationv2.SubscribeFrame{SessionId: sessionID})
	if snapshot := nextServerFrame(t, client).GetSnapshot(); snapshot == nil || snapshot.GetPending() {
		t.Fatalf("initial subscribe snapshot = %+v, want non-pending", snapshot)
	}
	// Drain the initial tail reconcile request.
	if frame := nextConnectorFrame(t, host); frame.GetBackfill() == nil {
		t.Fatalf("initial subscribe frame = %+v, want tail reconcile", frame)
	}

	// The upgraded connector re-describes the same native open step with a
	// turn-scoped id. The positional start at 10:20 conflicts; its later step/end
	// must not append and leave the old step open.
	newStep := reviewStepStart("new-step-start", "turn-1", "turn-1.scoped:1", 0, 1, ts)
	newStep.SourceOrdinal = "10:20"
	newEnd := reviewStepEnd("new-step-end", "turn-1", "turn-1.scoped:1", 0, 1, ts)
	newEnd.SourceOrdinal = "10:30"
	conflict := &waystationv2.EventBatch{
		SessionId: sessionID, Events: []*waystationv2.ConversationEvent{newStep, newEnd}, Final: true,
	}
	server.handleConnectorEventsV2(ctx, host, &waystationv2.ConnectorFrame{BatchId: "step-conflict",
		Body: &waystationv2.ConnectorFrame_Events{Events: conflict}}, conflict)

	// The live ingest worker sees NeedsRepair and schedules an async reset +
	// materialization request for the active subscription.
	gotMaterialization := false
	for attempt := 0; attempt < 5 && !gotMaterialization; attempt++ {
		frame := nextConnectorFrame(t, host)
		if backfill := frame.GetBackfill(); backfill != nil && backfill.GetMaterialization() {
			gotMaterialization = true
		}
	}
	if !gotMaterialization {
		t.Fatal("active subscription did not receive an immediate repair materialization request")
	}
	if needs, err := store.SessionWindowNeedsRepair(ctx, sessionID); err != nil || needs {
		t.Fatalf("repair did not reset the damaged window: needs=%v err=%v", needs, err)
	}

	// The native materialization now carries a complete turn with the scoped
	// step ids, and the existing subscriber receives a fresh snapshot without
	// resubscribing.
	scopedTurn := ev2TurnStart("scoped-turn-start", "turn-1", 0, ts)
	scopedTurn.SourceOrdinal = "10:10"
	scopedStep := reviewStepStart("scoped-step-start", "turn-1", "turn-1.scoped:1", 0, 1, ts)
	scopedStep.SourceOrdinal = "10:20"
	scopedEnd := reviewStepEnd("scoped-step-end", "turn-1", "turn-1.scoped:1", 0, 1, ts)
	scopedEnd.SourceOrdinal = "10:30"
	scopedTurnEnd := ev2TurnEnd("scoped-turn-end", "turn-1", 0, turnReasonCompleted, ts)
	scopedTurnEnd.SourceOrdinal = "10:40"
	materialization := &waystationv2.EventBatch{
		SessionId:       sessionID,
		Events:          []*waystationv2.ConversationEvent{scopedTurn, scopedStep, scopedEnd, scopedTurnEnd},
		Materialization: true, AtNativeStart: true, Final: true,
	}
	server.handleConnectorEventsV2(ctx, host, &waystationv2.ConnectorFrame{BatchId: "scoped-materialization",
		Body: &waystationv2.ConnectorFrame_Events{Events: materialization}}, materialization)

	snapshot := nextServerFrame(t, client).GetSnapshot()
	if snapshot == nil || snapshot.GetPending() || len(snapshot.GetEvents()) != 4 {
		t.Fatalf("post-repair snapshot = %+v, want 4 non-pending events", snapshot)
	}
	ids := eventIDs(snapshot.GetEvents())
	want := map[string]bool{"scoped-step-start": false, "scoped-step-end": false}
	for _, id := range ids {
		if _, ok := want[id]; ok {
			want[id] = true
		}
	}
	for id, found := range want {
		if !found {
			t.Fatalf("post-repair snapshot events = %v, missing %s", ids, id)
		}
	}
	if server.isPriming(sessionID) {
		t.Fatal("priming gate leaked after repaired materialization")
	}
}

// TestDowngradeRuntimeIgnoresConnectorClockSkewAndReconnect covers the
// disconnect downgrade: a connector-clock timestamp in the future must not keep
// a dead session "running", while a host that reconnected while the downgrade
// waited for the session lock must not be overwritten with stale interrupted
// state.
func TestDowngradeRuntimeIgnoresConnectorClockSkewAndReconnect(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	server := newV2TestServer(t, store)
	futureTime := time.Now().UTC().Add(time.Hour)
	futureRunning := &waystationv2.RuntimeStatusFrame{
		SessionId: sessionID, TurnId: "turn-1", State: stateRunning, UpdatedAtUnixMs: futureTime.UnixMilli(),
	}
	if err := store.UpsertSessionRuntime(ctx, futureRunning); err != nil {
		t.Fatal(err)
	}
	server.setRuntimeStatus(futureRunning)
	// Offline disconnect: no connector is registered, so the busy session is
	// downgraded unconditionally despite the connector's future clock.
	server.downgradeHostRuntime(hostID)
	stored, err := store.SessionRuntimeState(ctx, sessionID)
	if err != nil || stored.GetState() != stateInterrupted {
		t.Fatalf("runtime after future-clock disconnect = %+v, %v; want interrupted", stored, err)
	}

	// Server downgrade with the session lock held while a new connector
	// registers: it must observe the live connector and skip the interruption.
	reconnectTime := time.Now().UTC().Add(time.Second)
	reconnectedRunning := &waystationv2.RuntimeStatusFrame{
		SessionId: sessionID, TurnId: "turn-1", State: stateRunning, UpdatedAtUnixMs: reconnectTime.UnixMilli(),
	}
	if err := store.UpsertSessionRuntime(ctx, reconnectedRunning); err != nil {
		t.Fatal(err)
	}
	server.setRuntimeStatus(reconnectedRunning)
	unlock := store.LockSessionWrite(sessionID)
	done := make(chan struct{})
	go func() {
		server.downgradeHostRuntime(hostID)
		close(done)
	}()
	time.Sleep(100 * time.Millisecond)
	reviewConnector(server, hostID, userID, hostID)
	unlock()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("downgrade did not finish after lock release")
	}
	stored, err = store.SessionRuntimeState(ctx, sessionID)
	if err != nil || stored.GetState() != stateRunning {
		t.Fatalf("runtime after reconnect downgrade = %+v, %v; want running", stored, err)
	}
}

// TestQueueDispatchAllowsInterruptedTerminalState ensures a disconnect
// downgrade to interrupted does not permanently stall the queue when the
// durable log has no open turn.
func TestQueueDispatchAllowsInterruptedTerminalState(t *testing.T) {
	store, _, _, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	if err := store.UpsertSessionRuntime(ctx, &waystationv2.RuntimeStatusFrame{
		SessionId: sessionID, TurnId: "turn-1", State: stateInterrupted,
		Reason: "connector_disconnected", UpdatedAtUnixMs: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	server := newV2TestServer(t, store)
	if !server.queueRuntimeDispatchable(ctx, sessionID) {
		t.Fatal("interrupted terminal runtime blocked queue dispatch")
	}
}

// TestSessionEventIdentityIndexes verifies the migration that keeps shifted
// identity lookups indexed.
func TestSessionEventIdentityIndexes(t *testing.T) {
	store, _, _, _ := ev2TestFixture(t)
	want := []string{
		"session_events_session_type_turn_idx",
		"session_events_session_type_step_idx",
		"session_events_session_type_message_idx",
		"session_events_session_type_call_idx",
		"session_events_session_type_source_ordinal_idx",
	}
	rows, err := store.pool.Query(context.Background(), `SELECT indexname FROM pg_indexes
		WHERE schemaname=current_schema() AND tablename='session_events' AND indexname = ANY($1)`, want)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	found := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		found[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, name := range want {
		if !found[name] {
			t.Fatalf("missing identity index %s (found %v)", name, found)
		}
	}
}
