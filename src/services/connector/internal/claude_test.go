package internal

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func copyClaudeFixture(t *testing.T, name string) (string, string) {
	t.Helper()
	home := t.TempDir()
	dir := filepath.Join(home, "projects", "-tmp-claude-project")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join("testdata", "claude", name))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "session-"+strings.TrimSuffix(name, ".jsonl")+".jsonl")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return home, path
}

func claudeTestProbe(context.Context, Config) claudeProbe {
	return claudeProbe{Available: true, Version: "2.1.319 (Claude Code)", Control: true, SupportsSessionID: true}
}

func newTestClaudeScanner(t *testing.T, home string) (*ClaudeScanner, *Index) {
	t.Helper()
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = index.Close() })
	scanner, err := NewClaudeScanner(Config{ClaudeHome: home, WorkspaceRoots: []string{home}}, State{DeviceID: "dev-1"}, index, claudeTestProbe)
	if err != nil {
		t.Fatal(err)
	}
	return scanner, index
}

func findClaudeItem(session *ParsedSession, itemID string) *ParsedItem {
	for i := range session.Items {
		if session.Items[i].ItemID == itemID {
			return &session.Items[i]
		}
	}
	return nil
}

func TestParseClaudePlainSession(t *testing.T) {
	home, path := copyClaudeFixture(t, "plain.jsonl")
	session, err := ParseClaudeSession("dev-1", home, path)
	if err != nil {
		t.Fatal(err)
	}
	if session.HarnessKind != "claude" || session.NativeSessionID != "11111111-1111-7111-8111-111111111111" {
		t.Fatalf("session identity = kind %q native %q", session.HarnessKind, session.NativeSessionID)
	}
	if session.Title != "Refactor the widget" || session.Cwd != "/tmp/claude-project" || session.Model != "claude-sonnet-4" {
		t.Fatalf("session metadata = title %q cwd %q model %q", session.Title, session.Cwd, session.Model)
	}
	kinds := make([]string, 0, len(session.Items))
	for _, item := range session.Items {
		kinds = append(kinds, item.Kind)
	}
	if strings.Join(kinds, ",") != "message,reasoning,message" {
		t.Fatalf("item kinds = %v", kinds)
	}
	var userPayload struct {
		Role   string `json:"role"`
		Blocks []struct {
			Text string `json:"text"`
		} `json:"blocks"`
	}
	if err := json.Unmarshal(session.Items[0].PayloadJSON, &userPayload); err != nil || userPayload.Role != "user" || userPayload.Blocks[0].Text != "Please refactor the widget" {
		t.Fatalf("user payload = %s err=%v", session.Items[0].PayloadJSON, err)
	}
	if session.LatestNativeMsgID == "" || session.UpdatedAtMS == 0 {
		t.Fatalf("latest/updated = %q/%d", session.LatestNativeMsgID, session.UpdatedAtMS)
	}
}

func TestParseClaudeMessageCreatedAt(t *testing.T) {
	home, path := copyClaudeFixture(t, "plain.jsonl")
	session, err := ParseClaudeSession("dev-1", home, path)
	if err != nil {
		t.Fatal(err)
	}
	userAt := time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC).UnixMilli()
	assistantAt := time.Date(2026, 11, 8, 10, 0, 1, 0, time.UTC).UnixMilli()
	assertItemCreatedAt(t, findClaudeItem(session, "claude_u-1"), userAt)
	assertItemCreatedAt(t, findClaudeItem(session, "claude_a-1_text_0"), assistantAt)
	assertItemCreatedAt(t, findClaudeItem(session, "claude_a-1_thinking_0"), assistantAt)
}

func TestParseClaudeToolUseAndResultMerge(t *testing.T) {
	home, path := copyClaudeFixture(t, "tools.jsonl")
	session, err := ParseClaudeSession("dev-1", home, path)
	if err != nil {
		t.Fatal(err)
	}
	tool := findClaudeItem(session, "tool:toolu_1")
	if tool == nil {
		t.Fatalf("tool item missing from %+v", session.Items)
	}
	if tool.Kind != "tool_call" || tool.Revision != 2 {
		t.Fatalf("tool item = %+v", tool)
	}
	var payload map[string]any
	if err := json.Unmarshal(tool.PayloadJSON, &payload); err != nil {
		t.Fatal(err)
	}
	if payload["toolName"] != "Bash" || payload["status"] != "completed" || !strings.Contains(payload["output"].(string), "file.txt") {
		t.Fatalf("tool payload = %+v", payload)
	}
	if payload["isError"] != false {
		t.Fatalf("tool error flag = %v", payload["isError"])
	}
}

func TestParseClaudeUnknownAndMalformedLines(t *testing.T) {
	home, path := copyClaudeFixture(t, "unknown.jsonl")
	session, _, stats, err := parseClaudeSessionFile("dev-1", home, path)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Malformed != 1 {
		t.Fatalf("malformed lines = %d, want 1", stats.Malformed)
	}
	rawCount := 0
	for _, item := range session.Items {
		if item.Kind == "raw" {
			rawCount++
		}
	}
	if rawCount < 2 {
		t.Fatalf("raw items = %d, items=%+v", rawCount, session.Items)
	}
	last := session.Items[len(session.Items)-1]
	if last.Kind != "message" || !strings.Contains(string(last.PayloadJSON), "Recovered after a malformed line") {
		t.Fatalf("last item = %+v", last)
	}
	if session.Title != "Unknown events stay visible" {
		t.Fatalf("title = %q", session.Title)
	}
}

func TestClaudeScannerIncrementalNoDuplicatesAndMissing(t *testing.T) {
	home, path := copyClaudeFixture(t, "plain.jsonl")
	scanner, _ := newTestClaudeScanner(t, home)
	first, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Harnesses) != 1 || first.Harnesses[0].GetKind() != "claude" {
		t.Fatalf("harnesses = %+v", first.Harnesses)
	}
	if len(first.Sessions) != 1 {
		t.Fatalf("sessions = %d", len(first.Sessions))
	}
	before := len(first.Sessions[0].Items)

	appendLine := `{"type":"assistant","uuid":"a-2","parentUuid":"a-1","sessionId":"11111111-1111-7111-8111-111111111111","cwd":"/tmp/claude-project","timestamp":"2026-11-08T10:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Second answer."}]}}` + "\n"
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(appendLine); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()

	second, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	session := second.Sessions[0]
	if len(session.Items) != before+1 {
		t.Fatalf("items after append = %d, want %d", len(session.Items), before+1)
	}
	if session.Title != "Refactor the widget" {
		t.Fatalf("title after incremental append = %q", session.Title)
	}
	if findClaudeItem(session, "claude_u-1") == nil || findClaudeItem(session, "claude_a-1_text_0") == nil {
		t.Fatalf("old items disappeared: %+v", session.Items)
	}

	// Re-reading the same append through a fresh offset must not duplicate the
	// item; an unchanged scan is also idempotent.
	third, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(third.Sessions[0].Items) != before+1 {
		t.Fatalf("unchanged scan items = %d", len(third.Sessions[0].Items))
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	fourth, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if fourth.Sessions[0].SourceState != "missing" {
		t.Fatalf("source state after remove = %q", fourth.Sessions[0].SourceState)
	}
}

func TestClaudeSessionCwdStaysAtProjectWorkspace(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "projects", "-tmp-project")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	nativeID := "66666666-6666-7666-8666-666666666666"
	path := filepath.Join(dir, nativeID+".jsonl")
	lines := []string{
		`{"type":"user","uuid":"u-1","sessionId":"` + nativeID + `","cwd":"/tmp/project","timestamp":"2026-12-17T09:00:00Z","message":{"role":"user","content":"go"}}`,
		`{"type":"assistant","uuid":"a-1","parentUuid":"u-1","sessionId":"` + nativeID + `","cwd":"/tmp/project/src","timestamp":"2026-12-17T09:00:01Z","message":{"id":"msg_1","role":"assistant","model":"claude-sonnet","stop_reason":"end_turn","content":[{"type":"text","text":"done"}]}}`,
		`{"type":"user","uuid":"u-2","parentUuid":"a-1","sessionId":"` + nativeID + `","cwd":"/tmp/project/src/deep","timestamp":"2026-12-17T09:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok","is_error":false}]}}`,
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	session, err := ParseClaudeSession("dev-1", home, path)
	if err != nil {
		t.Fatal(err)
	}
	if session.Cwd != "/tmp/project" {
		t.Fatalf("session cwd = %q, want initial project workspace", session.Cwd)
	}

	scanner, index := newTestClaudeScanner(t, home)
	first, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Sessions) != 1 || first.Sessions[0].Cwd != "/tmp/project" {
		t.Fatalf("scanned cwd = %+v", first.Sessions)
	}
	appendLine := `{"type":"assistant","uuid":"a-2","parentUuid":"u-2","sessionId":"` + nativeID + `","cwd":"/tmp/project/src/other","timestamp":"2026-12-17T09:00:03Z","message":{"id":"msg_2","role":"assistant","model":"claude-sonnet","stop_reason":"end_turn","content":[{"type":"text","text":"done again"}]}}` + "\n"
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(appendLine); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
	second, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Sessions) != 1 || second.Sessions[0].Cwd != "/tmp/project" {
		t.Fatalf("incremental cwd = %+v", second.Sessions)
	}

	stale := *second.Sessions[0]
	stale.Cwd = "/tmp/project/src/other"
	if err := index.SaveSession(&stale); err != nil {
		t.Fatal(err)
	}
	reloaded, err := NewClaudeScanner(Config{ClaudeHome: home, WorkspaceRoots: []string{home}}, State{DeviceID: "dev-1"}, index, claudeTestProbe)
	if err != nil {
		t.Fatal(err)
	}
	if cached := reloaded.byID[session.SessionID]; cached == nil || cached.Cwd != "/tmp/project" {
		t.Fatalf("repaired cached cwd = %+v", cached)
	}
}

func TestClaudeScannerIncrementalToolResultUpdate(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "projects", "-tmp-claude-project")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "session-tools.jsonl")
	lines := strings.Split(strings.TrimSpace(`{"type":"user","uuid":"u-1","sessionId":"22222222-2222-7222-8222-222222222222","cwd":"/tmp/claude-project","timestamp":"2026-11-08T10:00:00Z","message":{"role":"user","content":"List the files"}}
{"type":"assistant","uuid":"a-1","parentUuid":"u-1","sessionId":"22222222-2222-7222-8222-222222222222","cwd":"/tmp/claude-project","timestamp":"2026-11-08T10:00:01Z","message":{"role":"assistant","model":"claude-sonnet-4","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls"}}]}}`), "\n")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	scanner, _ := newTestClaudeScanner(t, home)
	first, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	tool := findClaudeItem(first.Sessions[0], "tool:toolu_1")
	if tool == nil || tool.Revision != 1 {
		t.Fatalf("initial tool = %+v", tool)
	}
	resultLine := `{"type":"user","uuid":"u-2","parentUuid":"a-1","sessionId":"22222222-2222-7222-8222-222222222222","cwd":"/tmp/claude-project","timestamp":"2026-11-08T10:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"file.txt","is_error":false}]}}` + "\n"
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(resultLine); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
	second, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	tool = findClaudeItem(second.Sessions[0], "tool:toolu_1")
	if tool == nil || tool.Revision != 2 || !strings.Contains(string(tool.PayloadJSON), "file.txt") {
		t.Fatalf("updated tool = %+v", tool)
	}
}

// Claude creates the transcript before writing the first user prompt. A scan
// that catches only the preliminary records must not freeze the placeholder
// title once the prompt lands in a later append.
func TestClaudeScannerReplacesPlaceholderTitleWithFirstPrompt(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "projects", "-tmp-claude-project")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	const nativeID = "44444444-4444-7444-8444-444444444444"
	path := filepath.Join(dir, "session-placeholder.jsonl")
	preliminary := strings.Join([]string{
		`{"type":"api-request-route","provider":"customEndpoint","sessionId":"` + nativeID + `"}`,
		`{"type":"queue-operation","operation":"enqueue","timestamp":"2026-11-08T10:00:00Z","sessionId":"` + nativeID + `"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(preliminary), 0o600); err != nil {
		t.Fatal(err)
	}
	scanner, _ := newTestClaudeScanner(t, home)
	first, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Sessions) != 1 {
		t.Fatalf("sessions = %d", len(first.Sessions))
	}
	if first.Sessions[0].Title != "Claude session 44444444" {
		t.Fatalf("preliminary title = %q", first.Sessions[0].Title)
	}
	appendToFile := func(line string) {
		t.Helper()
		file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.WriteString(line); err != nil {
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
	}
	appendToFile(`{"type":"user","uuid":"u-1","sessionId":"` + nativeID + `","cwd":"/tmp/claude-project","timestamp":"2026-11-08T10:00:01Z","message":{"role":"user","content":[{"type":"text","text":"Fix the session title"}]}}` + "\n")
	second, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if second.Sessions[0].Title != "Fix the session title" {
		t.Fatalf("title after first prompt = %q", second.Sessions[0].Title)
	}
	appendToFile(`{"type":"user","uuid":"u-2","parentUuid":"u-1","sessionId":"` + nativeID + `","cwd":"/tmp/claude-project","timestamp":"2026-11-08T10:00:02Z","message":{"role":"user","content":[{"type":"text","text":"A later follow-up"}]}}` + "\n")
	third, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if third.Sessions[0].Title != "Fix the session title" {
		t.Fatalf("title after later prompt = %q", third.Sessions[0].Title)
	}
}

func TestParseClaudeCombinesTextBlocksPerMessage(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "projects", "-tmp-claude-project")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "multi-text.jsonl")
	line := `{"type":"user","uuid":"u-1","sessionId":"33333333-3333-7333-8333-333333333333","cwd":"/tmp/claude-project","timestamp":"2026-11-08T10:00:00Z","message":{"role":"user","content":[{"type":"text","text":"看图"},{"type":"text","text":"This is an image marker."}]}}` + "\n"
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	session, err := ParseClaudeSession("dev-1", home, path)
	if err != nil {
		t.Fatal(err)
	}
	messages := 0
	for _, item := range session.Items {
		if item.Kind == "message" && item.ItemID == "claude_u-1_text_0" {
			messages++
			var payload struct {
				Role   string `json:"role"`
				Blocks []struct {
					Text string `json:"text"`
				} `json:"blocks"`
			}
			if err := json.Unmarshal(item.PayloadJSON, &payload); err != nil {
				t.Fatal(err)
			}
			if payload.Role != "user" || len(payload.Blocks) != 2 || payload.Blocks[1].Text != "This is an image marker." {
				t.Fatalf("payload = %s", item.PayloadJSON)
			}
		}
	}
	if messages != 1 {
		t.Fatalf("message items = %d, items=%+v", messages, session.Items)
	}
}

func TestParseClaudeInlineImageMaterializesPrivateFile(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "projects", "-tmp-claude-project")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "image.jsonl")
	line := `{"type":"user","uuid":"u-image","sessionId":"44444444-4444-7444-8444-444444444444","cwd":"/tmp/claude-project","timestamp":"2026-11-09T10:00:00Z","message":{"role":"user","content":[{"type":"text","text":"look"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAusB9Y9Zl9sAAAAASUVORK5CYII="}}]}}` + "\n"
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	session, err := ParseClaudeSession("dev-1", home, path)
	if err != nil {
		t.Fatal(err)
	}
	var message *ParsedItem
	for index := range session.Items {
		if session.Items[index].Kind == "message" {
			message = &session.Items[index]
			break
		}
	}
	if message == nil {
		t.Fatal("message item missing")
	}
	var payload struct {
		Blocks []struct {
			Type string `json:"type"`
			Path string `json:"path"`
			Mime string `json:"mime"`
		} `json:"blocks"`
	}
	if err := json.Unmarshal(message.PayloadJSON, &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Blocks) != 2 || payload.Blocks[1].Type != "image" || payload.Blocks[1].Mime != "image/png" || payload.Blocks[1].Path == "" {
		t.Fatalf("payload blocks = %+v", payload.Blocks)
	}
	info, err := os.Stat(payload.Blocks[1].Path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("materialized image stat = %#v err=%v", info, err)
	}
	_ = os.Remove(payload.Blocks[1].Path)
}

func TestParseClaudeSkipsMetaTurnCompanionUserEvents(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "projects", "-tmp-project")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	lines := `{"type":"user","uuid":"u1","sessionId":"55555555-5555-7555-8555-555555555555","cwd":"/tmp/project","timestamp":"2026-11-09T10:00:01Z","isMeta":true,"turnCompanion":true,"message":{"role":"user","content":[{"type":"text","text":"[Image: source: /tmp/claude/images/1.png]"}]}}
{"type":"user","uuid":"u2","sessionId":"55555555-5555-7555-8555-555555555555","cwd":"/tmp/project","timestamp":"2026-11-09T10:00:02Z","message":{"role":"user","content":[{"type":"text","text":"real question"}]}}
`
	path := filepath.Join(dir, "55555555-5555-7555-8555-555555555555.jsonl")
	if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	session, err := ParseClaudeSession("dev-1", home, path)
	if err != nil {
		t.Fatal(err)
	}
	if len(session.Items) != 1 || !strings.Contains(string(session.Items[0].PayloadJSON), "real question") {
		t.Fatalf("meta user event was not skipped: %+v", session.Items)
	}
}
