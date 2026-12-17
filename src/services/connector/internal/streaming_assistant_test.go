package internal

import (
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"
)

func TestAppServerTurnPublishesProgressiveAssistantDeltas(t *testing.T) {
	turn := newAppServerTurn(nil, NewNoticeManager(), "session-1")
	type delta struct {
		id    string
		text  string
		final bool
	}
	events := make(chan delta, 16)
	turn.onDelta = func(itemID, text string, final bool) {
		events <- delta{id: itemID, text: text, final: final}
	}
	turn.setThreadID("thread-1")

	first := json.RawMessage(`{"threadId":"thread-1","turnId":"turn-1","itemId":"msg_1","delta":"hello "}`)
	turn.onNotification("item/agentMessage/delta", first)
	second := json.RawMessage(`{"threadId":"thread-1","turnId":"turn-1","itemId":"msg_1","delta":"world"}`)
	turn.onNotification("item/agentMessage/delta", second)

	got := <-events
	if got.final || got.id != "msg_1" || got.text != "hello " {
		t.Fatalf("unexpected first delta %+v", got)
	}
	got = <-events
	if got.final || got.id != "msg_1" || got.text != "hello world" {
		t.Fatalf("unexpected accumulated delta %+v", got)
	}

	completed := json.RawMessage(`{"threadId":"thread-1","turn":{"id":"turn-1","status":"completed","items":[{"type":"agentMessage","id":"msg_1","text":"hello world"}]}}`)
	turn.onNotification("turn/completed", completed)
	got = <-events
	if !got.final || got.id != "msg_1" || got.text != "hello world" {
		t.Fatalf("unexpected final event %+v", got)
	}
	select {
	case <-turn.done:
	default:
		t.Fatal("turn/completed must finish the turn")
	}
}

// TestPublishStreamingAssistantEmitsProgressiveDeltas covers the v2 live
// streaming path: the unsent suffix of an assistant answer is emitted as
// assistant/delta events while the turn is still running, and an unmaterialized
// session never streams.
func TestPublishStreamingAssistantEmitsProgressiveDeltas(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := NewRuntime(Config{CodexHome: t.TempDir()}, State{DeviceID: "dev-1"}, index,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	session := &ParsedSession{SessionID: "ses-1", NativeSessionID: "native-1", HarnessKind: "codex"}
	peer := newPeer(nil)
	runtime.mu.Lock()
	runtime.peer = peer
	runtime.materialized["ses-1"] = true
	runtime.scan = ScanResult{ByID: map[string]*ParsedSession{"ses-1": session}, Sessions: []*ParsedSession{session}}
	runtime.mu.Unlock()

	runtime.publishStreamingAssistant("ses-1", "codex_msg_probe", "MOCK_CHUNK_1 ")
	time.Sleep(120 * time.Millisecond) // let the delta throttle window elapse
	runtime.publishStreamingAssistant("ses-1", "codex_msg_probe", "MOCK_CHUNK_1 MOCK_CHUNK_2")

	texts := make([]string, 0, 2)
	var lastOrdinal string
	for len(texts) < 2 {
		select {
		case frame := <-peer.send:
			batch := frame.GetEvents()
			if batch == nil || len(batch.GetEvents()) != 1 {
				continue
			}
			event := batch.GetEvents()[0]
			if event.GetType() != EventAssistantDelta {
				continue
			}
			delta := event.GetBody().GetAssistantDelta()
			if delta == nil || delta.GetChunk() == nil || delta.GetChunk().GetText() == nil {
				t.Fatalf("delta body = %+v", event.GetBody())
			}
			if event.GetMessageId() == "" || event.GetAttemptId() == "" {
				t.Fatalf("delta event lacks ids: %+v", event)
			}
			if event.GetSourceOrdinal() <= lastOrdinal {
				t.Fatalf("delta ordinal %q is not monotonic", event.GetSourceOrdinal())
			}
			lastOrdinal = event.GetSourceOrdinal()
			texts = append(texts, delta.GetChunk().GetText().GetText())
		case <-time.After(2 * time.Second):
			t.Fatalf("expected two live delta events, got %d", len(texts))
		}
	}
	if texts[0] != "MOCK_CHUNK_1 " || texts[1] != "MOCK_CHUNK_2" {
		t.Fatalf("progressive delta texts = %q", texts)
	}

	// A session nobody mirrors must not emit live frames.
	runtime.publishStreamingAssistant("ses-2", "codex_msg_other", "ignored")
	select {
	case frame := <-peer.send:
		t.Fatalf("unmaterialized session must not stream: %+v", frame)
	default:
	}
}
