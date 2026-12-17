package internal

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"

	"google.golang.org/protobuf/proto"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func newNoticeTestRuntime(t *testing.T, approvals bool) (*Runtime, *Index, *ParsedSession) {
	t.Helper()
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = index.Close() })
	runtime := NewRuntime(Config{CodexHome: t.TempDir()}, State{DeviceID: "dev-1"}, index, slog.New(slog.NewTextHandler(io.Discard, nil)))
	runtime.approvalAvailable = approvals
	session := &ParsedSession{
		SessionID: "ses-1", NativeSessionID: "native-1", HarnessKind: "codex", Path: "/tmp/session.jsonl",
		Cwd: "/tmp", Title: "Test", SourceState: "available", UpdatedAtMS: 1000,
		Items: []ParsedItem{{
			ItemID: "codex_msg_1", Kind: "message", Revision: 1, ContentHash: "hash-1",
			PayloadJSON: []byte(`{"role":"user","blocks":[{"type":"text","text":"hello"}],"createdAt":"2026-01-01T00:00:00Z"}`), Ordinal: 1,
		}},
	}
	runtime.scan = ScanResult{
		Harness:  &HarnessDescriptor{Capabilities: []string{"approve"}},
		ByID:     map[string]*ParsedSession{session.SessionID: session},
		Sessions: []*ParsedSession{session},
	}
	return runtime, index, session
}

func openRuntimeNotice(t *testing.T, runtime *Runtime, decisions *[]NoticeDecision) NoticeSnapshot {
	t.Helper()
	snapshot, err := runtime.notices.Open(NoticeOpen{
		SessionID: "ses-1", Kind: NoticeKindCommandApproval, Title: "Run command?", Body: "ls",
		Options: []NoticeOption{{ID: "accept", Label: "Allow once", Style: "primary"}, {ID: "decline", Label: "Deny", Style: "danger"}},
		TTL:     DefaultNoticeTTL, DedupeKey: "request-1",
		Respond: func(_ context.Context, decision NoticeDecision) error {
			*decisions = append(*decisions, decision)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

// outboxEventBatches decodes every durable v2 EventBatch in the outbox.
func outboxEventBatches(t *testing.T, index *Index) []*waystationv2.EventBatch {
	t.Helper()
	records, err := index.PendingOutbox(100)
	if err != nil {
		t.Fatal(err)
	}
	out := []*waystationv2.EventBatch{}
	for _, record := range records {
		var frame waystationv2.ConnectorFrame
		if err := proto.Unmarshal(record.Payload, &frame); err != nil {
			t.Fatal(err)
		}
		if batch := frame.GetEvents(); batch != nil {
			out = append(out, batch)
		}
	}
	return out
}

// findNoticeEvent returns the notice event for one state transition.
func findNoticeEvent(batches []*waystationv2.EventBatch, status string, revision int64) *waystationv2.ConversationEvent {
	for _, batch := range batches {
		for _, event := range batch.GetEvents() {
			switch status {
			case NoticeStatusOpen:
				if created := event.GetBody().GetNoticeCreated(); created != nil && created.GetRevision() == revision {
					return event
				}
			default:
				if resolved := event.GetBody().GetNoticeResolved(); resolved != nil && resolved.GetRevision() == revision {
					return event
				}
			}
		}
	}
	return nil
}

func noticeCommand(noticeID string, revision int64, optionID, commandID string) *Command {
	payload, _ := json.Marshal(map[string]any{
		"noticeId": noticeID, "noticeRevision": revision, "optionId": optionID, "responseJson": "",
	})
	return &Command{
		CommandId: commandID, SessionId: "ses-1", Kind: "notice.respond", PayloadJson: string(payload),
	}
}

func TestRuntimePublishesAndResolvesNoticeThroughDurableOutbox(t *testing.T) {
	runtime, index, _ := newNoticeTestRuntime(t, true)
	var decisions []NoticeDecision
	snapshot := openRuntimeNotice(t, runtime, &decisions)

	batches := outboxEventBatches(t, index)
	openEvent := findNoticeEvent(batches, NoticeStatusOpen, 1)
	if openEvent == nil {
		t.Fatalf("open notice was not persisted to the event outbox: %+v", batches)
	}
	if openEvent.GetBody().GetNoticeCreated().GetNoticeId() != snapshot.NoticeID {
		t.Fatalf("open notice event = %+v", openEvent)
	}

	// A backfill window publishes the file-backed user message and republishes
	// the live notice state for the late joiner.
	peer := newPeer(nil)
	runtime.handleBackfill(context.Background(), peer, &waystationv2.BackfillRequest{SessionId: "ses-1"})
	batches = outboxEventBatches(t, index)
	foundMessage, foundNotice := false, false
	for _, batch := range batches {
		for _, event := range batch.GetEvents() {
			if event.GetType() == EventUserMessage {
				foundMessage = true
			}
			if event.GetType() == EventNoticeCreated {
				foundNotice = true
			}
		}
	}
	if !foundMessage || !foundNotice {
		t.Fatalf("backfill window did not carry message and notice events: message=%v notice=%v", foundMessage, foundNotice)
	}

	runtime.handleCommand(context.Background(), nil, noticeCommand(snapshot.NoticeID, 1, "accept", "cmd-1"))
	if len(decisions) != 1 || decisions[0].OptionID != "accept" {
		t.Fatalf("adapter decisions = %+v", decisions)
	}
	results := outboxCommandResults(t, index)
	var terminal *waystationv2.CommandResultFrame
	for _, result := range results {
		if result.GetCommandId() == "cmd-1" && result.GetState() == "succeeded" {
			terminal = result
		}
	}
	if terminal == nil {
		t.Fatalf("no succeeded command result: %+v", results)
	}
	var resultPayload struct {
		Status   string `json:"status"`
		Revision int64  `json:"revision"`
	}
	if err := json.Unmarshal([]byte(terminal.GetResultJson()), &resultPayload); err != nil {
		t.Fatal(err)
	}
	if resultPayload.Status != NoticeStatusResolved || resultPayload.Revision != 2 {
		t.Fatalf("command result = %s", terminal.GetResultJson())
	}
	if findNoticeEvent(outboxEventBatches(t, index), NoticeStatusResolved, 2) == nil {
		t.Fatal("resolved notice revision was not emitted as a notice_resolved event")
	}

	// Same commandId is served from the persistent dedupe record.
	runtime.handleCommand(context.Background(), nil, noticeCommand(snapshot.NoticeID, 1, "accept", "cmd-1"))
	if len(decisions) != 1 {
		t.Fatalf("duplicate command re-executed: %d decisions", len(decisions))
	}

	// A new commandId with the same old revision/option is an idempotent
	// success and must not call the harness again.
	runtime.handleCommand(context.Background(), nil, noticeCommand(snapshot.NoticeID, 1, "accept", "cmd-2"))
	results = outboxCommandResults(t, index)
	if result := lastCommandResult(results, "cmd-2"); result == nil || result.GetState() != "succeeded" {
		t.Fatalf("idempotent duplicate result = %+v", result)
	} else if !containsJSONField(result.GetResultJson(), "idempotent", true) {
		t.Fatalf("idempotent duplicate result json = %s", result.GetResultJson())
	}
	if len(decisions) != 1 {
		t.Fatalf("idempotent duplicate re-executed: %d decisions", len(decisions))
	}

	// A different option after resolution is notice_not_open.
	runtime.handleCommand(context.Background(), nil, noticeCommand(snapshot.NoticeID, 2, "decline", "cmd-3"))
	results = outboxCommandResults(t, index)
	result := lastCommandResult(results, "cmd-3")
	if result == nil || result.GetState() != "failed" || result.GetErrorCode() != "notice_not_open" {
		t.Fatalf("conflicting response result = %+v", result)
	}
}

func TestRuntimeNoticeRespondUnknownAndUnsupported(t *testing.T) {
	runtime, index, _ := newNoticeTestRuntime(t, true)
	runtime.handleCommand(context.Background(), nil, noticeCommand("missing", 1, "accept", "cmd-missing"))
	result := lastCommandResult(outboxCommandResults(t, index), "cmd-missing")
	if result == nil || result.GetState() != "failed" || result.GetErrorCode() != "notice_not_found" {
		t.Fatalf("unknown notice result = %+v", result)
	}

	runtime.approvalAvailable = false
	var decisions []NoticeDecision
	snapshot := openRuntimeNotice(t, runtime, &decisions)
	runtime.handleCommand(context.Background(), nil, noticeCommand(snapshot.NoticeID, 1, "accept", "cmd-unsupported"))
	result = lastCommandResult(outboxCommandResults(t, index), "cmd-unsupported")
	if result == nil || result.GetState() != "failed" || result.GetErrorCode() != "unsupported_capability" {
		t.Fatalf("unsupported result = %+v", result)
	}
	if len(decisions) != 0 {
		t.Fatalf("unsupported adapter executed a decision: %+v", decisions)
	}
}

// TestRuntimeNoticeNotDuplicatedByIncrementalPublish covers the v2 replacement
// for the v1 "incremental timeline keeps unseen notices" rule: a notice is
// published once as a durable event and later tail publications do not
// resurrect or duplicate it.
func TestRuntimeNoticeNotDuplicatedByIncrementalPublish(t *testing.T) {
	runtime, index, _ := newNoticeTestRuntime(t, true)
	var decisions []NoticeDecision
	openRuntimeNotice(t, runtime, &decisions)
	countNoticeEvents := func() int {
		count := 0
		for _, batch := range outboxEventBatches(t, index) {
			for _, event := range batch.GetEvents() {
				if event.GetType() == EventNoticeCreated {
					count++
				}
			}
		}
		return count
	}
	if got := countNoticeEvents(); got != 1 {
		t.Fatalf("open notice events = %d, want 1", got)
	}
	peer := newPeer(nil)
	before := len(outboxEventBatches(t, index))
	runtime.publishSessionEvents(context.Background(), peer, "ses-1", publishOptions{Final: true})
	runtime.publishSessionEvents(context.Background(), peer, "ses-1", publishOptions{Final: true})
	if got := countNoticeEvents(); got != 1 {
		t.Fatalf("tail publication duplicated the notice: %d notice events", got)
	}
	if after := len(outboxEventBatches(t, index)); after <= before {
		t.Fatalf("tail publication produced no event batches: before=%d after=%d", before, after)
	}
}

func lastCommandResult(results []*waystationv2.CommandResultFrame, commandID string) *waystationv2.CommandResultFrame {
	var last *waystationv2.CommandResultFrame
	for _, result := range results {
		if result.GetCommandId() == commandID {
			last = result
		}
	}
	return last
}

func containsJSONField(raw, field string, want any) bool {
	var value map[string]any
	if json.Unmarshal([]byte(raw), &value) != nil {
		return false
	}
	got, ok := value[field]
	if !ok {
		return false
	}
	switch typed := want.(type) {
	case bool:
		actual, ok := got.(bool)
		return ok && actual == typed
	case float64:
		actual, ok := got.(float64)
		return ok && actual == typed
	case string:
		actual, ok := got.(string)
		return ok && actual == typed
	default:
		return false
	}
}
