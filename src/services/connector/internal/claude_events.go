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
	Role      string                    `json:"role"`
	Blocks    []claudeEventPayloadBlock `json:"blocks"`
	CreatedAt string                    `json:"createdAt"`
}

type claudeEventReasoningPayload struct {
	Text      string `json:"text"`
	Summary   bool   `json:"summary"`
	CreatedAt string `json:"createdAt"`
}

type claudeEventToolCallPayload struct {
	ToolName string          `json:"toolName"`
	CallID   string          `json:"callId"`
	Status   string          `json:"status"`
	Input    json.RawMessage `json:"input"`
	Output   string          `json:"output"`
	IsError  bool            `json:"isError"`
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
	synth := make([]SynthItem, 0, len(items))
	lastTS := ctx.FallbackTS
	for _, item := range items {
		converted, ts := claudeSynthItem(item, lastTS)
		if ts > 0 {
			lastTS = ts
		}
		if converted == nil {
			continue
		}
		synth = append(synth, *converted)
	}
	return BuildConversationEvents(firstNonEmpty(session.HarnessKind, "claude"), session.SessionID, synth, SynthOptions{
		Running:     ctx.Running,
		Interrupted: ctx.Interrupted,
		FallbackTS:  ctx.FallbackTS,
	}), nil
}

// claudeSynthItem maps one parsed Claude item. The returned timestamp is the
// item time observed for later items that carry no native timestamp of their
// own (notably tool calls).
func claudeSynthItem(item ParsedItem, lastTS int64) (*SynthItem, int64) {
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
			return &SynthItem{Kind: SynthUser, TS: ts, Ordinal: ordinal, Blocks: blocks, LocalAssets: assets}, ts
		case "assistant":
			// MessageKey ties the scan-built settlement to the id a live
			// streamer uses for the same native assistant message.
			return &SynthItem{
				Kind: SynthAssistantText, TS: ts, Ordinal: ordinal,
				Blocks: blocks, LocalAssets: assets, MessageKey: item.ItemID,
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
		return &SynthItem{
			Kind: SynthAssistantReasoning, TS: ts, Ordinal: ordinal,
			Blocks: []*waystationv2.ContentBlock{block}, MessageKey: item.ItemID,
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
	default:
		// A parsed kind this converter does not model yet: keep an ignorable
		// native record instead of dropping it silently.
		return claudeUnknownSynthItem(item, item.Kind, lastTS), 0
	}
}

// claudeUnknownSynthItem builds an ignorable unknown_native record.
func claudeUnknownSynthItem(item ParsedItem, nativeType string, ts int64) *SynthItem {
	if strings.TrimSpace(nativeType) == "" {
		nativeType = "unknown"
	}
	return &SynthItem{
		Kind: SynthUnknown, TS: ts, Ordinal: stableOrdinal(int64(item.Ordinal)),
		NativeType: nativeType, RawJSON: truncateUTF8(string(item.PayloadJSON), 16*1024),
	}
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
