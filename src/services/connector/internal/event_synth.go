package internal

import (
	"fmt"
	"strings"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// Shared native-item -> canonical-event synthesis.
//
// Adapters translate their parsed native items into the small SynthItem model
// below. This builder owns the cross-adapter semantics the protocol requires:
// deterministic turn/step boundaries, one assistant settlement per step, tool
// call/result pairing, stable ids and ordering anchors. Adapters therefore only
// describe what happened (message text, tool call, tool result), never how the
// conversation event stream must be shaped.
//
// The event stream follows the DSH conversation grammar:
//
//	turn/start -> user/message -> step/start -> assistant/message? -> tool/call ->
//	tool/result -> step/end -> turn/end
//
// A live (running) trailing turn never gets step/end or turn/end; its assistant
// content is still settled so a late joiner sees the partial answer.

// SynthItemKind classifies one native item for the builder.
type SynthItemKind string

const (
	SynthUser               SynthItemKind = "user"
	SynthAssistantText      SynthItemKind = "assistant_text"
	SynthAssistantReasoning SynthItemKind = "assistant_reasoning"
	SynthToolCall           SynthItemKind = "tool_call"
	// SynthTurnStart / SynthTurnEnd are explicit native turn boundaries.
	// Adapters that can see them (DSH v4 logs) must emit a boundary even when
	// a turn starts without a human user message (for example a background
	// subagent-settled notification). Without the boundary the builder folds
	// that turn's steps into an earlier, already-closed turn.
	SynthTurnStart SynthItemKind = "turn_start"
	SynthTurnEnd   SynthItemKind = "turn_end"
	SynthUnknown   SynthItemKind = "unknown"
)

// SynthToolCall is one native tool call, optionally with its final result.
type SynthToolCallInfo struct {
	CallID    string
	Name      string
	Arguments string
	Title     string
	// Status is "running" until the native result arrives.
	Status  string
	Output  string
	IsError bool
}

// conversationEventSplitText bounds one text chunk when a native item exceeds
// the wire event budget (200 KiB). Splitting keeps every frame valid instead
// of letting ValidateEvent drop the whole event ("poison frame").
const (
	conversationEventSplitText = 96 * 1024
	conversationEventSplitHard = 180 * 1024
)

// SynthItem is one adapter-neutral native item in source order.
type SynthItem struct {
	Kind     SynthItemKind
	TS       int64
	Ordinal  string
	Blocks   []*waystationv2.ContentBlock
	RPCID    string
	TimeZone string
	// MessageKey is the native message identity for assistant content. Live
	// streaming deltas and the later settlement must share it so the client
	// folds them into one message.
	MessageKey string
	// SeparateMessage forces this assistant item to start its own settled
	// message instead of extending the previous one. Adapters whose native log
	// records one assistant message per item (the mock harness, progressive
	// E1 output) set this; harnesses that emit reasoning+text blocks for one
	// model step leave it false.
	SeparateMessage bool
	// NativeIdentity is a stable upstream identity for this item (for example
	// a DSH native event/item id). When set, user/unknown event keys derive
	// from it instead of the positional ordinal, so inserting an earlier
	// native item does not shift later event ids. Ordinal still controls order.
	NativeIdentity string
	// TurnKey names the native turn (for example the DSH native turn number or
	// a Claude/ACP user item id). On SynthTurnStart/SynthTurnEnd it anchors the
	// explicit turn boundary; on SynthUser it can match a current explicit
	// turn or anchor a newly opened turn. When set, turn/step ids derive
	// from it instead of the positional turn counter, so inserting an earlier
	// turn leaves later turn/step ids stable. Empty preserves positional ids.
	TurnKey string
	// StepKey is the stable native step identity for assistant content and
	// tool calls (for example the native model response id). Consecutive
	// reasoning/text/tool items with the same non-empty StepKey share one step;
	// a different key closes the current step and opens a new one. Empty
	// preserves the positional `<turnKey>.step:<n>` behavior.
	StepKey  string
	ToolCall SynthToolCallInfo
	// TurnReason / TurnError carry a native turn/end outcome for SynthTurnEnd.
	TurnReason string
	TurnError  string
	NativeType string
	RawJSON    string
	// LocalAssets maps a Block index to the native local file path of an image
	// block that must be uploaded before the event can be published.
	LocalAssets map[int]string
}

// SynthOptions controls builder behavior.
type SynthOptions struct {
	// Running keeps the trailing turn open (no step/end or turn/end).
	Running bool
	// FallbackTS is used for items whose native timestamp is unavailable.
	FallbackTS int64
	// Interrupted closes the trailing turn with reason=aborted (user stop).
	// DSH renders aborted turns as a clean "Stopped" state, while the
	// interrupted reason is reserved for a crashed/restarted agent process.
	Interrupted bool
	// SuppressRunningAssistant keeps a still-growing native assistant message
	// out of the durable log until it settles. ACP streams text as transient
	// deltas so the final settlement is published once with its final chunk
	// layout, avoiding an unsplit event whose id later changes to ":part0".
	SuppressRunningAssistant bool
}

// BuildConversationEvents turns ordered synth items into canonical events.
func BuildConversationEvents(harnessKind, sessionID string, items []SynthItem, opts SynthOptions) []*EventDraft {
	builder := &conversationBuilder{
		harnessKind:              harnessKind,
		sessionID:                sessionID,
		running:                  opts.Running,
		interrupted:              opts.Interrupted,
		suppressRunningAssistant: opts.SuppressRunningAssistant,
		fallbackTS:               eventTS(opts.FallbackTS),
	}
	for _, item := range items {
		builder.consume(item)
	}
	builder.finish()
	return builder.drafts
}

type conversationBuilder struct {
	harnessKind              string
	sessionID                string
	running                  bool
	interrupted              bool
	suppressRunningAssistant bool
	fallbackTS               int64
	drafts                   []*EventDraft

	turnIndex int
	stepIndex int
	turnKey   string
	stepKey   string
	// nativeStepKey is the native StepKey of the currently open step (empty
	// for positional steps). usedStepKeys tracks native step keys already
	// opened in the current turn so a step reopened by a tool->assistant
	// transition never repeats a step event id.
	nativeStepKey string
	usedStepKeys  map[string]struct{}
	turnOpen      bool
	stepOpen      bool
	stepTools     bool
	// explicitTurn lets a user message join a turn opened by SynthTurnStart.
	// A keyed input can join repeatedly; the legacy unkeyed input joins once.
	explicitTurn bool

	assistantBlocks []*waystationv2.ContentBlock
	assistantAssets map[int]string
	assistantTS     int64
	assistantOrd    string
	assistantKey    string
	// assistantMessageKey is the native message identity of the current
	// settlement (preferred over the synthetic turn/step key).
	assistantMessageKey string

	lastOrdinal string
	lastTS      int64
}

func (b *conversationBuilder) ord(ordinal string, rank int) string {
	if ordinal == "" {
		ordinal = b.lastOrdinal
	}
	if ordinal == "" {
		return ""
	}
	return fmt.Sprintf("%s:%03d", ordinal, rank)
}

func (b *conversationBuilder) time(ts int64) int64 {
	if ts > 0 {
		return ts
	}
	if b.lastTS > 0 {
		return b.lastTS
	}
	return b.fallbackTS
}

func (b *conversationBuilder) appendEvent(event *waystationv2.ConversationEvent, ordinal string) {
	b.appendEventWithAssets(event, ordinal, nil)
}

func (b *conversationBuilder) appendEventWithAssets(event *waystationv2.ConversationEvent, ordinal string, assets map[int]string) {
	if event == nil {
		return
	}
	event.SourceOrdinal = ordinal
	if event.GetTsUnixMs() <= 0 {
		event.TsUnixMs = b.time(0)
	}
	draft := &EventDraft{Event: event}
	if len(assets) > 0 {
		draft.LocalAssets = assets
	}
	b.drafts = append(b.drafts, draft)
}

func (b *conversationBuilder) currentAssistantKey() string {
	if b.assistantMessageKey != "" {
		return b.assistantMessageKey
	}
	if b.assistantKey == "" {
		stepKey := b.stepKey
		if stepKey == "" {
			stepKey = fmt.Sprintf("turn:%d.step:%d", b.turnIndex, b.stepIndex)
		}
		b.assistantKey = stepKey + ".assistant"
	}
	return b.assistantKey
}

func (b *conversationBuilder) beginTurn(ts int64, ordinal string) {
	b.beginTurnWithKey(ts, ordinal, "")
}

func (b *conversationBuilder) beginTurnWithKey(ts int64, ordinal, nativeTurnKey string) {
	b.closeTurn(TurnReasonCompleted, "", b.lastOrdinal)
	b.turnIndex++
	b.stepIndex = 0
	b.usedStepKeys = nil
	if key := strings.TrimSpace(nativeTurnKey); key != "" {
		b.turnKey = key
	} else {
		b.turnKey = fmt.Sprintf("turn:%d", b.turnIndex)
	}
	b.turnOpen = true
	b.lastOrdinal = ordinal
	b.lastTS = b.time(ts)
	b.appendEvent(NewTurnStartEvent(b.harnessKind, b.sessionID, b.turnKey, uint32(b.turnIndex), b.time(ts)), b.ord(ordinal, 10))
}

func (b *conversationBuilder) beginStep(ts int64, ordinal string) {
	b.beginStepWithKey(ts, ordinal, "")
}

// beginStepWithKey opens or keeps the current step. A non-empty nativeStepKey
// that differs from the open step's native key closes the current step and
// opens a new one under that key; empty or equal keys keep the current step
// (or open a positional step when none is open), preserving legacy behavior.
func (b *conversationBuilder) beginStepWithKey(ts int64, ordinal, nativeStepKey string) {
	nativeStepKey = strings.TrimSpace(nativeStepKey)
	if !b.turnOpen {
		b.beginTurn(ts, ordinal)
	}
	if b.stepOpen {
		if nativeStepKey == "" || nativeStepKey == b.nativeStepKey {
			return
		}
		b.closeStep(ts, firstNonEmpty(b.lastOrdinal, ordinal))
	}
	b.stepIndex++
	if nativeStepKey != "" {
		// Step ids must be scoped by the turn: native message ids can repeat
		// across turns (ACP's optional messageId has no session-wide uniqueness
		// contract), and an unscoped step id would collide with the earlier turn.
		scopedKey := b.turnKey + ":" + nativeStepKey
		if _, used := b.usedStepKeys[nativeStepKey]; !used {
			b.stepKey = scopedKey
		} else {
			// A tool->assistant transition reopens a step; never repeat an
			// already used native step id within the same turn.
			b.stepKey = fmt.Sprintf("%s.step:%d", scopedKey, b.stepIndex)
		}
		if b.usedStepKeys == nil {
			b.usedStepKeys = map[string]struct{}{}
		}
		b.usedStepKeys[nativeStepKey] = struct{}{}
		b.nativeStepKey = nativeStepKey
	} else {
		b.nativeStepKey = ""
		b.stepKey = fmt.Sprintf("%s.step:%d", b.turnKey, b.stepIndex)
	}
	b.stepOpen = true
	b.stepTools = false
	b.assistantKey = fmt.Sprintf("%s.assistant", b.stepKey)
	b.appendEvent(NewStepStartEvent(b.harnessKind, b.sessionID, b.turnKey, b.stepKey, uint32(b.turnIndex), uint32(b.stepIndex), b.time(ts)), b.ord(ordinal, 20))
}

func (b *conversationBuilder) flushAssistant() {
	if len(b.assistantBlocks) == 0 {
		return
	}
	ts := b.time(b.assistantTS)
	assets := b.assistantAssets
	messageKey := b.currentAssistantKey()
	chunks := splitOversizedBlocks(b.assistantBlocks)
	if len(chunks) == 0 {
		chunks = [][]*waystationv2.ContentBlock{b.assistantBlocks}
	}
	for index, chunk := range chunks {
		partKey := messageKey
		messageIdentityKey := messageKey
		if len(chunks) > 1 {
			partKey = fmt.Sprintf("%s:part%d", messageKey, index)
			if index != 0 {
				messageIdentityKey = partKey
			}
		}
		b.appendEventWithAssets(NewAssistantMessagePartEvent(
			b.harnessKind, b.sessionID, partKey, messageIdentityKey, b.turnKey, b.stepKey, "",
			chunk, nil, false, "", b.ord(b.assistantOrd, 30+index), ts,
		), b.ord(b.assistantOrd, 30+index), assets)
		assets = nil // assets belong to the first settlement only
	}
	b.assistantBlocks = nil
	b.assistantAssets = nil
	b.assistantTS = 0
	b.assistantOrd = ""
	b.assistantMessageKey = ""
}

func (b *conversationBuilder) closeStep(ts int64, ordinal string) {
	b.flushAssistant()
	if !b.stepOpen {
		return
	}
	b.appendEvent(NewStepEndEvent(b.harnessKind, b.sessionID, b.turnKey, b.stepKey, uint32(b.turnIndex), uint32(b.stepIndex), b.time(ts)), b.ord(ordinal, 85))
	b.stepOpen = false
	b.nativeStepKey = ""
}

func (b *conversationBuilder) closeTurn(reason, errorMessage string, ordinal string) {
	if !b.turnOpen {
		return
	}
	ts := b.time(0)
	b.closeStep(ts, ordinal)
	b.appendEvent(NewTurnEndEvent(b.harnessKind, b.sessionID, b.turnKey, uint32(b.turnIndex), reason, errorMessage, ts), b.ord(ordinal, 90))
	b.turnOpen = false
	b.explicitTurn = false
	b.nativeStepKey = ""
}

func (b *conversationBuilder) consume(item SynthItem) {
	ts := b.time(item.TS)
	ordinal := item.Ordinal
	if ordinal == "" {
		ordinal = b.lastOrdinal
	}
	switch item.Kind {
	case SynthTurnStart:
		if b.turnOpen {
			b.closeTurn(TurnReasonCompleted, "", b.lastOrdinal)
		}
		b.beginTurnWithKey(ts, ordinal, item.TurnKey)
		b.explicitTurn = true
		b.lastOrdinal = firstNonEmpty(item.Ordinal, ordinal)
		b.lastTS = ts
	case SynthTurnEnd:
		if !b.turnOpen {
			return
		}
		reason := strings.TrimSpace(item.TurnReason)
		if reason == "" {
			reason = TurnReasonCompleted
		}
		b.lastTS = ts
		b.closeTurn(reason, item.TurnError, firstNonEmpty(item.Ordinal, ordinal))
		b.lastOrdinal = firstNonEmpty(item.Ordinal, ordinal)
		b.lastTS = ts
	case SynthUser:
		turnKey := strings.TrimSpace(item.TurnKey)
		joinsExplicitTurn := b.turnOpen && b.explicitTurn && (turnKey == "" || turnKey == b.turnKey)
		if !joinsExplicitTurn {
			b.beginTurnWithKey(ts, ordinal, turnKey)
		} else if turnKey != "" {
			// Separate assistant work on either side of a steer, without
			// closing the native turn before its actual end arrives.
			b.closeStep(ts, b.lastOrdinal)
		}
		b.explicitTurn = joinsExplicitTurn && turnKey != ""
		blocks := compactBlocks(item.Blocks...)
		if len(blocks) == 0 {
			blocks = compactBlocks(textBlock("[unsupported user content]"))
		}
		rpcID := strings.TrimSpace(item.RPCID)
		chunks := splitOversizedBlocks(blocks)
		if len(chunks) == 0 {
			chunks = [][]*waystationv2.ContentBlock{blocks}
		}
		baseKey := firstNonEmpty(item.NativeIdentity, item.Ordinal, ordinal, fmt.Sprintf("turn:%d", b.turnIndex))
		for index, chunk := range chunks {
			partKey := baseKey
			if len(chunks) > 1 {
				partKey = fmt.Sprintf("%s:part%d", baseKey, index)
			}
			event := NewUserMessageEvent(b.harnessKind, b.sessionID, partKey, chunk, rpcID, item.TimeZone, ts)
			if b.explicitTurn {
				event.TurnId = nativeTurnID(b.harnessKind, b.sessionID, b.turnKey)
			}
			assets := remapAssetIndexes(item.LocalAssets, 0, len(item.Blocks), len(chunk))
			b.appendEventWithAssets(event, b.ord(ordinal, 40+index), assets)
			if rpcID != "" && len(b.drafts) > 0 {
				b.drafts[len(b.drafts)-1].NativeClientMessageID = true
			}
		}
		b.lastOrdinal = firstNonEmpty(item.Ordinal, ordinal)
		b.lastTS = ts
	case SynthAssistantText:
		continueSameMessage := b.suppressRunningAssistant && item.MessageKey != "" &&
			item.MessageKey == b.assistantMessageKey
		b.beginStepWithKey(ts, ordinal, item.StepKey)
		if b.stepTools && !continueSameMessage {
			b.closeStep(ts, firstNonEmpty(b.lastOrdinal, ordinal))
			b.beginStepWithKey(ts, ordinal, item.StepKey)
		}
		if b.assistantTS == 0 {
			b.assistantTS = ts
		}
		b.assistantOrd = firstNonEmpty(item.Ordinal, ordinal)
		b.appendAssistantBlocks(item)
		b.lastOrdinal = firstNonEmpty(item.Ordinal, ordinal)
		b.lastTS = ts
	case SynthAssistantReasoning:
		b.beginStepWithKey(ts, ordinal, item.StepKey)
		if b.stepTools {
			b.closeStep(ts, firstNonEmpty(b.lastOrdinal, ordinal))
			b.beginStepWithKey(ts, ordinal, item.StepKey)
		}
		if b.assistantTS == 0 {
			b.assistantTS = ts
		}
		b.assistantOrd = firstNonEmpty(item.Ordinal, ordinal)
		b.appendAssistantBlocks(item)
		b.lastOrdinal = firstNonEmpty(item.Ordinal, ordinal)
		b.lastTS = ts
	case SynthToolCall:
		toolStepKey := item.StepKey
		if b.suppressRunningAssistant && len(b.assistantBlocks) > 0 &&
			strings.TrimSpace(toolStepKey) != "" && strings.TrimSpace(toolStepKey) != b.nativeStepKey {
			// ACP can attach messageId to a tool_call before the assistant text
			// chunks carry it. Keep the pending assistant step open across that
			// tool boundary instead of closing/flushing the partial answer.
			toolStepKey = ""
		}
		b.beginStepWithKey(ts, ordinal, toolStepKey)
		if !b.suppressRunningAssistant {
			b.flushAssistant()
		}
		call := item.ToolCall
		callID := strings.TrimSpace(call.CallID)
		if callID == "" {
			call.CallID = nativeEventID(b.harnessKind, b.sessionID, "tool:"+firstNonEmpty(item.Ordinal, ordinal))
			callID = call.CallID
		}
		b.appendEvent(NewToolCallEvent(
			b.harnessKind, b.sessionID, callID, b.turnKey, b.stepKey,
			call.Name, truncateToolText(call.Arguments), call.Title, b.ord(ordinal, 60), ts,
		), b.ord(ordinal, 60))
		status := strings.ToLower(strings.TrimSpace(call.Status))
		terminal := status == "succeeded" || status == "failed" || status == "completed" || status == "error" || status == "cancelled" ||
			call.Output != "" || call.IsError
		if terminal {
			isError := call.IsError || status == "failed" || status == "error"
			var toolErr *waystationv2.ToolError
			if isError {
				toolErr = &waystationv2.ToolError{Name: "tool_error", Code: "TOOL_FAILED"}
			}
			content := compactBlocks(textBlock(truncateToolText(call.Output)))
			b.appendEvent(NewToolResultEvent(
				b.harnessKind, b.sessionID, callID, b.turnKey, b.stepKey,
				content, isError, toolErr, "", b.ord(ordinal, 70), b.time(ts),
			), b.ord(ordinal, 70))
		}
		b.stepTools = true
		b.lastOrdinal = firstNonEmpty(item.Ordinal, ordinal)
		b.lastTS = ts
	case SynthUnknown:
		if strings.TrimSpace(item.NativeType) == "" {
			return
		}
		raw := item.RawJSON
		if raw == "" && len(item.Blocks) > 0 {
			raw = "[content omitted]"
		}
		b.appendEvent(NewUnknownNativeEvent(
			b.harnessKind, b.sessionID,
			firstNonEmpty(item.NativeIdentity, item.Ordinal, ordinal, stableOrdinal(int64(len(b.drafts)))),
			item.NativeType, raw, b.ord(ordinal, 80), ts,
		), b.ord(ordinal, 80))
		b.lastOrdinal = firstNonEmpty(item.Ordinal, ordinal)
		b.lastTS = ts
	}
}

func (b *conversationBuilder) finish() {
	if !b.turnOpen {
		return
	}
	if b.running {
		// A live turn shows its partial answer but stays open.
		if !b.suppressRunningAssistant {
			b.flushAssistant()
		}
		return
	}
	reason := TurnReasonCompleted
	if b.interrupted {
		reason = TurnReasonAborted
	}
	b.closeTurn(reason, "", b.lastOrdinal)
}

// appendAssistantBlocks appends one item's blocks and records image assets at
// their final index inside the settlement.
func (b *conversationBuilder) appendAssistantBlocks(item SynthItem) {
	if item.SeparateMessage && len(b.assistantBlocks) > 0 {
		b.flushAssistant()
	}
	if item.MessageKey != "" {
		if item.Kind == SynthAssistantText {
			// Text is what the live streamer publishes, so it wins the identity.
			b.assistantMessageKey = item.MessageKey
		} else if b.assistantMessageKey == "" {
			b.assistantMessageKey = item.MessageKey
		}
	}
	offset := len(b.assistantBlocks)
	b.assistantBlocks = append(b.assistantBlocks, item.Blocks...)
	if len(item.LocalAssets) == 0 {
		return
	}
	if b.assistantAssets == nil {
		b.assistantAssets = map[int]string{}
	}
	for index, path := range item.LocalAssets {
		if index < 0 || index >= len(item.Blocks) {
			continue
		}
		b.assistantAssets[offset+index] = path
	}
}

// remapAssetIndexes shifts local asset indexes from item-relative to
// output-block-relative positions when leading empty blocks were dropped.
func remapAssetIndexes(assets map[int]string, offset, sourceLen, outputLen int) map[int]string {
	if len(assets) == 0 {
		return nil
	}
	out := make(map[int]string, len(assets))
	for index, path := range assets {
		if index < 0 || index >= sourceLen {
			continue
		}
		target := offset + index
		if target < 0 || target >= outputLen {
			continue
		}
		out[target] = path
	}
	return out
}

// splitOversizedBlocks groups content blocks into chunks that each fit one
// event's text budget. Long text blocks are split at the budget; small blocks
// are packed together. It never returns an empty slice for non-empty input.
func splitOversizedBlocks(blocks []*waystationv2.ContentBlock) [][]*waystationv2.ContentBlock {
	if len(blocks) == 0 {
		return nil
	}
	chunks := make([][]*waystationv2.ContentBlock, 0, 1)
	current := make([]*waystationv2.ContentBlock, 0, len(blocks))
	size := 0
	for _, block := range blocks {
		if block == nil {
			continue
		}
		text := blockTextForSplit(block)
		if len(text) <= conversationEventSplitText {
			// Small block: pack when it still fits.
			if size+len(text) > conversationEventSplitHard && len(current) > 0 {
				chunks = append(chunks, current)
				current = make([]*waystationv2.ContentBlock, 0, len(blocks))
				size = 0
			}
			current = append(current, block)
			size += len(text)
			continue
		}
		// Large text block: split into budget-sized pieces, each its own event.
		for start := 0; start < len(text); start += conversationEventSplitText {
			end := start + conversationEventSplitText
			if end > len(text) {
				end = len(text)
			}
			piece := truncateBlockToText(block, text[start:end])
			if len(current) > 0 {
				chunks = append(chunks, current)
				current = make([]*waystationv2.ContentBlock, 0, 1)
				size = 0
			}
			chunks = append(chunks, []*waystationv2.ContentBlock{piece})
		}
	}
	if len(current) > 0 {
		chunks = append(chunks, current)
	}
	return chunks
}

func blockTextForSplit(block *waystationv2.ContentBlock) string {
	switch value := block.GetBlock().(type) {
	case *waystationv2.ContentBlock_Text:
		return value.Text.GetText()
	case *waystationv2.ContentBlock_Reasoning:
		return value.Reasoning.GetText()
	case *waystationv2.ContentBlock_Json:
		return value.Json.GetJson()
	default:
		return ""
	}
}

// truncateBlockToText returns a copy of a text-ish block carrying `text`.
func truncateBlockToText(block *waystationv2.ContentBlock, text string) *waystationv2.ContentBlock {
	switch value := block.GetBlock().(type) {
	case *waystationv2.ContentBlock_Text:
		return textBlock(text)
	case *waystationv2.ContentBlock_Reasoning:
		return reasoningBlock(text, value.Reasoning.GetSummary())
	case *waystationv2.ContentBlock_Json:
		return jsonBlock(text)
	default:
		return block
	}
}

// truncateToolText bounds one tool argument/result string; the marker keeps
// the truncation visible instead of silently corrupting JSON.
func truncateToolText(text string) string {
	if len(text) <= conversationEventSplitText {
		return text
	}
	return truncateUTF8(text, conversationEventSplitText) + "\n…[truncated]"
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
