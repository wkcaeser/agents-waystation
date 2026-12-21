package internal

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// Codex adapter: parsed Codex JSONL items -> adapter-neutral SynthItem values.
//
// The Codex parse layer already normalizes raw rollout lines into a small
// payload dialect (message/reasoning/tool_call/diff/image/status). This
// converter reads only that dialect; the shared builder owns the cross-adapter
// turn/step/tool semantics and stable event identity.
//
// Payload dialect (see normalizeCodexItem):
//
//	message   {"role","blocks":[{"type":"text","text"} | {"type":"image","path","name"}],"createdAt"?}
//	reasoning {"text","summary","createdAt"?}
//	tool_call {"toolName","callId","status","input","output","exitCode"?}
//	diff      {"toolName","status","changes","stdout","stderr"}
//	image     {"path","name"?}
//	status    {"status","text"}
//	raw       {"type","raw"}

// codexEventPayloadBlock is one parsed message content block.
type codexEventPayloadBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
	Path string `json:"path"`
	Name string `json:"name"`
	Mime string `json:"mime"`
}

type codexEventMessagePayload struct {
	Role      string                   `json:"role"`
	Blocks    []codexEventPayloadBlock `json:"blocks"`
	CreatedAt string                   `json:"createdAt"`
}

type codexEventAutomationInputPayload struct {
	AutomationName string `json:"automationName"`
	AutomationID   string `json:"automationId"`
	CreatedAt      string `json:"createdAt"`
}

type codexEventReasoningPayload struct {
	Text      string `json:"text"`
	Summary   bool   `json:"summary"`
	CreatedAt string `json:"createdAt"`
}

type codexEventToolCallPayload struct {
	ToolName string          `json:"toolName"`
	CallID   string          `json:"callId"`
	Status   string          `json:"status"`
	Input    json.RawMessage `json:"input"`
	Output   string          `json:"output"`
	IsError  bool            `json:"isError"`
	ExitCode *int            `json:"exitCode"`
}

type codexEventDiffChange struct {
	Path string          `json:"path"`
	Kind json.RawMessage `json:"kind"`
	Diff string          `json:"diff"`
}

type codexEventDiffPayload struct {
	ToolName string          `json:"toolName"`
	Status   string          `json:"status"`
	Changes  json.RawMessage `json:"changes"`
	Stdout   string          `json:"stdout"`
	Stderr   string          `json:"stderr"`
}

type codexEventImagePayload struct {
	Path string `json:"path"`
	Name string `json:"name"`
}

type codexEventRawPayload struct {
	Type string `json:"type"`
}

// codexSessionEvents converts a parsed Codex session into canonical events.
func codexSessionEvents(session *ParsedSession, ctx converterContext) ([]*EventDraft, error) {
	if session == nil {
		return nil, nil
	}
	items := append([]ParsedItem(nil), session.Items...)
	sort.SliceStable(items, func(i, j int) bool { return items[i].Ordinal < items[j].Ordinal })
	synth := make([]SynthItem, 0, len(items))
	lastTS := ctx.FallbackTS
	if groups, ok := codexTurnGroups(session, items); ok {
		for index, group := range groups {
			lastTS = appendCodexTurnSynth(&synth, index, group, lastTS, session.Title)
		}
	} else {
		realUserTurns := map[string]bool{}
		for _, item := range items {
			if item.TurnID != "" && codexItemIsRealUser(item) {
				realUserTurns[item.TurnID] = true
			}
		}
		for _, item := range items {
			if codexItemIsAutomationInput(item) && item.TurnID != "" && realUserTurns[item.TurnID] {
				continue
			}
			converted, ts := codexSynthItemWithSessionTitle(item, lastTS, session.Title)
			if ts > 0 {
				lastTS = ts
			}
			if converted == nil {
				continue
			}
			synth = append(synth, *converted)
		}
	}
	return BuildConversationEvents(firstNonEmpty(session.HarnessKind, "codex"), session.SessionID, synth, SynthOptions{
		Running:                  ctx.Running,
		SuppressRunningAssistant: ctx.SuppressRunningAssistant,
		Interrupted:              ctx.Interrupted,
		FallbackTS:               ctx.FallbackTS,
	}), nil
}

type codexTurnGroup struct {
	turn  ParsedTurn
	items []ParsedItem
}

// codexTurnGroups groups items under their native turns when turn metadata is
// usable. Sessions from older Codex versions keep the legacy positional fold.
func codexTurnGroups(session *ParsedSession, items []ParsedItem) ([]codexTurnGroup, bool) {
	if session == nil || len(session.NativeTurns) == 0 {
		return nil, false
	}
	hasItemTurn := false
	for _, item := range items {
		if strings.TrimSpace(item.TurnID) != "" {
			hasItemTurn = true
			break
		}
	}
	hasOrdinal := false
	for _, turn := range session.NativeTurns {
		if turn.RolloutOrdinal > 0 {
			hasOrdinal = true
			break
		}
	}
	if !hasItemTurn && !hasOrdinal {
		return nil, false
	}
	groups := make([]codexTurnGroup, len(session.NativeTurns))
	turnIndex := map[string]int{}
	for index, turn := range session.NativeTurns {
		groups[index] = codexTurnGroup{turn: turn}
		if turnID := strings.TrimSpace(turn.TurnID); turnID != "" {
			turnIndex[turnID] = index
		}
	}
	var unassigned []ParsedItem
	for _, item := range items {
		if turnID := strings.TrimSpace(item.TurnID); turnID != "" {
			if index, ok := turnIndex[turnID]; ok {
				groups[index].items = append(groups[index].items, item)
				continue
			}
		}
		unassigned = append(unassigned, item)
	}
	if len(unassigned) > 0 {
		starts := make([]int, len(groups))
		hasStart := false
		for index := range groups {
			if len(groups[index].items) > 0 {
				starts[index] = groups[index].items[0].Ordinal
				hasStart = true
			} else if groups[index].turn.RolloutOrdinal > 0 {
				starts[index] = groups[index].turn.RolloutOrdinal
				hasStart = true
			}
		}
		if !hasStart {
			groups[0].items = append(groups[0].items, unassigned...)
		} else {
			for _, item := range unassigned {
				chosen := -1
				for index, start := range starts {
					if start > 0 && start <= item.Ordinal {
						chosen = index
					}
				}
				if chosen < 0 {
					chosen = 0
					for index, start := range starts {
						if start > 0 {
							chosen = index
							break
						}
					}
				}
				groups[chosen].items = append(groups[chosen].items, item)
			}
		}
	}
	for index := range groups {
		sort.SliceStable(groups[index].items, func(a, b int) bool {
			return groups[index].items[a].Ordinal < groups[index].items[b].Ordinal
		})
	}
	return groups, true
}

func codexTurnEndOutcome(status string) (reason, errorMessage string) {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "interrupted", "aborted":
		return TurnReasonAborted, ""
	case "failed", "error":
		return TurnReasonError, "turn failed"
	case "completed", "complete", "succeeded":
		return TurnReasonCompleted, ""
	default:
		return "", ""
	}
}

func appendCodexTurnSynth(synth *[]SynthItem, index int, group codexTurnGroup, lastTS int64, sessionTitle string) int64 {
	turn := group.turn
	hasRealUser := false
	for _, item := range group.items {
		if codexItemIsRealUser(item) {
			hasRealUser = true
			break
		}
	}
	turnID := strings.TrimSpace(turn.TurnID)
	if turnID == "" {
		turnID = fmt.Sprintf("codex-turn:%d", index+1)
	}
	startOrdinal := ""
	if len(group.items) > 0 {
		startOrdinal = stableOrdinal(int64(group.items[0].Ordinal))
	} else if turn.RolloutOrdinal > 0 {
		startOrdinal = stableOrdinal(int64(turn.RolloutOrdinal))
	} else {
		startOrdinal = stableOrdinal(int64(index + 1))
	}
	startTS := turn.StartedAtMS
	if startTS <= 0 {
		startTS = lastTS
	}
	*synth = append(*synth, SynthItem{
		Kind: SynthTurnStart, TS: startTS, Ordinal: startOrdinal, TurnKey: turnID,
	})
	if startTS > 0 {
		lastTS = startTS
	}
	for _, item := range group.items {
		if hasRealUser && codexItemIsAutomationInput(item) {
			continue
		}
		converted, ts := codexSynthItemWithSessionTitle(item, lastTS, sessionTitle)
		if ts > 0 {
			lastTS = ts
		}
		if converted != nil {
			if converted.Kind == SynthUser {
				// A steer is a second user input to this same native turn.
				converted.TurnKey = turnID
			}
			*synth = append(*synth, *converted)
		}
	}
	if codexTurnStatusOpen(turn.Status) {
		return lastTS
	}
	reason, errorMessage := codexTurnEndOutcome(turn.Status)
	if reason == "" {
		return lastTS
	}
	endOrdinal := startOrdinal
	if len(group.items) > 0 {
		endOrdinal = stableOrdinal(int64(group.items[len(group.items)-1].Ordinal))
	} else if turn.RolloutOrdinal > 0 {
		endOrdinal = stableOrdinal(int64(turn.RolloutOrdinal))
	}
	endTS := turn.CompletedAtMS
	if endTS <= 0 {
		endTS = lastTS
	}
	if endTS > 0 {
		lastTS = endTS
	}
	*synth = append(*synth, SynthItem{
		Kind: SynthTurnEnd, TS: endTS, Ordinal: endOrdinal, TurnKey: turnID,
		TurnReason: reason, TurnError: errorMessage,
	})
	return lastTS
}

// codexSynthItem maps one parsed Codex item. The returned timestamp is the item
// time observed for later items that carry no native timestamp of their own.
func codexSynthItem(item ParsedItem, lastTS int64) (*SynthItem, int64) {
	return codexSynthItemWithSessionTitle(item, lastTS, "")
}

func codexSynthItemWithSessionTitle(item ParsedItem, lastTS int64, sessionTitle string) (*SynthItem, int64) {
	ordinal := stableOrdinal(int64(item.Ordinal))
	switch item.Kind {
	case "automation_input":
		var payload codexEventAutomationInputPayload
		if json.Unmarshal(item.PayloadJSON, &payload) != nil {
			payload = codexEventAutomationInputPayload{}
		}
		ts := codexEventTime(payload.CreatedAt, lastTS)
		label := codexAutomationInputLabel(sessionTitle, payload)
		return &SynthItem{
			Kind: SynthUser, TS: ts, Ordinal: ordinal,
			Blocks: compactBlocks(textBlock(label)), NativeIdentity: item.ItemID,
		}, ts
	case "message":
		var payload codexEventMessagePayload
		if json.Unmarshal(item.PayloadJSON, &payload) != nil {
			return codexUnknownSynthItem(item, item.Kind, lastTS), 0
		}
		ts := codexEventTime(payload.CreatedAt, lastTS)
		role := strings.ToLower(strings.TrimSpace(payload.Role))
		blocks, assets := codexEventBlocks(payload.Blocks, role)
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
			// A role this adapter does not model must not be rendered as a
			// conversation bubble; keep the native record for diagnostics.
			return codexUnknownSynthItem(item, "message:"+role, ts), ts
		}
	case "reasoning":
		var payload codexEventReasoningPayload
		if json.Unmarshal(item.PayloadJSON, &payload) != nil {
			return codexUnknownSynthItem(item, item.Kind, lastTS), 0
		}
		ts := codexEventTime(payload.CreatedAt, lastTS)
		block := reasoningBlock(payload.Text, payload.Summary)
		if block == nil {
			return nil, ts
		}
		return &SynthItem{
			Kind: SynthAssistantReasoning, TS: ts, Ordinal: ordinal,
			Blocks: []*waystationv2.ContentBlock{block}, MessageKey: item.ItemID,
		}, ts
	case "tool_call":
		var payload codexEventToolCallPayload
		if json.Unmarshal(item.PayloadJSON, &payload) != nil {
			return codexUnknownSynthItem(item, item.Kind, lastTS), 0
		}
		status, isError := codexToolStatus(payload.Status, payload.IsError, payload.ExitCode)
		// Codex tool items carry no timestamp of their own; use the last known
		// native time (or the session fallback) so ts stays positive.
		return &SynthItem{
			Kind: SynthToolCall, TS: lastTS, Ordinal: ordinal,
			ToolCall: SynthToolCallInfo{
				CallID:    payload.CallID,
				Name:      payload.ToolName,
				Arguments: codexToolArguments(payload.Input),
				Status:    status,
				Output:    payload.Output,
				IsError:   isError,
			},
		}, 0
	case "diff":
		var payload codexEventDiffPayload
		if json.Unmarshal(item.PayloadJSON, &payload) != nil {
			return codexUnknownSynthItem(item, item.Kind, lastTS), 0
		}
		text := codexDiffText(payload)
		// Rendered assistant text, but not the live-streamed native message:
		// leave MessageKey empty so it cannot override that message identity.
		return &SynthItem{
			Kind: SynthAssistantText, TS: lastTS, Ordinal: ordinal,
			Blocks: compactBlocks(textBlock(text)),
		}, 0
	case "image":
		var payload codexEventImagePayload
		if json.Unmarshal(item.PayloadJSON, &payload) != nil {
			return codexUnknownSynthItem(item, item.Kind, lastTS), 0
		}
		block, assets := codexImageBlock(payload)
		// Rendered assistant text, but not the live-streamed native message:
		// leave MessageKey empty so it cannot override that message identity.
		return &SynthItem{
			Kind: SynthAssistantText, TS: lastTS, Ordinal: ordinal,
			Blocks: block, LocalAssets: assets,
		}, 0
	case "status":
		// Codex "status" items (e.g. context compaction) have no conversation
		// text to render; keep them as ignorable native records.
		return codexUnknownSynthItem(item, item.Kind, lastTS), 0
	default:
		// A parsed kind this converter does not model yet: keep an ignorable
		// native record instead of dropping it silently.
		nativeType := item.Kind
		if nativeType == "raw" {
			var payload codexEventRawPayload
			if json.Unmarshal(item.PayloadJSON, &payload) == nil && strings.TrimSpace(payload.Type) != "" {
				nativeType = strings.TrimSpace(payload.Type)
			}
		}
		return codexUnknownSynthItem(item, nativeType, lastTS), 0
	}
}

func codexItemIsAutomationInput(item ParsedItem) bool {
	return item.Kind == "automation_input"
}

func codexItemIsRealUser(item ParsedItem) bool {
	if item.Kind != "message" {
		return false
	}
	var payload codexEventMessagePayload
	if json.Unmarshal(item.PayloadJSON, &payload) != nil {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(payload.Role), "user") {
		return false
	}
	parts := make([]string, 0, len(payload.Blocks))
	for _, block := range payload.Blocks {
		if block.Type == "text" || block.Type == "markdown" {
			parts = append(parts, block.Text)
		}
	}
	return !codexSyntheticUserPrompt(strings.Join(parts, "\n"))
}

func codexAutomationInputLabel(sessionTitle string, payload codexEventAutomationInputPayload) string {
	if title := strings.TrimSpace(sessionTitle); title != "" && !codexTitleNeedsMetadata(title) {
		return "自动化任务：" + title
	}
	if name := strings.TrimSpace(payload.AutomationName); name != "" {
		return "自动化任务：" + name
	}
	if id := strings.TrimSpace(payload.AutomationID); id != "" {
		return "自动化任务：" + id
	}
	return "自动化任务"
}

// codexUnknownSynthItem builds an ignorable unknown_native record.
func codexUnknownSynthItem(item ParsedItem, nativeType string, ts int64) *SynthItem {
	if strings.TrimSpace(nativeType) == "" {
		nativeType = "unknown"
	}
	return &SynthItem{
		Kind: SynthUnknown, TS: ts, Ordinal: stableOrdinal(int64(item.Ordinal)),
		NativeType: nativeType, RawJSON: truncateUTF8(string(item.PayloadJSON), 16*1024),
	}
}

// codexEventBlocks maps parsed message blocks to wire blocks and records local
// image paths for upload. Output block indexes account for dropped empty text.
func codexEventBlocks(blocks []codexEventPayloadBlock, role string) ([]*waystationv2.ContentBlock, map[int]string) {
	out := make([]*waystationv2.ContentBlock, 0, len(blocks))
	assets := map[int]string{}
	for _, block := range blocks {
		switch strings.ToLower(strings.TrimSpace(block.Type)) {
		case "text", "markdown":
			if strings.TrimSpace(block.Text) == "" {
				continue
			}
			text := block.Text
			if role == "user" {
				text = codexStripUserRequestWrapper(text)
				if strings.TrimSpace(text) == "" {
					continue
				}
				if codexSyntheticUserPrompt(text) {
					return nil, nil
				}
			} else if role == "assistant" {
				cleaned, ok := sanitizeCodexAssistantText(text)
				if !ok || strings.TrimSpace(cleaned) == "" {
					continue
				}
				text = cleaned
			}
			out = append(out, textBlock(text))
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

// codexImageBlock renders a standalone generated image item as assistant text
// with a placeholder plus the local image asset.
func codexImageBlock(payload codexEventImagePayload) ([]*waystationv2.ContentBlock, map[int]string) {
	name := strings.TrimSpace(payload.Name)
	if name == "" {
		name = "image"
	}
	path := strings.TrimSpace(payload.Path)
	blocks := []*waystationv2.ContentBlock{textBlock("[image: " + name + "]")}
	assets := map[int]string{}
	blocks = append(blocks, imageBlock(&waystationv2.AssetRef{Name: name}, name))
	if path != "" {
		assets[1] = path
	}
	if len(assets) == 0 {
		assets = nil
	}
	return compactBlocks(blocks...), assets
}

// codexEventTime parses a payload createdAt (RFC3339Nano) into epoch ms,
// falling back to the previous item time so a zero timestamp never reaches the
// protocol.
func codexEventTime(createdAt string, fallback int64) int64 {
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

// codexToolStatus normalizes Codex tool status words and derives the error flag
// from the native status and process exit code.
func codexToolStatus(status string, isError bool, exitCode *int) (string, bool) {
	normalized := strings.ToLower(strings.TrimSpace(status))
	switch normalized {
	case "completed", "succeeded", "success":
		normalized = "succeeded"
	case "failed", "error", "errored":
		normalized = "failed"
	case "in_progress", "running", "pending":
		normalized = "running"
	case "declined", "cancelled", "canceled", "aborted":
		normalized = "cancelled"
	}
	failed := isError || normalized == "failed" || (exitCode != nil && *exitCode != 0)
	if failed {
		normalized = "failed"
	}
	return normalized, failed
}

// codexToolArguments renders the native tool input as the JSON string the
// protocol requires for arguments_json.
func codexToolArguments(input json.RawMessage) string {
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

// codexDiffText renders a FileChange item as a readable diff block. It supports
// the native change list shape and falls back to the raw changes payload when
// only that is available.
func codexDiffText(payload codexEventDiffPayload) string {
	parts := make([]string, 0, 4)
	var changes []codexEventDiffChange
	if len(payload.Changes) > 0 && json.Unmarshal(payload.Changes, &changes) == nil {
		for _, change := range changes {
			path := strings.TrimSpace(change.Path)
			kind := codexDiffChangeKind(change.Kind)
			diff := strings.TrimSpace(change.Diff)
			header := path
			if kind != "" {
				if header != "" {
					header += " (" + kind + ")"
				} else {
					header = kind
				}
			}
			switch {
			case header != "" && diff != "":
				parts = append(parts, header+"\n"+diff)
			case header != "":
				parts = append(parts, header)
			case diff != "":
				parts = append(parts, diff)
			}
		}
	}
	if len(parts) == 0 {
		if body := codexChangeBody(payload.Changes); body != "" {
			parts = append(parts, body)
		}
	}
	if stdout := strings.TrimSpace(payload.Stdout); stdout != "" {
		parts = append(parts, stdout)
	}
	if stderr := strings.TrimSpace(payload.Stderr); stderr != "" {
		parts = append(parts, stderr)
	}
	if len(parts) == 0 {
		return "[file change: " + firstNonEmpty(strings.TrimSpace(payload.ToolName), "apply_patch") + "]"
	}
	return "```diff\n" + strings.Join(parts, "\n\n") + "\n```"
}

// codexChangeBody renders a changes payload of unknown shape: a plain string is
// used verbatim, JSON is pretty-printed, anything else is passed through.
func codexChangeBody(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return strings.TrimSpace(text)
	}
	var indented bytes.Buffer
	if json.Indent(&indented, raw, "", "  ") == nil {
		return indented.String()
	}
	return strings.TrimSpace(string(raw))
}

// codexDiffChangeKind extracts the native change kind, which may be a plain
// string or an object with a type field.
func codexDiffChangeKind(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return strings.TrimSpace(text)
	}
	var object struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &object) == nil {
		return strings.TrimSpace(object.Type)
	}
	return ""
}
