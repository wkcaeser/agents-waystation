package internal

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseCodexSessionCapturesLastTurnControlSettings(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "sessions", "2026", "11", "08", "rollout-control.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"timestamp":"2026-11-08T00:00:00Z","ordinal":1,"type":"session_meta","payload":{"session_id":"01a1ba40-5b55-7101-8db3-f63e629d2e0d","timestamp":"2026-11-08T00:00:00Z","cwd":"/workspace"}}
{"timestamp":"2026-11-08T00:00:01Z","ordinal":2,"type":"turn_context","payload":{"model":"model-a","effort":"low","sandbox_policy":{"type":"read-only"}}}
{"timestamp":"2026-11-08T00:00:02Z","ordinal":3,"type":"turn_context","payload":{"model":"model-b","effort":"max","sandbox_policy":{"type":"workspace-write"}}}
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	session, err := ParseCodexSession("device-1", root, path)
	if err != nil {
		t.Fatal(err)
	}
	if session.Model != "model-b" || session.ReasoningEffort != "max" || session.PermissionMode != "workspace-write" {
		t.Fatalf("session controls = model %q effort %q permission %q", session.Model, session.ReasoningEffort, session.PermissionMode)
	}
}

func TestIndexPersistsSessionControlSettings(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	want := &ParsedSession{
		SessionID: "ses-1", NativeSessionID: "native-1", HarnessKind: "codex", Path: "/tmp/session.jsonl",
		Title: "Title", Cwd: "/workspace", Model: "model-a", ReasoningEffort: "low", PermissionMode: "read-only",
		UpdatedAtMS: 1, SourceState: "available",
	}
	if err := index.SaveSession(want); err != nil {
		t.Fatal(err)
	}
	sessions, err := index.LoadSessions()
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("sessions = %d", len(sessions))
	}
	got := sessions[0]
	if got.Model != want.Model || got.ReasoningEffort != want.ReasoningEffort || got.PermissionMode != want.PermissionMode {
		t.Fatalf("loaded controls = model %q effort %q permission %q", got.Model, got.ReasoningEffort, got.PermissionMode)
	}
}
