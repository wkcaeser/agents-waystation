package internal

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Codex keeps a growing share of thread history in its SQLite store
// (state_5.sqlite + thread_history_1.sqlite) and can drop or never write the
// rollout JSONL for a thread. The file scanner then sees a session with no
// items and materializes an empty conversation. This loader is the fallback:
// it reads the projected items for one native thread so history survives the
// rollout disappearing.

type codexDBItem struct {
	Type             string          `json:"type"`
	ID               string          `json:"id"`
	Content          json.RawMessage `json:"content"`
	Text             string          `json:"text"`
	Summary          []string        `json:"summary"`
	Command          string          `json:"command"`
	Cwd              string          `json:"cwd"`
	Status           string          `json:"status"`
	AggregatedOutput string          `json:"aggregatedOutput"`
	ExitCode         *int            `json:"exitCode"`
	Changes          json.RawMessage `json:"changes"`
	Stdout           string          `json:"stdout"`
	Stderr           string          `json:"stderr"`
	Path             string          `json:"path"`
}

type codexDBMeta struct {
	Title             string
	TitleFromMetadata bool
	Name              string
	ThreadSource      string
	FirstUserMessage  string
	Cwd               string
	Model             string
	Effort            string
	UpdatedAtMS       int64
}

func codexTitleLooksAutomation(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "<heartbeat") || strings.HasPrefix(lower, "<external_automation_run") ||
		strings.HasPrefix(lower, "automation:") {
		return true
	}
	return strings.ContainsAny(trimmed, "\r\n")
}

func chooseCodexTitle(rawTitle, threadName, threadSource, firstUserMessage string) string {
	title := strings.TrimSpace(rawTitle)
	if title == "" || codexTitleLooksAutomation(title) {
		if name := strings.TrimSpace(threadName); name != "" && !codexTitleLooksAutomation(name) {
			return cleanTitle(name)
		}
		if first := strings.TrimSpace(firstUserMessage); first != "" && !codexTitleLooksAutomation(first) {
			return cleanTitle(first)
		}
		if title != "" && !codexTitleLooksAutomation(title) {
			return cleanTitle(title)
		}
		return ""
	}
	return cleanTitle(title)
}

func codexTitleNeedsMetadata(current string) bool {
	trimmed := strings.TrimSpace(current)
	return trimmed == "" || codexTitleLooksAutomation(trimmed) || strings.HasPrefix(trimmed, "Codex session ")
}

func applyCodexMetadataTitle(current string, meta codexDBMeta) string {
	if strings.TrimSpace(meta.Title) != "" && (meta.TitleFromMetadata || codexTitleNeedsMetadata(current)) {
		return meta.Title
	}
	return current
}

func codexSQLiteColumns(db *sql.DB, table string) (map[string]bool, error) {
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns := map[string]bool{}
	for rows.Next() {
		var cid, notNull, pk int
		var name, kind string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &kind, &notNull, &defaultValue, &pk); err != nil {
			return nil, err
		}
		columns[strings.ToLower(strings.TrimSpace(name))] = true
	}
	return columns, rows.Err()
}

// loadCodexHistory reads one thread's items from Codex's SQLite history. A
// missing history database is reported as an error so callers can fall back to
// the rollout view; a thread with no items returns (nil, nil).
func loadCodexHistory(codexHome, nativeSessionID string) ([]ParsedItem, codexDBMeta, error) {
	items, _, meta, err := loadCodexHistoryData(codexHome, nativeSessionID)
	return items, meta, err
}

func loadCodexHistoryData(codexHome, nativeSessionID string) ([]ParsedItem, []ParsedTurn, codexDBMeta, error) {
	nativeSessionID = strings.TrimSpace(nativeSessionID)
	if nativeSessionID == "" {
		return nil, nil, codexDBMeta{}, fmt.Errorf("empty native session id")
	}
	historyPath := filepath.Join(codexHome, "thread_history_1.sqlite")
	db, err := openCodexDB(historyPath)
	if err != nil {
		return nil, nil, codexDBMeta{}, err
	}
	defer db.Close()
	itemColumns, err := codexSQLiteColumns(db, "thread_items")
	if err != nil || len(itemColumns) == 0 {
		if err == nil {
			err = fmt.Errorf("thread_items table missing")
		}
		return nil, nil, codexDBMeta{}, err
	}
	textExpr := func(name string) string {
		if itemColumns[strings.ToLower(name)] {
			return "COALESCE(" + name + ",'')"
		}
		return "''"
	}
	numberExpr := func(name string) string {
		if itemColumns[strings.ToLower(name)] {
			return "COALESCE(" + name + ",0)"
		}
		return "0"
	}
	orderBy := "rowid ASC"
	if itemColumns["rollout_ordinal"] {
		orderBy = "rollout_ordinal ASC"
		if itemColumns["updated_at_ordinal"] {
			orderBy += ", updated_at_ordinal ASC"
		}
	} else if itemColumns["updated_at_ordinal"] {
		orderBy = "updated_at_ordinal ASC"
	}
	query := `SELECT ` + textExpr("item_id") + `, ` + textExpr("item_type") + `, COALESCE(item_json,''),
		` + numberExpr("created_at_ms") + `, ` + numberExpr("rollout_ordinal") + `, ` + textExpr("turn_id") + `
		FROM thread_items WHERE thread_id=? ORDER BY ` + orderBy
	rows, err := db.Query(query, nativeSessionID)
	if err != nil {
		return nil, nil, codexDBMeta{}, err
	}
	defer rows.Close()
	items := make([]ParsedItem, 0, 256)
	seenItems := map[string]int{}
	ordinal := 0
	for rows.Next() {
		var itemID, itemType, turnID string
		var raw []byte
		var createdMS int64
		var rolloutOrdinal int
		if err := rows.Scan(&itemID, &itemType, &raw, &createdMS, &rolloutOrdinal, &turnID); err != nil {
			return nil, nil, codexDBMeta{}, err
		}
		ordinal++
		if rolloutOrdinal > 0 {
			ordinal = rolloutOrdinal
		}
		item, ok := normalizeCodexDBItem(raw, itemType, itemID, ordinal, createdMS)
		if !ok {
			continue
		}
		item.TurnID = strings.TrimSpace(turnID)
		// A later projection of the same item supersedes the earlier row.
		if index, exists := seenItems[item.ItemID]; exists {
			items[index] = item
			continue
		}
		seenItems[item.ItemID] = len(items)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, codexDBMeta{}, err
	}
	turns, _ := loadCodexTurnsDB(db, nativeSessionID)
	meta := loadCodexDBMeta(codexHome, nativeSessionID)
	return items, turns, meta, nil
}

func loadCodexTurnsDB(db *sql.DB, threadID string) ([]ParsedTurn, error) {
	columns, err := codexSQLiteColumns(db, "thread_turns")
	if err != nil || len(columns) == 0 || !columns["turn_id"] {
		if err != nil {
			return nil, err
		}
		return nil, nil
	}
	textExpr := func(name string) string {
		if columns[strings.ToLower(name)] {
			return "COALESCE(" + name + ",'')"
		}
		return "''"
	}
	numberExpr := func(name string) string {
		if columns[strings.ToLower(name)] {
			return "COALESCE(" + name + ",0)"
		}
		return "0"
	}
	query := `SELECT ` + textExpr("turn_id") + `, ` + textExpr("status") + `,
		` + numberExpr("rollout_ordinal") + `, ` + numberExpr("started_at") + `, ` + numberExpr("completed_at") + `
		FROM thread_turns`
	var args []any
	if columns["thread_id"] {
		query += ` WHERE thread_id=?`
		args = append(args, threadID)
	}
	switch {
	case columns["rollout_ordinal"]:
		query += ` ORDER BY rollout_ordinal ASC`
	case columns["started_at"]:
		query += ` ORDER BY started_at ASC`
	default:
		query += ` ORDER BY turn_id ASC`
	}
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var turns []ParsedTurn
	for rows.Next() {
		var turnID, status string
		var rolloutOrdinal int
		var startedAt, completedAt float64
		if err := rows.Scan(&turnID, &status, &rolloutOrdinal, &startedAt, &completedAt); err != nil {
			return nil, err
		}
		turnID = strings.TrimSpace(turnID)
		if turnID == "" {
			continue
		}
		if strings.TrimSpace(status) == "" {
			status = "completed"
		}
		turns = append(turns, ParsedTurn{
			TurnID: turnID, Status: strings.TrimSpace(status), RolloutOrdinal: rolloutOrdinal,
			StartedAtMS: codexEpochMS(startedAt), CompletedAtMS: codexEpochMS(completedAt),
		})
	}
	return turns, rows.Err()
}

func openCodexDB(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?mode=ro&_pragma=busy_timeout(2000)")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func codexThreadsSelect(columns map[string]bool) string {
	textExpr := func(name string) string {
		if columns[strings.ToLower(name)] {
			return "COALESCE(" + name + ",'')"
		}
		return "''"
	}
	numberExpr := func(name string) string {
		if columns[strings.ToLower(name)] {
			return "COALESCE(" + name + ",0)"
		}
		return "0"
	}
	return textExpr("title") + `, ` + textExpr("name") + `, ` + textExpr("thread_source") + `, ` + textExpr("first_user_message") + `,
		` + textExpr("cwd") + `, ` + textExpr("model") + `, ` + textExpr("reasoning_effort") + `, ` + numberExpr("updated_at_ms")
}

func scanCodexDBMeta(scan func(...any) error) (codexDBMeta, error) {
	var meta codexDBMeta
	var rawTitle, name, threadSource, firstUser, cwd, model, effort string
	var updatedMS int64
	if err := scan(&rawTitle, &name, &threadSource, &firstUser, &cwd, &model, &effort, &updatedMS); err != nil {
		return codexDBMeta{}, err
	}
	meta.Name = name
	meta.ThreadSource = threadSource
	meta.FirstUserMessage = firstUser
	meta.Title = chooseCodexTitle(rawTitle, name, threadSource, firstUser)
	meta.TitleFromMetadata = meta.Title != "" && (strings.TrimSpace(rawTitle) == "" || codexTitleLooksAutomation(rawTitle))
	meta.Cwd = cwd
	meta.Model = model
	meta.Effort = effort
	meta.UpdatedAtMS = updatedMS
	return meta, nil
}

func loadCodexDBMeta(codexHome, nativeSessionID string) codexDBMeta {
	db, err := openCodexDB(filepath.Join(codexHome, "state_5.sqlite"))
	if err != nil {
		return codexDBMeta{}
	}
	defer db.Close()
	columns, err := codexSQLiteColumns(db, "threads")
	if err != nil || len(columns) == 0 || !columns["id"] {
		return codexDBMeta{}
	}
	query := `SELECT ` + codexThreadsSelect(columns) + ` FROM threads WHERE id=?`
	row := db.QueryRow(query, nativeSessionID)
	meta, err := scanCodexDBMeta(func(args ...any) error { return row.Scan(args...) })
	if err != nil {
		return codexDBMeta{}
	}
	return meta
}

func loadAllCodexDBMeta(codexHome string) map[string]codexDBMeta {
	result := map[string]codexDBMeta{}
	db, err := openCodexDB(filepath.Join(codexHome, "state_5.sqlite"))
	if err != nil {
		return result
	}
	defer db.Close()
	columns, err := codexSQLiteColumns(db, "threads")
	if err != nil || len(columns) == 0 || !columns["id"] {
		return result
	}
	rows, err := db.Query(`SELECT id, ` + codexThreadsSelect(columns) + ` FROM threads`)
	if err != nil {
		return result
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		meta, err := scanCodexDBMeta(func(args ...any) error {
			all := make([]any, 0, len(args)+1)
			all = append(all, &id)
			all = append(all, args...)
			return rows.Scan(all...)
		})
		if err != nil {
			continue
		}
		id = strings.TrimSpace(id)
		if id != "" {
			result[id] = meta
		}
	}
	return result
}

// codexThreadIDsWithItems lists the threads the SQLite projection can serve,
// used by the scanner to advertise DB-only threads instead of marking them
// missing.
func codexThreadIDsWithItems(codexHome string) map[string]struct{} {
	result := map[string]struct{}{}
	db, err := openCodexDB(filepath.Join(codexHome, "thread_history_1.sqlite"))
	if err != nil {
		return result
	}
	defer db.Close()
	rows, err := db.Query(`SELECT thread_id FROM thread_items GROUP BY thread_id`)
	if err != nil {
		return result
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil && id != "" {
			result[id] = struct{}{}
		}
	}
	return result
}

// normalizeCodexDBItem maps one projected Codex item (camelCase, as stored by
// Codex's SQLite projection) to the same ParsedItem shape the rollout parser
// produces. Keeping the payload shapes identical means the rest of the Codex
// converter (turns, steps, tool results) needs no special cases.
func normalizeCodexDBItem(raw []byte, itemType, itemID string, ordinal int, createdMS int64) (ParsedItem, bool) {
	if len(raw) == 0 {
		return ParsedItem{}, false
	}
	var item codexDBItem
	if err := json.Unmarshal(raw, &item); err != nil {
		return ParsedItem{}, false
	}
	if item.Type != "" {
		itemType = item.Type
	}
	createdAt := ""
	if createdMS > 0 {
		createdAt = time.UnixMilli(createdMS).UTC().Format(time.RFC3339Nano)
	}
	var kind string
	var payload any
	switch itemType {
	case "userMessage", "agentMessage":
		role := "user"
		if itemType == "agentMessage" {
			role = "assistant"
		}
		blocks := codexContentBlocks(item.Content, role)
		if len(blocks) == 0 && role == "assistant" && strings.TrimSpace(item.Text) != "" {
			if cleaned, ok := sanitizeCodexAssistantText(item.Text); ok && strings.TrimSpace(cleaned) != "" {
				blocks = []map[string]any{{"type": "text", "text": cleaned}}
			}
		}
		if len(blocks) == 0 {
			return ParsedItem{}, false
		}
		kind = "message"
		payload = withCreatedAt(map[string]any{"role": role, "blocks": blocks}, createdAt)
	case "reasoning":
		text := strings.Join(item.Summary, "\n\n")
		if strings.TrimSpace(text) == "" && len(item.Content) > 0 {
			var content []codexContent
			if json.Unmarshal(item.Content, &content) == nil {
				parts := make([]string, 0, len(content))
				for _, block := range content {
					if strings.TrimSpace(block.Text) != "" {
						parts = append(parts, block.Text)
					}
				}
				text = strings.Join(parts, "\n\n")
			}
		}
		if strings.TrimSpace(text) == "" {
			return ParsedItem{}, false
		}
		kind = "reasoning"
		payload = withCreatedAt(map[string]any{"text": text, "summary": true}, createdAt)
	case "commandExecution":
		input := map[string]any{"command": item.Command}
		if cwd := fileURLToPath(item.Cwd); cwd != "" {
			input["cwd"] = cwd
		}
		kind = "tool_call"
		payload = map[string]any{
			"toolName": "shell", "callId": item.ID, "status": item.Status,
			"input": input, "output": truncateUTF8(item.AggregatedOutput, 120*1024), "exitCode": item.ExitCode,
		}
		if len(item.AggregatedOutput) > 120*1024 {
			payload.(map[string]any)["truncated"] = true
		}
	case "fileChange":
		kind = "diff"
		payload = map[string]any{
			"toolName": "apply_patch", "status": item.Status,
			"changes": json.RawMessage(truncateRaw(item.Changes, 120*1024)),
			"stdout":  truncateUTF8(item.Stdout, 32*1024), "stderr": truncateUTF8(item.Stderr, 32*1024),
		}
	case "imageView":
		path := fileURLToPath(item.Path)
		kind = "image"
		payload = map[string]any{"path": path}
		if name := filepath.Base(strings.TrimSpace(path)); name != "" && name != "." && name != string(filepath.Separator) {
			payload.(map[string]any)["name"] = name
		}
	case "contextCompaction":
		kind = "status"
		payload = map[string]any{"status": "compacted", "text": "Context compacted"}
	default:
		kind = "raw"
		payload = map[string]any{"type": itemType, "raw": json.RawMessage(raw)}
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return ParsedItem{}, false
	}
	if itemID == "" {
		itemID = fmt.Sprintf("db-%d", ordinal)
	}
	return ParsedItem{
		ItemID: "codex_" + itemID, Kind: kind, Revision: int64(ordinal) + 1,
		ContentHash: contentHash(data), PayloadJSON: data, Ordinal: ordinal,
	}, true
}

type codexHistoryEntry struct {
	items    []ParsedItem
	turns    []ParsedTurn
	meta     codexDBMeta
	loadedAt time.Time
}

const codexHistoryCacheTTL = 5 * time.Minute

// codexHistorySession returns a copy of session carrying SQLite-backed items.
// The session is left untouched when the projection has no items.
func (r *Runtime) codexHistorySession(session *ParsedSession) *ParsedSession {
	if session == nil || strings.TrimSpace(session.NativeSessionID) == "" {
		return session
	}
	key := session.NativeSessionID
	r.codexHistoryMu.Lock()
	entry, cached := r.codexHistory[key]
	r.codexHistoryMu.Unlock()
	if cached && time.Since(entry.loadedAt) < codexHistoryCacheTTL {
		return applyCodexHistory(session, entry)
	}
	items, turns, meta, err := loadCodexHistoryData(r.cfg.CodexHome, key)
	if err != nil {
		r.logger.Debug("codex sqlite history unavailable", "session", session.SessionID, "error", err)
		return session
	}
	if len(items) == 0 && len(turns) == 0 {
		return session
	}
	entry = codexHistoryEntry{items: items, turns: turns, meta: meta, loadedAt: time.Now()}
	r.codexHistoryMu.Lock()
	r.codexHistory[key] = entry
	r.codexHistoryMu.Unlock()
	return applyCodexHistory(session, entry)
}

func applyCodexHistory(session *ParsedSession, entry codexHistoryEntry) *ParsedSession {
	enriched := *session
	enriched.Items = append([]ParsedItem(nil), entry.items...)
	enriched.NativeTurns = append([]ParsedTurn(nil), entry.turns...)
	if entry.meta.UpdatedAtMS > enriched.UpdatedAtMS {
		enriched.UpdatedAtMS = entry.meta.UpdatedAtMS
	}
	enriched.Title = applyCodexMetadataTitle(enriched.Title, entry.meta)
	if strings.TrimSpace(enriched.Cwd) == "" {
		enriched.Cwd = entry.meta.Cwd
	}
	if strings.TrimSpace(enriched.Model) == "" {
		enriched.Model = entry.meta.Model
	}
	if strings.TrimSpace(enriched.ReasoningEffort) == "" {
		enriched.ReasoningEffort = entry.meta.Effort
	}
	return &enriched
}

// discoverCodexDBThreads adds threads that only exist in Codex's SQLite
// projection to the scan result. Without this a migrated thread is absent from
// the catalog, so the Server cannot request its history at all.
func (s *CodexScanner) discoverCodexDBThreads(ctx context.Context, codexHome, harnessID string, seen map[string]struct{}) {
	threadIDs := codexThreadIDsWithItems(codexHome)
	if len(threadIDs) == 0 {
		return
	}
	db, err := openCodexDB(filepath.Join(codexHome, "state_5.sqlite"))
	if err != nil {
		return
	}
	defer db.Close()
	columns, err := codexSQLiteColumns(db, "threads")
	if err != nil || len(columns) == 0 || !columns["id"] {
		return
	}
	textExpr := func(name string) string {
		if columns[strings.ToLower(name)] {
			return "COALESCE(" + name + ",'')"
		}
		return "''"
	}
	numberExpr := func(name string) string {
		if columns[strings.ToLower(name)] {
			return "COALESCE(" + name + ",0)"
		}
		return "0"
	}
	query := `SELECT id, ` + codexThreadsSelect(columns) + `, ` + numberExpr("archived") + `, ` + textExpr("rollout_path") + ` FROM threads`
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var id, rawTitle, name, threadSource, firstUser, cwd, model, effort, rolloutPath string
		var updatedMS int64
		var archived int
		if err := rows.Scan(&id, &rawTitle, &name, &threadSource, &firstUser, &cwd, &model, &effort, &updatedMS, &archived, &rolloutPath); err != nil {
			return
		}
		if archived != 0 || id == "" {
			continue
		}
		if _, ok := threadIDs[id]; !ok {
			continue
		}
		sessionID := SessionID(s.state.DeviceID, harnessID, id)
		if _, ok := seen[sessionID]; ok {
			continue
		}
		// A rollout the file walk already covered must not be duplicated. When
		// the path exists but was not scanned (e.g. outside sessions/), let the
		// file walk win on the next pass.
		if rolloutPath != "" {
			if _, err := os.Stat(rolloutPath); err == nil {
				continue
			}
		}
		title := chooseCodexTitle(rawTitle, name, threadSource, firstUser)
		if title == "" {
			title = "Codex session " + shortID(id)
		}
		session := &ParsedSession{
			SessionID: sessionID, NativeSessionID: id, HarnessID: harnessID, HarnessKind: "codex",
			Path: rolloutPath, Title: title, Cwd: cwd, Model: model, ReasoningEffort: effort,
			UpdatedAtMS: updatedMS, SourceState: "available",
		}
		s.byID[sessionID] = session
		seen[sessionID] = struct{}{}
	}
}
