package internal

import (
	"encoding/json"
	"sort"
	"strings"
	"time"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// ACP adapter: parsed ACP session/update items -> adapter-neutral SynthItem
// values.
//
// acp_normalize.go already folds ACP notifications into a small parsed-item
// dialect (kind message/reasoning/tool_call/plan/raw) with in-place revisions
// merged, so this converter only reads the current payload state. The shared
// builder owns turn/step boundaries, assistant settlement, tool call/result
// pairing and stable ids; this file must never shape the event grammar itself.
//
// Mapping:
//
//	message(user)      -> SynthUser (text/image blocks; local image paths)
//	message(assistant) -> SynthAssistantText (MessageKey = item id)
//	reasoning          -> SynthAssistantReasoning (MessageKey = item id)
//	tool_call          -> SynthToolCall (normalized status, derived is_error)
//	plan               -> SynthUnknown ignorable, native_type "plan"
//	raw / unknown kind -> SynthUnknown ignorable with the native update type
//
// The MessageKey is the parsed item id: ACP content grows in place, so the item
// id is the stable native message identity a later scan and the live streamer
// must share. Plans are agent-side state, not model output; rendering them as
// readable assistant text would fabricate conversation content, so the
// protocol's unknown_native escape hatch is used instead.
// Raw items are kept for diagnostics rather than silently dropped, matching
// the adapter contract that an unmodelled native event becomes ignorable.

// acpEventPayloadBlock is one parsed message content block.
type acpEventPayloadBlock struct {
	Type    string `json:"type"`
	Text    string `json:"text"`
	Name    string `json:"name"`
	Mime    string `json:"mime"`
	Path    string `json:"path"`
	URI     string `json:"uri"`
	Size    int64  `json:"size"`
	AssetID string `json:"assetId"`
}

type acpEventMessagePayload struct {
	Role      string                 `json:"role"`
	Blocks    []acpEventPayloadBlock `json:"blocks"`
	CreatedAt string                 `json:"createdAt"`
	MessageID string                 `json:"messageId,omitempty"`
	// IdentityLocked is set when the native messageId was present from the
	// message's first chunk. Only such a message has a stable message/step id
	// for live delta streaming; a message that acquires its id mid-stream keeps
	// its durable settlement deferred until completion.
	IdentityLocked bool `json:"identityLocked,omitempty"`
}

type acpEventReasoningPayload struct {
	Text      string `json:"text"`
	Summary   bool   `json:"summary"`
	CreatedAt string `json:"createdAt"`
	MessageID string `json:"messageId,omitempty"`
}

type acpEventToolCallPayload struct {
	ToolName  string          `json:"toolName"`
	Title     string          `json:"title"`
	Kind      string          `json:"kind"`
	CallID    string          `json:"callId"`
	Status    string          `json:"status"`
	Input     json.RawMessage `json:"input"`
	Output    string          `json:"output"`
	IsError   bool            `json:"isError"`
	Truncated bool            `json:"truncated"`
	CreatedAt string          `json:"createdAt"`
	MessageID string          `json:"messageId,omitempty"`
}

// acpEventTimedPayload carries the synthesized createdAt the ACP normalize
// layer stamps onto plan and unknown items.
type acpEventTimedPayload struct {
	CreatedAt string `json:"createdAt"`
}

type acpEventRawPayload struct {
	NativeType string `json:"nativeType"`
	CreatedAt  string `json:"createdAt"`
}

// acpSessionEvents converts a parsed ACP session into canonical events. Items
// are consumed in native ordinal order; an equal ordinal is broken by item id
// so the output order is deterministic even for coalesced updates.
func acpSessionEvents(session *ParsedSession, ctx converterContext) ([]*EventDraft, error) {
	if session == nil {
		return nil, nil
	}
	items := append([]ParsedItem(nil), session.Items...)
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].Ordinal != items[j].Ordinal {
			return items[i].Ordinal < items[j].Ordinal
		}
		return items[i].ItemID < items[j].ItemID
	})
	synth := make([]SynthItem, 0, len(items))
	lastTS := ctx.FallbackTS
	for _, item := range items {
		converted, ts := acpSynthItem(item, lastTS)
		if ts > 0 {
			lastTS = ts
		}
		if converted == nil {
			continue
		}
		synth = append(synth, *converted)
	}
	return BuildConversationEvents(firstNonEmpty(session.HarnessKind, "acp"), session.SessionID, synth, SynthOptions{
		Running:                  ctx.Running,
		SuppressRunningAssistant: ctx.SuppressRunningAssistant,
		Interrupted:              ctx.Interrupted,
		FallbackTS:               ctx.FallbackTS,
	}), nil
}

// acpSynthItem maps one parsed item. The returned timestamp is the item time
// observed for later items that carry no native timestamp of their own.
func acpSynthItem(item ParsedItem, lastTS int64) (*SynthItem, int64) {
	ordinal := stableOrdinal(int64(item.Ordinal))
	switch item.Kind {
	case "message":
		var payload acpEventMessagePayload
		if json.Unmarshal(item.PayloadJSON, &payload) != nil {
			return acpUnknownSynthItem(item, item.Kind, lastTS), lastTS
		}
		ts := acpEventTime(payload.CreatedAt, lastTS)
		blocks, assets := acpEventBlocks(payload.Blocks)
		if len(blocks) == 0 {
			return nil, ts
		}
		role := strings.ToLower(strings.TrimSpace(payload.Role))
		switch role {
		case "user":
			return &SynthItem{
				Kind: SynthUser, TS: ts, Ordinal: ordinal,
				Blocks: blocks, LocalAssets: assets,
				NativeIdentity: strings.TrimSpace(item.ItemID),
				TurnKey:        acpTurnKey(item.ItemID),
			}, ts
		case "assistant":
			return &SynthItem{
				Kind: SynthAssistantText, TS: ts, Ordinal: ordinal,
				Blocks: blocks, LocalAssets: assets, MessageKey: item.ItemID,
				StepKey: acpMessageStepKey(payload.MessageID),
			}, ts
		default:
			// A role this adapter does not model must not become a fabricated
			// conversation bubble; keep the native record for diagnostics.
			return acpUnknownSynthItem(item, "message:"+role, ts), ts
		}
	case "reasoning":
		var payload acpEventReasoningPayload
		if json.Unmarshal(item.PayloadJSON, &payload) != nil {
			return acpUnknownSynthItem(item, item.Kind, lastTS), lastTS
		}
		ts := acpEventTime(payload.CreatedAt, lastTS)
		block := reasoningBlock(payload.Text, payload.Summary)
		if block == nil {
			return nil, ts
		}
		return &SynthItem{
			Kind: SynthAssistantReasoning, TS: ts, Ordinal: ordinal,
			Blocks: []*waystationv2.ContentBlock{block}, MessageKey: item.ItemID,
			StepKey: acpMessageStepKey(payload.MessageID),
		}, ts
	case "tool_call":
		var payload acpEventToolCallPayload
		if json.Unmarshal(item.PayloadJSON, &payload) != nil {
			return acpUnknownSynthItem(item, item.Kind, lastTS), lastTS
		}
		ts := acpEventTime(payload.CreatedAt, lastTS)
		status, isError := acpToolStatus(payload.Status, payload.IsError)
		name, title := acpToolCallIdentity(payload)
		return &SynthItem{
			Kind: SynthToolCall, TS: ts, Ordinal: ordinal,
			StepKey: acpMessageStepKey(payload.MessageID),
			ToolCall: SynthToolCallInfo{
				CallID:    strings.TrimSpace(payload.CallID),
				Name:      name,
				Arguments: acpToolArguments(payload.Input),
				Title:     title,
				Status:    status,
				Output:    payload.Output,
				IsError:   isError,
			},
		}, ts
	case "plan":
		// ACP plans have no canonical policy event. Keep them ignorable with
		// their raw payload so the plan state is not lost and no assistant text
		// is fabricated.
		var payload acpEventTimedPayload
		_ = json.Unmarshal(item.PayloadJSON, &payload)
		ts := acpEventTime(payload.CreatedAt, lastTS)
		return acpUnknownSynthItem(item, "plan", ts), ts
	case "raw":
		var payload acpEventRawPayload
		nativeType := item.Kind
		ts := lastTS
		if json.Unmarshal(item.PayloadJSON, &payload) == nil {
			if value := strings.TrimSpace(payload.NativeType); value != "" {
				nativeType = value
			}
			ts = acpEventTime(payload.CreatedAt, lastTS)
		}
		return acpUnknownSynthItem(item, nativeType, ts), ts
	default:
		// A parsed kind this converter does not model yet: keep an ignorable
		// native record instead of dropping it silently.
		var payload acpEventTimedPayload
		ts := lastTS
		if json.Unmarshal(item.PayloadJSON, &payload) == nil {
			ts = acpEventTime(payload.CreatedAt, lastTS)
		}
		return acpUnknownSynthItem(item, item.Kind, ts), ts
	}
}

// acpUnknownSynthItem builds an ignorable unknown_native record with the
// truncated native payload, mirroring the other adapter converters.
func acpUnknownSynthItem(item ParsedItem, nativeType string, ts int64) *SynthItem {
	if strings.TrimSpace(nativeType) == "" {
		nativeType = "unknown"
	}
	return &SynthItem{
		Kind: SynthUnknown, TS: ts, Ordinal: stableOrdinal(int64(item.Ordinal)),
		NativeIdentity: strings.TrimSpace(item.ItemID),
		NativeType:     nativeType, RawJSON: truncateUTF8(string(item.PayloadJSON), 16*1024),
	}
}

// acpTurnKey anchors a user-opened turn to the native user message item id.
func acpTurnKey(itemID string) string {
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		return ""
	}
	return "acp_turn:" + itemID
}

// acpMessageStepKey groups the reasoning/text/tool items of one native ACP
// message (shared messageId) in one step. Empty keeps positional grouping.
func acpMessageStepKey(messageID string) string {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return ""
	}
	return "acp_msg:" + messageID
}

// acpStreamingAssistant returns the trailing assistant message's current text
// and revision when the last projected ACP item is an assistant message. Only
// that trailing item can still grow while a prompt is active; its live text is
// sent as transient assistant/delta events and the durable settlement waits for
// the completed message.
func acpStreamingAssistant(session *ParsedSession) (itemID, text string, revision int64, ok bool) {
	if session == nil || len(session.Items) == 0 {
		return "", "", 0, false
	}
	// Tool-call/update items can sit after the assistant message item in ordinal
	// order while the same native message keeps streaming. Walk back to the
	// nearest message item, stopping at a user turn boundary.
	for index := len(session.Items) - 1; index >= 0; index-- {
		item := session.Items[index]
		if item.Kind != "message" {
			continue
		}
		var payload acpEventMessagePayload
		if json.Unmarshal(item.PayloadJSON, &payload) != nil {
			continue
		}
		role := strings.ToLower(strings.TrimSpace(payload.Role))
		if role == "user" {
			return "", "", 0, false
		}
		if role != "assistant" || !payload.IdentityLocked {
			return "", "", 0, false
		}
		parts := make([]string, 0, len(payload.Blocks))
		for _, block := range payload.Blocks {
			switch strings.ToLower(strings.TrimSpace(block.Type)) {
			case "text", "markdown":
				if block.Text != "" {
					parts = append(parts, block.Text)
				}
			}
		}
		if len(parts) == 0 {
			return "", "", 0, false
		}
		return item.ItemID, strings.Join(parts, "\n\n"), item.Revision, true
	}
	return "", "", 0, false
}

// acpEventBlocks maps parsed message blocks to wire blocks and records local
// image paths for upload. Only text and image blocks carry conversation
// content in the normalized ACP dialect; other block types are preserved
// upstream as raw items. Output indexes account for dropped empty text blocks.
func acpEventBlocks(blocks []acpEventPayloadBlock) ([]*waystationv2.ContentBlock, map[int]string) {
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
			// Never copy a signed URL into the event: the wire blocks reference
			// an uploaded asset id and the server decorates URLs on read.
			ref := &waystationv2.AssetRef{
				AssetId: strings.TrimSpace(block.AssetID),
				Mime:    strings.TrimSpace(block.Mime),
				Name:    name,
				Size:    block.Size,
			}
			out = append(out, imageBlock(ref, name))
			if ref.AssetId != "" {
				continue
			}
			path := strings.TrimSpace(block.Path)
			if path == "" && strings.HasPrefix(strings.TrimSpace(block.URI), "file://") {
				path = fileURLToPath(strings.TrimSpace(block.URI))
			}
			if path != "" {
				assets[len(out)-1] = path
			}
		}
	}
	if len(assets) == 0 {
		assets = nil
	}
	return out, assets
}

// acpEventTime parses a payload createdAt (RFC3339Nano) into epoch
// milliseconds, falling back to the previous item time so a zero timestamp
// never reaches the protocol.
func acpEventTime(createdAt string, fallback int64) int64 {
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

// acpToolStatus normalizes ACP tool status words into the canonical
// running/completed/failed/cancelled vocabulary and derives is_error from the
// native status. Cancelled calls stay terminal but not errors, matching the
// shared is_error policy of the other adapter converters; the builder still
// settles them with a tool/result so a client cannot treat them as running.
func acpToolStatus(status string, isError bool) (string, bool) {
	normalized := strings.ToLower(strings.TrimSpace(status))
	switch normalized {
	case "completed", "succeeded", "success", "done":
		normalized = "completed"
	case "failed", "error", "errored":
		normalized = "failed"
	case "cancelled", "canceled", "aborted", "interrupted", "declined", "denied":
		normalized = "cancelled"
	default:
		normalized = "running"
	}
	failed := isError || normalized == "failed"
	if failed {
		normalized = "failed"
	}
	return normalized, failed
}

// acpToolCallIdentity resolves the model-visible tool name and the optional
// presentation title. The normalize layer stores the ACP title in toolName (ACP
// has no separate name), and kind is only a fallback label when neither exists.
func acpToolCallIdentity(payload acpEventToolCallPayload) (string, string) {
	name := strings.TrimSpace(payload.ToolName)
	title := strings.TrimSpace(payload.Title)
	if name == "" {
		name = title
	}
	if name == "" {
		name = strings.TrimSpace(payload.Kind)
	}
	if name == "" {
		name = "tool"
	}
	return name, title
}

// acpToolArguments renders the native tool input as the JSON string the
// protocol requires for arguments_json; a JSON string input is passed through
// as text.
func acpToolArguments(input json.RawMessage) string {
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
