package internal

import (
	"encoding/json"
	"sort"
	"strings"
)

// Mock harness adapter: parsed synthetic session items -> canonical events.
//
// The deterministic mock harness (E1) emits plain message items with
// `{role, blocks, createdAt}` payloads. Keeping the converter here means the
// v2 write path (send/approve/interrupt) can be exercised end to end without a
// real coding agent.

type mockEventMessagePayload struct {
	Role      string                 `json:"role"`
	Blocks    []dshEventPayloadBlock `json:"blocks"`
	CreatedAt string                 `json:"createdAt"`
}

// mockSessionEvents converts a parsed mock session into canonical events.
func mockSessionEvents(session *ParsedSession, ctx converterContext) ([]*EventDraft, error) {
	if session == nil {
		return nil, nil
	}
	items := append([]ParsedItem(nil), session.Items...)
	sort.SliceStable(items, func(i, j int) bool { return items[i].Ordinal < items[j].Ordinal })
	synth := make([]SynthItem, 0, len(items))
	lastTS := ctx.FallbackTS
	for _, item := range items {
		payload := mockEventMessagePayload{}
		if json.Unmarshal(item.PayloadJSON, &payload) != nil {
			continue
		}
		ts := dshPayloadTime(payload.CreatedAt, lastTS)
		if ts > 0 {
			lastTS = ts
		}
		blocks, assets := dshContentBlocks(payload.Blocks)
		if len(blocks) == 0 {
			continue
		}
		ordinal := stableOrdinal(int64(item.Ordinal))
		role := strings.ToLower(strings.TrimSpace(payload.Role))
		if role == "user" {
			synth = append(synth, SynthItem{Kind: SynthUser, TS: ts, Ordinal: ordinal, Blocks: blocks, LocalAssets: assets})
			continue
		}
		synth = append(synth, SynthItem{
			Kind: SynthAssistantText, TS: ts, Ordinal: ordinal,
			Blocks: blocks, LocalAssets: assets, MessageKey: item.ItemID,
			SeparateMessage: true,
		})
	}
	return BuildConversationEvents(session.HarnessKind, session.SessionID, synth, SynthOptions{
		Running:                  ctx.Running,
		SuppressRunningAssistant: ctx.SuppressRunningAssistant,
		Interrupted:              ctx.Interrupted,
		FallbackTS:               ctx.FallbackTS,
	}), nil
}
