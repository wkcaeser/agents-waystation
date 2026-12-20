package internal

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func expectNoConnectorBackfill(t *testing.T, host *connectorConnV2, wait time.Duration) {
	t.Helper()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case encoded := <-host.send:
			var frame waystationv2.ServerToConnectorFrame
			if err := proto.Unmarshal(encoded, &frame); err != nil {
				t.Fatal(err)
			}
			if backfill := frame.GetBackfill(); backfill != nil {
				t.Fatalf("unexpected materialization backfill before old stream ended: %+v", backfill)
			}
		case <-timer.C:
			return
		}
	}
}

func waitForConnectorBackfill(t *testing.T, host *connectorConnV2, wait time.Duration) *waystationv2.BackfillRequest {
	t.Helper()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case encoded := <-host.send:
			var frame waystationv2.ServerToConnectorFrame
			if err := proto.Unmarshal(encoded, &frame); err != nil {
				t.Fatal(err)
			}
			if backfill := frame.GetBackfill(); backfill != nil {
				return backfill
			}
		case <-timer.C:
			t.Fatal("timed out waiting for fresh repair materialization backfill")
			return nil
		}
	}
}

// TestFinalCapableMaterializationWaitsForFinal covers the additive connector
// capability: a connector advertising events.materialization.final must not be
// completed by the legacy 2s chunk-idle heuristic while its serialized chunks
// are still arriving; only the Final batch (or the escape timeout) completes it.
func TestFinalCapableMaterializationWaitsForFinal(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	server := newV2TestServer(t, store)
	server.primingTimeout = 2 * time.Second
	server.primingIdle = 50 * time.Millisecond
	host := reviewConnector(server, hostID, userID, hostID, "history.relay.v1", capabilityMaterializationFinal)
	client := reviewSubscriber(t, store, server, userID)

	server.handleV2Subscribe(ctx, client, &waystationv2.SubscribeFrame{SessionId: sessionID})
	if snapshot := nextServerFrame(t, client).GetSnapshot(); snapshot == nil || !snapshot.GetPending() {
		t.Fatal("cold open did not send a pending snapshot")
	}
	if backfill := nextConnectorFrame(t, host).GetBackfill(); backfill == nil || !backfill.GetMaterialization() {
		t.Fatalf("cold open backfill = %+v, want materialization", backfill)
	}

	chunk := &waystationv2.EventBatch{
		SessionId: sessionID, Events: ev2TurnEvents(1, 1_700_000_000_000, true),
		Materialization: true, AtNativeStart: true,
	}
	server.handleConnectorEventsV2(ctx, host, &waystationv2.ConnectorFrame{BatchId: "final-capable-chunk",
		Body: &waystationv2.ConnectorFrame_Events{Events: chunk}}, chunk)
	time.Sleep(300 * time.Millisecond)
	if !server.isPriming(sessionID) {
		t.Fatal("Final-capable connector's chunk-idle timeout opened the gate before Final")
	}
	assertNoV2Frame(t, client)

	marker := &waystationv2.EventBatch{
		SessionId: sessionID, Materialization: true, AtNativeStart: true, Final: true,
	}
	server.handleConnectorEventsV2(ctx, host, &waystationv2.ConnectorFrame{BatchId: "final-capable-end",
		Body: &waystationv2.ConnectorFrame_Events{Events: marker}}, marker)
	if server.isPriming(sessionID) {
		t.Fatal("Final marker did not open the gate")
	}
	snapshot := nextServerFrame(t, client).GetSnapshot()
	if snapshot == nil || snapshot.GetPending() || len(snapshot.GetEvents()) != 4 {
		t.Fatalf("Final snapshot = %+v, want 4 non-pending events", snapshot)
	}
}

// TestFinalCapableMaterializationEscapesWithoutFinal verifies the escape
// timeout still bounds a Final-capable materialization whose Final marker never
// arrives.
func TestFinalCapableMaterializationEscapesWithoutFinal(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	server := newV2TestServer(t, store)
	server.primingTimeout = 500 * time.Millisecond
	server.primingIdle = time.Hour
	host := reviewConnector(server, hostID, userID, hostID, "history.relay.v1", capabilityMaterializationFinal)
	client := reviewSubscriber(t, store, server, userID)

	server.handleV2Subscribe(ctx, client, &waystationv2.SubscribeFrame{SessionId: sessionID})
	if snapshot := nextServerFrame(t, client).GetSnapshot(); snapshot == nil || !snapshot.GetPending() {
		t.Fatal("cold open did not send a pending snapshot")
	}
	if backfill := nextConnectorFrame(t, host).GetBackfill(); backfill == nil || !backfill.GetMaterialization() {
		t.Fatalf("cold open backfill = %+v, want materialization", backfill)
	}
	chunk := &waystationv2.EventBatch{
		SessionId: sessionID, Events: ev2TurnEvents(1, 1_700_000_000_000, true),
		Materialization: true, AtNativeStart: true,
	}
	server.handleConnectorEventsV2(ctx, host, &waystationv2.ConnectorFrame{BatchId: "escape-chunk",
		Body: &waystationv2.ConnectorFrame_Events{Events: chunk}}, chunk)

	snapshot := nextServerFrame(t, client).GetSnapshot()
	if snapshot == nil || snapshot.GetPending() || len(snapshot.GetEvents()) != 4 {
		t.Fatalf("escape snapshot = %+v, want 4 non-pending events", snapshot)
	}
	if server.isPriming(sessionID) {
		t.Fatal("escape timeout did not open the gate")
	}
}

// TestPrimingStuckChunkWatchdogOpensGate ensures a timer firing while a chunk
// ingest is still in flight re-arms a bounded watchdog and eventually opens the
// gate instead of leaving no timer and wedging the session forever.
func TestPrimingStuckChunkWatchdogOpensGate(t *testing.T) {
	store, _, _, sessionID := ev2TestFixture(t)
	server := newV2TestServer(t, store)
	server.primingTimeout = 50 * time.Millisecond
	server.primingIdle = 50 * time.Millisecond
	server.beginPriming(sessionID)
	server.beginPrimingChunk(sessionID)

	deadline := time.Now().Add(2 * time.Second)
	for server.isPriming(sessionID) {
		if time.Now().After(deadline) {
			t.Fatal("stuck in-flight chunk wedged the priming gate with no watchdog")
		}
		time.Sleep(10 * time.Millisecond)
	}
	deadline = time.Now().Add(2 * time.Second)
	for {
		needs, err := store.SessionWindowNeedsRepair(context.Background(), sessionID)
		if err != nil {
			t.Fatal(err)
		}
		if needs {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("stuck-ingest watchdog did not persist the repair mark")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestRedispatchWaitsForCompleteConnectorCatalog covers the command/scan race:
// commands are not redelivered on hello until the connector publishes a
// complete (non-delta) SessionSnapshot, so session.create/interrupt cannot
// execute against an empty initial scan.
func TestRedispatchWaitsForCompleteConnectorCatalog(t *testing.T) {
	store := NewStore(testStorePool(t))
	fixture := setupCommandFixture(t, store)
	server := newCommandTestServer(t, store)
	ctx := context.Background()
	command, created, err := store.CreateCommand(ctx, fixture.user.ID, fixture.host.ID, fixture.session,
		"session.send", []byte(`{"text":"queued"}`), "ready-command", "", time.Minute)
	if err != nil || !created {
		t.Fatalf("create command = %+v created=%v err=%v", command, created, err)
	}
	connector := newConnectorConnV2(nil, fixture.host.ID, fixture.user.ID, fixture.host.ID)
	server.hubV2.AddConnector(connector)
	done := make(chan struct{})
	go func() {
		server.redispatchPendingV2WhenReady(ctx, connector)
		close(done)
	}()

	assertNoConnectorFrame(t, connector)

	delta := &waystationv2.SessionSnapshot{Delta: true}
	server.handleConnectorSessionsV2(ctx, connector, &waystationv2.ConnectorFrame{
		BatchId: "delta-snapshot", Body: &waystationv2.ConnectorFrame_Sessions{Sessions: delta},
	}, delta)
	assertNoConnectorFrame(t, connector)

	complete := &waystationv2.SessionSnapshot{Complete: true}
	server.handleConnectorSessionsV2(ctx, connector, &waystationv2.ConnectorFrame{
		BatchId: "complete-snapshot", Body: &waystationv2.ConnectorFrame_Sessions{Sessions: complete},
	}, complete)
	var got *waystationv2.ConnectorCommand
	for attempt := 0; attempt < 5 && got == nil; attempt++ {
		if cmd := nextConnectorFrame(t, connector).GetCommand(); cmd != nil {
			got = cmd
		}
	}
	if got == nil || got.GetCommandId() != command.ID {
		t.Fatalf("redispatched command = %+v, want %s", got, command.ID)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("readiness-gated redispatch did not return")
	}
}

// TestRedispatchFallsBackAfterScanTimeout verifies the timeout fallback still
// delivers a queued command when a connector never sends a complete snapshot.
func TestRedispatchFallsBackAfterScanTimeout(t *testing.T) {
	store := NewStore(testStorePool(t))
	fixture := setupCommandFixture(t, store)
	server := newCommandTestServer(t, store)
	server.connectorScanReadyTimeout = 50 * time.Millisecond
	ctx := context.Background()
	command, created, err := store.CreateCommand(ctx, fixture.user.ID, fixture.host.ID, fixture.session,
		"session.send", []byte(`{"text":"queued"}`), "timeout-command", "", time.Minute)
	if err != nil || !created {
		t.Fatalf("create command = %+v created=%v err=%v", command, created, err)
	}
	connector := newConnectorConnV2(nil, fixture.host.ID, fixture.user.ID, fixture.host.ID)
	server.hubV2.AddConnector(connector)

	start := time.Now()
	server.redispatchPendingV2WhenReady(ctx, connector)
	if elapsed := time.Since(start); elapsed < 30*time.Millisecond {
		t.Fatalf("redispatch did not wait for the scan readiness fallback (%v)", elapsed)
	}
	got := nextConnectorFrame(t, connector).GetCommand()
	if got == nil || got.GetCommandId() != command.ID {
		t.Fatalf("timeout fallback command = %+v, want %s", got, command.ID)
	}
}

// TestRepairSubscribePersistsDamageFlagWhenRequestFails covers repair-on-
// subscribe: ResetSessionWindow clears the flag, then the materialization
// request fails. The handler must re-mark needs_repair before releasing the
// gate/broadcasting the non-pending snapshot so the next reconnect/subscribe
// retries the repair.
func TestRepairSubscribePersistsDamageFlagWhenRequestFails(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(1, 1_700_000_000_000, true), true)
	if err := store.MarkSessionWindowNeedsRepair(ctx, sessionID); err != nil {
		t.Fatal(err)
	}
	server := newV2TestServer(t, store)
	host := reviewConnector(server, hostID, userID, hostID, "history.relay.v1")
	host.send = make(chan []byte) // full: materialization request cannot be queued
	client := reviewSubscriber(t, store, server, userID)
	server.handleV2Subscribe(ctx, client, &waystationv2.SubscribeFrame{SessionId: sessionID})

	first := nextServerFrame(t, client).GetSnapshot()
	if first == nil || !first.GetPending() {
		t.Fatalf("repair subscribe snapshot = %+v, want pending", first)
	}
	second := nextServerFrame(t, client).GetSnapshot()
	if second == nil || second.GetPending() {
		t.Fatalf("failed materialization snapshot = %+v, want non-pending", second)
	}
	if server.isPriming(sessionID) {
		t.Fatal("failed repair materialization leaked the priming gate")
	}
	needs, err := store.SessionWindowNeedsRepair(ctx, sessionID)
	if err != nil || !needs {
		t.Fatalf("SessionWindowNeedsRepair after failed repair request = %v, %v; want true", needs, err)
	}
}

// TestRepairReloadFailureForcesPendingWithoutReplay covers a coverage reload
// error after ResetSessionWindow: the handler must not use the stale pre-reset
// head to replay, must re-mark needs_repair, and must force pending
// materialization for the active subscriber.
func TestRepairReloadFailureForcesPendingWithoutReplay(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(1, 1_700_000_000_000, true), true)
	if err := store.MarkSessionWindowNeedsRepair(ctx, sessionID); err != nil {
		t.Fatal(err)
	}
	server := newV2TestServer(t, store)
	host := reviewConnector(server, hostID, userID, hostID, "history.relay.v1")
	client := reviewSubscriber(t, store, server, userID)

	var coverageCalls atomic.Int32
	store.coverageForHook = func(id string) error {
		if id == sessionID && coverageCalls.Add(1) == 2 {
			return errors.New("injected coverage reload failure")
		}
		return nil
	}
	t.Cleanup(func() { store.coverageForHook = nil })

	server.handleV2Subscribe(ctx, client, &waystationv2.SubscribeFrame{SessionId: sessionID, AfterSeq: 1})
	snapshot := nextServerFrame(t, client).GetSnapshot()
	if snapshot == nil || !snapshot.GetPending() {
		t.Fatalf("reload-failure subscribe frame = %+v, want pending snapshot (no stale replay)", snapshot)
	}
	if snapshot.GetFromSeq() != 0 || snapshot.GetToSeq() != 0 || len(snapshot.GetEvents()) != 0 {
		t.Fatalf("reload-failure snapshot = from %d to %d events %d, want empty pending window",
			snapshot.GetFromSeq(), snapshot.GetToSeq(), len(snapshot.GetEvents()))
	}
	assertNoV2Frame(t, client)
	needs, err := store.SessionWindowNeedsRepair(ctx, sessionID)
	if err != nil || !needs {
		t.Fatalf("SessionWindowNeedsRepair after reload failure = %v, %v; want true", needs, err)
	}
	if !server.isPriming(sessionID) {
		t.Fatal("reload failure did not keep the priming gate closed")
	}
	if backfill := nextConnectorFrame(t, host).GetBackfill(); backfill == nil || !backfill.GetMaterialization() {
		t.Fatalf("reload-failure backfill = %+v, want materialization", backfill)
	}
	finalEvents := ev2TurnEvents(1, 1_700_000_000_000, true)
	finalBatch := &waystationv2.EventBatch{
		SessionId: sessionID, Events: finalEvents, Materialization: true, AtNativeStart: true, Final: true,
	}
	server.handleConnectorEventsV2(ctx, host, &waystationv2.ConnectorFrame{BatchId: "reload-final",
		Body: &waystationv2.ConnectorFrame_Events{Events: finalBatch}}, finalBatch)
	finalSnapshot := nextServerFrame(t, client).GetSnapshot()
	if finalSnapshot == nil || finalSnapshot.GetPending() || len(finalSnapshot.GetEvents()) != len(finalEvents) {
		t.Fatalf("reload-failure Final snapshot = %+v, want non-pending completed window", finalSnapshot)
	}
	if server.isPriming(sessionID) {
		t.Fatal("successful Final materialization did not open the priming gate")
	}
	needs, err = store.SessionWindowNeedsRepair(ctx, sessionID)
	if err != nil || needs {
		t.Fatalf("SessionWindowNeedsRepair after successful Final materialization = %v, %v; want false", needs, err)
	}
}

// TestResumeSubscribedSessionsFailedEnqueueClearsPending covers the reconnect
// resume path when the materialization request cannot be queued: the active
// subscriber must get a non-pending snapshot rather than waiting forever.
func TestResumeSubscribedSessionsFailedEnqueueClearsPending(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	server := newV2TestServer(t, store)
	host := reviewConnector(server, hostID, userID, hostID, "history.relay.v1")
	host.send = make(chan []byte) // full: resume materialization request fails
	client := reviewSubscriber(t, store, server, userID)
	reviewSubscription(t, server, client, sessionID)

	server.resumeSubscribedSessions(ctx, hostID)
	snapshot := nextV2Frame(t, client).GetSnapshot()
	if snapshot == nil || snapshot.GetPending() {
		t.Fatalf("resume failed-enqueue snapshot = %+v, want non-pending snapshot", snapshot)
	}
	if server.isPriming(sessionID) {
		t.Fatal("resume failed enqueue leaked the priming gate")
	}
}

// TestPrimingWatchdogForceOpensBehindStuckSessionLock reproduces the watchdog
// wedge: a stuck materialization chunk holds the session write lock longer than
// the watchdog, so flushPriming must remove the gate immediately without DB
// I/O, persist the repair mark asynchronously, and never publish an unlocked
// stale fallback snapshot.
func TestPrimingWatchdogForceOpensBehindStuckSessionLock(t *testing.T) {
	store, userID, _, sessionID := ev2TestFixture(t)
	server := newV2TestServer(t, store)
	server.primingTimeout = 50 * time.Millisecond
	server.primingIdle = 50 * time.Millisecond
	client := reviewSubscriber(t, store, server, userID)
	reviewSubscription(t, server, client, sessionID)

	unlock := store.LockSessionWrite(sessionID)
	defer unlock()
	server.beginPriming(sessionID)
	server.beginPrimingChunk(sessionID) // simulate a stuck in-flight chunk ingest

	deadline := time.Now().Add(2 * time.Second)
	for server.isPriming(sessionID) {
		if time.Now().After(deadline) {
			t.Fatal("watchdog did not remove the priming gate while the session lock was stuck")
		}
		time.Sleep(10 * time.Millisecond)
	}
	needs := false
	deadline = time.Now().Add(2 * time.Second)
	for !needs {
		var err error
		needs, err = store.SessionWindowNeedsRepair(context.Background(), sessionID)
		if err != nil {
			t.Fatal(err)
		}
		if needs {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("watchdog did not asynchronously mark the window for repair")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Watchdog recovery must not publish an unlocked stale snapshot.
	select {
	case <-client.send:
		t.Fatal("watchdog recovery published a stale fallback snapshot")
	case <-time.After(150 * time.Millisecond):
	}
}

// TestPrimingWatchdogOpensGateBeforeCoverageRepairMark holds a row lock on
// session_event_coverage so the repair UPDATE blocks. The gate must still open
// immediately (no synchronous DB I/O before removal), and the repair mark must
// retry and persist after the coverage lock is released.
func TestPrimingWatchdogOpensGateBeforeCoverageRepairMark(t *testing.T) {
	store, userID, _, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	if _, err := store.pool.Exec(ctx, `INSERT INTO session_event_coverage(session_id) VALUES($1)
		ON CONFLICT (session_id) DO NOTHING`, sessionID); err != nil {
		t.Fatal(err)
	}
	tx, err := store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()
	var lockedID string
	if err := tx.QueryRow(ctx, `SELECT session_id FROM session_event_coverage
		WHERE session_id=$1 FOR UPDATE`, sessionID).Scan(&lockedID); err != nil {
		t.Fatal(err)
	}

	server := newV2TestServer(t, store)
	server.primingTimeout = 50 * time.Millisecond
	server.primingIdle = 50 * time.Millisecond
	server.watchdogRepairAttemptTimeout = 50 * time.Millisecond
	server.watchdogRepairRetryDelays = []time.Duration{150 * time.Millisecond}
	client := reviewSubscriber(t, store, server, userID)
	reviewSubscription(t, server, client, sessionID)
	unlockSession := store.LockSessionWrite(sessionID)
	defer unlockSession()
	server.beginPriming(sessionID)
	server.beginPrimingChunk(sessionID)

	deadline := time.Now().Add(2 * time.Second)
	for server.isPriming(sessionID) {
		if time.Now().After(deadline) {
			t.Fatal("watchdog gate removal blocked behind a locked coverage row")
		}
		time.Sleep(10 * time.Millisecond)
	}
	needs, err := store.SessionWindowNeedsRepair(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if needs {
		t.Fatal("repair mark completed while the coverage row was still locked")
	}
	// Let the first bounded attempt time out behind the row lock; the async
	// worker must retry after the lock is released.
	time.Sleep(120 * time.Millisecond)

	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	committed = true
	deadline = time.Now().Add(2 * time.Second)
	for {
		needs, err = store.SessionWindowNeedsRepair(ctx, sessionID)
		if err != nil {
			t.Fatal(err)
		}
		if needs {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("repair mark did not complete after releasing coverage row lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case <-client.send:
		t.Fatal("watchdog recovery published a stale fallback snapshot")
	case <-time.After(150 * time.Millisecond):
	}
}

// TestWatchdogOldStreamDefersRepairUntilFinal reproduces the watchdog mid-stream
// edge: chunk1 triggers the watchdog, but repair/reset and the new gate must
// wait until the old stream's Final. Old chunks and Final must not start or
// close a new repair gate, and only the fresh repair materialization may notify.
func TestWatchdogOldStreamDefersRepairUntilFinal(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	server := newV2TestServer(t, store)
	host := reviewConnector(server, hostID, userID, hostID, "history.relay.v1", capabilityMaterializationFinal)
	client := reviewSubscriber(t, store, server, userID)
	server.handleV2Subscribe(ctx, client, &waystationv2.SubscribeFrame{SessionId: sessionID})
	if snapshot := nextServerFrame(t, client).GetSnapshot(); snapshot == nil || !snapshot.GetPending() {
		t.Fatal("cold open did not send a pending snapshot")
	}
	if backfill := nextConnectorFrame(t, host).GetBackfill(); backfill == nil || !backfill.GetMaterialization() {
		t.Fatalf("cold-open backfill = %+v, want initial materialization", backfill)
	}
	// Short enough to exercise the watchdog during chunk1; beginPrimingChunk
	// below resets the existing initial timer with these values.
	server.primingTimeout = 50 * time.Millisecond
	server.primingIdle = 50 * time.Millisecond

	// Block chunk1's ingest while the watchdog fires. The gate must be removed
	// immediately and allow the old stream to drain without starting a repair.
	unlock := store.LockSessionWrite(sessionID)
	locked := true
	defer func() {
		if locked {
			unlock()
		}
	}()
	chunk1 := &waystationv2.EventBatch{
		SessionId: sessionID, Events: ev2TurnEvents(1, 1_700_000_000_000, true),
		Materialization: true, AtNativeStart: true,
	}
	chunk1Done := make(chan struct{})
	go func() {
		server.handleConnectorEventsV2(ctx, host, &waystationv2.ConnectorFrame{BatchId: "old-chunk-1",
			Body: &waystationv2.ConnectorFrame_Events{Events: chunk1}}, chunk1)
		close(chunk1Done)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for !server.hasWatchdogRepairOwed(sessionID) {
		if time.Now().After(deadline) {
			t.Fatal("watchdog did not record a repair obligation for chunk1")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if server.isPriming(sessionID) {
		t.Fatal("watchdog did not remove the old gate while chunk1 was in flight")
	}
	if !server.watchdogOldStreamActive(sessionID) {
		t.Fatal("watchdog did not track the pre-watchdog stream as still open")
	}
	expectNoConnectorBackfill(t, host, 120*time.Millisecond)

	unlock()
	locked = false
	select {
	case <-chunk1Done:
	case <-time.After(2 * time.Second):
		t.Fatal("old chunk1 handler did not return after lock release")
	}
	if server.isPriming(sessionID) {
		t.Fatal("returning old chunk1 started a new repair gate before old stream ended")
	}
	// Restore a roomy timeout for the eventual fresh repair gate; only the
	// original stream needed the short watchdog timeout.
	server.primingTimeout = 5 * time.Second
	expectNoConnectorBackfill(t, host, 150*time.Millisecond)

	// Old non-final chunk2 still belongs to the old stream and must not start a
	// repair gate or request.
	chunk2 := &waystationv2.EventBatch{
		SessionId: sessionID, Events: ev2TurnEvents(2, 1_700_000_000_000, true),
		Materialization: true,
	}
	server.handleConnectorEventsV2(ctx, host, &waystationv2.ConnectorFrame{BatchId: "old-chunk-2",
		Body: &waystationv2.ConnectorFrame_Events{Events: chunk2}}, chunk2)
	if server.isPriming(sessionID) {
		t.Fatal("old chunk2 started a new repair gate before Final")
	}
	if !server.watchdogOldStreamActive(sessionID) {
		t.Fatal("old stream ended before its Final batch")
	}
	expectNoConnectorBackfill(t, host, 150*time.Millisecond)

	// Old Final ends the stream and schedules repair. It must not itself notify
	// a stale window, clear repair state, or close a new gate.
	oldFinal := &waystationv2.EventBatch{
		SessionId: sessionID, Materialization: true, AtNativeStart: true, Final: true,
	}
	server.handleConnectorEventsV2(ctx, host, &waystationv2.ConnectorFrame{BatchId: "old-final",
		Body: &waystationv2.ConnectorFrame_Events{Events: oldFinal}}, oldFinal)
	backfill := waitForConnectorBackfill(t, host, 3*time.Second)
	if backfill == nil || !backfill.GetMaterialization() {
		t.Fatalf("fresh repair backfill = %+v, want materialization", backfill)
	}
	if !server.isPriming(sessionID) {
		t.Fatal("fresh repair gate was not established after old Final completed")
	}
	if server.watchdogOldStreamActive(sessionID) {
		t.Fatal("old stream remained active after old Final")
	}
	if server.hasWatchdogRepairOwed(sessionID) {
		t.Fatal("watchdog repair obligation was not consumed by the reset/rebuild")
	}
	// No snapshot from the old stream or repair setup may reach the client.
	assertNoV2Frame(t, client)

	// The fresh repair materialization now completes the new gate normally.
	fresh := &waystationv2.EventBatch{
		SessionId: sessionID, Events: ev2TurnEvents(1, 1_700_000_000_000, true),
		Materialization: true, AtNativeStart: true, Final: true,
	}
	server.handleConnectorEventsV2(ctx, host, &waystationv2.ConnectorFrame{BatchId: "fresh-final",
		Body: &waystationv2.ConnectorFrame_Events{Events: fresh}}, fresh)
	freshSnapshot := nextServerFrame(t, client).GetSnapshot()
	if freshSnapshot == nil || freshSnapshot.GetPending() || len(freshSnapshot.GetEvents()) != 4 {
		t.Fatalf("fresh repair snapshot = %+v, want 4 non-pending events", freshSnapshot)
	}
	if server.isPriming(sessionID) {
		t.Fatal("fresh repair gate leaked after its Final batch")
	}
}

// TestClearSpeculativeRepairOwnership verifies that only the materialization
// that owns the current repair epoch may clear needs_repair, and never while a
// watchdog repair obligation or later live repair event is pending.
func TestClearSpeculativeRepairOwnership(t *testing.T) {
	store, _, _, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	server := newV2TestServer(t, store)

	if err := store.MarkSessionWindowNeedsRepair(ctx, sessionID); err != nil {
		t.Fatal(err)
	}
	server.captureMaterializationRepairEpoch(sessionID)
	if !server.clearSpeculativeRepairIfOwned(ctx, sessionID) {
		t.Fatal("owned speculative repair mark was not cleared")
	}
	if needs, err := store.SessionWindowNeedsRepair(ctx, sessionID); err != nil || needs {
		t.Fatalf("needs_repair after owned clear = %v, %v; want false", needs, err)
	}

	if err := store.MarkSessionWindowNeedsRepair(ctx, sessionID); err != nil {
		t.Fatal(err)
	}
	server.captureMaterializationRepairEpoch(sessionID)
	epoch := server.beginWatchdogRepair(sessionID, false, 1)
	server.markWatchdogRepairPersisted(sessionID, epoch)
	if server.clearSpeculativeRepairIfOwned(ctx, sessionID) {
		t.Fatal("cleared needs_repair while a watchdog repair obligation was pending")
	}
	if needs, err := store.SessionWindowNeedsRepair(ctx, sessionID); err != nil || !needs {
		t.Fatalf("needs_repair after blocked watchdog clear = %v, %v; want true", needs, err)
	}
	server.consumeWatchdogRepair(sessionID)

	if err := store.MarkSessionWindowNeedsRepair(ctx, sessionID); err != nil {
		t.Fatal(err)
	}
	server.captureMaterializationRepairEpoch(sessionID)
	server.noteRepairEvent(sessionID)
	if server.clearSpeculativeRepairIfOwned(ctx, sessionID) {
		t.Fatal("cleared needs_repair after a concurrent live-ingest repair event")
	}
	if needs, err := store.SessionWindowNeedsRepair(ctx, sessionID); err != nil || !needs {
		t.Fatalf("needs_repair after blocked live repair clear = %v, %v; want true", needs, err)
	}
}

// TestNewMaterializationRequestExtendsPrimingTimeout covers markPrimingMaterialization:
// a materialization request accepted on an existing gate near its deadline must
// bump the timer generation and arm a fresh initial timeout.
func TestNewMaterializationRequestExtendsPrimingTimeout(t *testing.T) {
	store, _, _, sessionID := ev2TestFixture(t)
	server := newV2TestServer(t, store)
	server.primingTimeout = time.Second
	server.beginPriming(sessionID)
	time.Sleep(600 * time.Millisecond)
	server.markPrimingMaterialization(sessionID)
	time.Sleep(600 * time.Millisecond)
	if !server.isPriming(sessionID) {
		t.Fatal("new materialization request did not extend the priming timeout")
	}
	deadline := time.Now().Add(2 * time.Second)
	for server.isPriming(sessionID) {
		if time.Now().After(deadline) {
			t.Fatal("extended priming timeout did not eventually open the gate")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestReconnectConnectorRuntimeOverwritesServerDowngrade covers runtime clock
// skew on reconnect: a live connector runtime frame whose timestamp is behind
// the server clock must replace a server-authored disconnect downgrade.
func TestReconnectConnectorRuntimeOverwritesServerDowngrade(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	server := newV2TestServer(t, store)
	running := &waystationv2.RuntimeStatusFrame{
		SessionId: sessionID, TurnId: "turn-1", State: stateRunning,
		UpdatedAtUnixMs: time.Now().UTC().UnixMilli(), Source: "connector",
	}
	if err := store.UpsertSessionRuntime(ctx, running); err != nil {
		t.Fatal(err)
	}
	server.setRuntimeStatus(running)
	server.downgradeHostRuntime(hostID)
	stored, err := store.SessionRuntimeState(ctx, sessionID)
	if err != nil || stored.GetState() != stateInterrupted || stored.GetSource() != "server" {
		t.Fatalf("runtime after disconnect downgrade = %+v, %v; want interrupted/server", stored, err)
	}

	connector := reviewConnector(server, hostID, userID, hostID)
	past := time.Now().UTC().Add(-10 * time.Second)
	pastRuntime := &waystationv2.RuntimeStatusFrame{
		SessionId: sessionID, TurnId: "turn-1", State: stateRunning,
		UpdatedAtUnixMs: past.UnixMilli(), Source: "connector",
	}
	server.handleConnectorRuntimeV2(ctx, connector, &waystationv2.ConnectorFrame{}, pastRuntime)
	stored, err = store.SessionRuntimeState(ctx, sessionID)
	if err != nil || stored.GetState() != stateRunning {
		t.Fatalf("runtime after past-skewed reconnect = %+v, %v; want running", stored, err)
	}
	if stored.GetSource() != "connector" {
		t.Fatalf("reconnect runtime source = %q, want connector", stored.GetSource())
	}
	if memory := server.runtimeStatus(sessionID); memory == nil || memory.GetState() != stateRunning {
		t.Fatalf("in-memory runtime after reconnect = %+v, want running", memory)
	}
}
