package internal

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func seedCodexHistoryDB(t *testing.T, codexHome, threadID string, items []map[string]any) {
	t.Helper()
	if err := os.MkdirAll(codexHome, 0o755); err != nil {
		t.Fatal(err)
	}
	stateDB, err := sql.Open("sqlite", filepath.Join(codexHome, "state_5.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stateDB.Exec(`CREATE TABLE threads (
		id TEXT PRIMARY KEY, title TEXT, cwd TEXT, model TEXT, reasoning_effort TEXT,
		created_at_ms INTEGER, updated_at_ms INTEGER, archived INTEGER, rollout_path TEXT)`); err != nil {
		t.Fatal(err)
	}
	rollout := filepath.Join(codexHome, "sessions", "2026", "11", "08", "rollout-missing-"+threadID+".jsonl")
	if _, err := stateDB.Exec(`INSERT INTO threads(id,title,cwd,model,reasoning_effort,created_at_ms,updated_at_ms,archived,rollout_path)
		VALUES(?,?,?,?,?,?,?,0,?)`, threadID, "Recovered thread", "/work", "gpt-5", "high", 1, 1_794_000_000_000, rollout); err != nil {
		t.Fatal(err)
	}
	stateDB.Close()

	historyDB, err := sql.Open("sqlite", filepath.Join(codexHome, "thread_history_1.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := historyDB.Exec(`CREATE TABLE thread_items (
		thread_id TEXT, item_id TEXT, item_type TEXT, item_json TEXT,
		created_at_ms INTEGER, rollout_ordinal INTEGER, updated_at_ordinal INTEGER)`); err != nil {
		t.Fatal(err)
	}
	for index, item := range items {
		raw, _ := json.Marshal(item)
		if _, err := historyDB.Exec(`INSERT INTO thread_items(thread_id,item_id,item_type,item_json,created_at_ms,rollout_ordinal,updated_at_ordinal)
			VALUES(?,?,?,?,?,?,?)`, threadID, item["id"], item["type"], string(raw), 1_794_000_000_000+int64(index)*1000, index+1, index+1); err != nil {
			t.Fatal(err)
		}
	}
	historyDB.Close()
}

func TestLoadCodexHistoryFromSQLite(t *testing.T) {
	home := t.TempDir()
	threadID := "01a1b729-5a5d-7511-be98-68294bad5ed3"
	seedCodexHistoryDB(t, home, threadID, []map[string]any{
		{"type": "userMessage", "id": "u1", "content": []map[string]any{{"type": "text", "text": "build it"}}},
		{"type": "reasoning", "id": "r1", "summary": []string{"think"}},
		{"type": "commandExecution", "id": "c1", "command": "/bin/bash -c 'go test ./...'", "cwd": "/work", "status": "completed", "aggregatedOutput": "ok", "exitCode": 0},
		{"type": "agentMessage", "id": "a1", "text": "done"},
	})
	items, meta, err := loadCodexHistory(home, threadID)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 4 {
		t.Fatalf("items = %d, want 4", len(items))
	}
	if meta.Title != "Recovered thread" || meta.UpdatedAtMS != 1_794_000_000_000 {
		t.Fatalf("meta = %+v", meta)
	}
	session := &ParsedSession{SessionID: "sess", NativeSessionID: threadID, HarnessKind: "codex", Items: items, UpdatedAtMS: meta.UpdatedAtMS}
	drafts, err := codexSessionEvents(session, converterContext{FallbackTS: meta.UpdatedAtMS})
	if err != nil {
		t.Fatal(err)
	}
	types := make([]string, 0, len(drafts))
	for _, draft := range drafts {
		types = append(types, draft.Event.GetType())
	}
	for _, want := range []string{"turn/start", "user/message", "assistant/message", "tool/call", "tool/result", "turn/end"} {
		found := false
		for _, got := range types {
			if got == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("drafts %v missing %s", types, want)
		}
	}
}

func TestCodexScannerDiscoversSQLiteOnlyThread(t *testing.T) {
	home := t.TempDir()
	threadID := "01a1af1f-f60b-7c31-a204-da8f71afacf2"
	seedCodexHistoryDB(t, home, threadID, []map[string]any{
		{"type": "userMessage", "id": "u1", "content": []map[string]any{{"type": "text", "text": "hello"}}},
	})
	if err := os.MkdirAll(filepath.Join(home, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	scanner, err := NewCodexScanner(Config{CodexHome: home}, State{DeviceID: "dev-1"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	scanner.versionChecked = true
	scanner.catalogChecked = true
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	result, err := scanner.Scan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var found *ParsedSession
	for _, session := range result.Sessions {
		if session.NativeSessionID == threadID {
			found = session
		}
	}
	if found == nil {
		t.Fatalf("sqlite-only thread not discovered: %d sessions", len(result.Sessions))
	}
	if found.SourceState != "available" {
		t.Fatalf("source state = %q, want available", found.SourceState)
	}
	items, _, err := loadCodexHistory(home, threadID)
	if err != nil || len(items) != 1 {
		t.Fatalf("history items = %d, err = %v", len(items), err)
	}
}
