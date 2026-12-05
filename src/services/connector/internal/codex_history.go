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
	Title       string
	Cwd         string
	Model       string
	Effort      string
	UpdatedAtMS int64
}

// loadCodexHistory reads one thread's items from Codex's SQLite history. A
// missing history database is reported as an error so callers can fall back to
// the rollout view; a thread with no items returns (nil, nil).
func loadCodexHistory(codexHome, nativeSessionID string) ([]ParsedItem, codexDBMeta, error) {
	nativeSessionID = strings.TrimSpace(nativeSessionID)
	if nativeSessionID == "" {
		return nil, codexDBMeta{}, fmt.Errorf("empty native session id")
	}
	historyPath := filepath.Join(codexHome, "thread_history_1.sqlite")
	db, err := openCodexDB(historyPath)
	if err != nil {
		return nil, codexDBMeta{}, err
	}
	defer db.Close()
	rows, err := db.Query(`SELECT COALESCE(item_id,''), COALESCE(item_type,''), item_json, COALESCE(created_at_ms,0), COALESCE(rollout_ordinal,0)
		FROM thread_items WHERE thread_id=? ORDER BY rollout_ordinal ASC, updated_at_ordinal ASC`, nativeSessionID)
	if err != nil {
		return nil, codexDBMeta{}, err
	}
	defer rows.Close()
	items := make([]ParsedItem, 0, 256)
	seenItems := map[string]int{}
	ordinal := 0
	for rows.Next() {
		var itemID, itemType string
		var raw []byte
		var createdMS int64
		var rolloutOrdinal int
		if err := rows.Scan(&itemID, &itemType, &raw, &createdMS, &rolloutOrdinal); err != nil {
			return nil, codexDBMeta{}, err
		}
		ordinal++
		if rolloutOrdinal > 0 {
			ordinal = rolloutOrdinal
		}
		item, ok := normalizeCodexDBItem(raw, itemType, itemID, ordinal, createdMS)
		if !ok {
			continue
		}
		// A later projection of the same item supersedes the earlier row.
		if index, exists := seenItems[item.ItemID]; exists {
			items[index] = item
			continue
		}
		seenItems[item.ItemID] = len(items)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, codexDBMeta{}, err
	}
	meta := loadCodexDBMeta(codexHome, nativeSessionID)
	return items, meta, nil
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

func loadCodexDBMeta(codexHome, nativeSessionID string) codexDBMeta {
	db, err := openCodexDB(filepath.Join(codexHome, "state_5.sqlite"))
	if err != nil {
		return codexDBMeta{}
	}
	defer db.Close()
	var meta codexDBMeta
	var updatedMS sql.NullInt64
	err = db.QueryRow(`SELECT COALESCE(title,''), COALESCE(cwd,''), COALESCE(model,''), COALESCE(reasoning_effort,''), COALESCE(updated_at_ms,0)
		FROM threads WHERE id=?`, nativeSessionID).Scan(&meta.Title, &meta.Cwd, &meta.Model, &meta.Effort, &updatedMS)
	if err != nil {
		return codexDBMeta{}
	}
	if updatedMS.Valid {
		meta.UpdatedAtMS = updatedMS.Int64
	}
	return meta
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
			blocks = []map[string]any{{"type": "text", "text": item.Text}}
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
	items, meta, err := loadCodexHistory(r.cfg.CodexHome, key)
	if err != nil {
		r.logger.Debug("codex sqlite history unavailable", "session", session.SessionID, "error", err)
		return session
	}
	if len(items) == 0 {
		return session
	}
	entry = codexHistoryEntry{items: items, meta: meta, loadedAt: time.Now()}
	r.codexHistoryMu.Lock()
	r.codexHistory[key] = entry
	r.codexHistoryMu.Unlock()
	return applyCodexHistory(session, entry)
}

func applyCodexHistory(session *ParsedSession, entry codexHistoryEntry) *ParsedSession {
	enriched := *session
	enriched.Items = entry.items
	if entry.meta.UpdatedAtMS > enriched.UpdatedAtMS {
		enriched.UpdatedAtMS = entry.meta.UpdatedAtMS
	}
	if strings.TrimSpace(enriched.Title) == "" {
		enriched.Title = entry.meta.Title
	}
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
	rows, err := db.QueryContext(ctx, `SELECT id, COALESCE(title,''), COALESCE(cwd,''), COALESCE(model,''), COALESCE(reasoning_effort,''),
		COALESCE(updated_at_ms,0), COALESCE(archived,0), COALESCE(rollout_path,'') FROM threads`)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var id, title, cwd, model, effort, rolloutPath string
		var updatedMS int64
		var archived int
		if err := rows.Scan(&id, &title, &cwd, &model, &effort, &updatedMS, &archived, &rolloutPath); err != nil {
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
		session := &ParsedSession{
			SessionID: sessionID, NativeSessionID: id, HarnessID: harnessID, HarnessKind: "codex",
			Path: rolloutPath, Title: title, Cwd: cwd, Model: model, ReasoningEffort: effort,
			UpdatedAtMS: updatedMS, SourceState: "available",
		}
		s.byID[sessionID] = session
		seen[sessionID] = struct{}{}
	}
}
