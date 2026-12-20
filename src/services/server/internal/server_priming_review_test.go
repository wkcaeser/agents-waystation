package internal

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func reviewSubscriber(t *testing.T, store *Store, server *Server, userID string) *clientConnV2 {
	t.Helper()
	viewer, err := store.UpsertViewerDevice(context.Background(), userID, uuid.NewString(), "Review Viewer", "web")
	if err != nil {
		t.Fatal(err)
	}
	client := newClientConnV2(nil, userID, viewer.ID)
	server.hubV2.AddClient(client)
	return client
}

func reviewSubscription(t *testing.T, server *Server, client *clientConnV2, sessionID string) {
	t.Helper()
	subscription := server.hubV2.Subscribe(client, sessionID)
	if !subscription.finish(0) {
		t.Fatal("could not activate review subscription")
	}
}

func reviewConnector(server *Server, hostID, userID, deviceID string, capabilities ...string) *connectorConnV2 {
	host := newConnectorConnV2(nil, hostID, userID, deviceID)
	host.setCapabilities(capabilities)
	server.hubV2.AddConnector(host)
	return host
}

// TestResumeSubscribedSessionsReconcilesHealthyWindow covers the connector
// reconnect path for an already-subscribed healthy session: the server asks the
// connector to reconcile the tail so live publishing resumes, and propagates
// enqueue failures instead of claiming success.
func TestResumeSubscribedSessionsReconcilesHealthyWindow(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(1, 1_700_000_000_000, true), true)
	server := newV2TestServer(t, store)
	host := reviewConnector(server, hostID, userID, hostID, "history.relay.v1")
	client := reviewSubscriber(t, store, server, userID)
	reviewSubscription(t, server, client, sessionID)

	server.resumeSubscribedSessions(ctx, hostID)
	frame := nextConnectorFrame(t, host)
	backfill := frame.GetBackfill()
	if backfill == nil || backfill.GetMaterialization() || backfill.GetTargetTurns() != sessionWindowDefaultTurns {
		t.Fatalf("resume backfill = %+v, want a tail reconcile request", backfill)
	}

	host.send = make(chan []byte)
	if server.requestV2TailReconcile(ctx, sessionID, hostID) {
		t.Fatal("tail reconcile reported success when the connector enqueue failed")
	}
}

// TestResumeSubscribedSessionsMaterializesEmptyWindow covers a pending/empty
// already-subscribed session after connector reconnect: the server re-arms the
// priming gate and requests materialization rather than leaving the subscriber
// with the empty pending snapshot.
func TestResumeSubscribedSessionsMaterializesEmptyWindow(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	server := newV2TestServer(t, store)
	host := reviewConnector(server, hostID, userID, hostID, "history.relay.v1")
	client := reviewSubscriber(t, store, server, userID)
	reviewSubscription(t, server, client, sessionID)

	server.resumeSubscribedSessions(ctx, hostID)
	frame := nextConnectorFrame(t, host)
	backfill := frame.GetBackfill()
	if backfill == nil || !backfill.GetMaterialization() || backfill.GetTargetTurns() != sessionWindowDefaultTurns {
		t.Fatalf("empty resume backfill = %+v, want a materialization request", backfill)
	}
	if !server.isPriming(sessionID) {
		t.Fatal("resume did not arm the priming gate for an empty subscribed window")
	}
	_ = server.endPriming(sessionID)
}

// TestPrimingClaimReleaseDoesNotEndOtherSubscriberGate covers shared priming:
// one subscriber failing/releasing must not open another subscriber's gate or
// broadcast a partial snapshot, while the last failed claim may publish a
// non-pending snapshot.
func TestPrimingClaimReleaseDoesNotEndOtherSubscriberGate(t *testing.T) {
	store, userID, _, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	server := newV2TestServer(t, store)
	server.primingTimeout = time.Hour
	client := reviewSubscriber(t, store, server, userID)
	reviewSubscription(t, server, client, sessionID)

	claimA := server.beginPriming(sessionID)
	claimB := server.beginPriming(sessionID)
	if claimA == nil || claimB == nil || !server.isPriming(sessionID) {
		t.Fatal("priming claims were not created")
	}
	server.resolveFailedPriming(ctx, sessionID, claimB)
	if !server.isPriming(sessionID) {
		t.Fatal("releasing one subscriber's claim ended another subscriber's priming gate")
	}
	select {
	case <-client.send:
		t.Fatal("non-last failed claim broadcast a partial snapshot")
	case <-time.After(150 * time.Millisecond):
	}

	server.markPrimingMaterialization(sessionID)
	if dropped := server.releasePriming(claimA); dropped {
		t.Fatal("releasing the last subscriber opened a gate with materialization in flight")
	}
	if !server.isPriming(sessionID) {
		t.Fatal("materialization gate opened after all subscribers released")
	}
	_ = server.endPriming(sessionID)
	if server.isPriming(sessionID) {
		t.Fatal("final materialization did not open the gate")
	}

	lastClaim := server.beginPriming(sessionID)
	server.resolveFailedPriming(ctx, sessionID, lastClaim)
	if server.isPriming(sessionID) {
		t.Fatal("last failed claim did not open the gate")
	}
	frame := nextV2Frame(t, client)
	snapshot := frame.GetSnapshot()
	if snapshot == nil || snapshot.GetPending() {
		t.Fatalf("last failed claim frame = %+v, want a non-pending snapshot", frame)
	}
}

// TestLegacyMaterializationCompletesOnIdle covers pre-eeabe02 connectors that
// omit EventBatch.Final on materialization chunks: after the last chunk
// quiesces, the server publishes the completed window and opens the gate.
func TestLegacyMaterializationCompletesOnIdle(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	server := newV2TestServer(t, store)
	server.primingTimeout = time.Hour
	server.primingIdle = 250 * time.Millisecond
	host := reviewConnector(server, hostID, userID, hostID, "history.relay.v1")
	client := reviewSubscriber(t, store, server, userID)

	server.handleV2Subscribe(ctx, client, &waystationv2.SubscribeFrame{SessionId: sessionID})
	if snapshot := nextServerFrame(t, client).GetSnapshot(); snapshot == nil || !snapshot.GetPending() {
		t.Fatal("cold open did not send a pending snapshot")
	}
	if backfill := nextConnectorFrame(t, host).GetBackfill(); backfill == nil || !backfill.GetMaterialization() {
		t.Fatalf("cold open backfill = %+v, want materialization", backfill)
	}

	events := ev2TurnEvents(1, 1_700_000_000_000, true)
	batch := &waystationv2.EventBatch{
		SessionId: sessionID, Events: events, Materialization: true, AtNativeStart: true,
	}
	server.handleConnectorEventsV2(ctx, host, &waystationv2.ConnectorFrame{BatchId: "legacy-chunk",
		Body: &waystationv2.ConnectorFrame_Events{Events: batch}}, batch)
	if !server.isPriming(sessionID) {
		t.Fatal("legacy chunk without Final opened the priming gate immediately")
	}

	snapshot := nextServerFrame(t, client).GetSnapshot()
	if snapshot == nil || snapshot.GetPending() || len(snapshot.GetEvents()) != len(events) {
		t.Fatalf("legacy materialization snapshot = %+v, want %d non-pending events", snapshot, len(events))
	}
	if server.isPriming(sessionID) {
		t.Fatal("priming gate leaked after legacy idle completion")
	}
}

// TestSlowMaterializationChunksExtendPrimingTimeout sends a non-final chunk,
// waits past the original absolute timeout, and verifies activity kept the gate
// closed. A final empty marker (the updated ACP connector's completion shape)
// then publishes the window and opens the gate.
func TestSlowMaterializationChunksExtendPrimingTimeout(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	server := newV2TestServer(t, store)
	server.primingTimeout = time.Second
	server.primingIdle = 2 * time.Second
	host := reviewConnector(server, hostID, userID, hostID, "history.relay.v1")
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
	server.handleConnectorEventsV2(ctx, host, &waystationv2.ConnectorFrame{BatchId: "chunk-1",
		Body: &waystationv2.ConnectorFrame_Events{Events: chunk}}, chunk)
	time.Sleep(1200 * time.Millisecond)
	if !server.isPriming(sessionID) {
		t.Fatal("absolute priming timeout opened the gate while materialization chunks were still active")
	}

	marker := &waystationv2.EventBatch{
		SessionId: sessionID, Materialization: true, AtNativeStart: true, Final: true,
	}
	server.handleConnectorEventsV2(ctx, host, &waystationv2.ConnectorFrame{BatchId: "chunk-final",
		Body: &waystationv2.ConnectorFrame_Events{Events: marker}}, marker)
	if server.isPriming(sessionID) {
		t.Fatal("final empty materialization marker did not open the gate")
	}
	snapshot := nextServerFrame(t, client).GetSnapshot()
	if snapshot == nil || snapshot.GetPending() || len(snapshot.GetEvents()) != 4 {
		t.Fatalf("final empty marker snapshot = %+v, want the 4 chunk events", snapshot)
	}
}

// TestNoRelayBackfillClearsPendingSnapshot covers pre-relay connectors: the
// full-backfill fallback must publish a non-pending snapshot so the client's
// history loader does not stay stuck.
func TestNoRelayBackfillClearsPendingSnapshot(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	server := newV2TestServer(t, store)
	host := reviewConnector(server, hostID, userID, hostID)
	client := reviewSubscriber(t, store, server, userID)

	server.handleV2Subscribe(ctx, client, &waystationv2.SubscribeFrame{SessionId: sessionID})
	if snapshot := nextServerFrame(t, client).GetSnapshot(); snapshot == nil || !snapshot.GetPending() {
		t.Fatal("cold open did not send a pending snapshot")
	}
	backfill := nextConnectorFrame(t, host).GetBackfill()
	if backfill == nil || !backfill.GetFull() || backfill.GetMaterialization() {
		t.Fatalf("no-relay fallback backfill = %+v, want full backfill", backfill)
	}
	snapshot := nextServerFrame(t, client).GetSnapshot()
	if snapshot == nil || snapshot.GetPending() {
		t.Fatalf("no-relay fallback snapshot = %+v, want non-pending window", snapshot)
	}
	if server.isPriming(sessionID) {
		t.Fatal("no-relay fallback leaked the priming gate")
	}
}
