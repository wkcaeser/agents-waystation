package internal

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

const acpAdapterVersion = "acp/1"

// acpSessionState is the in-memory WTP projection of one native ACP session.
// It is deliberately not persisted: ACP's own session store is the source of
// truth, and the Connector's SQLite index only needs the timeline items that
// the runtime currently has materialized.
type acpSessionState struct {
	nativeID  string
	sessionID string
	harnessID string
	cwd       string
	title     string
	model     string

	items             []ParsedItem
	itemIndex         map[string]int
	ordinal           int
	latestNativeMsgID string
	updatedAtMS       int64

	currentRole     string
	roleSegments    map[string]int
	currentSegments map[string]string
	// suspendedSegments remembers a positional message segment interrupted by a
	// tool call so a later mid-stream messageId can adopt the same item instead
	// of splitting one native message into positional + native duplicates.
	suspendedSegments map[string]string
	lastChunkHash     map[string]string
	rawDedupe         map[string]string

	pendingCommands map[string]struct{}
	live            bool
	hasLocalCache   bool
	sourceState     string
}

func newACPSessionState(nativeID, sessionID, harnessID, cwd, title string, nowMS int64) *acpSessionState {
	if strings.TrimSpace(title) == "" {
		title = "ACP session " + shortID(nativeID)
	}
	return &acpSessionState{
		nativeID: nativeID, sessionID: sessionID, harnessID: harnessID, cwd: cwd, title: cleanTitle(title),
		updatedAtMS: nowMS, itemIndex: map[string]int{},
		roleSegments: map[string]int{}, currentSegments: map[string]string{},
		suspendedSegments: map[string]string{},
		lastChunkHash:     map[string]string{}, rawDedupe: map[string]string{},
		pendingCommands: map[string]struct{}{}, live: true, sourceState: "available",
	}
}

func (s *acpSessionState) snapshot() *ParsedSession {
	items := append([]ParsedItem(nil), s.items...)
	sort.SliceStable(items, func(i, j int) bool { return items[i].Ordinal < items[j].Ordinal })
	sourceState := s.sourceState
	if sourceState == "" {
		sourceState = "available"
	}
	return &ParsedSession{
		SessionID: s.sessionID, NativeSessionID: s.nativeID, HarnessID: s.harnessID, HarnessKind: "acp",
		Title: s.title, Cwd: s.cwd, Model: s.model, LatestNativeMsgID: s.latestNativeMsgID,
		UpdatedAtMS: s.updatedAtMS, SourceState: sourceState, Items: items,
	}
}

// emit deduplicates by stable item id and content hash. A repeated update with
// the same bytes does not bump revision; a changed payload bumps it once.
func (s *acpSessionState) emit(item ParsedItem) (ParsedItem, bool) {
	if item.ItemID == "" || len(item.PayloadJSON) == 0 {
		return ParsedItem{}, false
	}
	item.ContentHash = contentHash(item.PayloadJSON)
	if index, ok := s.itemIndex[item.ItemID]; ok {
		existing := s.items[index]
		if existing.ContentHash == item.ContentHash {
			return existing, false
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
	s.latestNativeMsgID = item.ItemID
	s.updatedAtMS = nowMS()
	return item, true
}

func (s *acpSessionState) emitPayload(itemID, kind string, payload any, nowMS int64) (ParsedItem, bool) {
	if nowMS <= 0 {
		nowMS = time.Now().UnixMilli()
	}
	// ACP updates carry no per-item timestamp; stamp the projection so the
	// stock transcript does not show 1970 rows.
	if fields, ok := payload.(map[string]any); ok {
		if _, exists := fields["createdAt"]; !exists {
			fields["createdAt"] = time.UnixMilli(nowMS).UTC().Format(time.RFC3339Nano)
		}
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return ParsedItem{}, false
	}
	item := ParsedItem{ItemID: itemID, Kind: kind, PayloadJSON: data}
	emitted, changed := s.emit(item)
	if changed {
		s.updatedAtMS = nowMS
	}
	return emitted, changed
}

func (s *acpSessionState) currentItem(itemID string) (ParsedItem, bool) {
	index, ok := s.itemIndex[itemID]
	if !ok {
		return ParsedItem{}, false
	}
	return s.items[index], true
}

// rekeyItem changes the stable id of an existing in-memory item (for example a
// positional streaming message that receives its native messageId mid-stream).
// Existing references are updated so later chunks and the converter see one
// message identity rather than two fragments.
func (s *acpSessionState) rekeyItem(oldID, newID, messageID string, identityLocked bool) bool {
	oldID = strings.TrimSpace(oldID)
	newID = strings.TrimSpace(newID)
	if oldID == "" || newID == "" || oldID == newID {
		return oldID != "" && oldID == newID
	}
	index, ok := s.itemIndex[oldID]
	if !ok {
		return false
	}
	if _, exists := s.itemIndex[newID]; exists {
		return false
	}
	item := s.items[index]
	if messageID = strings.TrimSpace(messageID); messageID != "" {
		var payload map[string]any
		if json.Unmarshal(item.PayloadJSON, &payload) == nil {
			payload["messageId"] = messageID
			payload["identityLocked"] = identityLocked
			if data, err := json.Marshal(payload); err == nil {
				item.PayloadJSON = data
				item.ContentHash = contentHash(data)
			}
		}
	}
	item.ItemID = newID
	s.items[index] = item
	delete(s.itemIndex, oldID)
	s.itemIndex[newID] = index
	if s.latestNativeMsgID == oldID {
		s.latestNativeMsgID = newID
	}
	for role, segment := range s.currentSegments {
		if segment == oldID {
			s.currentSegments[role] = ""
		}
	}
	return true
}

// adoptNativeUserIdentity gives an optimistic user message the stable identity
// of the agent's echoed user update when it carries a native messageId. Replay
// after a connector restart then produces the same item/turn identity.
func (s *acpSessionState) adoptNativeUserIdentity(oldID, messageID string) bool {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return false
	}
	newID := fmt.Sprintf("acp:%s:user:msg:%s", s.sessionID, messageID)
	return s.rekeyItem(oldID, newID, messageID, true)
}

func (s *acpSessionState) appendMessageChunk(role, nativeType, text, messageID string, nowMS int64) (ParsedItem, bool) {
	if strings.TrimSpace(text) == "" {
		return ParsedItem{}, false
	}
	messageID = strings.TrimSpace(messageID)
	itemID := ""
	identityLocked := false
	if role == "user" {
		// A new user message starts a turn boundary; never adopt an assistant
		// positional segment from an earlier turn.
		s.suspendedSegments = map[string]string{}
	}
	if messageID != "" {
		// A native message id gives the message a stable identity independent
		// of how many earlier updates were projected. It also ends any
		// positional segment for the role so a later id-less chunk starts a
		// fresh positional segment instead of extending an unrelated message.
		itemID = fmt.Sprintf("acp:%s:%s:msg:%s", s.sessionID, role, messageID)
		// A message may start without the optional messageId and receive it on
		// a later update. Re-key the active positional segment instead of
		// splitting one message into two items with different identities.
		rekeyed := false
		if _, exists := s.itemIndex[itemID]; !exists {
			switch {
			case s.currentRole == role:
				if oldID := s.currentSegments[role]; oldID != "" {
					rekeyed = s.rekeyItem(oldID, itemID, messageID, true)
				}
			default:
				if oldID := s.suspendedSegments[role]; oldID != "" {
					if s.rekeyItem(oldID, itemID, messageID, true) {
						rekeyed = true
						if s.currentSegments[role] == oldID {
							s.currentSegments[role] = ""
						}
					}
				}
			}
		}
		delete(s.suspendedSegments, role)
		if !rekeyed {
			identityLocked = true
		}
		s.currentSegments[role] = ""
	} else {
		itemID = s.currentSegments[role]
		if s.currentRole != role || itemID == "" {
			// Id-less chunks after a tool boundary start a fresh positional
			// segment after the tool; only a chunk that actually carries a
			// messageId may adopt the suspended pre-tool segment.
			delete(s.suspendedSegments, role)
			s.roleSegments[role]++
			itemID = fmt.Sprintf("acp:%s:%s:%d", s.sessionID, role, s.roleSegments[role])
			s.currentSegments[role] = itemID
		}
	}
	s.currentRole = role
	chunkHash := contentHash([]byte(text))
	if s.lastChunkHash[itemID] == chunkHash {
		return ParsedItem{}, false
	}
	fullText := text
	if existing, ok := s.currentItem(itemID); ok {
		var existingPayload map[string]any
		if json.Unmarshal(existing.PayloadJSON, &existingPayload) == nil {
			if locked, ok := existingPayload["identityLocked"].(bool); ok {
				identityLocked = locked
			}
		}
		var payload struct {
			Role   string `json:"role"`
			Text   string `json:"text"`
			Blocks []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"blocks"`
		}
		if json.Unmarshal(existing.PayloadJSON, &payload) == nil {
			if role == "reasoning" {
				fullText = payload.Text + text
			} else if len(payload.Blocks) > 0 {
				fullText = payload.Blocks[0].Text + text
			}
		}
	}
	var payload map[string]any
	switch role {
	case "reasoning":
		payload = map[string]any{"text": fullText, "summary": true}
	case "user", "assistant":
		payload = map[string]any{"role": role, "blocks": []map[string]any{{"type": "text", "text": fullText}}}
	default:
		return ParsedItem{}, false
	}
	if messageID != "" {
		payload["messageId"] = messageID
		payload["identityLocked"] = identityLocked
	}
	item, changed := s.emitPayload(itemID, map[string]string{"reasoning": "reasoning", "user": "message", "assistant": "message"}[role], payload, nowMS)
	if changed {
		s.lastChunkHash[itemID] = chunkHash
	}
	return item, changed
}

func (s *acpSessionState) endMessageSegment() {
	s.currentRole = ""
	s.suspendedSegments = map[string]string{}
}

// suspendMessageSegment remembers the current positional message while a tool
// call/update is processed in the middle of a native message stream. The next
// chunk that supplies a messageId can adopt that item instead of creating a
// duplicate positional/native pair.
func (s *acpSessionState) suspendMessageSegment() {
	if s.currentRole != "" {
		if id := s.currentSegments[s.currentRole]; id != "" {
			if s.suspendedSegments == nil {
				s.suspendedSegments = map[string]string{}
			}
			s.suspendedSegments[s.currentRole] = id
		}
	}
	s.currentRole = ""
}

func (s *acpSessionState) emitRaw(nativeType string, redacted any, nowMS int64) (ParsedItem, bool) {
	data, err := json.Marshal(redacted)
	if err != nil {
		data = []byte(`{"redacted":"unable to encode"}`)
	}
	key := nativeType + "\x00" + contentHash(data)
	if itemID, ok := s.rawDedupe[key]; ok {
		if item, exists := s.currentItem(itemID); exists {
			return item, false
		}
	}
	// Raw items are content-addressed: the same native type + payload keeps
	// the same item id when earlier updates shift positional ordinals.
	sum := sha256.Sum256([]byte(nativeType + "\x00" + string(data)))
	itemID := fmt.Sprintf("acp:%s:raw:%s", s.sessionID, hex.EncodeToString(sum[:16]))
	item, changed := s.emitPayload(itemID, "raw", map[string]any{
		"adapterVersion": acpAdapterVersion,
		"nativeType":     nativeType,
		"redacted":       redacted,
	}, nowMS)
	if changed {
		s.rawDedupe[key] = itemID
	}
	return item, changed
}

// applyUpdate normalizes one ACP session/update payload. It returns the items
// that became visible and the update type. Unknown fields and unknown content
// never fail the session; they become raw items.
func (s *acpSessionState) applyUpdate(raw json.RawMessage, nowMS int64) (string, []ParsedItem) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		if item, changed := s.emitRaw("invalid_update", redactACPRaw(raw, 64<<10), nowMS); changed {
			return "invalid_update", []ParsedItem{item}
		}
		return "invalid_update", nil
	}
	nativeType := acpStringValue(fields["sessionUpdate"])
	if nativeType == "" {
		if item, changed := s.emitRaw("missing_session_update", redactACPRaw(raw, 64<<10), nowMS); changed {
			return "missing_session_update", []ParsedItem{item}
		}
		return "missing_session_update", nil
	}
	messageID := acpUpdateMessageID(fields)
	var emitted []ParsedItem
	switch nativeType {
	case "user_message_chunk":
		s.consumeMessageChunk("user", nativeType, fields["content"], messageID, nowMS, &emitted)
	case "agent_message_chunk":
		s.consumeMessageChunk("assistant", nativeType, fields["content"], messageID, nowMS, &emitted)
	case "agent_thought_chunk":
		s.consumeMessageChunk("reasoning", nativeType, fields["content"], messageID, nowMS, &emitted)
	case "tool_call", "tool_call_update":
		s.suspendMessageSegment()
		if item, changed := s.applyToolCall(nativeType, fields, nowMS); changed {
			emitted = append(emitted, item)
		}
	case "plan":
		s.endMessageSegment()
		if item, changed := s.applyPlan(fields, nowMS); changed {
			emitted = append(emitted, item)
		}
	case "available_commands_update", "current_mode_update", "session_info_update", "config_option_update":
		// Known metadata that v1 deliberately does not project into the
		// timeline. The caller records a metric; the adapter does not pretend
		// these are catalog/selection support.
	default:
		s.endMessageSegment()
		if item, changed := s.emitRaw("session_update:"+nativeType, redactACPRaw(raw, 64<<10), nowMS); changed {
			emitted = append(emitted, item)
		}
	}
	return nativeType, emitted
}

func (s *acpSessionState) consumeMessageChunk(role, nativeType string, raw json.RawMessage, messageID string, nowMS int64, emitted *[]ParsedItem) {
	blocks := acpContentBlocks(raw)
	if len(blocks) == 0 {
		if item, changed := s.emitRaw(nativeType, redactACPRaw(raw, 64<<10), nowMS); changed {
			*emitted = append(*emitted, item)
		}
		return
	}
	for _, block := range blocks {
		blockType := acpStringValue(block["type"])
		if blockType == "text" || (blockType == "" && len(block["text"]) > 0) {
			text := acpStringValue(block["text"])
			if item, changed := s.appendMessageChunk(role, nativeType, text, messageID, nowMS); changed {
				*emitted = append(*emitted, item)
			}
			continue
		}
		metadata := acpContentMetadata(blockType, block)
		if item, changed := s.emitRaw(nativeType+":"+blockType, metadata, nowMS); changed {
			*emitted = append(*emitted, item)
		}
	}
}

func (s *acpSessionState) applyToolCall(nativeType string, fields map[string]json.RawMessage, nowMS int64) (ParsedItem, bool) {
	toolCallID := acpStringValue(fields["toolCallId"])
	if toolCallID == "" {
		return s.emitRaw(nativeType, redactACPRawMap(fields, 64<<10), nowMS)
	}
	itemID := "tool:" + toolCallID
	payload := map[string]any{}
	if existing, ok := s.currentItem(itemID); ok {
		_ = json.Unmarshal(existing.PayloadJSON, &payload)
	}
	if title := acpStringValue(fields["title"]); title != "" {
		payload["toolName"] = title
		payload["title"] = title
	}
	if kind := acpStringValue(fields["kind"]); kind != "" {
		payload["kind"] = kind
	}
	if status := acpStringValue(fields["status"]); status != "" {
		payload["status"] = status
		payload["isError"] = status == "failed"
	}
	if rawInput, ok := fields["rawInput"]; ok {
		if value, err := acpAnyValue(rawInput); err == nil {
			payload["input"] = truncateJSONValue(value, 64<<10)
		}
	}
	if locations, ok := fields["locations"]; ok {
		if value, err := acpAnyValue(locations); err == nil {
			payload["locations"] = value
		}
	}
	if content, ok := fields["content"]; ok {
		if text, truncated := acpToolContentText(content); text != "" {
			payload["output"] = text
			if truncated {
				payload["truncated"] = true
			}
		}
	}
	if rawOutput, ok := fields["rawOutput"]; ok {
		if value, err := acpAnyValue(rawOutput); err == nil {
			text := acpAnyText(value)
			if len(text) > 64<<10 {
				text = truncateUTF8(text, 64<<10)
				payload["truncated"] = true
			}
			if text != "" {
				payload["output"] = text
			}
		}
	}
	if _, ok := payload["callId"]; !ok {
		payload["callId"] = toolCallID
	}
	if _, ok := payload["toolName"]; !ok {
		payload["toolName"] = acpStringValue(fields["kind"])
	}
	if _, ok := payload["status"]; !ok {
		payload["status"] = "pending"
	}
	if messageID := acpUpdateMessageID(fields); messageID != "" {
		payload["messageId"] = messageID
	}
	return s.emitPayload(itemID, "tool_call", payload, nowMS)
}

// acpUpdateMessageID returns the optional native message identity an ACP
// session/update carries (some agents use camelCase, some snake_case).
func acpUpdateMessageID(fields map[string]json.RawMessage) string {
	for _, key := range []string{"messageId", "message_id"} {
		raw, ok := fields[key]
		if !ok {
			continue
		}
		var value string
		if json.Unmarshal(raw, &value) == nil {
			if trimmed := strings.TrimSpace(value); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func acpRawUpdateMessageID(raw json.RawMessage) string {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return ""
	}
	return acpUpdateMessageID(fields)
}

func (s *acpSessionState) applyPlan(fields map[string]json.RawMessage, nowMS int64) (ParsedItem, bool) {
	payload := map[string]any{}
	if entries, ok := fields["entries"]; ok {
		if value, err := acpAnyValue(entries); err == nil {
			payload["steps"] = value
		}
	}
	details := map[string]any{}
	for key, raw := range fields {
		if key == "sessionUpdate" || key == "entries" {
			continue
		}
		if value, err := acpAnyValue(raw); err == nil {
			details[key] = truncateJSONValue(value, 16<<10)
		}
	}
	if len(details) > 0 {
		payload["details"] = details
	}
	return s.emitPayload("acp:"+s.sessionID+":plan", "plan", payload, nowMS)
}

func acpSamePayloadIgnoringCreatedAt(left, right []byte) bool {
	var leftValue, rightValue map[string]any
	if err := json.Unmarshal(left, &leftValue); err != nil {
		return false
	}
	if err := json.Unmarshal(right, &rightValue); err != nil {
		return false
	}
	delete(leftValue, "createdAt")
	delete(rightValue, "createdAt")
	leftNormalized, leftErr := json.Marshal(leftValue)
	rightNormalized, rightErr := json.Marshal(rightValue)
	return leftErr == nil && rightErr == nil && string(leftNormalized) == string(rightNormalized)
}

func (s *acpSessionState) mergeLoaded(rebuilt *acpSessionState) {
	existing := map[string]ParsedItem{}
	for _, item := range s.items {
		existing[item.ItemID] = item
	}
	merged := make([]ParsedItem, 0, len(rebuilt.items))
	for _, item := range rebuilt.items {
		if previous, ok := existing[item.ItemID]; ok {
			if previous.ContentHash == item.ContentHash {
				item.Revision = previous.Revision
			} else if acpSamePayloadIgnoringCreatedAt(previous.PayloadJSON, item.PayloadJSON) {
				// ACP agents that omit message timestamps make the adapter
				// synthesise createdAt from the local clock. A repeated load
				// must not look like a content change; keep the first item so
				// the WTP revision stays stable.
				item = previous
			} else {
				item.Revision = previous.Revision + 1
			}
		}
		merged = append(merged, item)
	}
	s.items = merged
	s.currentRole = ""
	s.currentSegments = map[string]string{}
	s.suspendedSegments = map[string]string{}
	s.itemIndex = map[string]int{}
	for index, item := range s.items {
		s.itemIndex[item.ItemID] = index
	}
	s.ordinal = len(s.items)
	s.latestNativeMsgID = rebuilt.latestNativeMsgID
	s.updatedAtMS = rebuilt.updatedAtMS
	if rebuilt.cwd != "" {
		s.cwd = rebuilt.cwd
	}
	s.sourceState = "available"
	s.live = true
	s.hasLocalCache = true
}

// ---- ACP content helpers ----

func acpContentBlocks(raw json.RawMessage) []map[string]json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err == nil {
		return []map[string]json.RawMessage{object}
	}
	var array []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &array); err == nil {
		return array
	}
	return nil
}

func acpContentMetadata(blockType string, block map[string]json.RawMessage) map[string]any {
	metadata := map[string]any{"type": blockType}
	switch blockType {
	case "image", "audio":
		if mime := acpStringValue(block["mimeType"]); mime != "" {
			metadata["mimeType"] = mime
		}
		if uri := acpStringValue(block["uri"]); uri != "" {
			metadata["uri"] = uri
		}
		if data := acpStringValue(block["data"]); data != "" {
			metadata["dataBytes"] = len(data)
			metadata["data"] = "[redacted]"
		}
	case "resource", "resource_link":
		for _, key := range []string{"uri", "name", "mimeType"} {
			if value := acpStringValue(block[key]); value != "" {
				metadata[key] = value
			}
		}
		if size, ok := block["size"]; ok {
			if value, err := acpAnyValue(size); err == nil {
				metadata["size"] = value
			}
		}
		if resource, ok := block["resource"]; ok {
			var nested map[string]json.RawMessage
			if json.Unmarshal(resource, &nested) == nil {
				for _, key := range []string{"uri", "mimeType", "name"} {
					if value := acpStringValue(nested[key]); value != "" {
						metadata[key] = value
					}
				}
				if blob := acpStringValue(nested["blob"]); blob != "" {
					metadata["blobBytes"] = len(blob)
					metadata["blob"] = "[redacted]"
				}
				if text := acpStringValue(nested["text"]); text != "" {
					metadata["textBytes"] = len(text)
					metadata["text"] = "[redacted]"
				}
			}
		}
	default:
		return acpRedactedMapValue(block, 16<<10).(map[string]any)
	}
	return metadata
}

func acpToolContentText(raw json.RawMessage) (string, bool) {
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		var single map[string]json.RawMessage
		if err := json.Unmarshal(raw, &single); err != nil {
			if text := acpStringValue(raw); text != "" {
				return truncateUTF8(text, 64<<10), len(text) > 64<<10
			}
			return "", false
		}
		items = []map[string]json.RawMessage{single}
	}
	var parts []string
	truncated := false
	for _, item := range items {
		switch acpStringValue(item["type"]) {
		case "content":
			var nested map[string]json.RawMessage
			if json.Unmarshal(item["content"], &nested) == nil {
				if text := acpStringValue(nested["text"]); text != "" {
					parts = append(parts, text)
				}
			}
		case "diff":
			if value, err := acpAnyMapValue(item); err == nil {
				parts = append(parts, acpAnyText(value))
			}
		default:
			if value, err := acpAnyMapValue(item); err == nil {
				parts = append(parts, acpAnyText(value))
			}
		}
	}
	text := strings.TrimSpace(strings.Join(parts, "\n"))
	if len(text) > 64<<10 {
		text = truncateUTF8(text, 64<<10)
		truncated = true
	}
	return text, truncated
}

func acpAnyText(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case nil:
		return ""
	default:
		data, err := json.Marshal(typed)
		if err != nil {
			return ""
		}
		return string(data)
	}
}

func acpAnyValue(raw json.RawMessage) (any, error) {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, err
	}
	return value, nil
}

func acpStringValue(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var value string
	if json.Unmarshal(raw, &value) == nil {
		return value
	}
	var anyValue any
	if json.Unmarshal(raw, &anyValue) == nil {
		return acpAnyText(anyValue)
	}
	return ""
}

func truncateJSONValue(value any, max int) any {
	data, err := json.Marshal(value)
	if err != nil || len(data) <= max {
		return value
	}
	return map[string]any{"truncated": true, "bytes": len(data)}
}

func redactACPRaw(raw json.RawMessage, max int) any {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return truncateUTF8(string(raw), max)
	}
	return acpRedactedValue(value, max)
}

func redactACPRawMap(fields map[string]json.RawMessage, max int) any {
	value := make(map[string]any, len(fields))
	for key, raw := range fields {
		if parsed, err := acpAnyValue(raw); err == nil {
			value[key] = parsed
		}
	}
	return acpRedactedValue(value, max)
}

func acpRedactedMapValue(fields map[string]json.RawMessage, max int) any {
	value := make(map[string]any, len(fields))
	for key, raw := range fields {
		if parsed, err := acpAnyValue(raw); err == nil {
			value[key] = parsed
		}
	}
	return acpRedactedValue(value, max)
}

func acpRedactedValue(value any, max int) any {
	redacted := redactACPValue(value)
	data, err := json.Marshal(redacted)
	if err != nil || len(data) <= max {
		return redacted
	}
	return map[string]any{"truncated": true, "bytes": len(data)}
}

func redactACPValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			switch strings.ToLower(key) {
			case "data", "blob", "base64":
				if text, ok := item.(string); ok {
					out[key] = fmt.Sprintf("[redacted %d bytes]", len(text))
				} else {
					out[key] = "[redacted]"
				}
			default:
				out[key] = redactACPValue(item)
			}
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for index, item := range typed {
			out[index] = redactACPValue(item)
		}
		return out
	case string:
		if len(typed) > 4096 {
			return truncateUTF8(typed, 4096)
		}
		return typed
	default:
		return typed
	}
}

// addOptimisticUser creates the local user message before the agent echoes it.
// A matching native user_message_chunk is then suppressed by the adapter so a
// prompt produces exactly one user item. Inbound image attachments are part of
// the prompt on the wire; without their blocks this row cannot render an image
// card in the stock client (ACP echoes the image back as a redacted raw item).
func (s *acpSessionState) addOptimisticUser(text string, attachments []materializedAttachment, nowMS int64) string {
	s.roleSegments["user"]++
	itemID := fmt.Sprintf("acp:%s:user:%d", s.sessionID, s.roleSegments["user"])
	s.currentSegments["user"] = itemID
	s.currentRole = "user"
	s.suspendedSegments = map[string]string{}
	delete(s.currentSegments, "assistant")
	delete(s.currentSegments, "reasoning")
	blocks := make([]map[string]any, 0, 1+len(attachments))
	blocks = append(blocks, map[string]any{"type": "text", "text": text})
	for _, attachment := range attachments {
		descriptor := attachment.Descriptor
		if !strings.HasPrefix(strings.ToLower(descriptor.MIME), "image/") {
			continue
		}
		blocks = append(blocks, map[string]any{
			"type": "image", "assetId": descriptor.ID, "name": descriptor.Name,
			"mime": descriptor.MIME, "size": descriptor.Size, "url": descriptor.URL,
		})
	}
	s.emitPayload(itemID, "message", map[string]any{"role": "user", "blocks": blocks}, nowMS)
	return itemID
}

func acpAnyMapValue(fields map[string]json.RawMessage) (any, error) {
	data, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return nil, err
	}
	return value, nil
}
