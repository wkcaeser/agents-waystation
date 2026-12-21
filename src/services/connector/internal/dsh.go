package internal

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
)

const (
	maxDSHFileBytes = 64 << 20
	maxDSHLineBytes = 8 << 20

	// dshSubagentSourceState is persisted in the Connector-local index only.
	// DSH writes delegated child sessions under the same sessions tree as user
	// sessions; this marker keeps them out of the exposed session list across
	// Connector restarts without deleting their local cache or source file.
	dshSubagentSourceState = "subagent"
	// dshBlankSourceState travels in SessionSummary.source_state. Unlike a
	// subagent, a draft keeps its address and can become available on any scan.
	dshBlankSourceState = "dsh_blank"
)

type dshEnvelope struct {
	Type string          `json:"type"`
	Seq  *int64          `json:"seq"`
	Time int64           `json:"time"`
	Data json.RawMessage `json:"data"`
}

type dshEvent struct {
	line   []byte
	env    dshEnvelope
	seq    int64
	hasSeq bool
}

type dshHeader struct {
	ID              string `json:"id"`
	Version         int    `json:"version"`
	Cwd             string `json:"cwd"`
	CreatedAt       int64  `json:"createdAt"`
	AgentPreset     string `json:"agentPreset"`
	Origin          string `json:"origin"`
	ParentSession   string `json:"parentSession"`
	DelegationDepth int    `json:"delegationDepth"`
	IsSeeded        bool   `json:"isSeeded"`
}

// dshHeaderIsSubagent reports whether a v4 session header describes a
// delegated child session. DSH writes origin="subagent" on delegated children
// and records their nesting level in delegationDepth; either signal is
// authoritative on its own so a header emitted by a different DSH version is
// still classified conservatively. Root/user sessions have neither signal.
func dshHeaderIsSubagent(header dshHeader) bool {
	if header.DelegationDepth > 0 {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(header.Origin), "subagent")
}

type dshBlock struct {
	Type       string `json:"type"`
	Text       string `json:"text"`
	ID         string `json:"id"`
	Name       string `json:"name"`
	Arguments  string `json:"arguments"`
	Attachment struct {
		AttachmentID string `json:"attachmentId"`
		MediaType    string `json:"mediaType"`
		Name         string `json:"name"`
		Width        int    `json:"width"`
		Height       int    `json:"height"`
		Bytes        int64  `json:"bytes"`
	} `json:"attachment"`
}

type dshUserData struct {
	Content []dshBlock `json:"content"`
	Role    string     `json:"role"`
	ID      string     `json:"id"`
	Source  struct {
		Kind  string `json:"kind"`
		RpcID string `json:"rpcId"`
	} `json:"source"`
}

type dshAssistantData struct {
	Message struct {
		Role    string     `json:"role"`
		ID      string     `json:"id"`
		Content []dshBlock `json:"content"`
		Source  struct {
			Model string `json:"model"`
		} `json:"source"`
	} `json:"message"`
}

type dshToolCallData struct {
	CallID    string `json:"callId"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type dshToolResultData struct {
	Message struct {
		ToolCallID string     `json:"toolCallId"`
		Content    []dshBlock `json:"content"`
		IsError    bool       `json:"isError"`
		ID         string     `json:"id"`
	} `json:"message"`
}

type dshControlData struct {
	Preset string `json:"preset"`
	Mode   string `json:"mode"`
	Policy string `json:"policy"`
}

type dshTitleData struct {
	Title string `json:"title"`
}

type dshTurnStartData struct {
	Turn int `json:"turn"`
}

type dshTurnEndData struct {
	Turn   int             `json:"turn"`
	Reason json.RawMessage `json:"reason"`
}

type dshFile struct {
	events    []dshEvent
	header    dshHeader
	title     string
	maxSeq    int64
	malformed int64
	lines     int64
}

// isBlank recognizes an ordinary DSH Session with only initialization or
// selection records. Use the native log rather than parsed chat items: an
// accepted inbox entry, a command-only or failed turn, or an unrecognized
// event may carry work even when AW has no chat bubble to render yet.
func (f dshFile) isBlank() bool {
	if f.header.Version != dshSupportedSessionVersion || f.header.Origin != "" || f.header.ParentSession != "" ||
		f.header.IsSeeded || f.header.DelegationDepth != 0 || f.malformed != 0 ||
		len(f.events) == 0 || f.events[0].env.Type != "session" {
		return false
	}
	// The initial header must name the session; the display ID recovered from
	// a filename on parse failure is not evidence that this is a blank draft.
	var header dshHeader
	if err := json.Unmarshal(f.events[0].line, &header); err != nil || header.ID == "" {
		return false
	}
	for _, event := range f.events[1:] {
		switch event.env.Type {
		case "permission/preset", "sandbox/mode", "approval/policy", "team/mode", "session/end-seed",
			"model/selection", "agent-preset/selected", "working-directory/change", "workspace-root/change":
		default:
			return false
		}
	}
	return true
}

type dshParseState struct {
	deviceID   string
	dshHome    string
	path       string
	nativeID   string
	cwd        string
	model      string
	title      string
	firstUser  string
	previous   string
	permission string
	latestTS   time.Time
	malformed  int64

	items             []ParsedItem
	itemIndex         map[string]int
	ordinal           int
	latestNativeMsgID string
	changed           map[string]struct{}
	lastSeq           int64
	subagent          bool
	blank             bool
	nativeTurnOpen    bool
}

func newDSHParseState(deviceID, dshHome, path string, header dshHeader, fallback time.Time) *dshParseState {
	nativeID := strings.TrimSpace(header.ID)
	if nativeID == "" {
		nativeID = filepath.Base(filepath.Dir(path))
	}
	return &dshParseState{
		deviceID: deviceID, dshHome: dshHome, path: path, nativeID: nativeID,
		cwd: header.Cwd, latestTS: fallback, itemIndex: map[string]int{}, changed: map[string]struct{}{},
		lastSeq: -1, subagent: dshHeaderIsSubagent(header),
	}
}

func dshParseStateFromSession(session *ParsedSession, fallback time.Time) *dshParseState {
	latest := time.UnixMilli(session.UpdatedAtMS)
	if fallback.After(latest) {
		latest = fallback
	}
	state := &dshParseState{
		deviceID: session.HarnessID, dshHome: "", path: session.Path,
		nativeID: session.NativeSessionID, cwd: session.Cwd, model: session.Model,
		permission: session.PermissionMode, previous: session.Title, latestTS: latest,
		items: append([]ParsedItem(nil), session.Items...), itemIndex: map[string]int{},
		latestNativeMsgID: session.LatestNativeMsgID, changed: map[string]struct{}{},
		lastSeq: -1, subagent: session.SourceState == dshSubagentSourceState,
		nativeTurnOpen: session.NativeTurnOpen,
	}
	for index, item := range state.items {
		state.itemIndex[item.ItemID] = index
		if item.Ordinal > state.ordinal {
			state.ordinal = item.Ordinal
		}
	}
	return state
}

// readDSHFile decodes a v4 DSH JSONL file. The format is zstd-compressed JSONL;
// v1 reads the whole file (bounded) and relies on seq-based incremental item
// emission rather than byte offsets.
func readDSHFile(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	decoder, err := zstd.NewReader(file, zstd.WithDecoderConcurrency(1))
	if err != nil {
		return nil, err
	}
	defer decoder.Close()
	data, err := io.ReadAll(io.LimitReader(decoder, maxDSHFileBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxDSHFileBytes {
		return nil, errors.New("DSH session exceeds the connector decompression limit")
	}
	return data, nil
}

func parseDSHFile(path string) (dshFile, error) {
	data, err := readDSHFile(path)
	if err != nil {
		return dshFile{}, err
	}
	parsed := dshFile{maxSeq: -1}
	for _, line := range bytes.Split(data, []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		parsed.lines++
		if len(line) > maxDSHLineBytes {
			parsed.malformed++
			continue
		}
		var env dshEnvelope
		if err := json.Unmarshal(line, &env); err != nil {
			parsed.malformed++
			continue
		}
		event := dshEvent{line: append([]byte(nil), line...), env: env}
		if env.Seq != nil {
			event.seq = *env.Seq
			event.hasSeq = true
			if event.seq > parsed.maxSeq {
				parsed.maxSeq = event.seq
			}
		}
		switch env.Type {
		case "session":
			var header dshHeader
			if json.Unmarshal(line, &header) == nil {
				parsed.header = header
			}
		case "session/title":
			var title dshTitleData
			if json.Unmarshal(env.Data, &title) == nil && strings.TrimSpace(title.Title) != "" {
				parsed.title = strings.TrimSpace(title.Title)
			}
		}
		parsed.events = append(parsed.events, event)
	}
	if parsed.header.ID == "" {
		parsed.header.ID = filepath.Base(filepath.Dir(path))
	}
	if parsed.header.ID == "" && len(parsed.events) == 0 {
		return dshFile{}, errors.New("empty DSH session")
	}
	return parsed, nil
}

func (s *dshParseState) consumeEvent(event dshEvent, includeItems bool) {
	if event.hasSeq && event.seq > s.lastSeq {
		s.lastSeq = event.seq
	}
	if event.env.Type == "" {
		return
	}
	switch event.env.Type {
	case "session":
		var header dshHeader
		if json.Unmarshal(event.line, &header) == nil {
			if header.ID != "" {
				s.nativeID = header.ID
			}
			if strings.TrimSpace(header.Cwd) != "" {
				s.cwd = strings.TrimSpace(header.Cwd)
			}
			s.subagent = dshHeaderIsSubagent(header)
		}
		return
	case "session/title":
		var title dshTitleData
		if json.Unmarshal(event.env.Data, &title) == nil && strings.TrimSpace(title.Title) != "" {
			s.title = strings.TrimSpace(title.Title)
		}
		return
	case "permission/preset", "sandbox/mode":
		var control dshControlData
		if json.Unmarshal(event.env.Data, &control) == nil {
			if control.Mode != "" {
				s.permission = control.Mode
			} else if control.Preset != "" {
				s.permission = control.Preset
			}
		}
		return
	case "approval/policy":
		return
	case "turn/start":
		s.nativeTurnOpen = true
		if includeItems {
			var data dshTurnStartData
			_ = json.Unmarshal(event.env.Data, &data)
			s.emitItem(dshItem(s.eventID(event, ""), "turn_start", withCreatedAt(
				map[string]any{"turn": data.Turn}, createdAtFromUnixMilli(event.env.Time),
			)))
		}
		return
	case "turn/end":
		s.nativeTurnOpen = false
		if includeItems {
			var data dshTurnEndData
			_ = json.Unmarshal(event.env.Data, &data)
			payload := withCreatedAt(map[string]any{"turn": data.Turn}, createdAtFromUnixMilli(event.env.Time))
			if len(data.Reason) > 0 {
				var reason any
				if json.Unmarshal(data.Reason, &reason) == nil {
					payload["reason"] = reason
				} else {
					payload["reason"] = string(data.Reason)
				}
			}
			s.emitItem(dshItem(s.eventID(event, ""), "turn_end", payload))
		}
		return
	case "step/start", "step/end", "command/run", "command/done", "system/message":
		return
	}
	if !includeItems {
		return
	}
	switch event.env.Type {
	case "user/message":
		s.consumeUserMessage(event)
	case "assistant/message":
		s.consumeAssistantMessage(event)
	case "tool/call":
		s.consumeToolCall(event)
	case "tool/result":
		s.consumeToolResult(event)
	default:
		s.emitRaw(event, "")
	}
}

func (s *dshParseState) consumeUserMessage(event dshEvent) {
	var data dshUserData
	if json.Unmarshal(event.env.Data, &data) != nil {
		s.emitRaw(event, "")
		return
	}
	// DSH injects time-context/reminders as user-role events. Only the actual
	// user input belongs in Chat; synthetic context stays out of the transcript.
	if data.Source.Kind != "" && data.Source.Kind != "user" {
		return
	}
	blocks := make([]map[string]any, 0, len(data.Content))
	for _, block := range data.Content {
		switch block.Type {
		case "text":
			if strings.TrimSpace(block.Text) != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": block.Text})
			}
		case "image":
			name := strings.TrimSpace(block.Attachment.Name)
			if name == "" {
				name = "image"
			}
			image := map[string]any{"type": "image", "name": name}
			if mediaType := normalizeAttachmentMIME(block.Attachment.MediaType); mediaType != "" {
				image["mime"] = mediaType
			}
			if block.Attachment.Width > 0 {
				image["width"] = block.Attachment.Width
			}
			if block.Attachment.Height > 0 {
				image["height"] = block.Attachment.Height
			}
			if block.Attachment.Bytes > 0 {
				image["size"] = block.Attachment.Bytes
			}
			// DSH stores bytes by attachmentId under $DSH_HOME/attachments/v1.
			// The path is local metadata for the Connector; the client never
			// loads it directly and only receives an asset URL after upload.
			if attachmentPath, ok := dshAttachmentObjectPath(s.dshHome, block.Attachment.AttachmentID); ok {
				image["path"] = attachmentPath
			}
			blocks = append(blocks, image)
		}
	}
	if len(blocks) == 0 {
		return
	}
	if s.firstUser == "" {
		for _, block := range blocks {
			if text, ok := block["text"].(string); ok {
				if title := cleanTitle(text); title != "" {
					s.firstUser = title
					break
				}
			}
		}
	}
	payload := map[string]any{"role": "user", "blocks": blocks}
	if rpcID := strings.TrimSpace(data.Source.RpcID); rpcID != "" {
		payload["rpcId"] = rpcID
	}
	s.emitItem(dshItem(s.eventID(event, ""), "message", withCreatedAt(payload, createdAtFromUnixMilli(event.env.Time))))
}

func (s *dshParseState) consumeAssistantMessage(event dshEvent) {
	var data dshAssistantData
	if json.Unmarshal(event.env.Data, &data) != nil {
		s.emitRaw(event, "")
		return
	}
	if model := strings.TrimSpace(data.Message.Source.Model); model != "" {
		s.model = model
	}
	// Emit the assistant text before its tool calls. The native content order is
	// reasoning -> text -> tool-call for one model step, and the conversation
	// event stream must keep that order: a settlement before the tool/call it
	// requested. Emitting tool calls inline (the old behavior) placed the text
	// after its own tool call and broke the DSH step grammar.
	textBlocks := make([]map[string]any, 0, len(data.Message.Content))
	type reasoningBlock struct {
		index int
		text  string
	}
	reasoningBlocks := make([]reasoningBlock, 0, len(data.Message.Content))
	type toolCallBlock struct {
		id, name, arguments string
	}
	toolCalls := make([]toolCallBlock, 0, len(data.Message.Content))
	rawIndexes := make([]int, 0, 1)
	for index, block := range data.Message.Content {
		switch block.Type {
		case "text":
			if strings.TrimSpace(block.Text) != "" {
				textBlocks = append(textBlocks, map[string]any{"type": "text", "text": block.Text})
			}
		case "reasoning":
			if strings.TrimSpace(block.Text) != "" {
				reasoningBlocks = append(reasoningBlocks, reasoningBlock{index: index, text: block.Text})
			}
		case "tool-call":
			toolCalls = append(toolCalls, toolCallBlock{id: block.ID, name: block.Name, arguments: block.Arguments})
		default:
			rawIndexes = append(rawIndexes, index)
		}
	}
	for _, reasoning := range reasoningBlocks {
		s.emitItem(dshItem(s.eventID(event, fmt.Sprintf("_reasoning_%d", reasoning.index)), "reasoning", withCreatedAt(
			map[string]any{"text": reasoning.text, "summary": true}, createdAtFromUnixMilli(event.env.Time),
		)))
	}
	if len(textBlocks) > 0 {
		s.emitItem(dshItem(s.eventID(event, ""), "message", withCreatedAt(
			map[string]any{"role": "assistant", "blocks": textBlocks}, createdAtFromUnixMilli(event.env.Time),
		)))
	}
	for _, call := range toolCalls {
		s.emitToolCall(event, call.id, call.name, call.arguments)
	}
	for _, index := range rawIndexes {
		s.emitRaw(event, fmt.Sprintf("_raw_%d", index))
	}
}

func (s *dshParseState) consumeToolCall(event dshEvent) {
	var data dshToolCallData
	if json.Unmarshal(event.env.Data, &data) != nil {
		s.emitRaw(event, "")
		return
	}
	s.emitToolCall(event, data.CallID, data.Name, data.Arguments)
}

func (s *dshParseState) emitToolCall(event dshEvent, callID, name, arguments string) {
	callID = strings.TrimSpace(callID)
	if callID == "" {
		s.emitRaw(event, "")
		return
	}
	var input any = arguments
	if strings.TrimSpace(arguments) != "" {
		var parsed any
		if json.Unmarshal([]byte(arguments), &parsed) == nil {
			input = parsed
		}
	}
	s.emitItem(dshItem("tool:"+callID, "tool_call", map[string]any{
		"toolName": name, "callId": callID, "status": "running", "input": input,
	}))
}

func (s *dshParseState) consumeToolResult(event dshEvent) {
	var data dshToolResultData
	if json.Unmarshal(event.env.Data, &data) != nil {
		s.emitRaw(event, "")
		return
	}
	callID := strings.TrimSpace(data.Message.ToolCallID)
	if callID == "" {
		s.emitRaw(event, "")
		return
	}
	output := dshBlocksText(data.Message.Content)
	status := "succeeded"
	if data.Message.IsError {
		status = "failed"
	}
	itemID := "tool:" + callID
	if index, ok := s.itemIndex[itemID]; ok {
		var payload map[string]any
		if json.Unmarshal(s.items[index].PayloadJSON, &payload) != nil {
			payload = map[string]any{"callId": callID}
		}
		payload["output"] = output
		payload["isError"] = data.Message.IsError
		payload["status"] = status
		s.emitItem(dshItem(itemID, "tool_call", payload))
		return
	}
	s.emitItem(dshItem(itemID, "tool_call", map[string]any{
		"toolName": "", "callId": callID, "status": status, "output": output,
		"isError": data.Message.IsError, "orphanResult": true,
	}))
}

func (s *dshParseState) emitRaw(event dshEvent, suffix string) {
	raw := truncateUTF8(string(event.line), 64*1024)
	s.emitItem(dshItem(s.eventID(event, suffix), "raw", map[string]any{
		"type": event.env.Type, "raw": raw,
	}))
}

func (s *dshParseState) eventID(event dshEvent, suffix string) string {
	sequence := int64(s.ordinal + 1)
	if event.hasSeq {
		sequence = event.seq
	}
	native := s.nativeID
	if native == "" {
		native = "session"
	}
	return fmt.Sprintf("dsh_%s_%s_%d%s", native, sanitizeDSHType(event.env.Type), sequence, suffix)
}

func (s *dshParseState) emitItem(item ParsedItem) {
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

func (s *dshParseState) build() (*ParsedSession, error) {
	if s.nativeID == "" {
		return nil, fmt.Errorf("not a DSH session: %s", s.path)
	}
	root := dshSessionRoot(s.dshHome)
	harnessID := HarnessID(s.deviceID, "dsh", root)
	sessionID := SessionID(s.deviceID, harnessID, s.nativeID)
	cwd := s.cwd
	if cwd == "" {
		cwd = dshProjectCwd(s.dshHome, s.path)
	}
	fallback := dshFallbackTitle(s.nativeID)
	title := cleanTitle(s.title)
	if title == "" && s.previous != fallback && s.previous != "DSH session "+shortID(s.nativeID) {
		title = s.previous
	}
	if title == "" {
		title = s.firstUser
	}
	if title == "" {
		title = fallback
	}
	sourceState := "available"
	if s.subagent {
		sourceState = dshSubagentSourceState
	} else if s.blank {
		sourceState = dshBlankSourceState
	}
	return &ParsedSession{
		SessionID: sessionID, NativeSessionID: s.nativeID, HarnessID: harnessID,
		HarnessKind: "dsh", Path: s.path, Title: title, Cwd: cwd, Model: s.model,
		PermissionMode: s.permission, LatestNativeMsgID: s.latestNativeMsgID,
		UpdatedAtMS: s.latestTS.UnixMilli(), SourceState: sourceState, Items: s.items,
		NativeTurnOpen: s.nativeTurnOpen,
	}, nil
}

func dshFallbackTitle(nativeID string) string {
	if suffix := strings.TrimPrefix(nativeID, "session-"); suffix != "" {
		nativeID = suffix
	}
	return "DSH session " + shortID(nativeID)
}

func (s *dshParseState) changedItems() []ParsedItem {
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

func dshItem(itemID, kind string, payload any) ParsedItem {
	data, err := json.Marshal(payload)
	if err != nil {
		data = []byte(`{"type":"error"}`)
	}
	return ParsedItem{ItemID: itemID, Kind: kind, Revision: 1, ContentHash: contentHash(data), PayloadJSON: data}
}

func dshBlocksText(blocks []dshBlock) string {
	parts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if block.Text != "" {
			parts = append(parts, block.Text)
		}
	}
	return truncateUTF8(strings.Join(parts, "\n\n"), 120*1024)
}

func sanitizeDSHType(value string) string {
	var builder strings.Builder
	for _, runeValue := range value {
		if (runeValue >= 'a' && runeValue <= 'z') || (runeValue >= 'A' && runeValue <= 'Z') ||
			(runeValue >= '0' && runeValue <= '9') || runeValue == '.' || runeValue == '-' || runeValue == '_' {
			builder.WriteRune(runeValue)
		} else {
			builder.WriteByte('_')
		}
	}
	out := strings.Trim(builder.String(), "_")
	if out == "" {
		return "event"
	}
	return out
}

func dshProjectCwd(dshHome, sessionPath string) string {
	root := filepath.Join(dshHome, "sessions")
	relative, err := filepath.Rel(root, filepath.Dir(filepath.Dir(sessionPath)))
	if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return ""
	}
	decoded := strings.Trim(relative, "-")
	decoded = strings.ReplaceAll(decoded, "-", string(filepath.Separator))
	if decoded == "" {
		return ""
	}
	return string(filepath.Separator) + decoded
}

func dshSessionRoot(dshHome string) string {
	if absolute, err := filepath.Abs(dshHome); err == nil {
		return absolute
	}
	return dshHome
}

// dshAttachmentObjectPath maps a DSH content-addressed attachment id to the
// local object path. The id must be exactly "sha256:" plus 64 lowercase hex
// characters; anything else is treated as unavailable instead of being joined
// into a filesystem path.
func dshAttachmentObjectPath(dshHome, attachmentID string) (string, bool) {
	root := strings.TrimSpace(dshHome)
	value := strings.TrimSpace(attachmentID)
	if root == "" || !strings.HasPrefix(value, "sha256:") {
		return "", false
	}
	digest := strings.TrimPrefix(value, "sha256:")
	if len(digest) != 64 || strings.ToLower(digest) != digest {
		return "", false
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return "", false
	}
	return filepath.Join(dshSessionRoot(root), "attachments", "v1", "objects", digest[:2], digest), true
}

func isDSHSessionPath(dshHome, sessionPath string) bool {
	root := filepath.Join(dshSessionRoot(dshHome), "sessions")
	relative, err := filepath.Rel(root, sessionPath)
	return err == nil && relative != "." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

// scanDSHAdapter is the registry entry point for DSH discovery.
func (r *Runtime) scanDSHAdapter(ctx context.Context) (ScanResult, error) {
	r.mu.Lock()
	scanner := r.dshScanner
	probeFn := r.dshProbeFn
	r.mu.Unlock()
	if scanner == nil {
		var err error
		scanner, err = NewDSHScanner(r.cfg, r.state, r.index, probeFn, r.probeDSHBridge)
		if err != nil {
			return ScanResult{}, err
		}
		scanner.SetWebAttachments(r.dshWeb != nil)
		r.mu.Lock()
		r.dshScanner = scanner
		r.mu.Unlock()
	}
	result, err := scanner.Scan(ctx)
	if err != nil {
		return ScanResult{}, err
	}
	r.enrichDSHWebCatalog(ctx, &result)
	probe := scanner.Probe()
	r.mu.Lock()
	r.dshControl = harnessHasCapability(result.Harness, "create") && harnessHasCapability(result.Harness, "send")
	r.dshHeadlessControl = probe.Control
	r.dshSupportsApprovalPolicy = probe.SupportsApprovalPolicy
	r.mu.Unlock()
	return result, nil
}
