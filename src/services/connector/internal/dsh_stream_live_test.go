package internal

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// TestLiveDSHAssistantStream is the live probe for the DSH Web `session/follow`
// wire (request payload, frame/chunk JSON, durable id agreement). It needs a
// running DSH Web Host with valid model credentials and creates (then archives)
// a throwaway session, so it only runs when explicitly requested:
//
//	WAYSTATION_LIVE_DSH=1 go test ./internal/ -run TestLiveDSHAssistantStream -v
func TestLiveDSHAssistantStream(t *testing.T) {
	if strings.TrimSpace(os.Getenv("WAYSTATION_LIVE_DSH")) == "" {
		t.Skip("set WAYSTATION_LIVE_DSH=1 to probe the live DSH Web Host")
	}
	home := envOr("DSH_HOME", "/home/user/.dsh")
	webURL := envOr("WAYSTATION_DSH_WEB_URL", "http://127.0.0.1:3080")
	cfg := Config{
		DSHHome: home, DSHWebURL: webURL,
		DSHWebTokenLog: envOr("WAYSTATION_DSH_WEB_TOKEN_LOG", ""),
		WorkspaceRoots: []string{"/home/user/projects"},
	}
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := NewRuntime(cfg, State{DeviceID: "live-dsh-probe"}, index,
		slog.New(slog.NewTextHandler(liveTestWriter{t: t}, &slog.HandlerOptions{Level: slog.LevelDebug})))
	// The catalog probe shells out to the real CLI; the live stream does not
	// need it.
	runtime.dshProbeFn = func(context.Context, Config) dshProbe { return dshProbe{Available: true} }
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	runtime.startDSHRemoteEvents(ctx)
	defer runtime.stopDSHRemoteEvents()
	peer := newV2TestPeer()
	runtime.mu.Lock()
	runtime.peer = peer
	runtime.mu.Unlock()
	waitLiveMuxReady(t, runtime)

	workspaceID, err := runtime.dshWeb.ensureWorkspace(ctx, "/home/user/projects")
	if err != nil {
		t.Fatalf("create workspace: %v", err)
	}
	nativeID, err := runtime.dshWeb.create(ctx, workspaceID, "session-live-stream-"+uuid.NewString())
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	harnessID := HarnessID(runtime.state.DeviceID, "dsh", dshSessionRoot(cfg.DSHHome))
	sessionID := SessionID(runtime.state.DeviceID, harnessID, nativeID)
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanupCancel()
		_ = runtime.dshWeb.cancel(cleanupCtx, nativeID)
		if err := runtime.dshWeb.call(cleanupCtx, "workspace/archiveSession", map[string]any{
			"request": map[string]any{"sessionId": nativeID, "stopActivity": true},
		}, nil); err != nil {
			t.Logf("archive probe session %s: %v", nativeID, err)
		}
	})
	if err := runtime.dshWeb.executePermission(ctx, nativeID, "danger-full-access"); err != nil {
		t.Logf("set probe permission: %v", err)
	}
	// Warm the DSH scanner and the reconcile snapshot exactly like the
	// Connector's scan loop: a cold full scan takes seconds and the streaming
	// path deliberately never starts one.
	scan, err := runtime.scanAll(ctx)
	if err != nil {
		t.Fatalf("warm scan: %v", err)
	}
	runtime.mu.Lock()
	runtime.scan = scan
	runtime.materialized[sessionID] = true
	runtime.mu.Unlock()

	// Turn 1: reasoning + text only.
	first := liveStreamOneTurn(t, runtime, peer, sessionID, nativeID,
		"请用两句中文回答：先说明你正在思考，再给出 1+1 的结果。不要使用任何工具。")
	if !first.streamed {
		t.Fatal("first live turn published no text")
	}
	t.Logf("turn 1 streamed text: %q (reasoning: %v, steps: %v)", first.text, first.reasoning, first.steps)

	// Turn 2: a tool call, so the Host's step numbering and the converter's
	// step indexes diverge; the deltas must still land on the durable ids.
	second := liveStreamOneTurn(t, runtime, peer, sessionID, nativeID,
		"先用 bash 工具执行 `echo live-probe`，然后用一句话回答这个命令的输出。不要使用其他工具。")
	if !second.streamed {
		t.Fatal("second live turn published no text")
	}
	t.Logf("turn 2 streamed text: %q (reasoning: %v, steps: %v)", second.text, second.reasoning, second.steps)
}

type liveStreamTurn struct {
	text      string
	reasoning bool
	streamed  bool
	logged    bool
	steps     map[string]struct{}
}

// liveStreamOneTurn opens a follow stream, runs one prompt to completion, and
// verifies every streamed step has a durable assistant/message settlement
// carrying the same turn/step pair.
func liveStreamOneTurn(t *testing.T, runtime *Runtime, peer *wsPeer, sessionID, nativeID, prompt string) liveStreamTurn {
	t.Helper()
	// Drop frames a previous turn left in the queue so this turn only counts its
	// own deltas.
	for {
		select {
		case <-peer.send:
			continue
		default:
		}
		break
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	stream := runtime.startDSHWebAssistantStream(ctx, sessionID, nativeID)
	if stream == nil {
		t.Fatal("live assistant stream did not open against the DSH Web Host")
	}
	defer stream.Stop()
	if err := runtime.dshWeb.prompt(ctx, nativeID, prompt, "prompt-"+uuid.NewString(), nil); err != nil {
		t.Fatalf("prompt: %v", err)
	}
	result := liveStreamTurn{steps: map[string]struct{}{}}
	collect := func(frame *waystationv2.ConnectorFrame) {
		for _, event := range frame.GetEvents().GetEvents() {
			if event.GetType() != EventAssistantDelta {
				continue
			}
			if event.GetTurnId() == "" || event.GetStepId() == "" {
				t.Fatalf("live delta without durable turn/step: %v", event)
			}
			if want := ProvisionalStreamMessagePrefix + event.GetTurnId() + ":" + event.GetStepId(); event.GetMessageId() != want {
				t.Fatalf("delta message id = %q, want %q", event.GetMessageId(), want)
			}
			result.steps[event.GetTurnId()+"|"+event.GetStepId()] = struct{}{}
			if !result.logged {
				result.logged = true
				t.Logf("first live delta event: %s", event.String())
			}
			delta := event.GetBody().GetAssistantDelta()
			if delta == nil || delta.GetChunk() == nil {
				t.Fatalf("delta chunk missing: %v", event)
			}
			switch chunk := delta.GetChunk().GetChunk().(type) {
			case *waystationv2.ContentDelta_Text:
				result.text += chunk.Text.GetText()
				result.streamed = true
			case *waystationv2.ContentDelta_Reasoning:
				if chunk.Reasoning.GetText() != "" {
					result.reasoning = true
				}
			}
		}
	}
	idle := make(chan error, 1)
	go func() {
		for {
			wait, err := runtime.dshWeb.wait(ctx, nativeID, 10*time.Second)
			if err != nil {
				idle <- err
				return
			}
			if wait.Reason == "idle" {
				idle <- nil
				return
			}
		}
	}()
	deadline := time.After(180 * time.Second)
	for {
		select {
		case frame := <-peer.send:
			collect(frame)
		case err := <-idle:
			if err != nil {
				t.Fatalf("wait: %v", err)
			}
			// Drain deltas published around the settling checkpoint.
			for {
				select {
				case frame := <-peer.send:
					collect(frame)
					continue
				default:
				}
				break
			}
			goto settled
		case <-deadline:
			t.Fatalf("live turn never settled (published steps: %v, reasoning: %v)", result.steps, result.reasoning)
		}
	}

settled:
	if !result.streamed {
		t.Fatalf("live turn published no text (steps: %v)", result.steps)
	}
	// Give the last checkpoint flush a moment to settle.
	time.Sleep(500 * time.Millisecond)
	// The durable settlement must carry the same turn/step pair the provisional
	// deltas used; that is exactly what the client fold merges on.
	session := runtime.dshStreamSession(ctx, sessionID)
	if session == nil {
		t.Fatal("probe session never appeared in the DSH scan")
	}
	drafts, err := dshSessionEvents(session, converterContext{Running: false, FallbackTS: session.UpdatedAtMS})
	if err != nil {
		t.Fatal(err)
	}
	settledPairs := map[string]struct{}{}
	for _, draft := range drafts {
		if draft.Event.GetType() != EventAssistantMessage {
			continue
		}
		settledPairs[draft.Event.GetTurnId()+"|"+draft.Event.GetStepId()] = struct{}{}
	}
	for key := range result.steps {
		if _, ok := settledPairs[key]; !ok {
			t.Fatalf("streamed step %s has no durable assistant/message settlement (all settled: %v)", key, settledPairs)
		}
	}
	return result
}

// liveTestWriter forwards connector logs into the test output.
type liveTestWriter struct{ t *testing.T }

func (w liveTestWriter) Write(data []byte) (int, error) {
	w.t.Log(strings.TrimRight(string(data), "\n"))
	return len(data), nil
}

func waitLiveMuxReady(t *testing.T, runtime *Runtime) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.dshEvents == nil {
			t.Fatal("runtime has no DSH event stream")
		}
		runtime.dshEvents.mu.Lock()
		ready := runtime.dshEvents.clientID != ""
		runtime.dshEvents.mu.Unlock()
		if ready {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("DSH event mux never became ready")
}
