package internal

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func testEventsForSeq(seqs ...int64) []*waystationv2.ConversationEvent {
	events := make([]*waystationv2.ConversationEvent, 0, len(seqs))
	for _, seq := range seqs {
		events = append(events, &waystationv2.ConversationEvent{
			EventId: fmt.Sprintf("ev-%d", seq), Seq: seq, TsUnixMs: 1_700_000_000_000 + seq,
			Type: eventRuntimeState,
			Body: &waystationv2.EventBody{Event: &waystationv2.EventBody_RuntimeState{RuntimeState: &waystationv2.RuntimeState{State: stateIdle}}},
		})
	}
	return events
}

func drainV2EventSeqs(t *testing.T, c *clientConnV2, want int) []int64 {
	t.Helper()
	var seqs []int64
	deadline := time.After(3 * time.Second)
	for len(seqs) < want {
		select {
		case encoded := <-c.send:
			var frame waystationv2.ServerFrame
			if err := proto.Unmarshal(encoded, &frame); err != nil {
				t.Fatal(err)
			}
			if events := frame.GetEvents(); events != nil {
				for _, event := range events.GetEvents() {
					seqs = append(seqs, event.GetSeq())
				}
			}
		case <-deadline:
			t.Fatalf("timed out collecting events: got %v, want %d", seqs, want)
		}
	}
	return seqs
}

// TestV2HubSlowPendingSubscriberDoesNotBlockOthers pins the new handshake:
// broadcasts only append to the bounded pending buffer of an inactive
// subscription, so a stalled snapshot send never blocks ingest or other
// subscribers.
func TestV2HubSlowPendingSubscriberDoesNotBlockOthers(t *testing.T) {
	hub := newV2Hub()
	slow := newClientConnV2(nil, "user-1", "slow")
	slow.send = make(chan []byte, 1)
	slow.send <- []byte("stalled-writer")
	fast := newClientConnV2(nil, "user-1", "fast")
	fast.send = make(chan []byte, 1024)
	hub.AddClient(slow)
	hub.AddClient(fast)

	slowSub := hub.Subscribe(slow, "session-1") // inactive, initial snapshot/replay in flight
	fastSub := hub.Subscribe(fast, "session-1")
	if !fastSub.finish(0) {
		t.Fatal("fast subscription did not activate")
	}
	start := time.Now()
	done := make(chan struct{})
	go func() {
		for i := 0; i < 50; i++ {
			hub.BroadcastSessionEvents("session-1", testEventsForSeq(int64(i+1)))
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("broadcast blocked behind a pending slow subscriber")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("broadcast took %v; pending buffering must not backpressure ingest", elapsed)
	}
	if len(fast.send) != 50 {
		t.Fatalf("active subscriber received %d/50 frames", len(fast.send))
	}
	// Finishing the slow subscription flushes into its full socket queue; the
	// slow consumer is closed (resync) without blocking the caller.
	finished := make(chan struct{}, 1)
	go func() {
		slowSub.finish(0)
		finished <- struct{}{}
	}()
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("finish blocked flushing a full slow subscriber")
	}
	select {
	case <-slow.done:
	case <-time.After(time.Second):
		t.Fatal("slow subscriber was not closed when its full queue rejected the flush")
	}
}

// TestV2SubscriptionDetectsOverflowAndForcesResync verifies the bounded pending
// buffer closes the connection instead of silently dropping frames.
func TestV2SubscriptionDetectsOverflowAndForcesResync(t *testing.T) {
	hub := newV2Hub()
	slow := newClientConnV2(nil, "user-1", "slow")
	slow.send = make(chan []byte, 1024)
	fast := newClientConnV2(nil, "user-1", "fast")
	fast.send = make(chan []byte, 2048)
	hub.AddClient(slow)
	hub.AddClient(fast)
	slowSub := hub.Subscribe(slow, "session-1")
	fastSub := hub.Subscribe(fast, "session-1")
	if !fastSub.finish(0) {
		t.Fatal("fast subscription did not activate")
	}
	frame := &waystationv2.ServerFrame{Body: &waystationv2.ServerFrame_Runtime{Runtime: &waystationv2.RuntimeStatusFrame{
		SessionId: "session-1", State: stateIdle, UpdatedAtUnixMs: 1,
	}}}
	start := time.Now()
	for i := 0; i < v2SubPendingMaxFrames+5; i++ {
		hub.BroadcastSessionFrame("session-1", frame)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("overflow broadcasts took %v", elapsed)
	}
	select {
	case <-slow.done:
	case <-time.After(time.Second):
		t.Fatal("overflowed pending subscriber was not closed for resync")
	}
	if slowSub.finish(0) {
		t.Fatal("an overflowed subscription must not activate")
	}
	select {
	case <-fast.done:
		t.Fatal("overflow closed an unrelated subscriber")
	default:
	}
	if len(fast.send) != v2SubPendingMaxFrames+5 {
		t.Fatalf("fast subscriber got %d frames, want %d", len(fast.send), v2SubPendingMaxFrames+5)
	}
}

// TestV2SubscriptionFlushOrdersBufferedFramesAndDedupes proves the atomic
// activation contract: frames arriving while the snapshot is in flight are
// delivered after it in arrival order, timeline events already covered by the
// snapshot watermark are dropped, and duplicate live seqs are delivered once.
func TestV2SubscriptionFlushOrdersBufferedFramesAndDedupes(t *testing.T) {
	hub := newV2Hub()
	client := newClientConnV2(nil, "user-1", "device-1")
	client.send = make(chan []byte, 64)
	hub.AddClient(client)
	sub := hub.Subscribe(client, "session-1")
	// The handler sends the initial snapshot (covering seq 1..2) while the
	// subscription is still inactive.
	client.enqueue(&waystationv2.ServerFrame{Body: &waystationv2.ServerFrame_Snapshot{Snapshot: &waystationv2.SnapshotFrame{
		SessionId: "session-1", FromSeq: 1, ToSeq: 2,
		Events:   testEventsForSeq(1, 2),
		Coverage: &waystationv2.Coverage{EarliestSeq: 1, LatestSeq: 2},
	}}})
	// Live writes arrive during the snapshot read: some overlap the snapshot,
	// some are new, and a runtime frame is interleaved.
	hub.BroadcastSessionEvents("session-1", testEventsForSeq(1, 2, 3))
	hub.BroadcastSessionFrame("session-1", &waystationv2.ServerFrame{Body: &waystationv2.ServerFrame_Runtime{Runtime: &waystationv2.RuntimeStatusFrame{
		SessionId: "session-1", State: stateRunning, UpdatedAtUnixMs: 1,
	}}})
	hub.BroadcastSessionEvents("session-1", testEventsForSeq(3, 4))
	if !sub.finish(2) {
		t.Fatal("subscription did not activate")
	}

	snapshot := nextV2Frame(t, client).GetSnapshot()
	if snapshot == nil || snapshot.GetToSeq() != 2 {
		t.Fatalf("first frame = %+v, want snapshot to seq 2", snapshot)
	}
	firstEvents := nextV2Frame(t, client).GetEvents()
	if firstEvents == nil || len(firstEvents.GetEvents()) != 1 || firstEvents.GetEvents()[0].GetSeq() != 3 {
		t.Fatalf("first buffered events = %+v, want only seq 3", firstEvents)
	}
	if runtime := nextV2Frame(t, client).GetRuntime(); runtime == nil {
		t.Fatal("buffered runtime frame was not flushed in order")
	}
	secondEvents := nextV2Frame(t, client).GetEvents()
	if secondEvents == nil || len(secondEvents.GetEvents()) != 1 || secondEvents.GetEvents()[0].GetSeq() != 4 {
		t.Fatalf("second buffered events = %+v, want only seq 4", secondEvents)
	}
	assertNoV2Frame(t, client)
}

func TestV2SubscriptionKeepsNewerInitialSnapshot(t *testing.T) {
	const sessionID = "session-1"
	snapshotFrame := func(to, head int64, pending bool, events ...int64) *waystationv2.ServerFrame {
		from := int64(0)
		if len(events) > 0 {
			from = events[0]
		}
		return &waystationv2.ServerFrame{Body: &waystationv2.ServerFrame_Snapshot{Snapshot: &waystationv2.SnapshotFrame{
			SessionId: sessionID, FromSeq: from, ToSeq: to, Events: testEventsForSeq(events...),
			Coverage: &waystationv2.Coverage{LatestSeq: head}, Pending: pending,
		}}}
	}
	t.Run("older refresh cannot replace initial window", func(t *testing.T) {
		hub := newV2Hub()
		client := newClientConnV2(nil, "user-1", "device-1")
		hub.AddClient(client)
		sub := hub.Subscribe(client, sessionID)

		// The refresh and seq 2 arrive before the subscribe handler reads its
		// window. Both are buffered, but its initial window already has seq 2.
		hub.BroadcastSessionFrame(sessionID, snapshotFrame(1, 1, false, 1))
		hub.BroadcastSessionEvents(sessionID, testEventsForSeq(2))
		client.enqueue(snapshotFrame(2, 2, false, 1, 2))
		if !sub.finish(2) {
			t.Fatal("subscription did not activate")
		}
		if snapshot := nextV2Frame(t, client).GetSnapshot(); snapshot.GetToSeq() != 2 {
			t.Fatalf("first frame snapshot ends at %d, want 2", snapshot.GetToSeq())
		}
		select {
		case encoded := <-client.send:
			var frame waystationv2.ServerFrame
			if err := proto.Unmarshal(encoded, &frame); err != nil {
				t.Fatal(err)
			}
			t.Fatalf("flush sent an older snapshot or duplicate event: %v", &frame)
		default:
		}
	})
	t.Run("same head can finish an empty materialization", func(t *testing.T) {
		hub := newV2Hub()
		client := newClientConnV2(nil, "user-1", "device-1")
		hub.AddClient(client)
		sub := hub.Subscribe(client, sessionID)

		// A reset preserves the coverage head despite clearing the window.
		// Final materialization may find no events but still clears pending.
		client.enqueue(snapshotFrame(0, 2, true))
		hub.BroadcastSessionFrame(sessionID, snapshotFrame(0, 2, false))
		if !sub.finish(2) {
			t.Fatal("subscription did not activate")
		}
		if snapshot := nextV2Frame(t, client).GetSnapshot(); !snapshot.GetPending() {
			t.Fatal("first frame did not announce pending materialization")
		}
		if snapshot := nextV2Frame(t, client).GetSnapshot(); snapshot == nil || snapshot.GetPending() || snapshot.GetCoverage().GetLatestSeq() != 2 {
			t.Fatalf("same-head refresh did not clear pending: %v", snapshot)
		}
	})
}

// TestV2HubBroadcastRespectsByteBudget verifies large events are split into
// frames bounded by both the event count and the configured byte budget.
func TestV2HubBroadcastRespectsByteBudget(t *testing.T) {
	budget := 4 * 1024
	hub := newV2Hub()
	hub.frameByteBudget = budget
	client := newClientConnV2(nil, "user-1", "device-1")
	client.send = make(chan []byte, 256)
	hub.AddClient(client)
	sub := hub.Subscribe(client, "session-1")
	if !sub.finish(0) {
		t.Fatal("subscription did not activate")
	}
	events := make([]*waystationv2.ConversationEvent, 0, 40)
	for i := 0; i < 40; i++ {
		event := ev2AssistantMessage(fmt.Sprintf("ev-big-%d", i), "turn-1", fmt.Sprintf("msg-%d", i), strings.Repeat("x", 300), 1_700_000_000_000+int64(i))
		event.Seq = int64(i + 1)
		events = append(events, event)
	}
	hub.BroadcastSessionEvents("session-1", events)
	var got int64
	frames := 0
	for len(client.send) > 0 {
		frame := nextV2Frame(t, client)
		eventsFrame := frame.GetEvents()
		if eventsFrame == nil {
			t.Fatalf("unexpected frame %+v", frame)
		}
		frames++
		if size := proto.Size(frame); size > budget+256 {
			t.Fatalf("event frame size %d exceeds byte budget %d", size, budget)
		}
		for _, event := range eventsFrame.GetEvents() {
			if event.GetSeq() != got+1 {
				t.Fatalf("event seq = %d, want %d", event.GetSeq(), got+1)
			}
			got = event.GetSeq()
		}
	}
	if got != 40 || frames < 2 {
		t.Fatalf("delivered %d events in %d frames, want 40 events split across >=2 frames", got, frames)
	}
}

// TestV2HubBroadcastChunksByCount keeps the existing count-based chunking
// contract when the byte budget is large.
func TestV2HubBroadcastChunksByCount(t *testing.T) {
	hub := newV2Hub()
	hub.frameByteBudget = 10 << 20
	client := newClientConnV2(nil, "user-1", "device-1")
	client.send = make(chan []byte, 64)
	hub.AddClient(client)
	sub := hub.Subscribe(client, "session-1")
	if !sub.finish(0) {
		t.Fatal("subscription did not activate")
	}
	events := make([]*waystationv2.ConversationEvent, 0, sessionEventChunk*2+10)
	for i := 0; i < sessionEventChunk*2+10; i++ {
		event := ev2RuntimeState(fmt.Sprintf("ev-count-%d", i), "turn-1", stateIdle, 1_700_000_000_000+int64(i))
		event.Seq = int64(i + 1)
		events = append(events, event)
	}
	hub.BroadcastSessionEvents("session-1", events)
	counts := []int{}
	for len(client.send) > 0 {
		frame := nextV2Frame(t, client)
		counts = append(counts, len(frame.GetEvents().GetEvents()))
	}
	if len(counts) != 3 || counts[0] != sessionEventChunk || counts[1] != sessionEventChunk || counts[2] != 10 {
		t.Fatalf("frame counts = %v, want [200 200 10]", counts)
	}
}

// TestV2SubscribeReplayConcurrentIngestExactlyOnce races live ingest against a
// cursor replay through the real hub/handler path. Every event after the cursor
// must arrive exactly once in strictly increasing seq order.
func TestV2SubscribeReplayConcurrentIngestExactlyOnce(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	viewer, err := store.UpsertViewerDevice(ctx, userID, fmt.Sprintf("viewer-%d", time.Now().UnixNano()), "Viewer", "web")
	if err != nil {
		t.Fatal(err)
	}
	server := newV2TestServer(t, store)
	connector := newConnectorConnV2(nil, hostID, userID, hostID)
	server.hubV2.AddConnector(connector)
	ts := int64(1_700_000_000_000)
	ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(1, ts, true), false)

	client := newClientConnV2(nil, userID, viewer.ID)
	client.send = make(chan []byte, 4096)
	server.hubV2.AddClient(client)

	ingestDone := make(chan struct{})
	go func() {
		defer close(ingestDone)
		for turn := 2; turn <= 6; turn++ {
			batch := &waystationv2.EventBatch{SessionId: sessionID, Events: ev2TurnEvents(turn, ts, true), Final: true}
			server.handleConnectorEventsV2(ctx, connector, &waystationv2.ConnectorFrame{
				BatchId: fmt.Sprintf("live-%d", turn),
				Body:    &waystationv2.ConnectorFrame_Events{Events: batch},
			}, batch)
			time.Sleep(2 * time.Millisecond)
		}
	}()

	server.handleV2Subscribe(ctx, client, &waystationv2.SubscribeFrame{SessionId: sessionID, AfterSeq: 4})
	<-ingestDone
	finalSeq := int64(4 + 5*4)
	deadline := time.Now().Add(3 * time.Second)
	for {
		coverage, err := store.SessionCoverageFor(ctx, sessionID)
		if err == nil && coverage.LatestSeq >= finalSeq {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("ingest did not reach seq %d (coverage=%+v err=%v)", finalSeq, coverage, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	seqs := drainV2EventSeqs(t, client, int(finalSeq-4))
	want := int64(5)
	for index, seq := range seqs {
		if seq != want+int64(index) {
			t.Fatalf("event seq[%d] = %d, want %d (seqs=%v)", index, seq, want+int64(index), seqs)
		}
	}
	if seqs[0] != 5 || seqs[len(seqs)-1] != finalSeq {
		t.Fatalf("delivered range = [%d,%d], want [5,%d]", seqs[0], seqs[len(seqs)-1], finalSeq)
	}
}

// TestV2SlowSubscribeDoesNotBlockIngest uses the real handler: a slow client
// whose socket queue is full blocks inside snapshot delivery, yet ingest of a
// live batch is acked and broadcast to a fast subscriber promptly.
func TestV2SlowSubscribeDoesNotBlockIngest(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	viewer, err := store.UpsertViewerDevice(ctx, userID, fmt.Sprintf("viewer-%d", time.Now().UnixNano()), "Viewer", "web")
	if err != nil {
		t.Fatal(err)
	}
	server := newV2TestServer(t, store)
	connector := newConnectorConnV2(nil, hostID, userID, hostID)
	connector.send = make(chan []byte, 64)
	server.hubV2.AddConnector(connector)
	ts := int64(1_700_000_000_000)
	ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(1, ts, true), false)

	fast := newClientConnV2(nil, userID, viewer.ID)
	fast.send = make(chan []byte, 1024)
	server.hubV2.AddClient(fast)
	server.handleV2Subscribe(ctx, fast, &waystationv2.SubscribeFrame{SessionId: sessionID, AfterSeq: 0})
	if snapshot := nextV2Frame(t, fast).GetSnapshot(); snapshot == nil {
		t.Fatal("fast subscribe did not return snapshot")
	}

	slow := newClientConnV2(nil, userID, viewer.ID)
	slow.send = make(chan []byte, 1)
	slow.send <- []byte("stalled-socket")
	server.hubV2.AddClient(slow)
	slowCtx, stopSlow := context.WithCancel(ctx)
	slowDone := make(chan struct{})
	go func() {
		defer close(slowDone)
		server.handleV2Subscribe(slowCtx, slow, &waystationv2.SubscribeFrame{SessionId: sessionID, AfterSeq: 0})
	}()
	deadline := time.Now().Add(2 * time.Second)
	for len(server.hubV2.sessionSubscribers(sessionID)) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("slow subscription was not registered")
		}
		time.Sleep(5 * time.Millisecond)
	}

	start := time.Now()
	live := &waystationv2.EventBatch{SessionId: sessionID, Events: ev2TurnEvents(2, ts, true), Final: true}
	server.handleConnectorEventsV2(ctx, connector, &waystationv2.ConnectorFrame{
		BatchId: "live-slow-test", Body: &waystationv2.ConnectorFrame_Events{Events: live},
	}, live)
	// The worker acks only after committing and broadcasting; if broadcast
	// waited on the slow subscription's lock this blocks until the subscribe
	// handler unwinds.
	var ack *waystationv2.ConnectorAckFrame
	for ack == nil {
		frame := nextConnectorFrameV2(t, connector)
		if frame.GetAck() != nil {
			ack = frame.GetAck()
		}
	}
	if ack.GetState() != "accepted" || ack.GetHighestSeq() != 8 {
		t.Fatalf("ingest ack = %+v, want accepted highest 8", ack)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("ingest took %v behind slow subscriber", elapsed)
	}
	var fastLive []int64
	for len(fastLive) == 0 {
		frame := nextV2Frame(t, fast)
		if events := frame.GetEvents(); events != nil {
			for _, event := range events.GetEvents() {
				fastLive = append(fastLive, event.GetSeq())
			}
		}
	}
	for index, seq := range fastLive {
		if seq != int64(5+index) {
			t.Fatalf("fast subscriber live seqs = %v", fastLive)
		}
	}
	stopSlow()
	select {
	case <-slowDone:
	case <-time.After(2 * time.Second):
		t.Fatal("slow subscribe handler did not unwind after cancel")
	}
}

// TestAppendServerStateEventOrdersConcurrentWrites races server-authored state
// events against connector-style ingest. Holding the per-session ordering lock
// across commit and broadcast keeps every subscriber's stream strictly ordered
// and complete.
func TestAppendServerStateEventOrdersConcurrentWrites(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	server := newV2TestServer(t, store)
	viewer, err := store.UpsertViewerDevice(ctx, userID, fmt.Sprintf("viewer-%d", time.Now().UnixNano()), "Viewer", "web")
	if err != nil {
		t.Fatal(err)
	}
	client := newClientConnV2(nil, userID, viewer.ID)
	client.send = make(chan []byte, 4096)
	server.hubV2.AddClient(client)
	sub := server.hubV2.Subscribe(client, sessionID)
	if !sub.finish(0) {
		t.Fatal("subscription did not activate")
	}

	const ingestWorkers = 8
	const serverEvents = 12
	var wg sync.WaitGroup
	errs := make(chan error, ingestWorkers+serverEvents)
	for worker := 0; worker < ingestWorkers; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			events := []*waystationv2.ConversationEvent{
				ev2RuntimeState(fmt.Sprintf("ingest-%d-a", worker), "turn-a", stateRunning, 1_700_000_000_000+int64(worker*2)),
				ev2RuntimeState(fmt.Sprintf("ingest-%d-b", worker), "turn-a", stateIdle, 1_700_000_000_001+int64(worker*2)),
			}
			unlock := store.LockSessionWrite(sessionID)
			defer unlock()
			result, err := store.IngestSessionEvents(ctx, hostID, sessionID, events, "", false)
			if err != nil {
				errs <- err
				return
			}
			server.hubV2.BroadcastSessionEvents(sessionID, result.Written)
		}(worker)
	}
	for index := 0; index < serverEvents; index++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			event := sessionMetaEvent(sessionID, fmt.Sprintf("cmd-%d", index), "model-b", "high", "auto")
			if server.appendServerStateEvent(ctx, sessionID, event) == nil {
				errs <- fmt.Errorf("appendServerStateEvent %d returned nil", index)
			}
		}(index)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	total := ingestWorkers*2 + serverEvents
	seqs := drainV2EventSeqs(t, client, total)
	for index, seq := range seqs {
		if want := int64(index + 1); seq != want {
			t.Fatalf("broadcast seq[%d] = %d, want %d (seqs=%v)", index, seq, want, seqs)
		}
	}
	assertNoV2Frame(t, client)
}

// TestSessionWriteLockRegistryIsPerSessionAndReclaims verifies the keyed lock
// registry: unrelated sessions never contend and entries disappear after use.
func TestSessionWriteLockRegistryIsPerSessionAndReclaims(t *testing.T) {
	var store Store
	unlockA := store.LockSessionWrite("session-a")
	if store.sessionLocks.size() != 1 {
		t.Fatalf("registry size = %d, want 1", store.sessionLocks.size())
	}
	acquiredB := make(chan func(), 1)
	go func() { acquiredB <- store.LockSessionWrite("session-b") }()
	select {
	case unlockB := <-acquiredB:
		unlockB()
	case <-time.After(time.Second):
		t.Fatal("unrelated session blocked behind session-a")
	}
	acquiredA2 := make(chan func(), 1)
	go func() { acquiredA2 <- store.LockSessionWrite("session-a") }()
	select {
	case <-acquiredA2:
		t.Fatal("same-session lock was not exclusive")
	case <-time.After(50 * time.Millisecond):
	}
	if store.sessionLocks.size() != 1 {
		t.Fatalf("registry size with waiter = %d, want 1 session entry", store.sessionLocks.size())
	}
	store.sessionLocks.mu.Lock()
	refs := store.sessionLocks.entries["session-a"].refs
	store.sessionLocks.mu.Unlock()
	if refs != 2 {
		t.Fatalf("session-a refs = %d, want 2 (holder + waiter)", refs)
	}
	unlockA()
	var unlockA2 func()
	select {
	case unlockA2 = <-acquiredA2:
	case <-time.After(time.Second):
		t.Fatal("waiter did not acquire after release")
	}
	unlockA2()
	if store.sessionLocks.size() != 0 {
		t.Fatalf("registry size after all unlocks = %d, want 0", store.sessionLocks.size())
	}
}

// TestSessionWriteLockRegistryConcurrentMutualExclusion is intended for -race:
// each session's critical section mutates state without other synchronization.
func TestSessionWriteLockRegistryConcurrentMutualExclusion(t *testing.T) {
	var store Store
	var counts [4]int64
	var wg sync.WaitGroup
	for worker := 0; worker < 16; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				index := (worker + i) % len(counts)
				unlock := store.LockSessionWrite(fmt.Sprintf("s-%d", index))
				counts[index]++
				unlock()
			}
		}(worker)
	}
	wg.Wait()
	var total int64
	for _, count := range counts {
		total += count
	}
	if total != 16*50 {
		t.Fatalf("counted %d writes, want %d", total, 16*50)
	}
	if store.sessionLocks.size() != 0 {
		t.Fatalf("registry leaked %d entries", store.sessionLocks.size())
	}
}

// TestV2SubscribeSnapshotConcurrentIngestExactlyOnce races live ingest against a
// cold snapshot subscribe. Whether the concurrent turn lands inside the
// snapshot or arrives as a buffered/live event, the client must observe it
// exactly once in seq order.
func TestV2SubscribeSnapshotConcurrentIngestExactlyOnce(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	viewer, err := store.UpsertViewerDevice(ctx, userID, fmt.Sprintf("viewer-%d", time.Now().UnixNano()), "Viewer", "web")
	if err != nil {
		t.Fatal(err)
	}
	server := newV2TestServer(t, store)
	connector := newConnectorConnV2(nil, hostID, userID, hostID)
	connector.send = make(chan []byte, 64)
	server.hubV2.AddConnector(connector)
	ts := int64(1_700_000_000_000)
	ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(1, ts, true), false)

	client := newClientConnV2(nil, userID, viewer.ID)
	client.send = make(chan []byte, 4096)
	server.hubV2.AddClient(client)
	start := make(chan struct{})
	go func() {
		<-start
		batch := &waystationv2.EventBatch{SessionId: sessionID, Events: ev2TurnEvents(2, ts, true), Final: true}
		server.handleConnectorEventsV2(ctx, connector, &waystationv2.ConnectorFrame{
			BatchId: "live-snapshot-2", Body: &waystationv2.ConnectorFrame_Events{Events: batch},
		}, batch)
	}()
	close(start)
	server.handleV2Subscribe(ctx, client, &waystationv2.SubscribeFrame{SessionId: sessionID})

	deadline := time.Now().Add(3 * time.Second)
	for {
		coverage, err := store.SessionCoverageFor(ctx, sessionID)
		if err == nil && coverage.LatestSeq >= 8 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("ingest did not reach seq 8 (coverage=%+v err=%v)", coverage, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	snapshot := nextV2Frame(t, client).GetSnapshot()
	if snapshot == nil {
		t.Fatal("first frame was not a snapshot")
	}
	if snapshot.GetToSeq() != 4 && snapshot.GetToSeq() != 8 {
		t.Fatalf("snapshot range = [%d,%d], want [1,4] or [1,8]", snapshot.GetFromSeq(), snapshot.GetToSeq())
	}
	for index, event := range snapshot.GetEvents() {
		if want := snapshot.GetFromSeq() + int64(index); event.GetSeq() != want {
			t.Fatalf("snapshot event[%d] seq = %d, want %d", index, event.GetSeq(), want)
		}
	}
	if snapshot.GetToSeq() == 8 {
		// Everything is already covered; no event frame may duplicate any seq.
		timer := time.After(120 * time.Millisecond)
	drain:
		for {
			select {
			case encoded := <-client.send:
				var frame waystationv2.ServerFrame
				if err := proto.Unmarshal(encoded, &frame); err != nil {
					t.Fatal(err)
				}
				if events := frame.GetEvents(); events != nil {
					for _, event := range events.GetEvents() {
						if event.GetSeq() <= 8 {
							t.Fatalf("duplicate event seq %d after snapshot covering 1..8", event.GetSeq())
						}
					}
				}
			case <-timer:
				break drain
			}
		}
		return
	}
	seen := snapshot.GetToSeq()
	for seen < 8 {
		frame := nextV2Frame(t, client)
		events := frame.GetEvents()
		if events == nil {
			continue
		}
		for _, event := range events.GetEvents() {
			if event.GetSeq() != seen+1 {
				t.Fatalf("event seq = %d, want %d (snapshot ended at %d)", event.GetSeq(), seen+1, snapshot.GetToSeq())
			}
			seen = event.GetSeq()
		}
	}
}

// TestWindowForClientReadsConsistentSnapshotUnderConcurrentIngest pins the
// repeatable-read window read: coverage, range and events always agree even
// while new turns are being committed.
func TestWindowForClientReadsConsistentSnapshotUnderConcurrentIngest(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	ts := int64(1_700_000_000_000)
	ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(1, ts, true), false)
	done := make(chan struct{})
	errCh := make(chan error, 1)
	go func() {
		defer close(done)
		for turn := 2; turn <= 12; turn++ {
			unlock := store.LockSessionWrite(sessionID)
			_, err := store.IngestSessionEvents(ctx, hostID, sessionID, ev2TurnEvents(turn, ts, true), "", false)
			unlock()
			if err != nil {
				errCh <- err
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	read := func() {
		window, err := store.WindowForClient(ctx, userID, sessionID, 2, 400)
		if err != nil {
			t.Fatal(err)
		}
		if window.ToSeq != window.Coverage.LatestSeq {
			t.Fatalf("window.ToSeq = %d, coverage.LatestSeq = %d", window.ToSeq, window.Coverage.LatestSeq)
		}
		if window.ToSeq == 0 {
			return
		}
		if len(window.Events) == 0 {
			t.Fatalf("non-empty window [%d,%d] carried no events", window.FromSeq, window.ToSeq)
		}
		for index, event := range window.Events {
			if want := window.FromSeq + int64(index); event.GetSeq() != want {
				t.Fatalf("window event[%d] seq = %d, want %d (range %d..%d)", index, event.GetSeq(), want, window.FromSeq, window.ToSeq)
			}
		}
		if last := window.Events[len(window.Events)-1].GetSeq(); last != window.ToSeq {
			t.Fatalf("window last event seq = %d, ToSeq = %d", last, window.ToSeq)
		}
	}
	for {
		read()
		select {
		case <-done:
			select {
			case err := <-errCh:
				t.Fatal(err)
			default:
			}
			read()
			return
		default:
		}
	}
}

// TestWindowResetAndGCDropRespectSessionWriteLock verifies repair and GC cannot
// interleave with an in-flight ingest holding the per-session ordering lock.
func TestWindowResetAndGCDropRespectSessionWriteLock(t *testing.T) {
	store, _, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(1, 1_700_000_000_000, true), false)

	unlock := store.LockSessionWrite(sessionID)
	resetDone := make(chan error, 1)
	go func() { resetDone <- store.ResetSessionWindow(ctx, sessionID) }()
	select {
	case <-resetDone:
		t.Fatal("ResetSessionWindow ran without taking the per-session lock")
	case <-time.After(75 * time.Millisecond):
	}
	unlock()
	select {
	case err := <-resetDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ResetSessionWindow did not complete after unlock")
	}

	ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(2, 1_700_000_000_000, true), false)
	unlock = store.LockSessionWrite(sessionID)
	dropDone := make(chan struct {
		ok  bool
		err error
	}, 1)
	cutoff := time.Now().UTC().Add(time.Hour)
	go func() {
		ok, err := store.DropSessionDetails(ctx, sessionID, cutoff)
		dropDone <- struct {
			ok  bool
			err error
		}{ok, err}
	}()
	select {
	case <-dropDone:
		t.Fatal("DropSessionDetails ran without taking the per-session lock")
	case <-time.After(75 * time.Millisecond):
	}
	unlock()
	select {
	case result := <-dropDone:
		if result.err != nil || !result.ok {
			t.Fatalf("DropSessionDetails = ok=%v err=%v, want ok", result.ok, result.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("DropSessionDetails did not complete after unlock")
	}
}

func TestRuntimeBroadcastSerializesWithSessionWrites(t *testing.T) {
	store, userID, _, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	viewer, err := store.UpsertViewerDevice(ctx, userID, fmt.Sprintf("runtime-viewer-%d", time.Now().UnixNano()), "Viewer", "web")
	if err != nil {
		t.Fatal(err)
	}
	server := newV2TestServer(t, store)
	client := newClientConnV2(nil, userID, viewer.ID)
	client.send = make(chan []byte, 8)
	server.hubV2.AddClient(client)
	sub := server.hubV2.Subscribe(client, sessionID)
	if !sub.finish(0) {
		t.Fatal("subscription did not activate")
	}

	unlock := store.LockSessionWrite(sessionID)
	done := make(chan error, 1)
	go func() {
		done <- server.broadcastV2RuntimeFrame(ctx, &waystationv2.RuntimeStatusFrame{
			SessionId: sessionID, State: stateRunning, UpdatedAtUnixMs: time.Now().UnixMilli(),
		})
	}()
	select {
	case err := <-done:
		t.Fatalf("runtime broadcast bypassed the session write lock: %v", err)
	case <-time.After(75 * time.Millisecond):
	}
	unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runtime broadcast after unlock: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runtime broadcast did not finish after the session write lock was released")
	}
	if runtime := nextV2Frame(t, client).GetRuntime(); runtime == nil || runtime.GetSessionId() != sessionID {
		t.Fatalf("runtime frame = %+v, want session %s", runtime, sessionID)
	}
}
