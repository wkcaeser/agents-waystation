package internal

import (
	"encoding/json"
	"sort"
	"strings"
	"time"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// Claude adapter: parsed Claude Code stream-json items -> adapter-neutral
// SynthItem values.
//
// The Claude parse layer normalizes native messages, thinking blocks and tool
// use/result pairs into a small payload dialect. Tool results are patched back
// onto the originating tool_call item (status completed/failed, output,
// isError), so this converter only has to describe what happened; the shared
// builder owns turn/step boundaries and tool call/result pairing.
//
// Payload dialect (see claude.go):
//
//	message   {"role","blocks":[{"type":"text","text"} | {"type":"image","path","name","mime"}],"createdAt"?}
//	reasoning {"text","summary","createdAt"?}
//	tool_call {"toolName","callId","status","input","output"?,"isError"?}
//	raw       {"type","subtype","raw"}

// claudeEventPayloadBlock is one parsed message content block.
type claudeEventPayloadBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
	Path string `json:"path"`
	Name string `json:"name"`
	Mime string `json:"mime"`
}

type claudeEventMessagePayload struct {
	Role       string                    `json:"role"`
	Blocks     []claudeEventPayloadBlock `json:"blocks"`
	CreatedAt  string                    `json:"createdAt"`
	MessageID  string                    `json:"messageId"`
	StopReason string                    `json:"stopReason"`
}

type claudeEventReasoningPayload struct {
	Text       string `json:"text"`
	Summary    bool   `json:"summary"`
	CreatedAt  string `json:"createdAt"`
	MessageID  string `json:"messageId"`
	StopReason string `json:"stopReason"`
}

type claudeEventToolCallPayload struct {
	ToolName   string          `json:"toolName"`
	CallID     string          `json:"callId"`
	Status     string          `json:"status"`
	Input      json.RawMessage `json:"input"`
	Output     string          `json:"output"`
	IsError    bool            `json:"isError"`
	MessageID  string          `json:"messageId"`
	StopReason string          `json:"stopReason"`
}

type claudeEventRawPayload struct {
	Type string `json:"type"`
}

// claudeSessionEvents converts a parsed Claude session into canonical events.
func claudeSessionEvents(session *ParsedSession, ctx converterContext) ([]*EventDraft, error) {
	if session == nil {
		return nil, nil
	}
	items := append([]ParsedItem(nil), session.Items...)
	sort.SliceStable(items, func(i, j int) bool { return items[i].Ordinal < items[j].Ordinal })
	// Claude Code writes one JSONL row per content block, sharing message.id
	// across the rows of one model response. A reasoning row for a response
	// can be scanned before that response's text or tool_use rows exist. Hold
	// those provisional reasoning rows until the response has rendered
	// content; otherwise the reasoning-only settlement is published under the
	// same native response identity as the later final answer and the server
	// drops the final answer as a duplicate event id.
	renderedAssistant := make(map[string]bool)
	for _, item := range items {
		switch item.Kind {
		case "message":
			var payload claudeEventMessagePayload
			if json.Unmarshal(item.PayloadJSON, &payload) != nil ||
				!strings.EqualFold(strings.TrimSpace(payload.Role), "assistant") ||
				strings.TrimSpace(payload.MessageID) == "" {
				continue
			}
			if len(payload.Blocks) > 0 {
				renderedAssistant[strings.TrimSpace(payload.MessageID)] = true
			}
		case "tool_call":
			var payload claudeEventToolCallPayload
			if json.Unmarshal(item.PayloadJSON, &payload) == nil {
				if id := strings.TrimSpace(payload.MessageID); id != "" {
					renderedAssistant[id] = true
				}
			}
		}
	}
	synth := make([]SynthItem, 0, len(items))
	lastTS := ctx.FallbackTS
	for _, item := range items {
		converted, ts := claudeSynthItem(item, lastTS, renderedAssistant)
		if ts > 0 {
			lastTS = ts
		}
		if converted == nil {
			continue
		}
		synth = append(synth, *converted)
	}
	return BuildConversationEvents(firstNonEmpty(session.HarnessKind, "claude"), session.SessionID, synth, SynthOptions{
		Running:                  ctx.Running,
		SuppressRunningAssistant: ctx.SuppressRunningAssistant,
		Interrupted:              ctx.Interrupted,
		FallbackTS:               ctx.FallbackTS,
	}), nil
}

// claudeSynthItem maps one parsed Claude item. The returned timestamp is the
// item time observed for later items that carry no native timestamp of their
// own (notably tool calls).
func claudeSynthItem(item ParsedItem, lastTS int64, renderedAssistant map[string]bool) (*SynthItem, int64) {
	ordinal := stableOrdinal(int64(item.Ordinal))
	switch item.Kind {
	case "message":
		var payload claudeEventMessagePayload
		if json.Unmarshal(item.PayloadJSON, &payload) != nil {
			return claudeUnknownSynthItem(item, item.Kind, lastTS), 0
		}
		ts := claudeEventTime(payload.CreatedAt, lastTS)
		role := strings.ToLower(strings.TrimSpace(payload.Role))
		blocks, assets := claudeEventBlocks(payload.Blocks)
		if len(blocks) == 0 {
			return nil, ts
		}
		switch role {
		case "user":
			return &SynthItem{
				Kind: SynthUser, TS: ts, Ordinal: ordinal,
				Blocks: blocks, LocalAssets: assets,
				NativeIdentity: strings.TrimSpace(item.ItemID),
				TurnKey:        claudeTurnKey(item.ItemID),
			}, ts
		case "assistant":
			// Keep the parsed item id as the message identity: existing
			// transcripts already published rows under these ids, and the
			// rendered row is what the builder settles on.
			return &SynthItem{
				Kind: SynthAssistantText, TS: ts, Ordinal: ordinal,
				Blocks: blocks, LocalAssets: assets, MessageKey: item.ItemID,
				StepKey: claudeMessageStepKey(payload.MessageID),
			}, ts
		default:
			// Unknown roles are not conversation bubbles; keep the native
			// record as an ignorable unknown instead of guessing a role.
			return claudeUnknownSynthItem(item, "message:"+role, ts), ts
		}
	case "reasoning":
		var payload claudeEventReasoningPayload
		if json.Unmarshal(item.PayloadJSON, &payload) != nil {
			return claudeUnknownSynthItem(item, item.Kind, lastTS), 0
		}
		ts := claudeEventTime(payload.CreatedAt, lastTS)
		block := reasoningBlock(payload.Text, payload.Summary)
		if block == nil {
			return nil, ts
		}
		messageID := strings.TrimSpace(payload.MessageID)
		if messageID != "" && !renderedAssistant[messageID] {
			// The response has only reasoning rows so far; its text/tool rows
			// can still arrive under the same message id on the next scan.
			return nil, ts
		}
		return &SynthItem{
			Kind: SynthAssistantReasoning, TS: ts, Ordinal: ordinal,
			Blocks: []*waystationv2.ContentBlock{block}, MessageKey: item.ItemID,
			StepKey: claudeMessageStepKey(messageID),
		}, ts
	case "tool_call":
		var payload claudeEventToolCallPayload
		if json.Unmarshal(item.PayloadJSON, &payload) != nil {
			return claudeUnknownSynthItem(item, item.Kind, lastTS), 0
		}
		status, isError := claudeToolStatus(payload.Status, payload.IsError)
		// Claude tool items carry no timestamp of their own; use the last known
		// native time (or the session fallback) so ts stays positive.
		return &SynthItem{
			Kind: SynthToolCall, TS: lastTS, Ordinal: ordinal,
			StepKey: claudeMessageStepKey(payload.MessageID),
			ToolCall: SynthToolCallInfo{
				CallID:    payload.CallID,
				Name:      payload.ToolName,
				Arguments: claudeToolArguments(payload.Input),
				Status:    status,
				Output:    payload.Output,
				IsError:   isError,
			},
		}, 0
	case "raw":
		nativeType := "raw"
		var payload claudeEventRawPayload
		if json.Unmarshal(item.PayloadJSON, &payload) == nil && strings.TrimSpace(payload.Type) != "" {
			nativeType = strings.TrimSpace(payload.Type)
		}
		return claudeUnknownSynthItem(item, nativeType, lastTS), 0
	case "turn_end":
		// Internal parser marker for Claude Code's synthetic user interrupt row;
		// it affects native-turn activity but is not a rendered event.
		return nil, lastTS
	default:
		// A parsed kind this converter does not model yet: keep an ignorable
		// native record instead of dropping it silently.
		return claudeUnknownSynthItem(item, item.Kind, lastTS), 0
	}
}

// claudeNativeTurnOpen reports whether the parsed Claude transcript ends
// inside an open model turn. Claude Code JSONL has no explicit turn-end row;
// assistant rows carry the API stop_reason on each content line. A
// tool_use/pause_turn response, a reasoning row, a pending/finished tool call,
// or a reasoning-only final row keeps the turn open. Only a response row with
// rendered text and a non-tool stop reason settles the assistant response.
// Legacy transcripts without any stop_reason keep the previous inference.
func claudeNativeTurnOpen(items []ParsedItem) bool {
	ordered := append([]ParsedItem(nil), items...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Ordinal < ordered[j].Ordinal })
	open := false
	modern := false
	for _, item := range ordered {
		switch item.Kind {
		case "message":
			var payload claudeEventMessagePayload
			if json.Unmarshal(item.PayloadJSON, &payload) != nil {
				continue
			}
			role := strings.ToLower(strings.TrimSpace(payload.Role))
			if role == "user" {
				open = true
				continue
			}
			if role != "assistant" {
				continue
			}
			reason := strings.TrimSpace(payload.StopReason)
			if reason != "" {
				modern = true
			}
			switch reason {
			case "tool_use", "pause_turn":
				open = true
			case "":
				// A partial modern row with no stop_reason yet cannot close
				// the response; legacy transcripts never set open above.
				if modern {
					open = true
				}
			default:
				// end_turn/stop_sequence/max_tokens/refusal: a thinking-only
				// row can precede the response's text row, so only rendered
				// message text settles the turn.
				open = !claudePayloadHasText(payload.Blocks)
			}
		case "reasoning", "tool_call":
			var payload struct {
				StopReason string `json:"stopReason"`
			}
			if json.Unmarshal(item.PayloadJSON, &payload) == nil && strings.TrimSpace(payload.StopReason) != "" {
				modern = true
			}
			open = true
		case "turn_end":
			open = false
		}
	}
	return modern && open
}

func claudePayloadHasText(blocks []claudeEventPayloadBlock) bool {
	for _, block := range blocks {
		if strings.EqualFold(strings.TrimSpace(block.Type), "text") && strings.TrimSpace(block.Text) != "" {
			return true
		}
	}
	return false
}

const maxClaudeNativeOpenTurnAge = 30 * time.Minute

// claudeNativeTurnActive is the Claude counterpart of codexNativeTurnActive:
// an external Claude Code (or ACP) process can still be working even though
// this Connector holds no in-memory run, so the scan snapshot must keep the
// trailing turn open instead of publishing turn/end ahead of the answer.
func claudeNativeTurnActive(session *ParsedSession) bool {
	if session == nil {
		return false
	}
	dialect := strings.ToLower(strings.TrimSpace(firstNonEmpty(session.EventDialect, session.HarnessKind)))
	if dialect != "claude" {
		return false
	}
	if session.UpdatedAtMS <= 0 {
		return false
	}
	if time.Since(time.UnixMilli(session.UpdatedAtMS)) > maxClaudeNativeOpenTurnAge {
		return false
	}
	return claudeNativeTurnOpen(session.Items)
}

// claudeNativeTurnActive honors the closed-at marker recorded when a
// connector-owned Claude run failed before the transcript wrote a closing row.
// Once the transcript advances (a new user turn), the marker is dropped.
func (r *Runtime) claudeNativeTurnActive(session *ParsedSession) bool {
	if !claudeNativeTurnActive(session) {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	closedAt, ok := r.claudeTurnClosedAt[session.SessionID]
	if !ok {
		return true
	}
	if session.UpdatedAtMS <= closedAt {
		return false
	}
	delete(r.claudeTurnClosedAt, session.SessionID)
	return true
}

// claudeUnknownSynthItem builds an ignorable unknown_native record.
func claudeUnknownSynthItem(item ParsedItem, nativeType string, ts int64) *SynthItem {
	if strings.TrimSpace(nativeType) == "" {
		nativeType = "unknown"
	}
	return &SynthItem{
		Kind: SynthUnknown, TS: ts, Ordinal: stableOrdinal(int64(item.Ordinal)),
		NativeIdentity: strings.TrimSpace(item.ItemID),
		NativeType:     nativeType, RawJSON: truncateUTF8(string(item.PayloadJSON), 16*1024),
	}
}

// claudeTurnKey anchors a user-opened turn to the native transcript item id.
func claudeTurnKey(itemID string) string {
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		return ""
	}
	return "claude_turn:" + itemID
}

// claudeMessageStepKey groups the reasoning/text/tool rows of one Claude model
// response (shared message.id) in one step. Empty keeps positional grouping.
func claudeMessageStepKey(messageID string) string {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return ""
	}
	return "claude_msg:" + messageID
}

// claudeEventBlocks maps parsed message blocks to wire blocks and records local
// image paths for upload. Output block indexes account for dropped empty text.
func claudeEventBlocks(blocks []claudeEventPayloadBlock) ([]*waystationv2.ContentBlock, map[int]string) {
	out := make([]*waystationv2.ContentBlock, 0, len(blocks))
	assets := map[int]string{}
	for _, block := range blocks {
		switch strings.ToLower(strings.TrimSpace(block.Type)) {
		case "text", "markdown":
			if strings.TrimSpace(block.Text) == "" {
				continue
			}
			out = append(out, textBlock(block.Text))
		case "image", "input_image", "local_image":
			name := strings.TrimSpace(block.Name)
			if name == "" {
				name = "image"
			}
			ref := &waystationv2.AssetRef{Name: name, Mime: strings.TrimSpace(block.Mime)}
			out = append(out, imageBlock(ref, name))
			if path := strings.TrimSpace(block.Path); path != "" {
				assets[len(out)-1] = path
			}
		}
	}
	if len(assets) == 0 {
		assets = nil
	}
	return out, assets
}

// claudeEventTime parses a payload createdAt (RFC3339Nano) into epoch ms,
// falling back to the previous item time so a zero timestamp never reaches the
// protocol.
func claudeEventTime(createdAt string, fallback int64) int64 {
	value := strings.TrimSpace(createdAt)
	if value == "" {
		return fallback
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil || parsed.UnixMilli() <= 0 {
		return fallback
	}
	return parsed.UnixMilli()
}

// claudeToolStatus normalizes Claude tool status words and derives the error
// flag from the native status or the isError flag patched onto the item.
func claudeToolStatus(status string, isError bool) (string, bool) {
	normalized := strings.ToLower(strings.TrimSpace(status))
	switch normalized {
	case "completed", "succeeded", "success":
		normalized = "completed"
	case "failed", "error", "errored":
		normalized = "failed"
	case "in_progress", "running", "pending":
		normalized = "running"
	case "declined", "cancelled", "canceled", "aborted":
		normalized = "cancelled"
	}
	failed := isError || normalized == "failed"
	if failed {
		normalized = "failed"
	}
	return normalized, failed
}

// claudeToolArguments renders the native tool input as the JSON string the
// protocol requires for arguments_json.
func claudeToolArguments(input json.RawMessage) string {
	trimmed := strings.TrimSpace(string(input))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	if trimmed[0] == '"' {
		var text string
		if json.Unmarshal(input, &text) == nil {
			return text
		}
	}
	return trimmed
}
