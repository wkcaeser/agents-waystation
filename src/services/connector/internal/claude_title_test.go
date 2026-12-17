package internal

import (
	"os"
	"path/filepath"
	"testing"
)

func TestClaudeParserUsesGeneratedAiTitle(t *testing.T) {
	home := t.TempDir()
	const nativeID = "01a28254-e0b8-7ec8-a57e-922ad66e81e0"
	dir := filepath.Join(home, "projects", "-home-test-project")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, nativeID+".jsonl")
	content := `{"type":"user","sessionId":"` + nativeID + `","cwd":"/home/test/project","timestamp":"2026-12-17T04:48:51.131Z","message":{"role":"user","content":"first prompt"}}
{"type":"ai-title","sessionId":"` + nativeID + `","aiTitle":"Generated Claude title"}
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	session, err := ParseClaudeSession("device-1", home, path)
	if err != nil {
		t.Fatal(err)
	}
	if session.Title != "Generated Claude title" {
		t.Fatalf("Claude title = %q, want generated ai-title", session.Title)
	}
}
