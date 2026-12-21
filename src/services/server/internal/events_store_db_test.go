package internal

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// ---- pure window helper tests ----

func TestSelectWindowStart(t *testing.T) {
	turns := []turnWindowRow{{StartSeq: 2, EndSeq: 5}, {StartSeq: 9, EndSeq: 12}}
	if got := selectWindowStart(turns, 12, 2, 400); got != 2 {
		t.Fatalf("selectWindowStart = %d, want oldest selected turn start 2", got)
	}
	if got := selectWindowStart(nil, 100, 2, 10); got != 91 {
		t.Fatalf("tail fallback = %d, want 91", got)
	}
	if got := selectWindowStart(nil, 5, 2, 100); got != 1 {
		t.Fatalf("tail fallback below 1 = %d, want 1", got)
	}
}

func TestWindowHasOlder(t *testing.T) {
	cases := []struct {
		from, earliest int64
		want           bool
	}{
		{from: 1, earliest: 1, want: false},
		{from: 2, earliest: 1, want: true},
		{from: 5, earliest: 0, want: false},
		{from: 0, earliest: 0, want: false},
	}
	for _, tc := range cases {
		if got := windowHasOlder(tc.from, tc.earliest); got != tc.want {
			t.Fatalf("windowHasOlder(%d,%d) = %v, want %v", tc.from, tc.earliest, got, tc.want)
		}
	}
}

// ---- PostgreSQL fixtures (skipped without WAYSTATION_TEST_DB_URL) ----

// ev2TestFixture creates an account, host and empty session for event-store
// integration tests.
func ev2TestFixture(t *testing.T) (*Store, string, string, string) {
	t.Helper()
	pool := testStorePool(t)
	ctx := context.Background()
	store := NewStore(pool)
	// Window tests exercise the read path, not retention; keep the whole log so
	// existing fixtures are not trimmed by gate A.
	store.SetEventRetainTurns(0)
	user, err := store.CreateUser(ctx, "events-"+uuid.NewString()+"@example.com", "hash", "Events")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	code, err := store.CreatePairingCode(ctx, user.ID, time.Minute)
	if err != nil {
		t.Fatalf("create pairing code: %v", err)
	}
	host, _, _, err := store.PairConnector(ctx, code, uuid.NewString(), "Host", "host", "linux", "test", "desktop")
	if err != nil {
		t.Fatalf("pair connector: %v", err)
	}
	harnessKey := uuid.NewString()
	stored, err := store.UpsertHarnesses(ctx, user.ID, host.ID, []*waystationv2.HarnessDescriptor{{
		HarnessId: harnessKey, Kind: "codex", DisplayName: "Codex", Enabled: true, SyncPolicy: "on_open",
	}})
	if err != nil {
		t.Fatalf("upsert harness: %v", err)
	}
	harnessID := stored[harnessKey]
	if harnessID == "" {
		t.Fatal("harness id missing from upsert map")
	}
	sessionID := uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO agent_sessions(id,user_id,host_id,harness_id,native_session_id)
		VALUES($1,$2,$3,$4,$5)`, sessionID, user.ID, host.ID, harnessID, "native-"+sessionID); err != nil {
		t.Fatalf("insert session: %v", err)
	}
	return store, user.ID, host.ID, sessionID
}

// ev2TurnEvents builds the four events of one complete conversation turn.
func ev2TurnEvents(turnNumber int, tsBase int64, complete bool) []*waystationv2.ConversationEvent {
	turnID := fmt.Sprintf("turn-%d", turnNumber)
	messageID := fmt.Sprintf("msg-%d", turnNumber)
	base := int64(turnNumber * 10)
	events := []*waystationv2.ConversationEvent{
		ev2TurnStart(fmt.Sprintf("ev-%d-start", turnNumber), turnID, uint32(turnNumber-1), tsBase+base),
		ev2UserMessage(fmt.Sprintf("ev-%d-user", turnNumber), turnID, fmt.Sprintf("rpc-%d", turnNumber), "question", tsBase+base+1),
		ev2AssistantMessage(fmt.Sprintf("ev-%d-assistant", turnNumber), turnID, messageID, "answer", tsBase+base+2),
	}
	if complete {
		events = append(events, ev2TurnEnd(fmt.Sprintf("ev-%d-end", turnNumber), turnID, uint32(turnNumber-1), turnReasonCompleted, tsBase+base+3))
	}
	return events
}

func ev2Ingest(t *testing.T, store *Store, hostID, sessionID string, events []*waystationv2.ConversationEvent, atNativeStart bool) IngestResult {
	t.Helper()
	unlock := store.LockSessionWrite(sessionID)
	defer unlock()
	result, err := store.IngestSessionEvents(context.Background(), hostID, sessionID, events, "", atNativeStart)
	if err != nil {
		t.Fatalf("ingest events: %v", err)
	}
	return result
}

// TestSessionEventsBeforeAlignedStartsAtTurnBoundary covers the Load-earlier
// page boundary: a raw seq page that starts mid-turn is expanded back to the
// containing turn/start instead of rendering a prompt-less answer.
func TestSessionEventsBeforeAlignedStartsAtTurnBoundary(t *testing.T) {
	store, _, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	var events []*waystationv2.ConversationEvent
	for turn := 1; turn <= 3; turn++ {
		events = append(events, ev2TurnEvents(turn, 1_700_000_000_000, true)...)
	}
	ev2Ingest(t, store, hostID, sessionID, events, true)

	// A 3-event page from the head starts at turn/end of turn 2 + both turn-3
	// user/assistant events, i.e. mid-turn; it must expand to turn-3 start.
	page, hasMore, err := store.SessionEventsBeforeAligned(ctx, sessionID, 0, 3)
	if err != nil {
		t.Fatalf("aligned fetch: %v", err)
	}
	if len(page) != 4 {
		t.Fatalf("aligned page has %d events, want 4 (turn start + 3)", len(page))
	}
	if page[0].GetType() != eventTurnStart {
		t.Fatalf("aligned page starts with %q, want turn/start", page[0].GetType())
	}
	if page[0].GetSeq() != 9 {
		t.Fatalf("aligned page starts at seq %d, want 9", page[0].GetSeq())
	}
	if !hasMore {
		t.Fatal("aligned page must report older history")
	}
}

// ---- ingest / seq / idempotency ----

func TestIngestSessionEventsAssignsContiguousSeqAndIsIdempotent(t *testing.T) {
	store, _, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	events := ev2TurnEvents(1, 1_700_000_000_000, true)

	first := ev2Ingest(t, store, hostID, sessionID, events, false)
	if len(first.Written) != 4 || first.HighestSeq != 4 {
		t.Fatalf("first ingest = %d written, highest %d; want 4/4", len(first.Written), first.HighestSeq)
	}
	for index, event := range first.Written {
		if want := int64(index + 1); event.GetSeq() != want {
			t.Fatalf("event %d seq = %d, want %d", index, event.GetSeq(), want)
		}
	}
	// Replaying the same batch is a strict no-op.
	replay := ev2Ingest(t, store, hostID, sessionID, events, false)
	if len(replay.Written) != 0 || replay.Duplicates != 4 || replay.HighestSeq != 4 {
		t.Fatalf("replay = %d written, %d duplicates, highest %d; want 0/4/4",
			len(replay.Written), replay.Duplicates, replay.HighestSeq)
	}
	// A partially overlapping batch appends only the new events.
	overlap := []*waystationv2.ConversationEvent{events[2], ev2RuntimeState("ev-new", "turn-1", stateRunning, 1_700_000_001_000)}
	appended := ev2Ingest(t, store, hostID, sessionID, overlap, false)
	if len(appended.Written) != 1 || appended.Written[0].GetSeq() != 5 || appended.HighestSeq != 5 {
		t.Fatalf("overlap append = %+v, want one event at seq 5", appended)
	}
	seqs, err := store.SessionEventSeqs(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(seqs) != 5 {
		t.Fatalf("seq count = %d, want 5", len(seqs))
	}
	for index, seq := range seqs {
		if want := int64(index + 1); seq != want {
			t.Fatalf("seq[%d] = %d, want %d (seq must be contiguous)", index, seq, want)
		}
	}
	count, err := store.SessionEventsCount(ctx, sessionID)
	if err != nil || count != 5 {
		t.Fatalf("event count = %d (%v), want 5", count, err)
	}
}

func TestIngestSessionEventsRejectsInvalidEventWithoutWriting(t *testing.T) {
	store, _, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	bad := ev2TurnStart("ev-bad", "turn-1", 0, 0) // ts <= 0
	unlock := store.LockSessionWrite(sessionID)
	_, err := store.IngestSessionEvents(ctx, hostID, sessionID, []*waystationv2.ConversationEvent{bad}, "", false)
	unlock()
	if !errors.Is(err, ErrEventInvalid) {
		t.Fatalf("error = %v, want ErrEventInvalid", err)
	}
	count, countErr := store.SessionEventsCount(ctx, sessionID)
	if countErr != nil || count != 0 {
		t.Fatalf("invalid ingest wrote %d events (%v), want 0", count, countErr)
	}
}

func TestIngestSessionEventsRejectsForeignHost(t *testing.T) {
	store, _, _, sessionID := ev2TestFixture(t)
	unlock := store.LockSessionWrite(sessionID)
	_, err := store.IngestSessionEvents(context.Background(), "another-host", sessionID, ev2TurnEvents(1, 1_700_000_000_000, true), "", false)
	unlock()
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("error = %v, want ErrNotFound", err)
	}
}

// ---- window / pagination / coverage ----

func TestWindowForClientUsesCompleteTurnBoundaries(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ts := int64(1_700_000_000_000)
	for turn := 1; turn <= 3; turn++ {
		ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(turn, ts, true), false)
	}

	window, err := store.WindowForClient(context.Background(), userID, sessionID, 2, 400)
	if err != nil {
		t.Fatal(err)
	}
	if window.FromSeq != 5 || window.ToSeq != 12 {
		t.Fatalf("window = [%d,%d], want [5,12] (start of the second-last complete turn)", window.FromSeq, window.ToSeq)
	}
	if len(window.Events) != 8 {
		t.Fatalf("window events = %d, want 8", len(window.Events))
	}
	if window.Events[0].GetSeq() != 5 || window.Events[len(window.Events)-1].GetSeq() != 12 {
		t.Fatalf("window seq range = [%d,%d], want [5,12]", window.Events[0].GetSeq(), window.Events[len(window.Events)-1].GetSeq())
	}
	if !window.HasOlder {
		t.Fatal("has_older should be true before the first complete turn")
	}
	if window.Coverage.EarliestSeq != 1 || window.Coverage.LatestSeq != 12 {
		t.Fatalf("coverage = %+v, want earliest 1 latest 12", window.Coverage)
	}

	// The event cap drops the older turn instead of splitting a turn boundary.
	capped, err := store.WindowForClient(context.Background(), userID, sessionID, 2, 4)
	if err != nil {
		t.Fatal(err)
	}
	if capped.FromSeq != 9 || len(capped.Events) != 4 {
		t.Fatalf("capped window = from %d, %d events; want from 9, 4 events", capped.FromSeq, len(capped.Events))
	}

	// More turns than the log holds selects the whole log.
	whole, err := store.WindowForClient(context.Background(), userID, sessionID, 10, 400)
	if err != nil {
		t.Fatal(err)
	}
	if whole.FromSeq != 1 || whole.HasOlder {
		t.Fatalf("whole window = from %d, has_older %v; want from 1, false", whole.FromSeq, whole.HasOlder)
	}
}

// TestWindowForClientIgnoresPreludeForHasOlder covers Claude/ACP transcripts
// whose hidden api-request/queue bookkeeping events precede the first
// turn/start: the rendered window begins at the first turn, but comparing its
// seq with coverage.earliest_seq used to advertise an empty "Load earlier" page.
func TestWindowForClientIgnoresPreludeForHasOlder(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ts := int64(1_700_000_000_000)
	ev2Ingest(t, store, hostID, sessionID, []*waystationv2.ConversationEvent{
		ev2UnknownNative("prelude-1", ts, true),
		ev2UnknownNative("prelude-2", ts+1, true),
	}, true)
	ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(1, ts, true), true)

	window, err := store.WindowForClient(context.Background(), userID, sessionID, 2, 400)
	if err != nil {
		t.Fatal(err)
	}
	if window.FromSeq != 3 || window.Coverage.EarliestSeq != 1 {
		t.Fatalf("window = from %d earliest %d, want from 3 earliest 1", window.FromSeq, window.Coverage.EarliestSeq)
	}
	if window.HasOlder {
		t.Fatal("hidden prelude events before the first turn must not advertise older history")
	}
}

func TestWindowForClientIncludesInProgressTail(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ts := int64(1_700_000_000_000)
	for turn := 1; turn <= 3; turn++ {
		ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(turn, ts, true), false)
	}
	// The live turn has no turn/end yet; its events must still be visible after
	// the complete-turn boundary.
	partial := ev2TurnEvents(4, ts, false)
	ev2Ingest(t, store, hostID, sessionID, partial, false)

	window, err := store.WindowForClient(context.Background(), userID, sessionID, 2, 400)
	if err != nil {
		t.Fatal(err)
	}
	if window.FromSeq != 5 {
		t.Fatalf("from_seq = %d, want 5 (last two COMPLETE turns, live tail included)", window.FromSeq)
	}
	if window.ToSeq != 15 || len(window.Events) != 11 {
		t.Fatalf("window = to %d with %d events; want to 15 with 11", window.ToSeq, len(window.Events))
	}
	if window.Events[len(window.Events)-1].GetSeq() != 15 {
		t.Fatalf("window tail seq = %d, want 15", window.Events[len(window.Events)-1].GetSeq())
	}
}

func TestSessionEventsBeforePagination(t *testing.T) {
	store, _, hostID, sessionID := ev2TestFixture(t)
	ts := int64(1_700_000_000_000)
	for turn := 1; turn <= 3; turn++ {
		ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(turn, ts, true), false)
	}
	events, hasMore, err := store.SessionEventsBefore(context.Background(), sessionID, 13, 3)
	if err != nil {
		t.Fatal(err)
	}
	if !hasMore {
		t.Fatal("has_more should be true when older events exist")
	}
	if len(events) != 3 || events[0].GetSeq() != 10 || events[2].GetSeq() != 12 {
		t.Fatalf("page = %d events, want seq 10..12", len(events))
	}
	// Reaching the log start terminates explicitly.
	events, hasMore, err = store.SessionEventsBefore(context.Background(), sessionID, 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 || hasMore {
		t.Fatalf("start page = %d events, has_more %v; want 0,false", len(events), hasMore)
	}
}

func TestCoverageBackfillState(t *testing.T) {
	store, _, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(1, 1_700_000_000_000, true), false)
	coverage, err := store.SessionCoverageFor(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if coverage.EarliestSeq != 1 || coverage.LatestSeq != 4 || coverage.BackfillComplete {
		t.Fatalf("coverage = %+v, want earliest 1 latest 4 backfill incomplete", coverage)
	}
	if err := store.MarkBackfillRequested(ctx, sessionID); err != nil {
		t.Fatal(err)
	}
	coverage, err = store.SessionCoverageFor(ctx, sessionID)
	if err != nil || !coverage.BackfillPending {
		t.Fatalf("backfill pending = %v (%v), want true", coverage.BackfillPending, err)
	}
	// The connector replays the first native turn. Even though all events are
	// duplicates, that turn still proves the retained window starts there.
	result := ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(1, 1_700_000_000_000, true), true)
	if !result.BackfillComplete {
		t.Fatal("ingest result should report backfill complete")
	}
	coverage, err = store.SessionCoverageFor(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if !coverage.BackfillComplete || coverage.BackfillPending {
		t.Fatalf("coverage after backfill = %+v, want complete and not pending", coverage)
	}
}

// ---- runtime ----

func TestSessionRuntimeTTL(t *testing.T) {
	store, _, _, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	now := time.Now().UTC()
	stale := now.Add(-2 * time.Hour)
	busy := &waystationv2.RuntimeStatusFrame{SessionId: sessionID, TurnId: "turn-1", State: stateRunning, UpdatedAtUnixMs: stale.UnixMilli()}
	if err := store.UpsertSessionRuntime(ctx, busy); err != nil {
		t.Fatal(err)
	}
	frame, err := store.sessionRuntimeStateAt(ctx, sessionID, now, 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if frame.GetState() != stateUnknown || frame.GetReason() != "runtime_expired" {
		t.Fatalf("expired runtime = %+v, want unknown/expired", frame)
	}
	// A longer TTL keeps the same row authoritative.
	frame, err = store.sessionRuntimeStateAt(ctx, sessionID, now, 3*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if frame.GetState() != stateRunning {
		t.Fatalf("fresh-enough runtime = %q, want running", frame.GetState())
	}
	// Terminal states never expire: a finished turn stays idle.
	idle := &waystationv2.RuntimeStatusFrame{SessionId: sessionID, TurnId: "turn-1", State: stateIdle, UpdatedAtUnixMs: stale.UnixMilli()}
	if err := store.UpsertSessionRuntime(ctx, idle); err != nil {
		t.Fatal(err)
	}
	frame, err = store.sessionRuntimeStateAt(ctx, sessionID, now, time.Minute)
	if err != nil || frame.GetState() != stateIdle {
		t.Fatalf("terminal runtime = %+v (%v), want idle", frame, err)
	}
}

func TestUpsertSessionRuntimeIgnoresOlderFrames(t *testing.T) {
	store, _, _, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	now := time.Now().UTC()
	if err := store.UpsertSessionRuntime(ctx, &waystationv2.RuntimeStatusFrame{
		SessionId: sessionID, State: stateIdle, UpdatedAtUnixMs: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	// A delayed "running" frame from before the turn end must not roll back.
	if err := store.UpsertSessionRuntime(ctx, &waystationv2.RuntimeStatusFrame{
		SessionId: sessionID, State: stateRunning, UpdatedAtUnixMs: now.Add(-time.Hour).UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	frame, err := store.SessionRuntimeState(ctx, sessionID)
	if err != nil || frame.GetState() != stateIdle {
		t.Fatalf("runtime = %+v (%v), want idle", frame, err)
	}
}

func TestDowngradeHostSessionsRuntime(t *testing.T) {
	store, _, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	if err := store.UpsertSessionRuntime(ctx, &waystationv2.RuntimeStatusFrame{
		SessionId: sessionID, State: stateRunning, UpdatedAtUnixMs: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	sessions, err := store.DowngradeHostSessionsRuntime(ctx, hostID, "connector_disconnected")
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0] != sessionID {
		t.Fatalf("downgraded sessions = %v, want [%s]", sessions, sessionID)
	}
	frame, err := store.SessionRuntimeState(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if frame.GetState() != stateInterrupted || frame.GetReason() != "connector_disconnected" {
		t.Fatalf("runtime after downgrade = %+v, want interrupted", frame)
	}
	// A second sweep is a no-op.
	sessions, err = store.DowngradeHostSessionsRuntime(ctx, hostID, "connector_disconnected")
	if err != nil || len(sessions) != 0 {
		t.Fatalf("second downgrade = %v (%v), want none", sessions, err)
	}
}

// TestIngestSessionEventsTurnIndexMaintained verifies the derived turn index is
// written for turn boundaries and that an end without a start still records.
func TestIngestSessionEventsTurnIndexMaintained(t *testing.T) {
	store, _, hostID, sessionID := ev2TestFixture(t)
	pool := store.Pool()
	ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(1, 1_700_000_000_000, true), false)
	var turnIndex, startSeq, endSeq int64
	var status string
	err := pool.QueryRow(context.Background(), `SELECT turn_index,start_seq,end_seq,status FROM session_turn_index WHERE session_id=$1 AND turn_id='turn-1'`, sessionID).
		Scan(&turnIndex, &startSeq, &endSeq, &status)
	if err != nil {
		t.Fatalf("load turn index: %v", err)
	}
	if turnIndex != 0 || startSeq != 1 || endSeq != 4 || status != turnReasonCompleted {
		t.Fatalf("turn index = {index:%d start:%d end:%d status:%q}, want {0,1,4,completed}", turnIndex, startSeq, endSeq, status)
	}
}

func TestTrimEventsToBudget(t *testing.T) {
	events := []*waystationv2.ConversationEvent{
		ev2UserMessage("e1", "turn-1", "r1", strings.Repeat("a", 100), 1_700_000_000_000),
		ev2UserMessage("e2", "turn-1", "r2", strings.Repeat("b", 100), 1_700_000_000_001),
		ev2UserMessage("e3", "turn-1", "r3", strings.Repeat("c", 100), 1_700_000_000_002),
	}
	kept, truncated := trimEventsPrefixToBudget(events, 300)
	if !truncated || len(kept) == 0 || kept[0].GetEventId() != "e1" {
		t.Fatalf("prefix trim = %d events (truncated %v), want a leading page from e1", len(kept), truncated)
	}
	suffix, truncated := trimEventsSuffixToBudget(events, 300)
	if !truncated || len(suffix) == 0 || suffix[len(suffix)-1].GetEventId() != "e3" {
		t.Fatalf("suffix trim = %d events (truncated %v), want a trailing page ending at e3", len(suffix), truncated)
	}
	if big, truncated := trimEventsPrefixToBudget(events, 1); len(big) != 1 || !truncated {
		t.Fatalf("tiny budget must keep exactly one event, got %d (truncated %v)", len(big), truncated)
	}
}

func TestTrimWindowEventsToBudgetKeepsWholeTurns(t *testing.T) {
	turns := []turnWindowRow{{StartSeq: 1, EndSeq: 2}, {StartSeq: 3, EndSeq: 4}}
	events := []*waystationv2.ConversationEvent{
		ev2UserMessage("e1", "turn-1", "r1", strings.Repeat("a", 200), 1_700_000_000_000),
		ev2AssistantMessage("e2", "turn-1", "m1", "a", 1_700_000_000_001),
		ev2UserMessage("e3", "turn-2", "r2", strings.Repeat("b", 10), 1_700_000_000_002),
		ev2AssistantMessage("e4", "turn-2", "m2", "b", 1_700_000_000_003),
	}
	for index := range events {
		events[index].Seq = int64(index + 1)
	}
	from, kept, hasOlder := trimWindowEventsToBudget(turns, events, 1, 300)
	if from != 3 || !hasOlder {
		t.Fatalf("from = %d, has_older %v; want the newest whole turn from 3 with older content", from, hasOlder)
	}
	if len(kept) != 2 || kept[0].GetSeq() != 3 {
		t.Fatalf("kept = %d events starting at %d, want 2 starting at 3", len(kept), kept[0].GetSeq())
	}
}

// TestDowngradeHostRuntimeBroadcastsInterrupted covers the disconnect
// downgrade on the v2 wire path: busy sessions become interrupted and
// subscribers observe the authoritative runtime frame.
func TestDowngradeHostRuntimeBroadcastsInterrupted(t *testing.T) {
	store, userID, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	viewer, err := store.UpsertViewerDevice(ctx, userID, uuid.NewString(), "Viewer", "web")
	if err != nil {
		t.Fatal(err)
	}
	server := newV2TestServer(t, store)
	client := newClientConnV2(nil, userID, viewer.ID)
	server.hubV2.AddClient(client)
	server.handleV2Subscribe(ctx, client, &waystationv2.SubscribeFrame{SessionId: sessionID})
	if frame := nextV2Frame(t, client); frame.GetSnapshot() == nil {
		t.Fatalf("subscribe did not return a snapshot: %+v", frame)
	}
	running := &waystationv2.RuntimeStatusFrame{SessionId: sessionID, TurnId: "turn-1", State: stateRunning, UpdatedAtUnixMs: time.Now().UnixMilli()}
	if err := store.UpsertSessionRuntime(ctx, running); err != nil {
		t.Fatal(err)
	}
	server.setRuntimeStatus(running)

	server.downgradeHostRuntime(hostID)

	frame := nextV2Frame(t, client)
	runtime := frame.GetRuntime()
	if runtime == nil || runtime.GetState() != stateInterrupted || runtime.GetReason() != "connector_disconnected" || runtime.GetSource() != "server" {
		t.Fatalf("downgrade frame = %+v", frame)
	}
	stored, err := store.SessionRuntimeState(ctx, sessionID)
	if err != nil || stored.GetState() != stateInterrupted {
		t.Fatalf("persisted runtime = %+v, %v", stored, err)
	}
}

// TestAppendServerSessionEventIsIdempotentAndDoesNotMarkUnread covers the
// server-authored state events: queue_state/session_meta are durable and
// replayable, but they must not make an idle session look unread.
func TestAppendServerSessionEventIsIdempotentAndDoesNotMarkUnread(t *testing.T) {
	store, _, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	queue := queueStateEvent(sessionID, &waystationv2.QueueSnapshot{
		SessionId: sessionID,
		Revision:  1,
		Items: []*waystationv2.QueueItem{{
			ItemId: "q1", Placement: "next-turn", Position: 0, Revision: 1,
			ClientItemId: "q1", ContentJson: "{}", CreatedAtUnixMs: 1, State: "queued",
		}},
	}, "enqueue")
	if queue == nil {
		t.Fatal("queueStateEvent returned nil")
	}
	stored, duplicate, err := store.AppendServerSessionEvent(ctx, sessionID, queue)
	if err != nil {
		t.Fatalf("append queue_state: %v", err)
	}
	if duplicate || stored == nil || stored.GetSeq() != 1 {
		t.Fatalf("first append = seq %d duplicate=%v", stored.GetSeq(), duplicate)
	}
	again, duplicate, err := store.AppendServerSessionEvent(ctx, sessionID, queue)
	if err != nil {
		t.Fatalf("re-append queue_state: %v", err)
	}
	if !duplicate || again != nil {
		t.Fatalf("second append = %v duplicate=%v, want idempotent duplicate", again, duplicate)
	}
	if unread, err := store.SessionHasUnread(ctx, sessionID, 0); err != nil || unread {
		t.Fatalf("queue_state must not mark the session unread: unread=%v err=%v", unread, err)
	}

	meta := sessionMetaEvent(sessionID, "cmd-selection-1", "model-b", "high", "auto")
	if _, _, err := store.AppendServerSessionEvent(ctx, sessionID, meta); err != nil {
		t.Fatalf("append session_meta: %v", err)
	}
	if unread, err := store.SessionHasUnread(ctx, sessionID, 0); err != nil || unread {
		t.Fatalf("session_meta must not mark the session unread: unread=%v err=%v", unread, err)
	}

	// A real conversation event after the state events still marks it unread.
	ev2Ingest(t, store, hostID, sessionID, ev2TurnEvents(1, time.Now().UnixMilli(), true), true)
	if unread, err := store.SessionHasUnread(ctx, sessionID, 0); err != nil || !unread {
		t.Fatalf("conversation events must mark the session unread: unread=%v err=%v", unread, err)
	}
	// Reading up to the head clears it even though state events are newer.
	coverage, err := store.SessionCoverageFor(ctx, sessionID)
	if err != nil {
		t.Fatalf("coverage: %v", err)
	}
	if unread, err := store.SessionHasUnread(ctx, sessionID, coverage.LatestSeq); err != nil || unread {
		t.Fatalf("read cursor at head must be read: unread=%v err=%v", unread, err)
	}
}

// TestAlignTrimmedWindowToTurnStart guards snapshots after a byte-budget trim:
// the window must start at a turn/start instead of rendering an answer whose
// question was cut off.
func TestAlignTrimmedWindowToTurnStart(t *testing.T) {
	events := []*waystationv2.ConversationEvent{
		{EventId: "orphan", Type: eventAssistantMessage, TurnId: "turn-1", Seq: 1},
		{EventId: "start", Type: eventTurnStart, TurnId: "turn-2", Seq: 2},
		{EventId: "question", Type: eventUserMessage, TurnId: "turn-2", Seq: 3},
		{EventId: "answer", Type: eventAssistantMessage, TurnId: "turn-2", Seq: 4},
	}
	aligned := alignTrimmedWindowToTurnStart(events)
	if len(aligned) != 3 || aligned[0].GetEventId() != "start" || aligned[0].GetType() != eventTurnStart {
		t.Fatalf("aligned window = %+v, want it to start at turn/start start", aligned)
	}
	// A suffix with no turn boundary is returned unchanged (single oversized turn).
	single := []*waystationv2.ConversationEvent{events[0], events[3]}
	if got := alignTrimmedWindowToTurnStart(single); len(got) != 2 {
		t.Fatalf("no-boundary window changed: %d events", len(got))
	}
}

func TestMaterializationContinuationKeepsKnownStart(t *testing.T) {
	store, _, hostID, sessionID := ev2TestFixture(t)
	store.SetEventRetainTurns(2)
	ctx := context.Background()
	prelude := ev2UnknownNative("native-prelude", 1_700_000_000_000, true)
	first := append([]*waystationv2.ConversationEvent{prelude}, ev2TurnEvents(1, 1_700_000_000_000, true)...)
	if _, err := store.IngestSessionEventsWithStart(ctx, hostID, sessionID, first, "", true, true); err != nil {
		t.Fatal(err)
	}
	// Only the first chunk carries AtNativeStart. The next exactly fills the
	// two-turn window. The ignorable prelude is evicted, but not turn 1.
	if _, err := store.IngestSessionEventsWithStart(ctx, hostID, sessionID, ev2TurnEvents(2, 1_700_000_000_000, true), "", false, true); err != nil {
		t.Fatal(err)
	}
	coverage, err := store.SessionCoverageFor(ctx, sessionID)
	if err != nil || !coverage.HistoryKnownToStart || !coverage.BackfillComplete || coverage.HistoryFloorTurnID != "turn-1" {
		t.Fatalf("materialized coverage = %+v, err=%v; must still include native turn 1", coverage, err)
	}

	// A reset really removes the first turn. Rebuilding a tail that starts at
	// turn 2 must not inherit the previous window's proof.
	if err := store.ResetSessionWindow(ctx, sessionID); err != nil {
		t.Fatal(err)
	}
	if _, err = store.IngestSessionEventsWithStart(ctx, hostID, sessionID, ev2TurnEvents(2, 1_700_000_000_000, true), "", false, true); err != nil {
		t.Fatal(err)
	}
	coverage, err = store.SessionCoverageFor(ctx, sessionID)
	if err != nil || coverage.HistoryKnownToStart || coverage.BackfillComplete || coverage.HistoryFloorTurnID != "turn-2" {
		t.Fatalf("rebuilt coverage = %+v, err=%v; must allow older native history", coverage, err)
	}
}

func TestNativeStartReplayCannotHideEvictedHistory(t *testing.T) {
	store, _, hostID, sessionID := ev2TestFixture(t)
	store.SetEventRetainTurns(2)
	ctx := context.Background()
	var native []*waystationv2.ConversationEvent
	for turn := 1; turn <= 3; turn++ {
		events := ev2TurnEvents(turn, 1_700_000_000_000, true)
		for index, event := range events {
			event.SourceOrdinal = fmt.Sprintf("%020d:%03d", turn*100, 10+index*10)
		}
		native = append(native, events...)
		ev2Ingest(t, store, hostID, sessionID, events, turn == 1)
	}
	// A full outbox recovery reaches native turn 1, but ingest filters that
	// turn (and deduplicates the retained tail). There was no window rebuild.
	result, err := store.IngestSessionEventsWithStart(ctx, hostID, sessionID, native, "", true, true)
	if err != nil || len(result.Written) != 0 || result.HistoryFiltered == 0 || result.BackfillComplete {
		t.Fatalf("native-start resync = %+v, err=%v; turn 1 should stay evicted", result, err)
	}
	coverage, err := store.SessionCoverageFor(ctx, sessionID)
	if err != nil || coverage.HistoryKnownToStart || coverage.BackfillComplete || coverage.HistoryFloorTurnID != "turn-2" {
		t.Fatalf("coverage after resync = %+v, err=%v; must allow older history before turn 2", coverage, err)
	}

	// An empty Final can clear pending on an empty window, but it cannot
	// override known retained history (e.g. a native scan temporarily failed).
	result, err = store.IngestSessionEventsWithStart(ctx, hostID, sessionID, nil, "", true, true)
	if err != nil || result.BackfillComplete {
		t.Fatalf("empty Final for retained history = %+v, err=%v; must not prove native start", result, err)
	}
	coverage, err = store.SessionCoverageFor(ctx, sessionID)
	if err != nil || coverage.HistoryKnownToStart || coverage.BackfillComplete {
		t.Fatalf("coverage after empty Final = %+v, err=%v; must allow older history", coverage, err)
	}
}

func TestEmptyMaterializationProvesNativeStartWithStateOnlyWindow(t *testing.T) {
	store, _, hostID, sessionID := ev2TestFixture(t)
	ctx := context.Background()
	if _, _, err := store.AppendServerSessionEvent(ctx, sessionID, sessionMetaEvent(sessionID, "selection", "model", "", "")); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkBackfillRequested(ctx, sessionID); err != nil {
		t.Fatal(err)
	}
	result, err := store.IngestSessionEventsWithStart(ctx, hostID, sessionID, nil, "", true, true)
	if err != nil || !result.BackfillComplete || len(result.Written) != 0 {
		t.Fatalf("empty materialization = %+v, err=%v; must prove native start without appending events", result, err)
	}
	coverage, err := store.SessionCoverageFor(ctx, sessionID)
	if err != nil || !coverage.HistoryKnownToStart || !coverage.BackfillComplete || coverage.BackfillPending || coverage.HistoryFloorTurnID != "" {
		t.Fatalf("empty native coverage = %+v, err=%v; must be complete without a history floor", coverage, err)
	}

	// New native activity can start while the server is disconnected. An
	// empty-session proof must not make the later trimmed window complete.
	if _, err := store.IngestSessionEventsWithStart(ctx, hostID, sessionID, ev2TurnEvents(2, 1_700_000_000_000, true), "", false, true); err != nil {
		t.Fatal(err)
	}
	coverage, err = store.SessionCoverageFor(ctx, sessionID)
	if err != nil || coverage.HistoryKnownToStart || coverage.BackfillComplete || coverage.HistoryFloorTurnID != "turn-2" {
		t.Fatalf("coverage after native turns arrive = %+v, err=%v; must allow paging before turn 2", coverage, err)
	}
}
