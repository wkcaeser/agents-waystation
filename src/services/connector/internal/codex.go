package internal

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

const maxCodexLineBytes = 8 * 1024 * 1024

var waystationNamespace = uuid.MustParse("3f2a7f47-31d0-5f92-9e43-68d4e2f5a811")
var errCodexSessionIdentityChanged = errors.New("codex session identity changed while tailing")

type ParsedItem struct {
	ItemID      string
	Kind        string
	Revision    int64
	ContentHash string
	PayloadJSON []byte
	Ordinal     int
}

type ParsedSession struct {
	SessionID         string
	NativeSessionID   string
	HarnessID         string
	HarnessKind       string
	Path              string
	Title             string
	Cwd               string
	Model             string
	ReasoningEffort   string
	PermissionMode    string
	LatestNativeMsgID string
	UpdatedAtMS       int64
	SourceState       string
	Items             []ParsedItem
	// NativeTurnOpen reports that the native log currently has an open turn
	// (turn/start without a following turn/end). A live DSH turn must stay open
	// across backfill/live publishes instead of being closed as completed.
	NativeTurnOpen bool
	// EventDialect selects the converter for this session's Items when they come
	// from a different scanner than HarnessKind (ACP sessions projected from the
	// underlying Claude Code file use the Claude item dialect).
	EventDialect string
}

type codexEnvelope struct {
	Timestamp string          `json:"timestamp"`
	Ordinal   int             `json:"ordinal"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

type codexSessionMeta struct {
	SessionID string `json:"session_id"`
	ID        string `json:"id"`
	Timestamp string `json:"timestamp"`
	Cwd       string `json:"cwd"`
}

type codexEventPayload struct {
	Type      string          `json:"type"`
	ThreadID  string          `json:"thread_id"`
	TurnID    string          `json:"turn_id"`
	Item      json.RawMessage `json:"item"`
	Info      json.RawMessage `json:"info"`
	Completed int64           `json:"completed_at"`
	Started   int64           `json:"started_at"`
	Message   string          `json:"last_agent_message"`
}

type codexItem struct {
	Type        string          `json:"type"`
	ID          string          `json:"id"`
	Role        string          `json:"role"`
	Content     json.RawMessage `json:"content"`
	SummaryText []string        `json:"summary_text"`
	Command     []string        `json:"command"`
	Cwd         string          `json:"cwd"`
	Status      string          `json:"status"`
	Aggregated  string          `json:"aggregated_output"`
	ExitCode    *int            `json:"exit_code"`
	Changes     json.RawMessage `json:"changes"`
	Stdout      string          `json:"stdout"`
	Stderr      string          `json:"stderr"`
	Path        string          `json:"path"`
}

type codexContent struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	Path     string `json:"path"`
	ImageURL string `json:"image_url"`
}

type codexTurnContext struct {
	Model         string `json:"model"`
	Effort        string `json:"effort"`
	SandboxPolicy struct {
		Type string `json:"type"`
	} `json:"sandbox_policy"`
}

type codexParseState struct {
	meta            codexSessionMeta
	seenMeta        bool
	items           []ParsedItem
	latestTS        time.Time
	malformed       int64
	model           string
	reasoningEffort string
	permissionMode  string
	// turnOpen tracks Codex's explicit event_msg turn markers
	// (task_started / task_complete / turn_aborted). The rollout is written
	// while the turn runs, so a scanner pass that happens mid-turn must not
	// close the trailing conversation turn; without this marker the first
	// reasoning item looked like a complete answer and every later tool call
	// landed after turn/end.
	turnOpen bool
}

type codexParseStats struct {
	Lines     int64
	Malformed int64
}

func stableUUID(parts ...string) string {
	return uuid.NewSHA1(waystationNamespace, []byte(strings.Join(parts, "\x00"))).String()
}

func HarnessID(deviceID, kind, root string) string {
	return stableUUID(deviceID, "harness", kind, root)
}

func SessionID(deviceID, harnessID, nativeSessionID string) string {
	return stableUUID(deviceID, "session", harnessID, nativeSessionID)
}

func stableItemID(sessionID, nativeID, kind string, ordinal int, payload []byte) string {
	if nativeID != "" {
		return "codex_" + nativeID
	}
	sum := sha256.Sum256(append([]byte(fmt.Sprintf("%s\x00%s\x00%d\x00", sessionID, kind, ordinal)), payload...))
	return "codex_" + hex.EncodeToString(sum[:16])
}

func contentHash(payload []byte) string {
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

// createdAtFromUnixMilli normalizes a native millisecond epoch timestamp to an
// RFC3339 UTC string. Non-positive values mean the event carried no timestamp.
func createdAtFromUnixMilli(milliseconds int64) string {
	if milliseconds <= 0 {
		return ""
	}
	return time.UnixMilli(milliseconds).UTC().Format(time.RFC3339Nano)
}

// createdAtFromRFC3339 normalizes a native RFC3339 timestamp to UTC. Empty or
// invalid values mean the event carried no usable timestamp.
func createdAtFromRFC3339(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return ""
	}
	return parsed.UTC().Format(time.RFC3339Nano)
}

// withCreatedAt adds the additive createdAt payload field only when the native
// event exposed a timestamp, so older events keep their existing payload shape.
func withCreatedAt(payload map[string]any, createdAt string) map[string]any {
	if createdAt != "" {
		payload["createdAt"] = createdAt
	}
	return payload
}

// ParseCodexSession parses a complete session file. Only newline-terminated
// JSONL records are consumed, so a file that is still being written never
// produces a partial item.
func ParseCodexSession(deviceID, codexHome, path string) (*ParsedSession, error) {
	session, _, _, err := parseCodexSessionFile(deviceID, codexHome, path)
	return session, err
}

func parseCodexSessionFile(deviceID, codexHome, path string) (*ParsedSession, int64, codexParseStats, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, 0, codexParseStats{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, 0, codexParseStats{}, err
	}
	state := newCodexParseState(info.ModTime())
	nextOffset, stats, err := readCompleteJSONLines(file, 0, state.consumeLine)
	if err != nil {
		return nil, 0, stats, err
	}
	stats.Malformed = state.malformed
	session, err := state.build(deviceID, codexHome, path)
	if err != nil {
		return nil, 0, stats, err
	}
	return session, nextOffset, stats, nil
}

// parseCodexSessionAppend tails only complete lines after offset and returns a
// new session value plus the items added by this pass. The caller commits the
// returned offset with those items before making the new session visible.
func parseCodexSessionAppend(session *ParsedSession, deviceID, codexHome, path string, offset int64, fallback time.Time) (*ParsedSession, []ParsedItem, int64, codexParseStats, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, offset, codexParseStats{}, err
	}
	defer file.Close()
	state := codexParseStateFromSession(session, fallback)
	startItems := len(state.items)
	nextOffset, stats, err := readCompleteJSONLines(file, offset, state.consumeLine)
	if err != nil {
		return nil, nil, offset, stats, err
	}
	stats.Malformed = state.malformed
	updated, err := state.build(deviceID, codexHome, path)
	if err != nil {
		return nil, nil, offset, stats, err
	}
	if updated.SessionID != session.SessionID {
		return nil, nil, offset, stats, errCodexSessionIdentityChanged
	}
	newItems := append([]ParsedItem(nil), updated.Items[startItems:]...)
	return updated, newItems, nextOffset, stats, nil
}

func newCodexParseState(fallback time.Time) *codexParseState {
	return &codexParseState{latestTS: fallback}
}

func codexParseStateFromSession(session *ParsedSession, fallback time.Time) *codexParseState {
	latest := time.UnixMilli(session.UpdatedAtMS)
	if fallback.After(latest) {
		latest = fallback
	}
	return &codexParseState{
		meta:            codexSessionMeta{SessionID: session.NativeSessionID, Cwd: session.Cwd},
		seenMeta:        true,
		items:           append([]ParsedItem(nil), session.Items...),
		latestTS:        latest,
		model:           session.Model,
		reasoningEffort: session.ReasoningEffort,
		permissionMode:  session.PermissionMode,
		turnOpen:        session.NativeTurnOpen,
	}
}

func (s *codexParseState) consumeLine(line []byte) {
	var env codexEnvelope
	if err := json.Unmarshal(line, &env); err != nil {
		s.malformed++
		return
	}
	switch env.Type {
	case "session_meta":
		var meta codexSessionMeta
		if err := json.Unmarshal(env.Payload, &meta); err == nil {
			s.meta = meta
			s.seenMeta = true
			s.observeTimestamp(meta.Timestamp)
		}
	case "turn_context":
		var context codexTurnContext
		if err := json.Unmarshal(env.Payload, &context); err != nil {
			s.malformed++
			return
		}
		if strings.TrimSpace(context.Model) != "" {
			s.model = strings.TrimSpace(context.Model)
		}
		if strings.TrimSpace(context.Effort) != "" {
			s.reasoningEffort = strings.TrimSpace(context.Effort)
		}
		if strings.TrimSpace(context.SandboxPolicy.Type) != "" {
			s.permissionMode = strings.TrimSpace(context.SandboxPolicy.Type)
		}
	case "event_msg":
		var payload codexEventPayload
		if err := json.Unmarshal(env.Payload, &payload); err != nil {
			s.malformed++
			return
		}
		// Codex marks the lifetime of a native turn explicitly. These markers
		// are the authoritative "is the rollout still running" signal: an
		// interrupted turn writes turn_aborted, a finished turn task_complete.
		switch payload.Type {
		case "task_started":
			s.turnOpen = true
			s.observeTimestamp(env.Timestamp)
			return
		case "task_complete", "turn_aborted":
			s.turnOpen = false
			s.observeTimestamp(env.Timestamp)
			return
		}
		if payload.Type != "item_completed" || len(payload.Item) == 0 {
			return
		}
		item, ok := normalizeCodexItem(payload.Item, env.Ordinal, createdAtFromRFC3339(env.Timestamp))
		if !ok {
			return
		}
		item.Ordinal = env.Ordinal
		s.items = append(s.items, item)
		s.observeTimestamp(env.Timestamp)
	}
}

func (s *codexParseState) observeTimestamp(value string) {
	if value == "" {
		return
	}
	if ts, err := time.Parse(time.RFC3339Nano, value); err == nil && ts.After(s.latestTS) {
		s.latestTS = ts
	}
}

func (s *codexParseState) build(deviceID, codexHome, path string) (*ParsedSession, error) {
	if !s.seenMeta || s.meta.SessionID == "" && s.meta.ID == "" {
		return nil, fmt.Errorf("not a Codex session: %s", path)
	}
	nativeID := s.meta.SessionID
	if nativeID == "" {
		nativeID = s.meta.ID
	}
	harnessID := HarnessID(deviceID, "codex", codexHome)
	sessionID := SessionID(deviceID, harnessID, nativeID)
	for i := range s.items {
		if s.items[i].ItemID == "" || s.items[i].ItemID == "codex_" {
			s.items[i].ItemID = stableItemID(sessionID, "", s.items[i].Kind, s.items[i].Ordinal, s.items[i].PayloadJSON)
		}
	}
	latestID := ""
	if len(s.items) > 0 {
		latestID = s.items[len(s.items)-1].ItemID
	}
	title := titleFromItems(s.items)
	if title == "" {
		title = "Codex session " + shortID(nativeID)
	}
	sourceState := "available"
	if isArchivedPath(codexHome, path) {
		sourceState = "archived"
	}
	return &ParsedSession{
		SessionID: sessionID, NativeSessionID: nativeID, HarnessID: harnessID, HarnessKind: "codex",
		Path: path, Title: title, Cwd: s.meta.Cwd, Model: s.model, ReasoningEffort: s.reasoningEffort,
		PermissionMode: s.permissionMode, LatestNativeMsgID: latestID,
		UpdatedAtMS: s.latestTS.UnixMilli(), SourceState: sourceState, Items: s.items,
		NativeTurnOpen: s.turnOpen,
	}, nil
}

func titleFromItems(items []ParsedItem) string {
	for _, item := range items {
		if item.Kind != "message" {
			continue
		}
		var payload struct {
			Role   string `json:"role"`
			Blocks []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"blocks"`
		}
		if json.Unmarshal(item.PayloadJSON, &payload) != nil || payload.Role != "user" {
			continue
		}
		for _, block := range payload.Blocks {
			if block.Type != "text" {
				continue
			}
			if title := cleanTitle(block.Text); title != "" {
				return title
			}
		}
	}
	return ""
}

func normalizeCodexItem(raw json.RawMessage, ordinal int, createdAt string) (ParsedItem, bool) {
	var item codexItem
	if err := json.Unmarshal(raw, &item); err != nil {
		return ParsedItem{}, false
	}
	var payload any
	var kind string
	switch item.Type {
	case "UserMessage", "AgentMessage":
		role := "user"
		if item.Type == "AgentMessage" {
			role = "assistant"
		}
		blocks := codexContentBlocks(item.Content, role)
		if len(blocks) == 0 {
			return ParsedItem{}, false
		}
		kind = "message"
		payload = withCreatedAt(map[string]any{"role": role, "blocks": blocks}, createdAt)
	case "Reasoning":
		text := strings.Join(item.SummaryText, "\n\n")
		if strings.TrimSpace(text) == "" {
			return ParsedItem{}, false
		}
		kind = "reasoning"
		payload = withCreatedAt(map[string]any{"text": text, "summary": true}, createdAt)
	case "CommandExecution":
		kind = "tool_call"
		payload = map[string]any{
			"toolName": "shell", "callId": item.ID, "status": item.Status,
			"input":  map[string]any{"command": item.Command, "cwd": fileURLToPath(item.Cwd)},
			"output": truncateUTF8(item.Aggregated, 120*1024), "exitCode": item.ExitCode,
		}
		if len(item.Aggregated) > 120*1024 {
			payload.(map[string]any)["truncated"] = true
		}
	case "FileChange":
		kind = "diff"
		payload = map[string]any{"toolName": "apply_patch", "status": item.Status, "changes": json.RawMessage(truncateRaw(item.Changes, 120*1024)), "stdout": truncateUTF8(item.Stdout, 32*1024), "stderr": truncateUTF8(item.Stderr, 32*1024)}
	case "ImageView":
		kind = "image"
		imagePath := fileURLToPath(item.Path)
		payload = map[string]any{"path": imagePath}
		if name := filepath.Base(strings.TrimSpace(imagePath)); name != "" && name != "." && name != string(filepath.Separator) {
			payload.(map[string]any)["name"] = name
		}
	case "ContextCompaction":
		kind = "status"
		payload = map[string]any{"status": "compacted", "text": "Context compacted"}
	default:
		kind = "raw"
		payload = map[string]any{"type": item.Type, "raw": json.RawMessage(raw)}
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return ParsedItem{}, false
	}
	itemID := ""
	if item.ID != "" {
		itemID = "codex_" + item.ID
	}
	return ParsedItem{ItemID: itemID, Kind: kind, Revision: int64(ordinal) + 1, ContentHash: contentHash(data), PayloadJSON: data, Ordinal: ordinal}, true
}

// readCompleteJSONLines consumes only newline-terminated records. A trailing
// partial line is left unread and does not move nextOffset. Complete but
// oversized lines are skipped and counted as malformed so one bad record does
// not block the rest of the file.
func readCompleteJSONLines(file *os.File, start int64, consume func([]byte)) (int64, codexParseStats, error) {
	var stats codexParseStats
	if _, err := file.Seek(start, io.SeekStart); err != nil {
		return start, stats, err
	}
	reader := bufio.NewReaderSize(file, 64*1024)
	next := start
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 && line[len(line)-1] == '\n' {
			next += int64(len(line))
			stats.Lines++
			if len(line)-1 > maxCodexLineBytes {
				stats.Malformed++
			} else {
				line = line[:len(line)-1]
				if len(line) > 0 && line[len(line)-1] == '\r' {
					line = line[:len(line)-1]
				}
				consume(line)
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return next, stats, nil
			}
			return next, stats, err
		}
	}
}

func codexContentBlocks(raw json.RawMessage, role string) []map[string]any {
	var content []codexContent
	if err := json.Unmarshal(raw, &content); err != nil {
		var single codexContent
		if err := json.Unmarshal(raw, &single); err != nil {
			return nil
		}
		content = []codexContent{single}
	}
	blocks := make([]map[string]any, 0, len(content))
	textParts := make([]string, 0, len(content))
	for _, c := range content {
		switch strings.ToLower(c.Type) {
		case "text", "input_text", "output_text":
			if c.Text != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": c.Text})
				textParts = append(textParts, c.Text)
			}
		case "local_image", "input_image", "image":
			path := fileURLToPath(strings.TrimSpace(c.Path))
			if path == "" {
				path = fileURLToPath(strings.TrimSpace(c.ImageURL))
			}
			if path == "" || strings.Contains(path, "://") {
				continue
			}
			name := filepath.Base(path)
			if name == "" || name == "." || name == string(filepath.Separator) {
				name = "image"
			}
			blocks = append(blocks, map[string]any{"type": "image", "path": path, "name": name})
		}
	}
	if role == "user" {
		trimmed := strings.TrimSpace(strings.Join(textParts, "\n\n"))
		if strings.HasPrefix(trimmed, "<environment_context>") || strings.HasPrefix(trimmed, "<skills_instructions>") || strings.HasPrefix(trimmed, "<permissions instructions>") {
			return nil
		}
	}
	return blocks
}

func truncateUTF8(value string, max int) string {
	if len(value) <= max {
		return value
	}
	var b strings.Builder
	for _, r := range value {
		if b.Len()+utf8.RuneLen(r) > max {
			break
		}
		b.WriteRune(r)
	}
	return b.String() + "\n…[truncated by Waystation]"
}

func truncateRaw(value json.RawMessage, max int) json.RawMessage {
	if len(value) <= max {
		return value
	}
	return json.RawMessage(`{"truncated":true,"reason":"payload exceeded connector frame budget"}`)
}

func fileURLToPath(value string) string {
	if strings.HasPrefix(value, "file://") {
		return strings.TrimPrefix(value, "file://")
	}
	return value
}

func cleanTitle(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	runes := []rune(text)
	if len(runes) > 80 {
		return string(runes[:77]) + "..."
	}
	return text
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func isArchivedPath(codexHome, path string) bool {
	rel, err := filepath.Rel(codexHome, path)
	if err != nil {
		return false
	}
	return strings.HasPrefix(rel, "archived_sessions"+string(filepath.Separator))
}

func (s *ParsedSession) ToSummary() *SessionSummary {
	return &SessionSummary{
		SessionId: s.SessionID, HarnessId: s.HarnessID, NativeSessionId: s.NativeSessionID,
		Title: s.Title, Cwd: s.Cwd, LatestNativeMsgId: s.LatestNativeMsgID,
		UpdatedAtUnixMs: s.UpdatedAtMS, SourceState: s.SourceState, Origin: "scanned",
		Model: s.Model, ReasoningEffort: s.ReasoningEffort, PermissionMode: s.PermissionMode,
	}
}

// scanCodexAdapter is the registry entry point for Codex discovery. The
// scanner instance is cached on the Runtime so file offsets survive scans.
func (r *Runtime) scanCodexAdapter(ctx context.Context) (ScanResult, error) {
	r.mu.Lock()
	scanner := r.scanner
	r.mu.Unlock()
	if scanner == nil {
		var err error
		scanner, err = NewCodexScanner(r.cfg, r.state, r.index)
		if err != nil {
			return ScanResult{}, err
		}
		r.mu.Lock()
		r.scanner = scanner
		r.mu.Unlock()
	}
	result, err := scanner.Scan(ctx)
	if err != nil {
		return ScanResult{}, err
	}
	r.mu.Lock()
	r.approvalAvailable = harnessHasCapability(result.Harness, "approve")
	r.mu.Unlock()
	return result, nil
}
