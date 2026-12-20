package internal

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// DSH adapter: parsed DSH v4 session items -> adapter-neutral SynthItem values.
//
// The DSH file already carries the conversation as an event log, but the
// connector's parsed item model flattens turn/step boundaries and message
// content blocks. This converter restores the semantics it needs and lets the
// shared builder produce the canonical conversation event stream. Only the DSH
// payload dialect is read here; the builder owns turn/step/tool semantics.

type dshEventPayloadBlock struct {
	Type    string `json:"type"`
	Text    string `json:"text"`
	Name    string `json:"name"`
	Mime    string `json:"mime"`
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	Width   int    `json:"width"`
	Height  int    `json:"height"`
	AssetID string `json:"assetId"`
}

type dshEventMessagePayload struct {
	Role      string                 `json:"role"`
	Blocks    []dshEventPayloadBlock `json:"blocks"`
	CreatedAt string                 `json:"createdAt"`
	RPCID     string                 `json:"rpcId"`
}

type dshEventReasoningPayload struct {
	Text      string `json:"text"`
	Summary   bool   `json:"summary"`
	CreatedAt string `json:"createdAt"`
}

type dshEventToolCallPayload struct {
	ToolName string          `json:"toolName"`
	CallID   string          `json:"callId"`
	Status   string          `json:"status"`
	Input    json.RawMessage `json:"input"`
	Output   string          `json:"output"`
	IsError  bool            `json:"isError"`
}

type dshEventTurnBoundaryPayload struct {
	Turn      int             `json:"turn"`
	Reason    json.RawMessage `json:"reason"`
	CreatedAt string          `json:"createdAt"`
}

type dshEventTurnEndReason struct {
	Kind  string `json:"kind"`
	Error *struct {
		Message string `json:"message"`
		Code    string `json:"code"`
	} `json:"error"`
}

// dshSessionEvents converts a parsed DSH session into canonical events.
func dshSessionEvents(session *ParsedSession, ctx converterContext) ([]*EventDraft, error) {
	if session == nil {
		return nil, nil
	}
	items := append([]ParsedItem(nil), session.Items...)
	sort.SliceStable(items, func(i, j int) bool { return items[i].Ordinal < items[j].Ordinal })
	synth := make([]SynthItem, 0, len(items))
	lastTS := ctx.FallbackTS
	for _, item := range items {
		converted, ts := dshSynthItem(item, lastTS)
		if ts > 0 {
			lastTS = ts
		}
		if converted == nil {
			continue
		}
		synth = append(synth, *converted)
	}
	// A full backfill of an actively running native turn must keep its trailing
	// turn open: closing it completed here made every later step of that native
	// turn land after turn/end.
	running := ctx.Running || (session.NativeTurnOpen && !ctx.Interrupted)
	return BuildConversationEvents(session.HarnessKind, session.SessionID, synth, SynthOptions{
		Running:                  running,
		SuppressRunningAssistant: ctx.SuppressRunningAssistant,
		Interrupted:              ctx.Interrupted,
		FallbackTS:               ctx.FallbackTS,
	}), nil
}

// dshSynthItem maps one parsed item. A nil result means the item carries no
// conversation content (raw bookkeeping records).
func dshSynthItem(item ParsedItem, fallbackTS int64) (*SynthItem, int64) {
	ordinal := stableOrdinal(int64(item.Ordinal))
	switch item.Kind {
	case "message":
		var payload dshEventMessagePayload
		if json.Unmarshal(item.PayloadJSON, &payload) != nil {
			return nil, 0
		}
		ts := dshPayloadTime(payload.CreatedAt, fallbackTS)
		role := strings.ToLower(strings.TrimSpace(payload.Role))
		if role == "user" {
			blocks, assets := dshContentBlocks(payload.Blocks)
			return &SynthItem{
				Kind: SynthUser, TS: ts, Ordinal: ordinal, Blocks: blocks, LocalAssets: assets,
				RPCID: strings.TrimSpace(payload.RPCID), NativeIdentity: item.ItemID,
			}, ts
		}
		blocks, assets := dshContentBlocks(payload.Blocks)
		return &SynthItem{Kind: SynthAssistantText, TS: ts, Ordinal: ordinal, Blocks: blocks, LocalAssets: assets, MessageKey: item.ItemID}, ts
	case "reasoning":
		var payload dshEventReasoningPayload
		if json.Unmarshal(item.PayloadJSON, &payload) != nil {
			return nil, 0
		}
		ts := dshPayloadTime(payload.CreatedAt, fallbackTS)
		block := reasoningBlock(payload.Text, payload.Summary)
		if block == nil {
			return nil, ts
		}
		return &SynthItem{Kind: SynthAssistantReasoning, TS: ts, Ordinal: ordinal, Blocks: []*waystationv2.ContentBlock{block}, MessageKey: item.ItemID}, ts
	case "tool_call":
		var payload dshEventToolCallPayload
		if json.Unmarshal(item.PayloadJSON, &payload) != nil {
			return nil, 0
		}
		arguments := ""
		if len(payload.Input) > 0 {
			arguments = string(payload.Input)
			if len(arguments) > 0 && arguments[0] == '"' {
				var text string
				if json.Unmarshal(payload.Input, &text) == nil {
					arguments = text
				}
			}
		}
		return &SynthItem{
			Kind: SynthToolCall, TS: fallbackTS, Ordinal: ordinal,
			ToolCall: SynthToolCallInfo{
				CallID: payload.CallID, Name: payload.ToolName, Arguments: arguments,
				Status: payload.Status, Output: payload.Output, IsError: payload.IsError,
			},
		}, 0
	case "turn_start":
		var payload dshEventTurnBoundaryPayload
		if json.Unmarshal(item.PayloadJSON, &payload) != nil {
			return nil, 0
		}
		ts := dshPayloadTime(payload.CreatedAt, fallbackTS)
		return &SynthItem{Kind: SynthTurnStart, TS: ts, Ordinal: ordinal, TurnKey: dshNativeTurnKey(payload.Turn)}, ts
	case "turn_end":
		var payload dshEventTurnBoundaryPayload
		if json.Unmarshal(item.PayloadJSON, &payload) != nil {
			return nil, 0
		}
		ts := dshPayloadTime(payload.CreatedAt, fallbackTS)
		reason, message := dshCanonicalTurnEndReason(payload.Reason)
		return &SynthItem{Kind: SynthTurnEnd, TS: ts, Ordinal: ordinal, TurnKey: dshNativeTurnKey(payload.Turn), TurnReason: reason, TurnError: message}, ts
	case "raw":
		return nil, 0
	default:
		// A parsed kind this converter does not model yet: keep an ignorable
		// native record for diagnostics instead of dropping it silently.
		raw := truncateUTF8(string(item.PayloadJSON), 4*1024)
		return &SynthItem{Kind: SynthUnknown, TS: fallbackTS, Ordinal: ordinal, NativeType: item.Kind, RawJSON: raw, NativeIdentity: item.ItemID}, 0
	}
}

// dshNativeTurnKey derives the stable turn identity from DSH's native turn
// number. Positional turn indices remain only as a fallback for files without
// turn boundary metadata.
func dshNativeTurnKey(turn int) string {
	if turn <= 0 {
		return ""
	}
	return fmt.Sprintf("native-turn:%d", turn)
}

// dshCanonicalTurnEndReason maps DSH's TurnEndReason union to the canonical
// event reason. A failed model turn (for example provider 429 RATE_LIMIT) must
// stay an error instead of being flattened to completed, otherwise AW renders
// it as a successful turn with no answer.
func dshCanonicalTurnEndReason(raw json.RawMessage) (string, string) {
	if len(raw) == 0 {
		return TurnReasonCompleted, ""
	}
	var reason dshEventTurnEndReason
	if json.Unmarshal(raw, &reason) != nil {
		return TurnReasonCompleted, ""
	}
	switch strings.TrimSpace(reason.Kind) {
	case "completed":
		return TurnReasonCompleted, ""
	case "aborted":
		return TurnReasonAborted, ""
	case "interrupted":
		return TurnReasonInterrupted, ""
	case "error":
		message := ""
		if reason.Error != nil {
			message = strings.TrimSpace(reason.Error.Message)
			if message == "" {
				message = strings.TrimSpace(reason.Error.Code)
			}
		}
		if message == "" {
			message = "turn failed"
		}
		return TurnReasonError, message
	case "max-tokens":
		return TurnReasonMaxTokens, ""
	case "blocked":
		return TurnReasonError, "turn blocked"
	default:
		return TurnReasonCompleted, ""
	}
}

// dshContentBlocks maps DSH content blocks to wire blocks and records local
// image paths for upload. Output block indexes match the input order minus
// dropped empty text blocks, so assets are remapped.
func dshContentBlocks(blocks []dshEventPayloadBlock) ([]*waystationv2.ContentBlock, map[int]string) {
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
			ref := &waystationv2.AssetRef{
				Name: strings.TrimSpace(block.Name), Mime: strings.TrimSpace(block.Mime),
				Size: block.Size, Width: uint32(maxInt(block.Width, 0)), Height: uint32(maxInt(block.Height, 0)),
				AssetId: strings.TrimSpace(block.AssetID),
			}
			if ref.Name == "" {
				ref.Name = "image"
			}
			out = append(out, imageBlock(ref, ref.Name))
			if ref.AssetId == "" && strings.TrimSpace(block.Path) != "" {
				assets[len(out)-1] = block.Path
			}
		case "file":
			ref := &waystationv2.AssetRef{
				Name: strings.TrimSpace(block.Name), Mime: strings.TrimSpace(block.Mime), Size: block.Size,
				AssetId: strings.TrimSpace(block.AssetID),
			}
			out = append(out, fileBlock(ref))
		case "reasoning":
			if strings.TrimSpace(block.Text) != "" {
				out = append(out, reasoningBlock(block.Text, true))
			}
		case "json":
			out = append(out, jsonBlock(block.Text))
		}
	}
	if len(assets) == 0 {
		assets = nil
	}
	return out, assets
}

// dshPayloadTime parses a payload createdAt string into epoch milliseconds,
// falling back to the previous item time so a zero timestamp never reaches the
// protocol.
func dshPayloadTime(createdAt string, fallback int64) int64 {
	value := strings.TrimSpace(createdAt)
	if value != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
			if parsed.UnixMilli() > 0 {
				return parsed.UnixMilli()
			}
		}
	}
	return fallback
}

func maxInt(value, floor int) int {
	if value > floor {
		return value
	}
	return floor
}
