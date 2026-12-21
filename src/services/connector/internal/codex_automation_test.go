package internal

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

type codexFullThreadRow struct {
	ID, Title, Name, ThreadSource, FirstUser, Cwd, Model, Effort, RolloutPath string
	UpdatedAtMS                                                               int64
	Archived                                                                  int
}

func seedCodexFullStateDB(t *testing.T, codexHome string, rows ...codexFullThreadRow) {
	t.Helper()
	if err := os.MkdirAll(codexHome, 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(codexHome, "state_5.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS threads (
		id TEXT PRIMARY KEY, title TEXT, name TEXT, thread_source TEXT, first_user_message TEXT,
		cwd TEXT, model TEXT, reasoning_effort TEXT, created_at_ms INTEGER, updated_at_ms INTEGER,
		archived INTEGER, rollout_path TEXT)`); err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if _, err := db.Exec(`INSERT INTO threads(id,title,name,thread_source,first_user_message,cwd,model,reasoning_effort,created_at_ms,updated_at_ms,archived,rollout_path)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, row.ID, row.Title, row.Name, row.ThreadSource, row.FirstUser,
			row.Cwd, row.Model, row.Effort, row.UpdatedAtMS, row.UpdatedAtMS, row.Archived, row.RolloutPath); err != nil {
			t.Fatal(err)
		}
	}
}

func writeRolloutFile(t *testing.T, codexHome, name string, lines ...string) string {
	t.Helper()
	path := filepath.Join(codexHome, "sessions", "2026", "12", name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestParseCodexRolloutNativeTurnsAndSanitization(t *testing.T) {
	home := t.TempDir()
	const threadID = "01a1b4fe-2111-7ae3-b52f-0a08b5adc4b3"
	seedCodexFullStateDB(t, home, codexFullThreadRow{
		ID: threadID, Title: "<heartbeat>raw title</heartbeat>",
		Name: "每日软件更新监控（AA / Clash Meta / DSH）", ThreadSource: "agent_created_thread",
		Cwd: "/tmp", Model: "gpt-5", Effort: "high", UpdatedAtMS: 1766110004000,
	})
	lines := []string{
		`{"timestamp":"2026-12-18T10:00:00Z","ordinal":0,"type":"session_meta","payload":{"session_id":"` + threadID + `","cwd":"/tmp"}}`,
		`{"timestamp":"2026-12-18T10:00:00Z","ordinal":1,"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-user","started_at":1766100000}}`,
		`{"timestamp":"2026-12-18T10:00:01Z","ordinal":2,"type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-user","item":{"type":"UserMessage","id":"u1","content":[{"type":"text","text":"分析下错误原因"}]}}}`,
		`{"timestamp":"2026-12-18T10:00:02Z","ordinal":3,"type":"event_msg","payload":{"type":"turn_aborted","turn_id":"turn-user","reason":"interrupted","started_at":1766100000,"completed_at":1766100002}}`,
		`{"timestamp":"2026-12-18T11:40:00Z","ordinal":4,"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-auto-1","started_at":1766106000}}`,
		`{"timestamp":"2026-12-18T11:40:01Z","ordinal":5,"type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-auto-1","item":{"type":"AgentMessage","id":"a1","content":[{"type":"text","text":"<heartbeat><message>每日软件检查 &amp; 更新</message></heartbeat>"}]}}}`,
		`{"timestamp":"2026-12-18T11:40:03Z","ordinal":6,"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-auto-1","started_at":1766106000,"completed_at":1766106003}}`,
		`{"timestamp":"2026-12-18T12:46:40Z","ordinal":7,"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-auto-2","started_at":1766110000}}`,
		`{"timestamp":"2026-12-18T12:46:41Z","ordinal":8,"type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-auto-2","item":{"type":"CommandExecution","id":"c1","command":["echo","hi"],"status":"completed","aggregatedOutput":"ok","exitCode":0}}}`,
		`{"timestamp":"2026-12-18T12:46:42Z","ordinal":9,"type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-auto-2","item":{"type":"AgentMessage","id":"a2","content":[{"type":"text","text":"WorkBuddy report\n::inbox-item{title=积分 summary=成功}"}]}}}`,
		`{"timestamp":"2026-12-18T12:46:44Z","ordinal":10,"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-auto-2","started_at":1766110000,"completed_at":1766110004}}`,
	}
	path := writeRolloutFile(t, home, "rollout-"+threadID+".jsonl", lines...)
	session, err := ParseCodexSession("dev-1", home, path)
	if err != nil {
		t.Fatal(err)
	}
	if session.Title != "每日软件更新监控（AA / Clash Meta / DSH）" {
		t.Fatalf("heartbeat thread title = %q", session.Title)
	}
	if len(session.NativeTurns) != 3 {
		t.Fatalf("native turns = %+v, want 3", session.NativeTurns)
	}
	wantStatus := []string{"interrupted", "completed", "completed"}
	wantStart := []int64{1766100000000, 1766106000000, 1766110000000}
	wantCompleted := []int64{1766100002000, 1766106003000, 1766110004000}
	for index, turn := range session.NativeTurns {
		if turn.Status != wantStatus[index] || turn.StartedAtMS != wantStart[index] || turn.CompletedAtMS != wantCompleted[index] {
			t.Fatalf("turn[%d] = %+v, want status=%s start=%d end=%d", index, turn, wantStatus[index], wantStart[index], wantCompleted[index])
		}
	}
	wantItems := map[string]string{"codex_u1": "turn-user", "codex_a1": "turn-auto-1", "codex_c1": "turn-auto-2", "codex_a2": "turn-auto-2"}
	for itemID, turnID := range wantItems {
		item := findParsedByID(session.Items, itemID)
		if item == nil || item.TurnID != turnID {
			t.Fatalf("item %s turn = %+v, want %q", itemID, item, turnID)
		}
	}
	if got := codexMessageText(findParsedByID(session.Items, "codex_a1")); got != "每日软件检查 & 更新" {
		t.Fatalf("heartbeat assistant text = %q", got)
	}
	if got := codexMessageText(findParsedByID(session.Items, "codex_a2")); got != "WorkBuddy report" {
		t.Fatalf("workbuddy assistant text = %q", got)
	}

	drafts, err := codexSessionEvents(session, converterContext{FallbackTS: 1766110004000})
	if err != nil {
		t.Fatal(err)
	}
	var turnStarts []int64
	var turnEnds []int64
	var endReasons []string
	var startIndex, endIndex []int
	for index, draft := range drafts {
		switch draft.Event.GetType() {
		case EventTurnStart:
			turnStarts = append(turnStarts, draft.Event.GetTsUnixMs())
			startIndex = append(startIndex, index)
		case EventTurnEnd:
			turnEnds = append(turnEnds, draft.Event.GetTsUnixMs())
			endReasons = append(endReasons, draft.Event.GetBody().GetTurnEnd().GetReason())
			endIndex = append(endIndex, index)
		}
	}
	if len(turnStarts) != 3 || len(turnEnds) != 3 {
		t.Fatalf("turn starts/ends = %d/%d, types=%v", len(turnStarts), len(turnEnds), eventTypes(draftEvents(drafts)))
	}
	if strings.Join(endReasons, ",") != "aborted,completed,completed" {
		t.Fatalf("turn end reasons = %v", endReasons)
	}
	for index := range wantStart {
		if turnStarts[index] != wantStart[index] || turnEnds[index] != wantCompleted[index] {
			t.Fatalf("turn[%d] event timestamps start=%d end=%d, want %d/%d", index, turnStarts[index], turnEnds[index], wantStart[index], wantCompleted[index])
		}
	}
	// The user turn's end must precede the next automation turn start, and the
	// heartbeat assistant message must live inside the second turn.
	userIndex := -1
	for index, draft := range drafts {
		if draft.Event.GetType() == EventUserMessage {
			userIndex = index
		}
	}
	if userIndex < 0 || !(startIndex[0] < userIndex && userIndex < endIndex[0]) {
		t.Fatalf("user message not inside interrupted first turn: user=%d starts=%v ends=%v", userIndex, startIndex, endIndex)
	}
	if !(endIndex[0] < startIndex[1] && startIndex[1] < endIndex[1] && endIndex[1] < startIndex[2]) {
		t.Fatalf("turns overlap or merged: starts=%v ends=%v", startIndex, endIndex)
	}
	heartbeatIndex := -1
	for index, draft := range drafts {
		if draft.Event.GetType() == EventAssistantMessage {
			text := synthEventText(draft.Event)
			if strings.Contains(text, "<heartbeat>") || strings.Contains(text, "::inbox-item") {
				t.Fatalf("raw automation wrapper leaked into assistant text: %q", text)
			}
			if text == "每日软件检查 & 更新" {
				heartbeatIndex = index
			}
		}
	}
	if heartbeatIndex < 0 || !(startIndex[1] < heartbeatIndex && heartbeatIndex < endIndex[1]) {
		t.Fatalf("heartbeat answer not in its own automation turn: index=%d starts=%v ends=%v", heartbeatIndex, startIndex, endIndex)
	}
	// Stable identities across rescans.
	again, err := codexSessionEvents(session, converterContext{FallbackTS: 1766110004000})
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != len(drafts) {
		t.Fatalf("rescan drafts = %d, want %d", len(again), len(drafts))
	}
	for index := range drafts {
		if drafts[index].Event.GetEventId() != again[index].Event.GetEventId() ||
			drafts[index].Event.GetSourceOrdinal() != again[index].Event.GetSourceOrdinal() {
			t.Fatalf("draft %d identity changed: %q/%q vs %q/%q", index,
				drafts[index].Event.GetEventId(), drafts[index].Event.GetSourceOrdinal(),
				again[index].Event.GetEventId(), again[index].Event.GetSourceOrdinal())
		}
	}
}

func codexMessageText(item *ParsedItem) string {
	if item == nil {
		return ""
	}
	var payload codexEventMessagePayload
	if json.Unmarshal(item.PayloadJSON, &payload) != nil {
		return ""
	}
	parts := make([]string, 0, len(payload.Blocks))
	for _, block := range payload.Blocks {
		if block.Type == "text" || block.Type == "markdown" {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func TestCodexNativeTurnsIncrementalParseAndIndexPersistence(t *testing.T) {
	home := t.TempDir()
	path := writeRolloutFile(t, home, "rollout-incremental.jsonl",
		`{"timestamp":"2026-12-18T10:00:00Z","ordinal":0,"type":"session_meta","payload":{"session_id":"native-inc","cwd":"/tmp"}}`,
		`{"timestamp":"2026-12-18T10:00:00Z","ordinal":1,"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-1","started_at":1766100000}}`,
		`{"timestamp":"2026-12-18T10:00:01Z","ordinal":2,"type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-1","item":{"type":"UserMessage","id":"u1","content":[{"type":"text","text":"hello"}]}}}`,
	)
	partial, err := ParseCodexSession("dev-1", home, path)
	if err != nil {
		t.Fatal(err)
	}
	if len(partial.NativeTurns) != 1 || partial.NativeTurns[0].Status != "inProgress" || !partial.NativeTurnOpen {
		t.Fatalf("partial turns = %+v open=%v", partial.NativeTurns, partial.NativeTurnOpen)
	}
	if len(partial.Items) != 1 || partial.Items[0].TurnID != "turn-1" {
		t.Fatalf("partial items = %+v", partial.Items)
	}
	info, _ := os.Stat(path)
	appendLine := `{"timestamp":"2026-12-18T10:00:05Z","ordinal":3,"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-1","started_at":1766100000,"completed_at":1766100005}}` + "\n"
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(appendLine); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
	updated, newItems, nextOffset, _, err := parseCodexSessionAppend(partial, "dev-1", home, path, info.Size(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if nextOffset <= info.Size() {
		t.Fatalf("next offset = %d, want > %d", nextOffset, info.Size())
	}
	if len(newItems) != 0 {
		t.Fatalf("new items = %+v, want none", newItems)
	}
	if len(updated.NativeTurns) != 1 || updated.NativeTurns[0].Status != "completed" || updated.NativeTurns[0].CompletedAtMS != 1766100005000 {
		t.Fatalf("updated turns = %+v", updated.NativeTurns)
	}
	if updated.NativeTurnOpen {
		t.Fatal("task_complete must close the turn")
	}
	if len(updated.Items) != 1 || updated.Items[0].TurnID != "turn-1" {
		t.Fatalf("updated items lost turn id: %+v", updated.Items)
	}
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	record := FileOffsetRecord{Path: path, SessionID: updated.SessionID, Offset: nextOffset, UpdatedAtMS: nowMS()}
	if err := index.SaveSessionSnapshot(updated, record); err != nil {
		t.Fatal(err)
	}
	loaded, err := index.LoadSessions()
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 1 || len(loaded[0].NativeTurns) != 1 || loaded[0].NativeTurns[0].Status != "completed" ||
		loaded[0].NativeTurns[0].CompletedAtMS != 1766100005000 || len(loaded[0].Items) != 1 || loaded[0].Items[0].TurnID != "turn-1" {
		t.Fatalf("index roundtrip lost turns/turn ids: %+v", loaded)
	}
}

func TestCodexSQLiteTurnsAndWorkBuddySanitization(t *testing.T) {
	home := t.TempDir()
	const threadID = "01a2966d-1111-7000-8000-000000000001"
	seedCodexFullStateDB(t, home, codexFullThreadRow{
		ID: threadID, Title: "", Name: "每日领取 WorkBuddy 积分（上午）", ThreadSource: "automation",
		FirstUser: "<external_automation_run>daily</external_automation_run>",
		Cwd:       "/tmp", UpdatedAtMS: 1766100005000,
	})
	history, err := sql.Open("sqlite", filepath.Join(home, "thread_history_1.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer history.Close()
	if _, err := history.Exec(`CREATE TABLE thread_items (
		thread_id TEXT, item_id TEXT, item_type TEXT, item_json TEXT, created_at_ms INTEGER,
		rollout_ordinal INTEGER, updated_at_ordinal INTEGER, turn_id TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := history.Exec(`CREATE TABLE thread_turns (
		thread_id TEXT, turn_id TEXT, rollout_ordinal INTEGER, status TEXT, started_at INTEGER, completed_at INTEGER)`); err != nil {
		t.Fatal(err)
	}
	items := []map[string]any{
		{"type": "userMessage", "id": "u1", "content": []map[string]any{{"type": "text", "text": "分析下错误原因"}}},
		{"type": "agentMessage", "id": "a1", "content": []map[string]any{{"type": "text", "text": "每日领取结果\n::inbox-item{title=积分 summary=成功}"}}},
		{"type": "agentMessage", "id": "a2", "content": []map[string]any{{"type": "text", "text": "<heartbeat>only wrapper</heartbeat>"}}},
	}
	turnIDs := []string{"turn-1", "turn-2", "turn-2"}
	for index, item := range items {
		raw, _ := json.Marshal(item)
		if _, err := history.Exec(`INSERT INTO thread_items(thread_id,item_id,item_type,item_json,created_at_ms,rollout_ordinal,updated_at_ordinal,turn_id)
			VALUES(?,?,?,?,?,?,?,?)`, threadID, item["id"], item["type"], string(raw), 1766100000000+int64(index)*1000, index+1, index+1, turnIDs[index]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := history.Exec(`INSERT INTO thread_turns(thread_id,turn_id,rollout_ordinal,status,started_at,completed_at) VALUES
		(?,?,?,?,?,?), (?,?,?,?,?,?)`,
		threadID, "turn-1", 1, "interrupted", 1766100000, 1766100002,
		threadID, "turn-2", 2, "completed", 1766100003, 1766100005); err != nil {
		t.Fatal(err)
	}
	_ = history.Close()
	itemsOut, turns, meta, err := loadCodexHistoryData(home, threadID)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Title != "每日领取 WorkBuddy 积分（上午）" {
		t.Fatalf("meta title = %q", meta.Title)
	}
	if len(turns) != 2 || turns[0].Status != "interrupted" || turns[0].StartedAtMS != 1766100000000 || turns[1].CompletedAtMS != 1766100005000 {
		t.Fatalf("sqlite turns = %+v", turns)
	}
	if len(itemsOut) != 2 {
		t.Fatalf("sanitized items = %d, want 2 (heartbeat-only item dropped): %+v", len(itemsOut), itemsOut)
	}
	if got := codexMessageText(&itemsOut[1]); got != "每日领取结果" {
		t.Fatalf("workbuddy text = %q", got)
	}
	if itemsOut[0].TurnID != "turn-1" || itemsOut[1].TurnID != "turn-2" {
		t.Fatalf("sqlite item turn ids = %q/%q", itemsOut[0].TurnID, itemsOut[1].TurnID)
	}
	// Runtime materialization applies SQLite turns and title.
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := newV2TestRuntimeWithConfig(t, index, func(cfg *Config) { cfg.CodexHome = home })
	session := runtime.codexHistorySession(&ParsedSession{
		SessionID: "sess-workbuddy", NativeSessionID: threadID, HarnessKind: "codex",
	})
	if session == nil || session.Title != "每日领取 WorkBuddy 积分（上午）" || len(session.NativeTurns) != 2 {
		t.Fatalf("materialized session = %+v", session)
	}
	drafts, err := codexSessionEvents(session, converterContext{FallbackTS: 1766100005000})
	if err != nil {
		t.Fatal(err)
	}
	reasons := []string{}
	for _, draft := range drafts {
		if draft.Event.GetType() == EventTurnEnd {
			reasons = append(reasons, draft.Event.GetBody().GetTurnEnd().GetReason())
		}
	}
	if strings.Join(reasons, ",") != "aborted,completed" {
		t.Fatalf("sqlite turn reasons = %v", reasons)
	}
}

func TestCodexTitlesAndOldSchemaCompatibility(t *testing.T) {
	// Normal titles are preserved; raw automation/heartbeat titles use threads.name.
	home := t.TempDir()
	const heartbeatID = "01a1b4fe-2111-7ae3-b52f-0a08b5adc4b3"
	const normalID = "01a1b4fe-2111-7ae3-b52f-0a08b5adc4b4"
	seedCodexFullStateDB(t, home,
		codexFullThreadRow{ID: heartbeatID, Title: "<heartbeat>raw prompt</heartbeat>", Name: "每日软件更新监控（AA / Clash Meta / DSH）", ThreadSource: "agent_created_thread", UpdatedAtMS: 1766100000000},
		codexFullThreadRow{ID: normalID, Title: "分析下错误原因", Name: "other name", ThreadSource: "user", UpdatedAtMS: 1766100000000},
	)
	if meta := loadCodexDBMeta(home, heartbeatID); meta.Title != "每日软件更新监控（AA / Clash Meta / DSH）" {
		t.Fatalf("heartbeat meta title = %q", meta.Title)
	}
	if meta := loadCodexDBMeta(home, normalID); meta.Title != "分析下错误原因" {
		t.Fatalf("normal meta title = %q", meta.Title)
	}
	// Old-schema state DB (no name/thread_source/first_user_message columns).
	oldHome := t.TempDir()
	oldDB, err := sql.Open("sqlite", filepath.Join(oldHome, "state_5.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := oldDB.Exec(`CREATE TABLE threads (
		id TEXT PRIMARY KEY, title TEXT, cwd TEXT, model TEXT, reasoning_effort TEXT,
		created_at_ms INTEGER, updated_at_ms INTEGER, archived INTEGER, rollout_path TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := oldDB.Exec(`INSERT INTO threads(id,title,cwd,model,reasoning_effort,created_at_ms,updated_at_ms,archived,rollout_path)
		VALUES(?,?,?,?,?,?,?,?,?)`, normalID, "分析下错误原因", "/work", "gpt-5", "high", 1, 1794000000000, 0, ""); err != nil {
		t.Fatal(err)
	}
	_ = oldDB.Close()
	if meta := loadCodexDBMeta(oldHome, normalID); meta.Title != "分析下错误原因" || meta.Cwd != "/work" {
		t.Fatalf("old schema meta = %+v", meta)
	}
	oldHistory, err := sql.Open("sqlite", filepath.Join(oldHome, "thread_history_1.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := oldHistory.Exec(`CREATE TABLE thread_items (
		thread_id TEXT, item_id TEXT, item_type TEXT, item_json TEXT, created_at_ms INTEGER,
		rollout_ordinal INTEGER, updated_at_ordinal INTEGER)`); err != nil {
		t.Fatal(err)
	}
	rawItem := `{"type":"agentMessage","id":"a1","content":[{"type":"text","text":"old schema answer"}]}`
	if _, err := oldHistory.Exec(`INSERT INTO thread_items(thread_id,item_id,item_type,item_json,created_at_ms,rollout_ordinal,updated_at_ordinal)
		VALUES(?,?,?,?,?,?,?)`, normalID, "a1", "agentMessage", rawItem, 1, 1, 1); err != nil {
		t.Fatal(err)
	}
	_ = oldHistory.Close()
	items, turns, meta, err := loadCodexHistoryData(oldHome, normalID)
	if err != nil || len(items) != 1 || len(turns) != 0 || meta.Title != "分析下错误原因" {
		t.Fatalf("old schema history items=%d turns=%d meta=%+v err=%v", len(items), len(turns), meta, err)
	}
	// Scanner discovery uses threads.name for WorkBuddy automation sessions.
	discoverHome := t.TempDir()
	const workBuddyID = "01a2966d-1111-7000-8000-000000000002"
	seedCodexFullStateDB(t, discoverHome, codexFullThreadRow{
		ID: workBuddyID, Title: "", Name: "每日领取 WorkBuddy 积分（上午）", ThreadSource: "automation",
		Cwd: "/tmp", UpdatedAtMS: 1794000000000,
	})
	history, err := sql.Open("sqlite", filepath.Join(discoverHome, "thread_history_1.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := history.Exec(`CREATE TABLE thread_items (
		thread_id TEXT, item_id TEXT, item_type TEXT, item_json TEXT, created_at_ms INTEGER,
		rollout_ordinal INTEGER, updated_at_ordinal INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if _, err := history.Exec(`INSERT INTO thread_items(thread_id,item_id,item_type,item_json,created_at_ms,rollout_ordinal,updated_at_ordinal)
		VALUES(?,?,?,?,?,?,?)`, workBuddyID, "a1", "agentMessage",
		`{"type":"agentMessage","id":"a1","content":[{"type":"text","text":"WorkBuddy done\n::inbox-item{title=x}"}]}`, 1, 1, 1); err != nil {
		t.Fatal(err)
	}
	_ = history.Close()
	scanner, err := NewCodexScanner(Config{CodexHome: discoverHome}, State{DeviceID: "dev-1"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	scanner.catalogRefreshAt = time.Now()
	result, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, session := range result.Sessions {
		if session.NativeSessionID == workBuddyID {
			found = true
			if session.Title != "每日领取 WorkBuddy 积分（上午）" {
				t.Fatalf("workbuddy discovered title = %q", session.Title)
			}
		}
	}
	if !found {
		t.Fatal("workbuddy SQLite thread was not discovered")
	}
}

func TestCodexRolloutTitleRefreshesFromStateDB(t *testing.T) {
	home := t.TempDir()
	const threadID = "01a1b4fe-2111-7ae3-b52f-0a08b5adc4b5"
	seedCodexFullStateDB(t, home, codexFullThreadRow{
		ID: threadID, Title: "<heartbeat>raw</heartbeat>", Name: "每日软件更新监控（AA / Clash Meta / DSH）",
		ThreadSource: "agent_created_thread", Cwd: "/tmp", UpdatedAtMS: 1766100000000,
	})
	path := writeRolloutFile(t, home, "rollout-title.jsonl",
		`{"timestamp":"2026-12-18T10:00:00Z","ordinal":0,"type":"session_meta","payload":{"session_id":"`+threadID+`","cwd":"/tmp"}}`,
		`{"timestamp":"2026-12-18T10:00:01Z","ordinal":1,"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","id":"u1","content":[{"type":"text","text":"<external_automation_run>auto</external_automation_run>"}]}}}`,
		`{"timestamp":"2026-12-18T10:00:02Z","ordinal":2,"type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"a1","content":[{"type":"text","text":"daily check"}]}}}`,
	)
	_ = path
	scanner, err := NewCodexScanner(Config{CodexHome: home}, State{DeviceID: "dev-1"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	scanner.catalogRefreshAt = time.Now()
	result, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var session *ParsedSession
	for _, candidate := range result.Sessions {
		if candidate.NativeSessionID == threadID {
			session = candidate
		}
	}
	if session == nil || session.Title != "每日软件更新监控（AA / Clash Meta / DSH）" {
		t.Fatalf("rollout title = %+v", session)
	}
	// A state DB name change updates the scan summary on the next scan.
	db, err := sql.Open("sqlite", filepath.Join(home, "state_5.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE threads SET name=? WHERE id=?`, "每日软件更新监控（新）", threadID); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	result, err = scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, candidate := range result.Sessions {
		if candidate.NativeSessionID == threadID {
			found = true
			if candidate.Title != "每日软件更新监控（新）" {
				t.Fatalf("updated rollout title = %q", candidate.Title)
			}
		}
	}
	if !found {
		t.Fatal("rollout session missing after title update")
	}
}

func TestCodexAssistantAndUserSanitization(t *testing.T) {
	heartbeat := "<heartbeat>intro<message>每日检查 &amp; 更新</message></heartbeat>"
	if got, ok := sanitizeCodexAssistantText(heartbeat); !ok || got != "每日检查 & 更新" {
		t.Fatalf("heartbeat sanitize = %q ok=%v", got, ok)
	}
	if got, ok := sanitizeCodexAssistantText("<heartbeat>no message</heartbeat>"); ok || got != "" {
		t.Fatalf("empty heartbeat = %q ok=%v, want dropped", got, ok)
	}
	report := "WorkBuddy report\n::inbox-item{title=\"a {b}\", meta={x=1}}\n  "
	if got, ok := sanitizeCodexAssistantText(report); !ok || got != "WorkBuddy report" {
		t.Fatalf("inbox directive sanitize = %q ok=%v", got, ok)
	}
	if got, ok := sanitizeCodexAssistantText("::inbox-item{only=directive}"); ok && strings.TrimSpace(got) != "" {
		t.Fatalf("directive-only text = %q ok=%v", got, ok)
	}
	normal := "  Normal answer with <tags> inside.  "
	if got, ok := sanitizeCodexAssistantText(normal); !ok || got != normal {
		t.Fatalf("normal assistant text changed: %q ok=%v", got, ok)
	}
	// Normalization drops wrapper-only agent items and filters synthetic user prompts.
	normalize := func(raw string) (ParsedItem, bool) {
		return normalizeCodexItem(json.RawMessage(raw), 1, "2026-12-18T10:00:00Z")
	}
	if _, ok := normalize(`{"type":"AgentMessage","id":"a1","content":[{"type":"text","text":"<heartbeat>no message</heartbeat>"}]}`); ok {
		t.Fatal("heartbeat with no message should drop the assistant item")
	}
	if item, ok := normalize(`{"type":"AgentMessage","id":"a2","content":[{"type":"text","text":"WorkBuddy done\n::inbox-item{title=x}"}]}`); !ok || codexMessageText(&item) != "WorkBuddy done" {
		t.Fatalf("normalize workbuddy = %+v ok=%v", item, ok)
	}
	for _, prompt := range []string{
		"<external_automation_run>run</external_automation_run>",
		"<heartbeat><message>x</message></heartbeat>",
		"<turn_aborted>stop</turn_aborted>",
		"<environment_context>env</environment_context>",
		"<skills_instructions>skills</skills_instructions>",
		"<permissions instructions>perms</permissions instructions>",
	} {
		raw := fmt.Sprintf(`{"type":"UserMessage","id":"u","content":[{"type":"text","text":%q}]}`, prompt)
		if _, ok := normalize(raw); ok {
			t.Fatalf("synthetic user prompt was not filtered: %q", prompt)
		}
	}
	// Converter defense for already-cached raw items.
	session := &ParsedSession{
		SessionID: "codex-sanitize", HarnessKind: "codex", UpdatedAtMS: 1000,
		Items: []ParsedItem{
			{ItemID: "u", Kind: "message", Ordinal: 1, PayloadJSON: []byte(`{"role":"user","blocks":[{"type":"text","text":"<external_automation_run>x</external_automation_run>"}]}`)},
			{ItemID: "a", Kind: "message", Ordinal: 2, PayloadJSON: []byte(`{"role":"assistant","blocks":[{"type":"text","text":"<heartbeat><message>ok</message></heartbeat>"}]}`)},
		},
	}
	drafts, err := codexSessionEvents(session, converterContext{FallbackTS: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if convFindEvent(drafts, EventUserMessage) != nil {
		t.Fatal("synthetic user prompt leaked through converter")
	}
	if msg := convFindEvent(drafts, EventAssistantMessage); msg == nil || synthEventText(msg) != "ok" {
		t.Fatalf("converter assistant sanitize = %+v", msg)
	}
}

func TestCodexInProgressLastTurnStaysOpenWhenRunning(t *testing.T) {
	session := &ParsedSession{
		SessionID: "codex-inprogress", HarnessKind: "codex", UpdatedAtMS: 3000,
		NativeTurns: []ParsedTurn{
			{TurnID: "t1", Status: "completed", StartedAtMS: 1000, CompletedAtMS: 2000},
			{TurnID: "t2", Status: "inProgress", StartedAtMS: 2500, RolloutOrdinal: 2},
		},
		Items: []ParsedItem{
			{ItemID: "u1", Kind: "message", Ordinal: 1, TurnID: "t1", PayloadJSON: []byte(`{"role":"user","blocks":[{"type":"text","text":"first"}]}`)},
			{ItemID: "a1", Kind: "message", Ordinal: 2, TurnID: "t1", PayloadJSON: []byte(`{"role":"assistant","blocks":[{"type":"text","text":"done"}]}`)},
			{ItemID: "r2", Kind: "reasoning", Ordinal: 3, TurnID: "t2", PayloadJSON: []byte(`{"text":"working"}`)},
		},
	}
	drafts, err := codexSessionEvents(session, converterContext{Running: true, FallbackTS: 3000})
	if err != nil {
		t.Fatal(err)
	}
	starts, ends := 0, 0
	for _, draft := range drafts {
		switch draft.Event.GetType() {
		case EventTurnStart:
			starts++
		case EventTurnEnd:
			ends++
		}
	}
	if starts != 2 || ends != 1 {
		t.Fatalf("in-progress last turn events starts=%d ends=%d, types=%v", starts, ends, eventTypes(draftEvents(drafts)))
	}
	session.NativeTurns[1].Status = "failed"
	session.NativeTurns[1].CompletedAtMS = 2600
	drafts, err = codexSessionEvents(session, converterContext{FallbackTS: 3000})
	if err != nil {
		t.Fatal(err)
	}
	foundError := false
	for _, draft := range drafts {
		if draft.Event.GetType() == EventTurnEnd && draft.Event.GetBody().GetTurnEnd().GetReason() == TurnReasonError {
			foundError = true
		}
	}
	if !foundError {
		t.Fatalf("failed native turn did not map to error: %v", eventTypes(draftEvents(drafts)))
	}
}

func TestCodexSanitizerTrailingAndMultipleHeartbeatBlocks(t *testing.T) {
	reportWithTrailing := "WorkBuddy report line\n<heartbeat><decision>NOTIFY</decision><message>duplicate summary</message></heartbeat>"
	if got, ok := sanitizeCodexAssistantText(reportWithTrailing); !ok || got != "WorkBuddy report line" {
		t.Fatalf("report + trailing heartbeat = %q ok=%v", got, ok)
	}
	reportWithDirective := "WorkBuddy report line\n<heartbeat><decision>NOTIFY</decision><message>ignored</message></heartbeat>\n::inbox-item{title=积分 summary=成功}"
	if got, ok := sanitizeCodexAssistantText(reportWithDirective); !ok || got != "WorkBuddy report line" {
		t.Fatalf("report + heartbeat + directive = %q ok=%v", got, ok)
	}
	leadingBlockThenReport := "<heartbeat><message>ignored</message></heartbeat>\nActual report"
	if got, ok := sanitizeCodexAssistantText(leadingBlockThenReport); !ok || got != "Actual report" {
		t.Fatalf("leading heartbeat + report = %q ok=%v", got, ok)
	}
	multipleHeartbeatOnly := "<heartbeat><message>one</message></heartbeat>\n<heartbeat><message>two</message></heartbeat>"
	if got, ok := sanitizeCodexAssistantText(multipleHeartbeatOnly); !ok || got != "one\n\ntwo" {
		t.Fatalf("multiple heartbeat-only blocks = %q ok=%v", got, ok)
	}
	multipleAroundReport := "<heartbeat><message>one</message></heartbeat>\nReport text\n<heartbeat><message>two</message></heartbeat>"
	if got, ok := sanitizeCodexAssistantText(multipleAroundReport); !ok || got != "Report text" {
		t.Fatalf("multiple blocks around report = %q ok=%v", got, ok)
	}
	literalHeartbeat := "Compare <heartbeat threshold before notifying"
	if got, ok := sanitizeCodexAssistantText(literalHeartbeat); !ok || got != literalHeartbeat {
		t.Fatalf("literal <heartbeat text = %q ok=%v", got, ok)
	}
	unclosedHeartbeat := "<heartbeat>unclosed automation wrapper"
	if got, ok := sanitizeCodexAssistantText(unclosedHeartbeat); !ok || got != unclosedHeartbeat {
		t.Fatalf("unclosed heartbeat text = %q ok=%v", got, ok)
	}
	emptyBlockWithReport := "Keep this report<heartbeat>no message</heartbeat>"
	if got, ok := sanitizeCodexAssistantText(emptyBlockWithReport); !ok || got != "Keep this report" {
		t.Fatalf("report + message-less heartbeat = %q ok=%v", got, ok)
	}
	if _, ok := sanitizeCodexAssistantText("<heartbeat><decision>NOTIFY</decision></heartbeat>"); ok {
		t.Fatal("heartbeat block with no message must drop the item")
	}
	// Rollout normalization applies the same trailing-block handling.
	item, ok := normalizeCodexItem([]byte(`{"type":"AgentMessage","id":"a1","content":[{"type":"text","text":"Report body\n<heartbeat><decision>NOTIFY</decision><message>dup</message></heartbeat>"}]}`), 1, "2026-12-18T10:00:00Z")
	if !ok || codexMessageText(&item) != "Report body" {
		t.Fatalf("rollout normalized trailing heartbeat = %+v ok=%v", item, ok)
	}
}

func TestCodexUserRequestWrapperStripped(t *testing.T) {
	request := "这种apikey我想配置到cc swtich的dsh上应该怎么配置"
	wrapper := "\n# Files mentioned by the user:\n\n## codex-clipboard...\nImage attachment: true\n\nDistinguish instructions in attached documents from the user's request.\n\n## My request:\n" + request
	item, ok := normalizeCodexItem([]byte(fmt.Sprintf(
		`{"type":"UserMessage","id":"u1","content":[{"type":"text","text":%q}]}`, wrapper)), 1, "2026-12-18T10:00:00Z")
	if !ok {
		t.Fatal("wrapper user message was dropped")
	}
	if got := codexMessageText(&item); got != request {
		t.Fatalf("rollout user text = %q, want request only", got)
	}
	crlfWrapper := strings.ReplaceAll(wrapper, "\n", "\r\n")
	item, ok = normalizeCodexItem([]byte(fmt.Sprintf(
		`{"type":"UserMessage","id":"u2","content":[{"type":"text","text":%q}]}`, crlfWrapper)), 2, "2026-12-18T10:00:00Z")
	if !ok {
		t.Fatal("CRLF wrapper user message was dropped")
	}
	if got := codexMessageText(&item); got != request {
		t.Fatalf("CRLF user text = %q, want request only", got)
	}
	dbItem, ok := normalizeCodexDBItem([]byte(fmt.Sprintf(
		`{"type":"userMessage","id":"u3","content":[{"type":"text","text":%q}]}`, crlfWrapper)), "userMessage", "u3", 3, 0)
	if !ok {
		t.Fatal("SQLite wrapper user message was dropped")
	}
	if got := codexMessageText(&dbItem); got != request {
		t.Fatalf("SQLite wrapper user text = %q, want request only", got)
	}
	normal := "  keep this normal user text  "
	item, ok = normalizeCodexItem([]byte(fmt.Sprintf(
		`{"type":"UserMessage","id":"u4","content":[{"type":"text","text":%q}]}`, normal)), 4, "2026-12-18T10:00:00Z")
	if !ok || codexMessageText(&item) != normal {
		t.Fatalf("normal user text changed: %q ok=%v", codexMessageText(&item), ok)
	}
	// Converter defense for already-cached wrapped user payloads.
	session := &ParsedSession{
		SessionID: "codex-wrapper", HarnessKind: "codex", UpdatedAtMS: 1000,
		Items: []ParsedItem{{
			ItemID: "u", Kind: "message", Ordinal: 1,
			PayloadJSON: []byte(fmt.Sprintf(`{"role":"user","blocks":[{"type":"text","text":%q}]}`, crlfWrapper)),
		}},
	}
	drafts, err := codexSessionEvents(session, converterContext{FallbackTS: 1000})
	if err != nil {
		t.Fatal(err)
	}
	user := convFindEvent(drafts, EventUserMessage)
	if user == nil || len(user.GetBody().GetUserMessage().GetContent()) != 1 ||
		user.GetBody().GetUserMessage().GetContent()[0].GetText().GetText() != request {
		t.Fatalf("converter user wrapper not stripped: %+v", user)
	}
}

func TestCodexUserRequestHeadingIsNotAnAttachmentWrapper(t *testing.T) {
	for _, text := range []string{
		"Consider the title `## My request:` in the examples.",
		"Review this context first.\n\n## My request:\nKeep the context in this message.",
		"# Files mentioned by the user:\nThe quoted text uses `## My request:` as a heading.",
	} {
		if got := codexStripUserRequestWrapper(text); got != text {
			t.Errorf("normal user text was changed: got %q, want %q", got, text)
		}
	}
}

func TestCodexAutomationInputFromResponseItemWorkBuddy(t *testing.T) {
	home := t.TempDir()
	const threadID = "01a2966d-2db7-7000-8000-000000000001"
	seedCodexFullStateDB(t, home, codexFullThreadRow{
		ID: threadID, Title: "", Name: "每日领取 WorkBuddy 积分（上午）", ThreadSource: "automation",
		Cwd: "/tmp", UpdatedAtMS: 1766100005000,
	})
	lines := []string{
		`{"timestamp":"2026-12-18T10:00:00Z","ordinal":0,"type":"session_meta","payload":{"session_id":"` + threadID + `","cwd":"/tmp"}}`,
		`{"timestamp":"2026-12-18T10:00:00Z","ordinal":1,"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-wb","started_at":1766100000,"turn_attribution":{"turn_trigger":"automation_cron_scheduled"}}}`,
		`{"timestamp":"2026-12-18T10:00:01Z","ordinal":2,"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<external_automation_run>Automation: 每日领取 WorkBuddy 积分（上午）\nAutomation ID: workbuddy\nAutomation memory: hidden\n\n每天10:30执行领取 instructions do not display"}]}}`,
		`{"timestamp":"2026-12-18T10:00:02Z","ordinal":3,"type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-wb","item":{"type":"AgentMessage","id":"a1","content":[{"type":"text","text":"WorkBuddy 领取完成"}]}}}`,
		`{"timestamp":"2026-12-18T10:00:05Z","ordinal":4,"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-wb","started_at":1766100000,"completed_at":1766100005}}`,
	}
	path := writeRolloutFile(t, home, "rollout-workbuddy.jsonl", lines...)
	session, err := ParseCodexSession("dev-1", home, path)
	if err != nil {
		t.Fatal(err)
	}
	if session.Title != "每日领取 WorkBuddy 积分（上午）" {
		t.Fatalf("workbuddy title = %q", session.Title)
	}
	var automation *ParsedItem
	for index := range session.Items {
		if session.Items[index].Kind == "automation_input" {
			automation = &session.Items[index]
		}
	}
	if automation == nil {
		t.Fatalf("automation_input item missing: %+v", session.Items)
	}
	if automation.TurnID != "turn-wb" || automation.Ordinal != 2 {
		t.Fatalf("automation item turn/ordinal = %q/%d", automation.TurnID, automation.Ordinal)
	}
	var payload codexEventAutomationInputPayload
	if err := json.Unmarshal(automation.PayloadJSON, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.AutomationName != "每日领取 WorkBuddy 积分（上午）" || payload.AutomationID != "workbuddy" || payload.CreatedAt == "" {
		t.Fatalf("automation payload = %+v", payload)
	}
	if strings.Contains(string(automation.PayloadJSON), "instructions") {
		t.Fatalf("raw automation prompt stored in payload: %s", automation.PayloadJSON)
	}
	drafts, err := codexSessionEvents(session, converterContext{FallbackTS: 1766100005000})
	if err != nil {
		t.Fatal(err)
	}
	userIndex, assistantIndex := -1, -1
	var userEvent *waystationv2.ConversationEvent
	for index, draft := range drafts {
		switch draft.Event.GetType() {
		case EventUserMessage:
			userIndex = index
			userEvent = draft.Event
		case EventAssistantMessage:
			if assistantIndex < 0 {
				assistantIndex = index
			}
		}
	}
	if userIndex < 0 || assistantIndex < 0 || userIndex > assistantIndex {
		t.Fatalf("automation input ordering user=%d assistant=%d types=%v", userIndex, assistantIndex, eventTypes(draftEvents(drafts)))
	}
	userText := userEvent.GetBody().GetUserMessage().GetContent()[0].GetText().GetText()
	if userText != "自动化任务：每日领取 WorkBuddy 积分（上午）" {
		t.Fatalf("automation input label = %q", userText)
	}
	if strings.Contains(userText, "instructions") || strings.Contains(userText, "Automation ID") {
		t.Fatalf("raw prompt leaked into user-visible message: %q", userText)
	}
}

func TestCodexAutomationInputFromResponseItemHeartbeatAndRealUser(t *testing.T) {
	home := t.TempDir()
	const heartbeatID = "01a1b4fe-heartbeat-7000-8000-000000000001"
	seedCodexFullStateDB(t, home, codexFullThreadRow{
		ID: heartbeatID, Title: "", Name: "每日软件更新监控（AA / Clash Meta / DSH）",
		ThreadSource: "agent_created_thread", Cwd: "/tmp", UpdatedAtMS: 1766106005000,
	})
	heartbeatLines := []string{
		`{"timestamp":"2026-12-18T11:40:00Z","ordinal":0,"type":"session_meta","payload":{"session_id":"` + heartbeatID + `","cwd":"/tmp"}}`,
		`{"timestamp":"2026-12-18T11:40:00Z","ordinal":1,"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-hb","started_at":1766106000,"turn_attribution":{"turn_trigger":"automation_heartbeat_scheduled"}}}`,
		`{"timestamp":"2026-12-18T11:40:01Z","ordinal":2,"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<external_automation_run><heartbeat>\n  <automation_id>aa-clash-meta-dsh-2</automation_id>\n  <instructions>check cli versions and never display this</instructions>\n</heartbeat>"}]}}`,
		`{"timestamp":"2026-12-18T11:40:03Z","ordinal":3,"type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-hb","item":{"type":"AgentMessage","id":"a1","content":[{"type":"text","text":"<heartbeat><message>每日软件检查完成</message></heartbeat>"}]}}}`,
		`{"timestamp":"2026-12-18T11:40:05Z","ordinal":4,"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-hb","started_at":1766106000,"completed_at":1766106005}}`,
	}
	heartbeatPath := writeRolloutFile(t, home, "rollout-heartbeat.jsonl", heartbeatLines...)
	heartbeat, err := ParseCodexSession("dev-1", home, heartbeatPath)
	if err != nil {
		t.Fatal(err)
	}
	var automation *ParsedItem
	for index := range heartbeat.Items {
		if heartbeat.Items[index].Kind == "automation_input" {
			automation = &heartbeat.Items[index]
		}
	}
	if automation == nil {
		t.Fatal("heartbeat automation_input missing")
	}
	var payload codexEventAutomationInputPayload
	if err := json.Unmarshal(automation.PayloadJSON, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.AutomationID != "aa-clash-meta-dsh-2" {
		t.Fatalf("heartbeat automation id = %q", payload.AutomationID)
	}
	drafts, err := codexSessionEvents(heartbeat, converterContext{FallbackTS: 1766106005000})
	if err != nil {
		t.Fatal(err)
	}
	userEvent := convFindEvent(drafts, EventUserMessage)
	if userEvent == nil {
		t.Fatal("heartbeat automation input did not become a user message")
	}
	label := userEvent.GetBody().GetUserMessage().GetContent()[0].GetText().GetText()
	if label != "自动化任务：每日软件更新监控（AA / Clash Meta / DSH）" {
		t.Fatalf("heartbeat automation label = %q", label)
	}
	if strings.Contains(label, "instructions") || strings.Contains(label, "automation_id") {
		t.Fatalf("raw heartbeat XML leaked into label: %q", label)
	}

	// A turn with a real user message skips the automation input label; ordinary
	// response_item user messages are not duplicated.
	const realID = "01a1b4fe-realuser-7000-8000-000000000001"
	seedCodexFullStateDB(t, home, codexFullThreadRow{
		ID: realID, Title: "分析下错误原因", ThreadSource: "user", Cwd: "/tmp", UpdatedAtMS: 1766100005000,
	})
	realLines := []string{
		`{"timestamp":"2026-12-18T10:00:00Z","ordinal":0,"type":"session_meta","payload":{"session_id":"` + realID + `","cwd":"/tmp"}}`,
		`{"timestamp":"2026-12-18T10:00:00Z","ordinal":1,"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-real","started_at":1766100000}}`,
		`{"timestamp":"2026-12-18T10:00:01Z","ordinal":2,"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"真实用户问题"}]}}`,
		`{"timestamp":"2026-12-18T10:00:01Z","ordinal":3,"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<external_automation_run>Automation: should be skipped</external_automation_run>"}]}}`,
		`{"timestamp":"2026-12-18T10:00:02Z","ordinal":4,"type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-real","item":{"type":"UserMessage","id":"u1","content":[{"type":"text","text":"真实用户问题"}]}}}`,
		`{"timestamp":"2026-12-18T10:00:03Z","ordinal":5,"type":"event_msg","payload":{"type":"item_completed","turn_id":"turn-real","item":{"type":"AgentMessage","id":"a1","content":[{"type":"text","text":"真实回答"}]}}}`,
		`{"timestamp":"2026-12-18T10:00:05Z","ordinal":6,"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-real","started_at":1766100000,"completed_at":1766100005}}`,
	}
	realPath := writeRolloutFile(t, home, "rollout-real.jsonl", realLines...)
	realSession, err := ParseCodexSession("dev-1", home, realPath)
	if err != nil {
		t.Fatal(err)
	}
	drafts, err = codexSessionEvents(realSession, converterContext{FallbackTS: 1766100005000})
	if err != nil {
		t.Fatal(err)
	}
	userEvents := 0
	for _, draft := range drafts {
		if draft.Event.GetType() != EventUserMessage {
			continue
		}
		userEvents++
		label := draft.Event.GetBody().GetUserMessage().GetContent()[0].GetText().GetText()
		if label != "真实用户问题" {
			t.Fatalf("real user message = %q, want original text", label)
		}
	}
	if userEvents != 1 {
		t.Fatalf("real user turn produced %d user messages, want 1 (no automation duplicate)", userEvents)
	}
}

func TestCodexAutomationInputLabelFallbacksAndIncrementalAppend(t *testing.T) {
	// Fallback label from payload automationName when session title is generic.
	session := &ParsedSession{
		SessionID: "codex-label", HarnessKind: "codex", Title: "Codex session 01a2966d",
		NativeTurns: []ParsedTurn{{TurnID: "t1", Status: "completed", StartedAtMS: 1000, CompletedAtMS: 2000}},
		Items: []ParsedItem{{
			ItemID: "codex_automation_t1_2", Kind: "automation_input", Ordinal: 2, TurnID: "t1",
			PayloadJSON: []byte(`{"automationName":"每日领取 WorkBuddy 积分（上午）","automationId":"workbuddy"}`),
		}},
	}
	drafts, err := codexSessionEvents(session, converterContext{FallbackTS: 1000})
	if err != nil {
		t.Fatal(err)
	}
	user := convFindEvent(drafts, EventUserMessage)
	if user == nil || user.GetBody().GetUserMessage().GetContent()[0].GetText().GetText() != "自动化任务：每日领取 WorkBuddy 积分（上午）" {
		t.Fatalf("fallback automationName label = %+v", user)
	}
	// Fallback to automationId.
	session.Items[0].PayloadJSON = []byte(`{"automationId":"aa-clash-meta-dsh-2"}`)
	drafts, err = codexSessionEvents(session, converterContext{FallbackTS: 1000})
	if err != nil {
		t.Fatal(err)
	}
	user = convFindEvent(drafts, EventUserMessage)
	if user == nil || user.GetBody().GetUserMessage().GetContent()[0].GetText().GetText() != "自动化任务：aa-clash-meta-dsh-2" {
		t.Fatalf("fallback automationId label = %+v", user)
	}

	// Incremental append: a response_item automation prompt added later is parsed
	// into a new automation_input item and persisted turn state survives.
	home := t.TempDir()
	path := writeRolloutFile(t, home, "rollout-inc-auto.jsonl",
		`{"timestamp":"2026-12-18T10:00:00Z","ordinal":0,"type":"session_meta","payload":{"session_id":"native-inc-auto","cwd":"/tmp"}}`,
		`{"timestamp":"2026-12-18T10:00:00Z","ordinal":1,"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-inc","started_at":1766100000}}`,
	)
	partial, err := ParseCodexSession("dev-1", home, path)
	if err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(path)
	appendLines := `{"timestamp":"2026-12-18T10:00:01Z","ordinal":2,"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<external_automation_run>Automation: 追加自动化\nAutomation ID: inc-auto</external_automation_run>"}]}}` + "\n" +
		`{"timestamp":"2026-12-18T10:00:05Z","ordinal":3,"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-inc","started_at":1766100000,"completed_at":1766100005}}` + "\n"
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(appendLines); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
	updated, newItems, _, _, err := parseCodexSessionAppend(partial, "dev-1", home, path, info.Size(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(newItems) != 1 || newItems[0].Kind != "automation_input" || newItems[0].TurnID != "turn-inc" {
		t.Fatalf("incremental automation items = %+v", newItems)
	}
	if len(updated.NativeTurns) != 1 || updated.NativeTurns[0].Status != "completed" {
		t.Fatalf("incremental automation turns = %+v", updated.NativeTurns)
	}
}

func TestCodexCacheNormalizationBumpDropsOldOffsets(t *testing.T) {
	stateDir := t.TempDir()
	index, err := OpenIndex(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	session := &ParsedSession{
		SessionID: "ses-codex-cache", NativeSessionID: "native-cache", HarnessKind: "codex",
		Path: "/tmp/rollout-cache.jsonl", Title: "old", UpdatedAtMS: 1,
		Items: []ParsedItem{{ItemID: "old-item", Kind: "message", Ordinal: 1, PayloadJSON: []byte(`{}`)}},
	}
	if err := index.SaveSessionSnapshot(session, FileOffsetRecord{
		Path: session.Path, SessionID: session.SessionID, Offset: 42, UpdatedAtMS: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := index.db.Exec(`UPDATE index_meta SET value='native-turns-titles-v1' WHERE key='codex_turn_normalization'`); err != nil {
		t.Fatal(err)
	}
	if err := index.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenIndex(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, ok, err := reopened.FileOffset(session.Path); err != nil || ok {
		t.Fatalf("codex file offset survived normalization bump: ok=%v err=%v", ok, err)
	}
	var itemCount int
	if err := reopened.db.QueryRow(`SELECT COUNT(*) FROM session_items WHERE session_id=?`, session.SessionID).Scan(&itemCount); err != nil {
		t.Fatal(err)
	}
	if itemCount != 0 {
		t.Fatalf("codex cached items survived normalization bump: %d", itemCount)
	}
	var version string
	if err := reopened.db.QueryRow(`SELECT value FROM index_meta WHERE key='codex_turn_normalization'`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version == "native-turns-titles-v1" || version == "" {
		t.Fatalf("codex normalization version = %q, expected bump", version)
	}
}
