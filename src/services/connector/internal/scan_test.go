package internal

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestCodexScannerTailsOnlyCompleteLines(t *testing.T) {
	cfg, state, index, path := setupCodexFixture(t)
	defer index.Close()
	scanner, err := NewCodexScanner(cfg, state, index)
	if err != nil {
		t.Fatal(err)
	}
	first, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	session := singleSession(t, first)
	if len(session.Items) != 4 {
		t.Fatalf("initial items = %d, want 4", len(session.Items))
	}
	harness := harnessByKind(first, "codex")
	if harness == nil {
		t.Fatalf("codex harness missing: %+v", first.Harnesses)
	}
	// The default fixture has no desktop host kind and always keeps Codex
	// image attachments.
	requireCapability(t, harness, "desktop_host", false)
	requireCapability(t, harness, "attachments", true)
	originalSize := fileSize(t, path)
	record, ok, err := index.FileOffset(path)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || record.Offset != originalSize {
		t.Fatalf("initial offset = %+v ok=%v, want %d", record, ok, originalSize)
	}

	complete := codexAgentMessageLine(5, "a2", "Second reply.") + "\n"
	partial := codexAgentMessageLine(6, "a3", "Third reply.")
	appendFile(t, path, complete+partial)

	second, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	session = second.ByID[session.SessionID]
	if session == nil || len(session.Items) != 5 {
		t.Fatalf("items after complete line = %d, want 5", len(session.Items))
	}
	if session.LatestNativeMsgID != "codex_a2" {
		t.Fatalf("latest msg id = %q, want codex_a2", session.LatestNativeMsgID)
	}
	record, ok, err = index.FileOffset(path)
	if err != nil {
		t.Fatal(err)
	}
	wantOffset := originalSize + int64(len(complete))
	if !ok || record.Offset != wantOffset {
		t.Fatalf("offset after partial line = %+v ok=%v, want %d", record, ok, wantOffset)
	}

	appendFile(t, path, "\n")
	third, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	session = third.ByID[session.SessionID]
	if session == nil || len(session.Items) != 6 {
		t.Fatalf("items after completing partial line = %d, want 6", len(session.Items))
	}
	record, _, err = index.FileOffset(path)
	if err != nil {
		t.Fatal(err)
	}
	if record.Offset != fileSize(t, path) {
		t.Fatalf("final offset = %d, want %d", record.Offset, fileSize(t, path))
	}
}

func TestCodexScannerResumesPersistedOffsetAfterReopen(t *testing.T) {
	cfg, state, index, path := setupCodexFixture(t)
	scanner, err := NewCodexScanner(cfg, state, index)
	if err != nil {
		t.Fatal(err)
	}
	first, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	session := singleSession(t, first)
	if err := index.Close(); err != nil {
		t.Fatal(err)
	}

	complete := codexAgentMessageLine(5, "a2", "After restart.") + "\n"
	appendFile(t, path, complete)

	reopened, err := OpenIndex(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	scanner, err = NewCodexScanner(cfg, state, reopened)
	if err != nil {
		t.Fatal(err)
	}
	second, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	session = second.ByID[session.SessionID]
	if session == nil || len(session.Items) != 5 {
		t.Fatalf("items after reopen = %d, want 5", len(session.Items))
	}
	record, ok, err := reopened.FileOffset(path)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || record.Offset != fileSize(t, path) {
		t.Fatalf("reopened offset = %+v ok=%v, want %d", record, ok, fileSize(t, path))
	}
}

func TestCodexScannerRebuildsAfterTruncateAndReplacement(t *testing.T) {
	cfg, state, index, path := setupCodexFixture(t)
	defer index.Close()
	scanner, err := NewCodexScanner(cfg, state, index)
	if err != nil {
		t.Fatal(err)
	}
	first, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	oldSession := singleSession(t, first)

	source, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(string(source), "\n")
	truncated := strings.Join(lines[:2], "")
	if err := os.WriteFile(path, []byte(truncated), 0o600); err != nil {
		t.Fatal(err)
	}
	second, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	session := second.ByID[oldSession.SessionID]
	if session == nil || len(session.Items) != 1 {
		t.Fatalf("items after truncate = %d, want 1", len(session.Items))
	}
	record, _, err := index.FileOffset(path)
	if err != nil {
		t.Fatal(err)
	}
	if record.Offset != int64(len(truncated)) {
		t.Fatalf("offset after truncate = %d, want %d", record.Offset, len(truncated))
	}

	replacement := `{"timestamp":"2026-11-08T01:00:00.000Z","ordinal":0,"type":"session_meta","payload":{"session_id":"replacement-native","timestamp":"2026-11-08T01:00:00.000Z","cwd":"/tmp/replacement"}}` + "\n" +
		`{"timestamp":"2026-11-08T01:00:01.000Z","ordinal":1,"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","id":"new-u1","content":[{"type":"text","text":"Replacement session."}]}}}` + "\n"
	if err := os.WriteFile(path, []byte(replacement), 0o600); err != nil {
		t.Fatal(err)
	}
	third, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	newSession := third.ByID[SessionID(state.DeviceID, HarnessID(state.DeviceID, "codex", cfg.CodexHome), "replacement-native")]
	if newSession == nil || len(newSession.Items) != 1 {
		t.Fatalf("replacement session = %+v", newSession)
	}
	if old := third.ByID[oldSession.SessionID]; old == nil || old.SourceState != "missing" {
		t.Fatalf("old session after replacement = %+v, want missing", old)
	}
	record, _, err = index.FileOffset(path)
	if err != nil {
		t.Fatal(err)
	}
	if record.SessionID != newSession.SessionID {
		t.Fatalf("offset session = %q, want %q", record.SessionID, newSession.SessionID)
	}
}

func TestCodexScannerUpdatesArchivePathWithoutDuplicate(t *testing.T) {
	cfg, state, index, path := setupCodexFixture(t)
	defer index.Close()
	scanner, err := NewCodexScanner(cfg, state, index)
	if err != nil {
		t.Fatal(err)
	}
	first, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	session := singleSession(t, first)
	archivedPath := filepath.Join(cfg.CodexHome, "archived_sessions", filepath.Base(path))
	if err := os.MkdirAll(filepath.Dir(archivedPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, archivedPath); err != nil {
		t.Fatal(err)
	}
	second, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Sessions) != 1 {
		t.Fatalf("sessions after archive = %d, want 1", len(second.Sessions))
	}
	archived := second.ByID[session.SessionID]
	if archived == nil || archived.SourceState != "archived" || archived.Path != archivedPath {
		t.Fatalf("archived session = %+v", archived)
	}
	if _, ok, err := index.FileOffset(path); err != nil || ok {
		t.Fatalf("old offset still exists: ok=%v err=%v", ok, err)
	}
	if _, ok, err := index.FileOffset(archivedPath); err != nil || !ok {
		t.Fatalf("archive offset missing: ok=%v err=%v", ok, err)
	}
}

func TestCodexScannerMarksMissingSession(t *testing.T) {
	cfg, state, index, path := setupCodexFixture(t)
	defer index.Close()
	scanner, err := NewCodexScanner(cfg, state, index)
	if err != nil {
		t.Fatal(err)
	}
	first, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	session := singleSession(t, first)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	second, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	missing := second.ByID[session.SessionID]
	if missing == nil || missing.SourceState != "missing" {
		t.Fatalf("missing session = %+v", missing)
	}
}

func TestCodexScannerAdvancesPastMalformedCompleteLine(t *testing.T) {
	cfg, state, index, path := setupCodexFixture(t)
	defer index.Close()
	scanner, err := NewCodexScanner(cfg, state, index)
	if err != nil {
		t.Fatal(err)
	}
	first, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	session := singleSession(t, first)
	appendFile(t, path, "{not-json}\n"+codexAgentMessageLine(5, "a2", "After quarantine.")+"\n")
	second, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	session = second.ByID[session.SessionID]
	if session == nil || len(session.Items) != 5 {
		t.Fatalf("items after malformed line = %d, want 5", len(session.Items))
	}
	record, _, err := index.FileOffset(path)
	if err != nil {
		t.Fatal(err)
	}
	if record.Offset != fileSize(t, path) {
		t.Fatalf("offset after malformed line = %d, want %d", record.Offset, fileSize(t, path))
	}
}

func TestCodexWatcherSignalsOnAppend(t *testing.T) {
	cfg, _, index, path := setupCodexFixture(t)
	defer index.Close()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	watcher, err := NewCodexWatcher(cfg.CodexHome, logger)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	notify := make(chan struct{}, 1)
	go watcher.Run(ctx, notify)
	appendFile(t, path, codexAgentMessageLine(5, "a2", "Watcher event.")+"\n")
	select {
	case <-notify:
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not signal after JSONL append")
	}
}

func setupCodexFixture(t *testing.T) (Config, State, *Index, string) {
	t.Helper()
	root := t.TempDir()
	stateDir := t.TempDir()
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
	cfg := Config{CodexHome: root, StateDir: stateDir, IntervalSec: 30}
	state := State{DeviceID: "device-1"}
	index, err := OpenIndex(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	return cfg, state, index, path
}

func singleSession(t *testing.T, result ScanResult) *ParsedSession {
	t.Helper()
	if len(result.Sessions) != 1 {
		t.Fatalf("sessions = %d, want 1", len(result.Sessions))
	}
	return result.Sessions[0]
}

func appendFile(t *testing.T, path, text string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(text); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}

func codexAgentMessageLine(ordinal int, id, text string) string {
	return `{"timestamp":"2026-11-08T00:00:05.000Z","ordinal":` + strconv.Itoa(ordinal) + `,"type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"` + id + `","content":[{"type":"text","text":"` + text + `"}]}}}`
}
