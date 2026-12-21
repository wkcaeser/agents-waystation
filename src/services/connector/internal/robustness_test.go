package internal

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
)

func TestHarnessAwareWatchFilterRecognizesDSHCompressedSessions(t *testing.T) {
	cases := []struct {
		name   string
		file   string
		label  string
		op     fsnotify.Op
		expect bool
	}{
		{"dsh v4 zstd write", "session.v4.jsonl.zstd", "dsh", fsnotify.Write, true},
		{"dsh future version", "session.v5.jsonl.zstd", "dsh", fsnotify.Write, true},
		{"dsh future uncompressed", "session.v5.jsonl", "dsh", fsnotify.Write, true},
		{"dsh plain session", "session.jsonl", "dsh", fsnotify.Write, true},
		{"dsh unrelated write", "notes.txt", "dsh", fsnotify.Write, false},
		{"codex jsonl write", "rollout-1.jsonl", "codex", fsnotify.Write, true},
		{"codex ignores dsh zstd", "session.v4.jsonl.zstd", "codex", fsnotify.Write, false},
		{"dsh directory create", "projects", "dsh", fsnotify.Create, true},
	}
	for _, tc := range cases {
		got := isHarnessWatchEvent(tc.label, filepath.Join("/tmp", tc.file), tc.op)
		if got != tc.expect {
			t.Fatalf("%s: isHarnessWatchEvent = %v, want %v", tc.name, got, tc.expect)
		}
	}
	watcher := &CodexWatcher{label: "dsh"}
	if !watcher.isWatchEvent("/tmp/session.v4.jsonl.zstd", fsnotify.Write) {
		t.Fatal("DSH watcher did not accept session.v4.jsonl.zstd write")
	}
}

func chmodForTest(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Skipf("chmod unsupported: %v", err)
	}
}

func skipRootChmod(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
}

func TestCodexScannerKeepsSessionStateWhenWalkIsIncomplete(t *testing.T) {
	skipRootChmod(t)
	home := t.TempDir()
	writeCodexFixture(t, home)
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	scanner, err := NewCodexScanner(Config{CodexHome: home, WorkspaceRoots: []string{home}}, State{DeviceID: "dev-1"}, index)
	if err != nil {
		t.Fatal(err)
	}
	result, err := scanner.Scan(context.Background())
	if err != nil || len(result.Sessions) != 1 {
		t.Fatalf("initial scan = %+v err=%v", result.Sessions, err)
	}
	blocked := filepath.Join(home, "sessions", "2026", "11", "08")
	chmodForTest(t, blocked, 0o000)
	defer os.Chmod(blocked, 0o755)
	result, err = scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Sessions) != 1 || result.Sessions[0].SourceState != "available" {
		t.Fatalf("incomplete scan marked session missing: %+v", result.Sessions)
	}
}

func TestClaudeScannerKeepsSessionStateWhenWalkIsIncomplete(t *testing.T) {
	skipRootChmod(t)
	home, _ := copyClaudeFixture(t, "plain.jsonl")
	scanner, _ := newTestClaudeScanner(t, home)
	result, err := scanner.Scan(context.Background())
	if err != nil || len(result.Sessions) != 1 {
		t.Fatalf("initial scan = %+v err=%v", result.Sessions, err)
	}
	blocked := filepath.Join(home, "projects", "-tmp-claude-project")
	chmodForTest(t, blocked, 0o000)
	defer os.Chmod(blocked, 0o755)
	result, err = scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Sessions) != 1 || result.Sessions[0].SourceState != "available" {
		t.Fatalf("incomplete scan marked Claude session missing: %+v", result.Sessions)
	}
}

func TestDSHScannerReportsUnsupportedVersionAndKeepsState(t *testing.T) {
	skipRootChmod(t)
	home := t.TempDir()
	compressDSHJSONL(t, home, "session-11111111-1111-7111-8111-111111111111", dshFixtureLines())
	scanner, _ := newTestDSHScanner(t, home)
	result, err := scanner.Scan(context.Background())
	if err != nil || len(result.Sessions) != 1 {
		t.Fatalf("initial scan = %+v err=%v", result.Sessions, err)
	}
	// A future format file must be reported and must not make the existing
	// session look missing.
	futureDir := filepath.Join(home, "sessions", "--tmp-dsh-project--", "session-future")
	if err := os.MkdirAll(futureDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(futureDir, "session.v5.jsonl.zstd"), []byte("future"), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err = scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Sessions) != 1 || result.Sessions[0].SourceState != "available" {
		t.Fatalf("unsupported version marked existing session missing: %+v", result.Sessions)
	}
	unsupported := scanner.UnsupportedFiles()
	if len(unsupported) != 1 || unsupported["v5"] == "" {
		t.Fatalf("unsupported DSH files = %v", unsupported)
	}
	// A walk permission error also keeps the previous state.
	blocked := filepath.Join(home, "sessions", "--tmp-dsh-project--", "session-11111111-1111-7111-8111-111111111111")
	chmodForTest(t, blocked, 0o000)
	defer os.Chmod(blocked, 0o755)
	result, err = scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Sessions) != 1 || result.Sessions[0].SourceState != "available" {
		t.Fatalf("DSH walk error marked session missing: %+v", result.Sessions)
	}
}

func dshIdentityItem(t *testing.T, itemID, kind string, ordinal int, payload map[string]any) ParsedItem {
	t.Helper()
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return ParsedItem{ItemID: itemID, Kind: kind, Revision: 1, Ordinal: ordinal, PayloadJSON: encoded}
}

func dshIdentityTurn(t *testing.T, number, startOrdinal int) []ParsedItem {
	t.Helper()
	prefix := "t" + string(rune('0'+number))
	items := []ParsedItem{
		dshIdentityItem(t, "dsh_native_turn_start_"+prefix, "turn_start", startOrdinal, map[string]any{"turn": number}),
		dshIdentityItem(t, "dsh_native_user_"+prefix, "message", startOrdinal+1, map[string]any{
			"role": "user", "blocks": []map[string]any{{"type": "text", "text": "prompt " + prefix}}, "rpcId": "rpc-" + prefix,
		}),
		dshIdentityItem(t, "dsh_native_assistant_"+prefix, "message", startOrdinal+2, map[string]any{
			"role": "assistant", "blocks": []map[string]any{{"type": "text", "text": "answer " + prefix}},
		}),
		dshIdentityItem(t, "tool:call-"+prefix, "tool_call", startOrdinal+3, map[string]any{
			"toolName": "bash", "callId": "call-" + prefix, "status": "succeeded", "output": "ok",
		}),
		dshIdentityItem(t, "dsh_native_turn_end_"+prefix, "turn_end", startOrdinal+4, map[string]any{
			"turn": number, "reason": map[string]any{"kind": "completed"},
		}),
	}
	return items
}

func eventIDSet(drafts []*EventDraft) map[string]string {
	out := map[string]string{}
	for _, draft := range drafts {
		out[draft.Event.GetEventId()] = draft.Event.GetType()
	}
	return out
}

// TestDSHEventIDsStayStableWhenEarlierTurnIsInserted verifies that DSH event
// identity comes from native turn/item identities, not positional indices:
// inserting an earlier turn shifts ordering ordinals but must not change any
// event id of the later turn.
func TestDSHEventIDsStayStableWhenEarlierTurnIsInserted(t *testing.T) {
	later := dshIdentityTurn(t, 2, 1)
	session := &ParsedSession{SessionID: "ses-identity", NativeSessionID: "native-identity", HarnessKind: "dsh", Items: later}
	original, err := dshSessionEvents(session, converterContext{})
	if err != nil {
		t.Fatal(err)
	}
	originalIDs := eventIDSet(original)
	if len(originalIDs) == 0 {
		t.Fatal("no events generated")
	}
	combined := append(dshIdentityTurn(t, 1, 1), dshIdentityTurn(t, 2, 6)...)
	session2 := &ParsedSession{SessionID: "ses-identity", NativeSessionID: "native-identity", HarnessKind: "dsh", Items: combined}
	regenerated, err := dshSessionEvents(session2, converterContext{})
	if err != nil {
		t.Fatal(err)
	}
	regeneratedIDs := eventIDSet(regenerated)
	for id, eventType := range originalIDs {
		if regeneratedIDs[id] != eventType {
			t.Fatalf("event id %s (%s) changed after inserting an earlier turn; regenerated ids: %v", id, eventType, regeneratedIDs)
		}
	}
	// Ordering ordinals did move; only identity stayed stable.
	var originalOrdinal, regeneratedOrdinal string
	for _, draft := range original {
		if draft.Event.GetType() == EventTurnStart && draft.Event.GetSourceOrdinal() > originalOrdinal {
			originalOrdinal = draft.Event.GetSourceOrdinal()
		}
	}
	for _, draft := range regenerated {
		if draft.Event.GetType() == EventTurnStart && draft.Event.GetSourceOrdinal() > regeneratedOrdinal {
			regeneratedOrdinal = draft.Event.GetSourceOrdinal()
		}
	}
	if originalOrdinal == regeneratedOrdinal {
		t.Fatalf("source ordinals did not shift; test setup did not insert earlier items")
	}
}

func TestDSHAvailabilityRejectsUnavailableWebOwnedSession(t *testing.T) {
	root := t.TempDir()
	runtime := newDSHBridgeRuntimeForTest(t, root)
	fake := &fakeRuntimeBridge{}
	runtime.dshBridge = fake
	runtime.dshControl = true
	runtime.selectionOverrides = map[string]SessionSelection{"sid-web": {Web: true}}
	runtime.dshWeb = &dshWebClient{}
	runtime.dshWebCatalogAt = time.Now()
	runtime.dshWebCatalogErr = errors.New("dsh web unavailable")
	session := &ParsedSession{SessionID: "sid-web", NativeSessionID: "native-web", HarnessKind: "dsh", Cwd: root}
	_, err := runtime.runDSHResume(context.Background(), "cmd", "req", session, "hello", nil)
	if err == nil || commandFailureCode(err) != "session_busy" {
		t.Fatalf("web-owned unavailable error = %v, want session_busy", err)
	}
	if len(fake.starts) != 0 {
		t.Fatalf("bridge was used as a second writer: %+v", fake.starts)
	}
	runtime.Close()
}

func TestDSHWebResumePersistsSingleWriterOwnership(t *testing.T) {
	fake, _, cfg := newDSHWebFake(t)
	runtime := dshWebTestRuntime(t, cfg)
	session := runtime.scan.ByID["dsh-session-1"]
	if runtime.dshWebOwns(session.SessionID) {
		t.Fatal("session unexpectedly web-owned before first send")
	}
	result, err := runtime.runDSHResume(context.Background(), "cmd-1", "6f1f5a86-3c6d-4a26-9a31-5c1f9d3b7e42", session, "hello", nil)
	if err != nil || result.Status != "completed" {
		t.Fatalf("web send = %+v err=%v", result, err)
	}
	if !runtime.dshWebOwns(session.SessionID) {
		t.Fatal("using DSH Web did not persist session ownership")
	}
	selections, err := runtime.index.LoadSessionSelections()
	if err != nil || !selections[session.SessionID].Web {
		t.Fatalf("persisted selection = %+v err=%v", selections, err)
	}
	// Once Web is unavailable the same session must fail closed instead of
	// falling back to the headless CLI.
	runtime.dshWebMu.Lock()
	runtime.dshWebCatalogAt = time.Now()
	runtime.dshWebCatalogErr = errors.New("down")
	runtime.dshWebMu.Unlock()
	fake.mu.Lock()
	before := len(fake.payloads["session/prompt"])
	fake.mu.Unlock()
	_, err = runtime.runDSHResume(context.Background(), "cmd-2", "req-2", session, "again", nil)
	if err == nil || commandFailureCode(err) != "session_busy" {
		t.Fatalf("second send error = %v, want session_busy", err)
	}
	fake.mu.Lock()
	after := len(fake.payloads["session/prompt"])
	fake.mu.Unlock()
	if after != before {
		t.Fatal("failed closed path still called DSH Web prompt")
	}
	runtime.Close()
}

func TestDSHSelectionUpdatePreservesWebOwnership(t *testing.T) {
	_, _, cfg := newDSHWebFake(t)
	runtime := dshWebTestRuntime(t, cfg)
	runtime.persistSelection("dsh-session-1", SessionSelection{Model: "model-a", ReasoningEffort: "max", Web: true})
	harness := runtime.scan.Harness
	state, raw, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-sel", SessionId: "dsh-session-1", Kind: "selection.update",
		PayloadJson: `{"catalogRevision":"` + harness.GetConfigRevision() + `","selectionJson":"{\"permissionMode\":\"read-only\"}"}`,
	})
	if err != nil || state != "succeeded" {
		t.Fatalf("selection update = state %q raw=%s err=%v", state, raw, err)
	}
	selection, _ := runtime.selectionForSession("dsh-session-1")
	if !selection.Web {
		t.Fatalf("selection update cleared Web ownership: %+v", selection)
	}
	runtime.Close()
}

func TestDSHUnsupportedFileDoesNotFreezeOtherMissingSessions(t *testing.T) {
	home := t.TempDir()
	path := compressDSHJSONL(t, home, "session-11111111-1111-7111-8111-111111111111", dshFixtureLines())
	scanner, _ := newTestDSHScanner(t, home)
	result, err := scanner.Scan(context.Background())
	if err != nil || len(result.Sessions) != 1 {
		t.Fatalf("initial scan = %+v err=%v", result.Sessions, err)
	}
	futureDir := filepath.Join(home, "sessions", "--tmp-dsh-project--", "session-future")
	if err := os.MkdirAll(futureDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(futureDir, "session.v5.jsonl.zstd"), []byte("future"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The existing v4 session disappears while an unrelated future-format file
	// remains. It must still be marked missing rather than freezing every
	// session in the home.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	result, err = scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Sessions) != 1 || result.Sessions[0].SourceState != "missing" {
		t.Fatalf("deleted DSH session was not marked missing: %+v", result.Sessions)
	}
}

func TestFailedPathCoversOnlyAffectedSubtree(t *testing.T) {
	failed := map[string]struct{}{"/home/user/projects/bad": {}}
	if !failedPathCovers(failed, "/home/user/projects/bad/session.jsonl") {
		t.Fatal("failed directory did not cover child session")
	}
	if !failedPathCovers(failed, "/home/user/projects/bad") {
		t.Fatal("failed path did not cover itself")
	}
	if failedPathCovers(failed, "/home/user/projects/good/session.jsonl") {
		t.Fatal("failed directory froze an unrelated session")
	}
}
