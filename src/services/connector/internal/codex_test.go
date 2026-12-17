package internal

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestParseCodexSession(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "sessions", "2026", "11", "08", "rollout-test.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	source, err := os.ReadFile("testdata/codex-session.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, source, 0o600); err != nil {
		t.Fatal(err)
	}
	session, err := ParseCodexSession("device-1", root, path)
	if err != nil {
		t.Fatal(err)
	}
	if session.NativeSessionID != "01a1ac56-b2f5-70a0-8cdf-be631e551a0a" {
		t.Fatalf("native session id = %q", session.NativeSessionID)
	}
	if session.Title != "Please inspect the build." {
		t.Fatalf("title = %q", session.Title)
	}
	if len(session.Items) != 4 {
		t.Fatalf("items = %d, want 4", len(session.Items))
	}
	if session.LatestNativeMsgID != "codex_a1" {
		t.Fatalf("latest msg id = %q", session.LatestNativeMsgID)
	}
	if !utf8.ValidString(session.Title) {
		t.Fatal("title is not valid UTF-8")
	}
}

// TestParseCodexNativeTurnMarkers guards the "session still running but shown
// as completed" bug: the rollout's explicit task_started/task_complete (and
// turn_aborted) markers must drive NativeTurnOpen, so a scanner pass in the
// middle of a turn cannot close it.
func TestParseCodexNativeTurnMarkers(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "sessions", "2026", "11", "08", "rollout-turn.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`{"timestamp":"2026-11-08T00:00:00Z","ordinal":0,"type":"session_meta","payload":{"session_id":"native-turn","cwd":"/tmp"}}`,
		`{"timestamp":"2026-11-08T00:00:01Z","ordinal":1,"type":"event_msg","payload":{"type":"task_started"}}`,
		`{"timestamp":"2026-11-08T00:00:02Z","ordinal":2,"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","id":"u1","content":[{"type":"text","text":"inspect"}]}}}`,
		`{"timestamp":"2026-11-08T00:00:03Z","ordinal":3,"type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"a1","content":[{"type":"text","text":"working"}]}}}`,
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	session, err := ParseCodexSession("device-1", root, path)
	if err != nil {
		t.Fatal(err)
	}
	if !session.NativeTurnOpen {
		t.Fatal("a rollout whose last marker is task_started must report an open native turn")
	}

	closed := strings.Join(append(lines, `{"timestamp":"2026-11-08T00:00:04Z","ordinal":4,"type":"event_msg","payload":{"type":"task_complete","last_agent_message":"done"}}`), "\n") + "\n"
	if err := os.WriteFile(path, []byte(closed), 0o600); err != nil {
		t.Fatal(err)
	}
	session, err = ParseCodexSession("device-1", root, path)
	if err != nil {
		t.Fatal(err)
	}
	if session.NativeTurnOpen {
		t.Fatal("task_complete must close the native turn")
	}

	aborted := strings.Join(append(lines, `{"timestamp":"2026-11-08T00:00:04Z","ordinal":4,"type":"event_msg","payload":{"type":"turn_aborted","reason":"interrupted"}}`), "\n") + "\n"
	if err := os.WriteFile(path, []byte(aborted), 0o600); err != nil {
		t.Fatal(err)
	}
	session, err = ParseCodexSession("device-1", root, path)
	if err != nil {
		t.Fatal(err)
	}
	if session.NativeTurnOpen {
		t.Fatal("turn_aborted must close the native turn")
	}
}

func TestParseCodexItemCreatedAt(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "sessions", "2026", "11", "08", "rollout-test.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	source, err := os.ReadFile("testdata/codex-session.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, source, 0o600); err != nil {
		t.Fatal(err)
	}
	session, err := ParseCodexSession("device-1", root, path)
	if err != nil {
		t.Fatal(err)
	}
	assertItemCreatedAt(t, findParsedByID(session.Items, "codex_u1"), time.Date(2026, 11, 8, 0, 0, 1, 0, time.UTC).UnixMilli())
	assertItemCreatedAt(t, findParsedByID(session.Items, "codex_r1"), time.Date(2026, 11, 8, 0, 0, 2, 0, time.UTC).UnixMilli())
	assertItemCreatedAt(t, findParsedByID(session.Items, "codex_a1"), time.Date(2026, 11, 8, 0, 0, 4, 0, time.UTC).UnixMilli())
}

func TestHarnessAndSessionIDsAreStable(t *testing.T) {
	h1 := HarnessID("device", "codex", "/tmp/codex")
	h2 := HarnessID("device", "codex", "/tmp/codex")
	if h1 != h2 {
		t.Fatal("harness id is not deterministic")
	}
	if SessionID("device", h1, "native") != SessionID("device", h2, "native") {
		t.Fatal("session id is not deterministic")
	}
	if SessionID("device", h1, "native-a") == SessionID("device", h1, "native-b") {
		t.Fatal("different native sessions must produce different ids")
	}
	if len(h1) != 36 {
		t.Fatalf("unexpected harness id: %s", h1)
	}
}
