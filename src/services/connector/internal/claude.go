package internal

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Claude Code stores one JSONL file per session under
// projects/<encoded-cwd>/<session-id>.jsonl. The shapes below are version-
// dependent; unknown types/blocks intentionally fall back to raw items.
type claudeEnvelope struct {
	Type          string          `json:"type"`
	Subtype       string          `json:"subtype"`
	UUID          string          `json:"uuid"`
	ParentUUID    string          `json:"parentUuid"`
	SessionID     string          `json:"sessionId"`
	SessionIDV2   string          `json:"session_id"`
	Cwd           string          `json:"cwd"`
	Timestamp     string          `json:"timestamp"`
	Summary       string          `json:"summary"`
	AiTitle       string          `json:"aiTitle"`
	CustomTitle   string          `json:"customTitle"`
	Model         string          `json:"model"`
	IsMeta        bool            `json:"isMeta"`
	TurnCompanion bool            `json:"turnCompanion"`
	Message       json.RawMessage `json:"message"`
	ToolResult    json.RawMessage `json:"toolUseResult"`
}

type claudeMessage struct {
	ID         string          `json:"id"`
	Role       string          `json:"role"`
	Model      string          `json:"model"`
	StopReason string          `json:"stop_reason"`
	Content    json.RawMessage `json:"content"`
}

type claudeContentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
	Source    struct {
		Type      string `json:"type"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
	} `json:"source"`
}

var errClaudeSessionIdentityChanged = errors.New("claude session identity changed while tailing")

type claudeParseState struct {
	deviceID   string
	claudeHome string
	path       string

	nativeSessionID string
	cwd             string
	model           string
	summary         string
	firstUserText   string
	previousTitle   string
	latestTS        time.Time
	malformed       int64

	items             []ParsedItem
	itemIndex         map[string]int
	ordinal           int
	latestNativeMsgID string
	changed           map[string]struct{}
}

func newClaudeParseState(deviceID, claudeHome, path string, fallback time.Time) *claudeParseState {
	nativeSessionID := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	return &claudeParseState{
		deviceID: deviceID, claudeHome: claudeHome, path: path,
		nativeSessionID: nativeSessionID, latestTS: fallback,
		itemIndex: map[string]int{}, changed: map[string]struct{}{},
	}
}

func claudeParseStateFromSession(session *ParsedSession, fallback time.Time) *claudeParseState {
	latest := time.UnixMilli(session.UpdatedAtMS)
	if fallback.After(latest) {
		latest = fallback
	}
	cwd := session.Cwd
	// Cached sessions written before the cwd was pinned may carry the last
	// tool directory instead of the project workspace. Recover the first cwd
	// from the transcript so a resumed session and the sidebar stay in the
	// workspace it was created in.
	if initial := claudeTranscriptCwd(session.Path); initial != "" {
		cwd = initial
	}
	state := &claudeParseState{
		path:            session.Path,
		nativeSessionID: session.NativeSessionID, cwd: cwd, model: session.Model,
		latestTS: latest, previousTitle: session.Title, items: append([]ParsedItem(nil), session.Items...),
		itemIndex: map[string]int{}, latestNativeMsgID: session.LatestNativeMsgID,
		changed: map[string]struct{}{},
	}
	for index, item := range state.items {
		state.itemIndex[item.ItemID] = index
		if item.Ordinal > state.ordinal {
			state.ordinal = item.Ordinal
		}
	}
	return state
}

// ParseClaudeSession parses a complete Claude JSONL file. Only newline-terminated
// records are consumed so a file being written never yields a partial item.
func ParseClaudeSession(deviceID, claudeHome, path string) (*ParsedSession, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	state := newClaudeParseState(deviceID, claudeHome, path, info.ModTime())
	if _, _, err := readCompleteJSONLines(file, 0, state.consumeLine); err != nil {
		return nil, err
	}
	session, err := state.build()
	if err != nil {
		return nil, err
	}
	return session, nil
}

func parseClaudeSessionFile(deviceID, claudeHome, path string) (*ParsedSession, int64, codexParseStats, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, 0, codexParseStats{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, 0, codexParseStats{}, err
	}
	state := newClaudeParseState(deviceID, claudeHome, path, info.ModTime())
	nextOffset, stats, err := readCompleteJSONLines(file, 0, state.consumeLine)
	if err != nil {
		return nil, 0, stats, err
	}
	stats.Malformed = state.malformed
	session, err := state.build()
	if err != nil {
		return nil, 0, stats, err
	}
	return session, nextOffset, stats, nil
}

func parseClaudeSessionAppend(session *ParsedSession, deviceID, claudeHome, path string, offset int64, fallback time.Time) (*ParsedSession, []ParsedItem, int64, codexParseStats, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, offset, codexParseStats{}, err
	}
	defer file.Close()
	state := claudeParseStateFromSession(session, fallback)
	state.deviceID = deviceID
	state.claudeHome = claudeHome
	state.path = path
	nextOffset, stats, err := readCompleteJSONLines(file, offset, state.consumeLine)
	if err != nil {
		return nil, nil, offset, stats, err
	}
	stats.Malformed = state.malformed
	updated, err := state.build()
	if err != nil {
		return nil, nil, offset, stats, err
	}
	if updated.SessionID != session.SessionID {
		return nil, nil, offset, stats, errClaudeSessionIdentityChanged
	}
	return updated, state.changedItems(), nextOffset, stats, nil
}

func (s *claudeParseState) consumeLine(line []byte) {
	var env claudeEnvelope
	if err := json.Unmarshal(line, &env); err != nil {
		s.malformed++
		return
	}
	if env.SessionID == "" {
		env.SessionID = env.SessionIDV2
	}
	if env.SessionID != "" {
		s.nativeSessionID = env.SessionID
	}
	// Claude writes the cwd of the directory its current tool/command is in,
	// which can drift into subdirectories after a Bash cd. The first cwd is
	// the project workspace and is the stable identity used for grouping.
	if s.cwd == "" {
		if cwd := strings.TrimSpace(env.Cwd); cwd != "" {
			s.cwd = cwd
		}
	}
	if strings.TrimSpace(env.Model) != "" {
		s.model = strings.TrimSpace(env.Model)
	}
	s.observeTimestamp(env.Timestamp)
	switch env.Type {
	case "summary":
		if strings.TrimSpace(env.Summary) != "" {
			s.summary = strings.TrimSpace(env.Summary)
		}
	case "ai-title":
		if strings.TrimSpace(env.AiTitle) != "" {
			s.summary = strings.TrimSpace(env.AiTitle)
		}
	case "custom-title":
		if strings.TrimSpace(env.CustomTitle) != "" {
			s.summary = strings.TrimSpace(env.CustomTitle)
		}
	case "user", "assistant":
		// Claude Code/ACP writes synthetic user-role companion events (image
		// markers, system reminders) with isMeta/turnCompanion. They are not user
		// input and must not become duplicated chat bubbles.
		if env.Type == "user" && (env.IsMeta || env.TurnCompanion) {
			return
		}
		s.consumeMessage(env, line)
	case "system":
		var system struct {
			Cwd   string `json:"cwd"`
			Model string `json:"model"`
		}
		_ = json.Unmarshal(line, &system)
		if system.Cwd != "" && s.cwd == "" {
			s.cwd = system.Cwd
		}
		if system.Model != "" {
			s.model = system.Model
		}
	default:
		s.emitRawEvent(env, line)
	}
}

func (s *claudeParseState) consumeMessage(env claudeEnvelope, line []byte) {
	if len(env.Message) == 0 {
		s.emitRawEvent(env, line)
		return
	}
	var message claudeMessage
	if err := json.Unmarshal(env.Message, &message); err != nil {
		s.malformed++
		return
	}
	role := message.Role
	if role == "" {
		role = env.Type
	}
	// Claude Code writes internal synthetic assistant rows (for example
	// "No response requested." when an ACP prompt is coalesced) with a
	// <synthetic> model and a stale timestamp. They are transport bookkeeping,
	// not model replies, and must not become reply bubbles or change the
	// session's model.
	if strings.EqualFold(strings.TrimSpace(role), "assistant") && strings.TrimSpace(message.Model) == "<synthetic>" {
		return
	}
	if message.Model != "" {
		s.model = message.Model
	}
	messageID := strings.TrimSpace(message.ID)
	stopReason := strings.TrimSpace(message.StopReason)
	eventKey := claudeEventKey(env, line)
	createdAt := createdAtFromRFC3339(env.Timestamp)
	blocks, err := decodeClaudeContent(message.Content)
	if err != nil {
		s.emitRawEvent(env, line)
		return
	}
	messageBlocks := make([]map[string]any, 0, len(blocks))
	for blockIndex, block := range blocks {
		switch block.Type {
		case "text":
			text := strings.TrimSpace(block.Text)
			if text == "" {
				continue
			}
			// Claude Code writes this synthetic user-role event when the user
			// stops a turn. It is not user input and must not become a YOU
			// bubble in the conversation.
			if role == "user" && text == "[Request interrupted by user]" {
				s.emitItem(claudeItem("claude_"+eventKey+"_interrupt", "turn_end", map[string]any{"type": "interrupt"}))
				continue
			}
			if role == "user" && strings.HasPrefix(text, "[Image: source: ") {
				continue
			}
			messageBlocks = append(messageBlocks, map[string]any{"type": "text", "text": text})
		case "image":
			if role != "user" {
				s.emitItem(claudeItem(fmt.Sprintf("claude_%s_raw_%d", eventKey, blockIndex), "raw", map[string]any{
					"type": "content_block", "blockType": block.Type, "raw": json.RawMessage(mustMarshal(block)),
				}))
				continue
			}
			if path, err := writeClaudeInlineImage(block.Source.Data, block.Source.MediaType); err == nil {
				messageBlocks = append(messageBlocks, map[string]any{
					"type": "image", "path": path, "name": filepath.Base(path), "mime": block.Source.MediaType,
				})
			}
		case "thinking", "reasoning":
			text := strings.TrimSpace(block.Thinking)
			if text == "" {
				text = strings.TrimSpace(block.Text)
			}
			if text == "" {
				continue
			}
			payload := map[string]any{"text": text, "summary": true}
			if messageID != "" {
				payload["messageId"] = messageID
			}
			if stopReason != "" {
				payload["stopReason"] = stopReason
			}
			s.emitItem(claudeItem(fmt.Sprintf("claude_%s_thinking_%d", eventKey, blockIndex), "reasoning", withCreatedAt(
				payload, createdAt,
			)))
		case "tool_use":
			toolID := strings.TrimSpace(block.ID)
			if toolID == "" {
				toolID = fmt.Sprintf("%s_tool_%d", eventKey, blockIndex)
			}
			if index, ok := s.itemIndex["tool:"+toolID]; ok {
				var existingPayload struct {
					Status string `json:"status"`
				}
				if json.Unmarshal(s.items[index].PayloadJSON, &existingPayload) == nil && existingPayload.Status == "completed" {
					continue
				}
			}
			var input any = map[string]any{}
			if len(block.Input) > 0 {
				_ = json.Unmarshal(block.Input, &input)
			}
			payload := map[string]any{
				"toolName": block.Name, "callId": toolID, "status": "running", "input": input,
			}
			if messageID != "" {
				payload["messageId"] = messageID
			}
			if stopReason != "" {
				payload["stopReason"] = stopReason
			}
			s.emitItem(claudeItem("tool:"+toolID, "tool_call", payload))
		case "tool_result":
			s.consumeToolResult(env, block, blockIndex)
		default:
			s.emitItem(claudeItem(fmt.Sprintf("claude_%s_raw_%d", eventKey, blockIndex), "raw", map[string]any{
				"type": "content_block", "blockType": block.Type, "raw": json.RawMessage(mustMarshal(block)),
			}))
		}
	}
	if len(messageBlocks) > 0 {
		itemID := "claude_" + eventKey
		if len(blocks) > 1 {
			itemID = fmt.Sprintf("claude_%s_text_0", eventKey)
		}
		payload := map[string]any{"role": role, "blocks": messageBlocks}
		if messageID != "" {
			payload["messageId"] = messageID
		}
		if stopReason != "" {
			payload["stopReason"] = stopReason
		}
		s.emitItem(claudeItem(itemID, "message", withCreatedAt(payload, createdAt)))
		if role == "user" && s.firstUserText == "" {
			for _, b := range messageBlocks {
				if text, ok := b["text"].(string); ok {
					if title := cleanTitle(text); title != "" {
						s.firstUserText = title
						break
					}
				}
			}
		}
	}
}

// Claude Code writes inbound image content as a base64 source block in its
// native transcript. Materialize it into a private, content-addressed temp
// file; the connector image asset resolver uploads it when the session is
// opened. The payload never exposes base64 to clients.
func writeClaudeInlineImage(data, mediaType string) (string, error) {
	raw := strings.TrimSpace(data)
	if raw == "" {
		return "", errors.New("empty inline image")
	}
	decoded, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return "", errors.New("invalid inline image")
	}
	if len(decoded) == 0 || len(decoded) > 20<<20 {
		return "", errors.New("inline image size is invalid")
	}
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if _, _, err := mime.ParseMediaType(mediaType); err != nil || !strings.HasPrefix(mediaType, "image/") {
		return "", errors.New("inline image type is invalid")
	}
	sum := sha256.Sum256(decoded)
	ext := ".img"
	switch mediaType {
	case "image/png":
		ext = ".png"
	case "image/jpeg":
		ext = ".jpg"
	case "image/gif":
		ext = ".gif"
	case "image/webp":
		ext = ".webp"
	default:
		return "", errors.New("inline image type is not allowed")
	}
	dir := filepath.Join(os.TempDir(), "waystation-claude-images")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, hex.EncodeToString(sum[:])+ext)
	if err := os.WriteFile(path, decoded, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

func (s *claudeParseState) consumeToolResult(env claudeEnvelope, block claudeContentBlock, blockIndex int) {
	toolID := strings.TrimSpace(block.ToolUseID)
	if toolID == "" {
		s.emitRawEvent(env, mustMarshal(block))
		return
	}
	output := claudeToolResultText(block.Content)
	if output == "" && len(env.ToolResult) > 0 {
		output = claudeToolResultText(env.ToolResult)
	}
	status := "completed"
	if block.IsError {
		status = "failed"
	}
	itemID := "tool:" + toolID
	if index, ok := s.itemIndex[itemID]; ok {
		var payload map[string]any
		if json.Unmarshal(s.items[index].PayloadJSON, &payload) != nil {
			payload = map[string]any{"callId": toolID}
		}
		payload["output"] = output
		payload["isError"] = block.IsError
		payload["status"] = status
		s.emitItem(claudeItem(itemID, "tool_call", payload))
		return
	}
	s.emitItem(claudeItem(itemID, "tool_call", map[string]any{
		"toolName": "", "callId": toolID, "status": status, "output": output, "isError": block.IsError,
		"orphanResult": true,
	}))
}

func (s *claudeParseState) emitRawEvent(env claudeEnvelope, raw []byte) {
	key := claudeEventKey(env, raw)
	s.emitItem(claudeItem("claude_"+key+"_raw", "raw", map[string]any{
		"type": env.Type, "subtype": env.Subtype, "raw": json.RawMessage(append([]byte(nil), raw...)),
	}))
}

func (s *claudeParseState) emitItem(item ParsedItem) {
	if item.ItemID == "" {
		return
	}
	if index, ok := s.itemIndex[item.ItemID]; ok {
		existing := s.items[index]
		if existing.ContentHash == item.ContentHash {
			return
		}
		item.Revision = existing.Revision + 1
		item.Ordinal = existing.Ordinal
		s.items[index] = item
	} else {
		item.Revision = 1
		s.ordinal++
		item.Ordinal = s.ordinal
		s.itemIndex[item.ItemID] = len(s.items)
		s.items = append(s.items, item)
	}
	s.changed[item.ItemID] = struct{}{}
	s.latestNativeMsgID = item.ItemID
}

func (s *claudeParseState) observeTimestamp(value string) {
	if strings.TrimSpace(value) == "" {
		return
	}
	if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil && parsed.After(s.latestTS) {
		s.latestTS = parsed
	}
}

func (s *claudeParseState) build() (*ParsedSession, error) {
	if s.nativeSessionID == "" {
		return nil, fmt.Errorf("not a Claude session: %s", s.path)
	}
	root, err := filepath.Abs(s.claudeHome)
	if err != nil {
		root = s.claudeHome
	}
	harnessID := HarnessID(s.deviceID, "claude", root)
	sessionID := SessionID(s.deviceID, harnessID, s.nativeSessionID)
	cwd := s.cwd
	if cwd == "" {
		cwd = claudeProjectCwd(s.claudeHome, s.path)
	}
	title := cleanTitle(s.summary)
	if title == "" {
		previous := s.previousTitle
		// Claude creates the transcript before its first prompt is written.
		// A scan during that window records the fallback title; later appends
		// must be allowed to replace it with the first user message instead of
		// freezing the placeholder as previousTitle.
		fallback := claudeFallbackTitle(s.nativeSessionID)
		if previous != "" && previous != fallback {
			title = previous
		}
	}
	if title == "" {
		title = s.firstUserText
	}
	if title == "" {
		title = claudeFallbackTitle(s.nativeSessionID)
	}
	latest := s.latestNativeMsgID
	if latest == "" && len(s.items) > 0 {
		latest = s.items[len(s.items)-1].ItemID
	}
	return &ParsedSession{
		SessionID: sessionID, NativeSessionID: s.nativeSessionID, HarnessID: harnessID,
		HarnessKind: "claude", Path: s.path, Title: title, Cwd: cwd, Model: s.model,
		LatestNativeMsgID: latest, UpdatedAtMS: s.latestTS.UnixMilli(), SourceState: "available",
		NativeTurnOpen: claudeNativeTurnOpen(s.items),
		Items:          s.items,
	}, nil
}

func claudeFallbackTitle(nativeSessionID string) string {
	return "Claude session " + shortID(nativeSessionID)
}

func (s *claudeParseState) changedItems() []ParsedItem {
	out := make([]ParsedItem, 0, len(s.changed))
	for id := range s.changed {
		if index, ok := s.itemIndex[id]; ok {
			out = append(out, s.items[index])
		}
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].Ordinal < out[j-1].Ordinal; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

func decodeClaudeContent(raw json.RawMessage) ([]claudeContentBlock, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return []claudeContentBlock{{Type: "text", Text: text}}, nil
	}
	var blocks []claudeContentBlock
	if err := json.Unmarshal(raw, &blocks); err == nil {
		return blocks, nil
	}
	var block claudeContentBlock
	if err := json.Unmarshal(raw, &block); err != nil || block.Type == "" {
		return nil, errors.New("unsupported Claude content shape")
	}
	return []claudeContentBlock{block}, nil
}

func claudeToolResultText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return truncateUTF8(text, 120*1024)
	}
	var blocks []claudeContentBlock
	if err := json.Unmarshal(raw, &blocks); err == nil {
		parts := make([]string, 0, len(blocks))
		for _, block := range blocks {
			if block.Text != "" {
				parts = append(parts, block.Text)
			}
		}
		return truncateUTF8(strings.Join(parts, "\n\n"), 120*1024)
	}
	var value map[string]any
	if err := json.Unmarshal(raw, &value); err == nil {
		for _, key := range []string{"stdout", "stderr", "output", "content", "text"} {
			if text, ok := value[key].(string); ok && strings.TrimSpace(text) != "" {
				return truncateUTF8(text, 120*1024)
			}
		}
	}
	return truncateUTF8(string(raw), 120*1024)
}

func claudeEventKey(env claudeEnvelope, raw []byte) string {
	if id := strings.TrimSpace(env.UUID); id != "" {
		return id
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

func claudeItem(itemID, kind string, payload any) ParsedItem {
	data, err := json.Marshal(payload)
	if err != nil {
		data = []byte(`{"type":"error"}`)
	}
	return ParsedItem{ItemID: itemID, Kind: kind, Revision: 1, ContentHash: contentHash(data), PayloadJSON: data}
}

func mustMarshal(value any) []byte {
	data, _ := json.Marshal(value)
	return data
}

func claudeProjectCwd(claudeHome, sessionPath string) string {
	root := filepath.Join(claudeHome, "projects")
	relative, err := filepath.Rel(root, filepath.Dir(sessionPath))
	if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return ""
	}
	decoded := strings.ReplaceAll(relative, "-", string(filepath.Separator))
	if !strings.HasPrefix(decoded, string(filepath.Separator)) {
		decoded = string(filepath.Separator) + decoded
	}
	return filepath.Clean(decoded)
}

// claudeTranscriptCwd returns the first non-empty cwd recorded in a Claude
// transcript. Later rows can carry a transient tool cwd after the agent
// changes directories; the first row identifies the project workspace.
func claudeTranscriptCwd(sessionPath string) string {
	if strings.TrimSpace(sessionPath) == "" {
		return ""
	}
	file, err := os.Open(sessionPath)
	if err != nil {
		return ""
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	for lines := 0; lines < 512; lines++ {
		var envelope struct {
			Cwd string `json:"cwd"`
		}
		if err := decoder.Decode(&envelope); err != nil {
			return ""
		}
		if cwd := strings.TrimSpace(envelope.Cwd); cwd != "" {
			return cwd
		}
	}
	return ""
}

// claudeSessionRoot is kept small so the scanner can share path validation with
// cached-session filtering.
func claudeSessionRoot(claudeHome string) string {
	if absolute, err := filepath.Abs(claudeHome); err == nil {
		return absolute
	}
	return claudeHome
}

func isClaudeSessionPath(claudeHome, sessionPath string) bool {
	root := filepath.Join(claudeSessionRoot(claudeHome), "projects")
	relative, err := filepath.Rel(root, sessionPath)
	return err == nil && relative != "." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

// scanClaudeAdapter is the registry entry point for Claude discovery.
func (r *Runtime) scanClaudeAdapter(ctx context.Context) (ScanResult, error) {
	r.mu.Lock()
	scanner := r.claudeScanner
	probeFn := r.claudeProbeFn
	r.mu.Unlock()
	if scanner == nil {
		var err error
		scanner, err = NewClaudeScanner(r.cfg, r.state, r.index, probeFn)
		if err != nil {
			return ScanResult{}, err
		}
		r.mu.Lock()
		r.claudeScanner = scanner
		r.mu.Unlock()
	}
	result, err := scanner.Scan(ctx)
	if err != nil {
		return ScanResult{}, err
	}
	r.applyClaudeControlSelections(&result)
	probe := scanner.Probe()
	r.mu.Lock()
	r.claudeControl = harnessHasCapability(result.Harness, "create") && harnessHasCapability(result.Harness, "send")
	r.claudeSupportsApproval = probe.SupportsApproval
	r.claudeSupportsAttachments = probe.SupportsAttachments
	r.claudeProbeObserved = true
	r.claudeSupportsSessionID = probe.SupportsSessionID
	r.mu.Unlock()
	return result, nil
}
