package internal

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// Conversation Event Protocol v2: canonical event constructors, stable
// identity derivation and validation.
//
// The connector adapters produce EventDraft values from native sessions. A
// draft carries a connector-private LocalAssets map (content block index ->
// native local path) because image bytes must be uploaded to the server before
// the wire event can reference an asset id; the local path never crosses the
// wire.
//
// Identity rules (docs/architecture.md):
//   - event_id is deterministic from (harness, session, native key);
//   - turn/step/message ids are deterministic from the native turn/step key;
//   - ts must be > 0 (adapters fall back to the native event time, then the
//     source file mtime).

// EventSchemaVersion is advertised in the WTP v2 hello frame.
const EventSchemaVersion = "1"

// SubprotocolV2 is the only WebSocket subprotocol the connector speaks:
// Conversation Events (WTP v2).
const SubprotocolV2 = "waystation.v2"

// Canonical event types.
const (
	EventTurnStart        = "turn/start"
	EventTurnEnd          = "turn/end"
	EventStepStart        = "step/start"
	EventStepEnd          = "step/end"
	EventUserMessage      = "user/message"
	EventAssistantDelta   = "assistant/delta"
	EventAssistantMessage = "assistant/message"
	EventAssistantAttempt = "assistant/attempt"
	EventToolCall         = "tool/call"
	EventToolResult       = "tool/result"
	EventNoticeCreated    = "notice_created"
	EventNoticeResolved   = "notice_resolved"
	EventRuntimeState     = "runtime_state"
	EventSessionMeta      = "session_meta"
	EventQueueState       = "queue_state"
	EventUnknownNative    = "unknown_native"
)

// TurnEndReason values.
const (
	TurnReasonCompleted   = "completed"
	TurnReasonAborted     = "aborted"
	TurnReasonInterrupted = "interrupted"
	TurnReasonError       = "error"
	TurnReasonMaxTokens   = "max_tokens"
)

// maxEventBytes bounds one wire event. Larger native content must be split by
// the adapter (delta chunks) or referenced as an asset.
const maxEventBytes = 200 * 1024

// EventDraft is one adapter-produced event plus connector-private asset
// locations that must be resolved before the event is published.
type EventDraft struct {
	Event *waystationv2.ConversationEvent
	// LocalAssets maps a ContentBlock index to the native local file path of
	// an image block that still needs an uploaded asset id.
	LocalAssets map[int]string
	// NativeClientMessageID marks a user event whose rpcId came from the
	// Harness itself (for example DSH echo of the prompt requestId). The
	// pending-client-message fallback must not overwrite it.
	NativeClientMessageID bool
}

// nativeEventID derives the stable id of one native event occurrence.
func nativeEventID(harnessKind, sessionID, nativeKey string) string {
	sum := sha256.Sum256([]byte(harnessKind + "\x00" + sessionID + "\x00" + nativeKey))
	return "evt_" + hex.EncodeToString(sum[:16])
}

// nativeMessageID derives a stable message id from a native message key.
func nativeMessageID(harnessKind, sessionID, nativeKey string) string {
	sum := sha256.Sum256([]byte("message\x00" + harnessKind + "\x00" + sessionID + "\x00" + nativeKey))
	return "msg_" + hex.EncodeToString(sum[:16])
}

// nativeTurnID derives a stable turn id from a native (or synthesized) turn key.
func nativeTurnID(harnessKind, sessionID, turnKey string) string {
	sum := sha256.Sum256([]byte("turn\x00" + harnessKind + "\x00" + sessionID + "\x00" + turnKey))
	return "turn_" + hex.EncodeToString(sum[:16])
}

// nativeStepID derives a stable step id from a native (or synthesized) step key.
func nativeStepID(harnessKind, sessionID, stepKey string) string {
	sum := sha256.Sum256([]byte("step\x00" + harnessKind + "\x00" + sessionID + "\x00" + stepKey))
	return "step_" + hex.EncodeToString(sum[:16])
}

// stableOrdinal formats a native ordering anchor so lexical order equals
// numeric order. Adapters use it for llm_event source_ordinal values.
func stableOrdinal(value int64) string {
	if value < 0 {
		value = 0
	}
	return fmt.Sprintf("%020d", value)
}

// eventTS normalizes an event timestamp: native epoch milliseconds win, then a
// positive fallback, then the connector clock. Never returns 0.
func eventTS(nativeMS int64) int64 {
	if nativeMS > 0 {
		return nativeMS
	}
	return time.Now().UnixMilli()
}

// newEvent builds the shared envelope of one canonical event.
func newEvent(eventID, eventType string, ts int64, body *waystationv2.EventBody) *waystationv2.ConversationEvent {
	return &waystationv2.ConversationEvent{
		EventId:  eventID,
		TsUnixMs: eventTS(ts),
		Type:     eventType,
		Body:     body,
		Surface:  &waystationv2.SurfaceOp{Op: &waystationv2.SurfaceOp_Append{Append: &waystationv2.AppendSurface{}}},
	}
}

func textBlock(text string) *waystationv2.ContentBlock {
	if text == "" {
		return nil
	}
	return &waystationv2.ContentBlock{Block: &waystationv2.ContentBlock_Text{Text: &waystationv2.TextBlock{Text: text}}}
}

func reasoningBlock(text string, summary bool) *waystationv2.ContentBlock {
	if text == "" {
		return nil
	}
	return &waystationv2.ContentBlock{Block: &waystationv2.ContentBlock_Reasoning{Reasoning: &waystationv2.ReasoningBlock{Text: text, Summary: summary}}}
}

func imageBlock(ref *waystationv2.AssetRef, alt string) *waystationv2.ContentBlock {
	if ref == nil {
		return nil
	}
	return &waystationv2.ContentBlock{Block: &waystationv2.ContentBlock_Image{Image: &waystationv2.ImageBlock{Asset: ref, Alt: alt}}}
}

func fileBlock(ref *waystationv2.AssetRef) *waystationv2.ContentBlock {
	if ref == nil {
		return nil
	}
	return &waystationv2.ContentBlock{Block: &waystationv2.ContentBlock_File{File: &waystationv2.FileBlock{Asset: ref}}}
}

func jsonBlock(value any) *waystationv2.ContentBlock {
	if value == nil {
		return nil
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	return &waystationv2.ContentBlock{Block: &waystationv2.ContentBlock_Json{Json: &waystationv2.JsonBlock{Json: string(encoded)}}}
}

// compactBlocks drops nil entries.
func compactBlocks(blocks ...*waystationv2.ContentBlock) []*waystationv2.ContentBlock {
	out := make([]*waystationv2.ContentBlock, 0, len(blocks))
	for _, block := range blocks {
		if block != nil {
			out = append(out, block)
		}
	}
	return out
}

// NewTurnStartEvent builds a turn/start event.
func NewTurnStartEvent(harnessKind, sessionID, turnKey string, turnIndex uint32, ts int64) *waystationv2.ConversationEvent {
	event := newEvent(nativeEventID(harnessKind, sessionID, "turn_start:"+turnKey), EventTurnStart, ts,
		&waystationv2.EventBody{Event: &waystationv2.EventBody_TurnStart{TurnStart: &waystationv2.TurnStart{TurnIndex: turnIndex}}})
	event.TurnId = nativeTurnID(harnessKind, sessionID, turnKey)
	event.Synthetic = true
	return event
}

// NewTurnEndEvent builds a turn/end event.
func NewTurnEndEvent(harnessKind, sessionID, turnKey string, turnIndex uint32, reason, errorMessage string, ts int64) *waystationv2.ConversationEvent {
	if reason == "" {
		reason = TurnReasonCompleted
	}
	event := newEvent(nativeEventID(harnessKind, sessionID, "turn_end:"+turnKey), EventTurnEnd, ts,
		&waystationv2.EventBody{Event: &waystationv2.EventBody_TurnEnd{TurnEnd: &waystationv2.TurnEnd{TurnIndex: turnIndex, Reason: reason, ErrorMessage: errorMessage}}})
	event.TurnId = nativeTurnID(harnessKind, sessionID, turnKey)
	event.Synthetic = true
	return event
}

// NewStepStartEvent builds a step/start event.
func NewStepStartEvent(harnessKind, sessionID, turnKey, stepKey string, turnIndex, stepIndex uint32, ts int64) *waystationv2.ConversationEvent {
	event := newEvent(nativeEventID(harnessKind, sessionID, "step_start:"+stepKey), EventStepStart, ts,
		&waystationv2.EventBody{Event: &waystationv2.EventBody_StepStart{StepStart: &waystationv2.StepStart{TurnIndex: turnIndex, StepIndex: stepIndex}}})
	event.TurnId = nativeTurnID(harnessKind, sessionID, turnKey)
	event.StepId = nativeStepID(harnessKind, sessionID, stepKey)
	event.Synthetic = true
	return event
}

// NewStepEndEvent builds a step/end event.
func NewStepEndEvent(harnessKind, sessionID, turnKey, stepKey string, turnIndex, stepIndex uint32, ts int64) *waystationv2.ConversationEvent {
	event := newEvent(nativeEventID(harnessKind, sessionID, "step_end:"+stepKey), EventStepEnd, ts,
		&waystationv2.EventBody{Event: &waystationv2.EventBody_StepEnd{StepEnd: &waystationv2.StepEnd{TurnIndex: turnIndex, StepIndex: stepIndex}}})
	event.TurnId = nativeTurnID(harnessKind, sessionID, turnKey)
	event.StepId = nativeStepID(harnessKind, sessionID, stepKey)
	event.Synthetic = true
	return event
}

// NewUserMessageEvent builds a user/message event. rpcID is the client message
// id echoed from the command; it may be empty for native messages the user
// sent outside Waystation, in which case the rpc id is derived locally.
func NewUserMessageEvent(harnessKind, sessionID, nativeKey string, content []*waystationv2.ContentBlock, rpcID, timeZone string, ts int64) *waystationv2.ConversationEvent {
	if rpcID == "" {
		rpcID = nativeEventID(harnessKind, sessionID, "user:"+nativeKey)
	}
	event := newEvent(nativeEventID(harnessKind, sessionID, "user:"+nativeKey), EventUserMessage, ts,
		&waystationv2.EventBody{Event: &waystationv2.EventBody_UserMessage{UserMessage: &waystationv2.UserMessage{Content: content, RpcId: rpcID, ClientTimeZone: timeZone}}})
	event.ClientMessageId = rpcID
	event.MessageId = nativeMessageID(harnessKind, sessionID, "user:"+nativeKey)
	event.SourceOrdinal = nativeKey
	return event
}

// NewAssistantDeltaEvent builds one streaming assistant delta.
func NewAssistantDeltaEvent(harnessKind, sessionID, messageKey, attemptID string, blockIndex uint32, chunk *waystationv2.ContentDelta, ordinal string, ts int64) *waystationv2.ConversationEvent {
	event := newEvent(nativeEventID(harnessKind, sessionID, "delta:"+messageKey+":"+ordinal), EventAssistantDelta, ts,
		&waystationv2.EventBody{Event: &waystationv2.EventBody_AssistantDelta{AssistantDelta: &waystationv2.AssistantDelta{BlockIndex: blockIndex, Chunk: chunk}}})
	event.MessageId = nativeMessageID(harnessKind, sessionID, messageKey)
	event.AttemptId = attemptID
	event.Ignorable = true
	event.SourceOrdinal = ordinal
	return event
}

// ProvisionalStreamMessagePrefix starts the message id of an assistant delta
// that was published live before its durable settlement exists. The client fold
// merges the settlement into the provisional message by the turn/step pair, so
// the rest of the id is exactly "<turnId>:<stepId>".
const ProvisionalStreamMessagePrefix = "stream:"

// NewProvisionalAssistantDeltaEvent builds one live-streamed assistant delta
// under the provisional message identity `stream:<turnId>:<stepId>`. turnID and
// stepID must be the ids the durable converter will assign to the step the
// stream belongs to; the later assistant/message settlement then carries the
// same pair and the client adopts the provisional message instead of appending
// a second bubble.
func NewProvisionalAssistantDeltaEvent(harnessKind, sessionID, turnID, stepID, attemptID string, blockIndex uint32, chunk *waystationv2.ContentDelta, ordinal string, ts int64) *waystationv2.ConversationEvent {
	messageID := ProvisionalStreamMessagePrefix + turnID + ":" + stepID
	event := NewAssistantDeltaEvent(harnessKind, sessionID, messageID, attemptID, blockIndex, chunk, ordinal, ts)
	event.MessageId = messageID
	event.TurnId = turnID
	event.StepId = stepID
	return event
}

// NewAssistantMessageEvent builds the settlement of one step's assistant output.
func NewAssistantMessageEvent(harnessKind, sessionID, messageKey, turnKey, stepKey, attemptID string, content []*waystationv2.ContentBlock, usage *waystationv2.TokenUsage, interrupted bool, stopReason string, ordinal string, ts int64) *waystationv2.ConversationEvent {
	return newAssistantMessageEvent(harnessKind, sessionID, messageKey, messageKey, turnKey, stepKey, attemptID, content, usage, interrupted, stopReason, ordinal, ts)
}

// NewAssistantMessagePartEvent builds one split part of an assistant
// settlement. eventKey distinguishes the part's event id while messageKey is
// the logical streamed message identity; part0 therefore keeps the unsplit
// message id so streamed deltas settle in place instead of leaving a dangling
// streaming bubble.
func NewAssistantMessagePartEvent(harnessKind, sessionID, eventKey, messageKey, turnKey, stepKey, attemptID string, content []*waystationv2.ContentBlock, usage *waystationv2.TokenUsage, interrupted bool, stopReason string, ordinal string, ts int64) *waystationv2.ConversationEvent {
	return newAssistantMessageEvent(harnessKind, sessionID, eventKey, messageKey, turnKey, stepKey, attemptID, content, usage, interrupted, stopReason, ordinal, ts)
}

func newAssistantMessageEvent(harnessKind, sessionID, eventKey, messageKey, turnKey, stepKey, attemptID string, content []*waystationv2.ContentBlock, usage *waystationv2.TokenUsage, interrupted bool, stopReason string, ordinal string, ts int64) *waystationv2.ConversationEvent {
	event := newEvent(nativeEventID(harnessKind, sessionID, "assistant:"+eventKey), EventAssistantMessage, ts,
		&waystationv2.EventBody{Event: &waystationv2.EventBody_AssistantMessage{AssistantMessage: &waystationv2.AssistantMessage{Content: content, Usage: usage, Interrupted: interrupted, StopReason: stopReason}}})
	event.TurnId = nativeTurnID(harnessKind, sessionID, turnKey)
	event.StepId = nativeStepID(harnessKind, sessionID, stepKey)
	event.MessageId = nativeMessageID(harnessKind, sessionID, messageKey)
	event.AttemptId = attemptID
	event.SourceOrdinal = ordinal
	return event
}

// NewAssistantAttemptEvent builds a failed/retried attempt marker.
func NewAssistantAttemptEvent(harnessKind, sessionID, messageKey, attemptID, outcome, errorMessage, ordinal string, ts int64) *waystationv2.ConversationEvent {
	event := newEvent(nativeEventID(harnessKind, sessionID, "attempt:"+attemptID), EventAssistantAttempt, ts,
		&waystationv2.EventBody{Event: &waystationv2.EventBody_AssistantAttempt{AssistantAttempt: &waystationv2.AssistantAttempt{Outcome: outcome, ErrorMessage: errorMessage}}})
	event.MessageId = nativeMessageID(harnessKind, sessionID, messageKey)
	event.AttemptId = attemptID
	event.Ignorable = true
	event.SourceOrdinal = ordinal
	return event
}

// NewToolCallEvent builds a tool/call event.
func NewToolCallEvent(harnessKind, sessionID, callID, turnKey, stepKey, name, argumentsJSON, title, ordinal string, ts int64) *waystationv2.ConversationEvent {
	event := newEvent(nativeEventID(harnessKind, sessionID, "tool_call:"+callID), EventToolCall, ts,
		&waystationv2.EventBody{Event: &waystationv2.EventBody_ToolCall{ToolCall: &waystationv2.ToolCall{Name: name, ArgumentsJson: argumentsJSON, Title: title}}})
	event.CallId = callID
	event.TurnId = nativeTurnID(harnessKind, sessionID, turnKey)
	event.StepId = nativeStepID(harnessKind, sessionID, stepKey)
	event.SourceOrdinal = ordinal
	return event
}

// NewToolResultEvent builds a tool/result event paired with its call.
func NewToolResultEvent(harnessKind, sessionID, callID, turnKey, stepKey string, content []*waystationv2.ContentBlock, isError bool, toolErr *waystationv2.ToolError, metaJSON, ordinal string, ts int64) *waystationv2.ConversationEvent {
	event := newEvent(nativeEventID(harnessKind, sessionID, "tool_result:"+callID), EventToolResult, ts,
		&waystationv2.EventBody{Event: &waystationv2.EventBody_ToolResult{ToolResult: &waystationv2.ToolResult{Content: content, IsError: isError, Error: toolErr, MetaJson: metaJSON}}})
	event.CallId = callID
	event.TurnId = nativeTurnID(harnessKind, sessionID, turnKey)
	event.StepId = nativeStepID(harnessKind, sessionID, stepKey)
	event.SourceOrdinal = ordinal
	return event
}

// NewUnknownNativeEvent preserves a native event the adapter does not model.
func NewUnknownNativeEvent(harnessKind, sessionID, nativeKey, nativeType, rawJSON, ordinal string, ts int64) *waystationv2.ConversationEvent {
	event := newEvent(nativeEventID(harnessKind, sessionID, "unknown:"+nativeKey), EventUnknownNative, ts,
		&waystationv2.EventBody{Event: &waystationv2.EventBody_UnknownNative{UnknownNative: &waystationv2.UnknownNative{NativeType: nativeType, RawJson: truncateUTF8(rawJSON, 16*1024)}}})
	event.Ignorable = true
	event.SourceOrdinal = ordinal
	return event
}

// NewNoticeCreatedEvent builds a notice_created event. Revision keeps the
// notice lifecycle monotonic; the event id includes it so each revision is a
// distinct immutable event.
func NewNoticeCreatedEvent(harnessKind, sessionID, noticeID string, revision int64, kind, title, body string, options []*waystationv2.NoticeOption, detailsJSON string, expiresAtMS, ts int64) *waystationv2.ConversationEvent {
	key := fmt.Sprintf("notice:%s:%d", noticeID, revision)
	event := newEvent(nativeEventID(harnessKind, sessionID, "created:"+key), EventNoticeCreated, ts,
		&waystationv2.EventBody{Event: &waystationv2.EventBody_NoticeCreated{NoticeCreated: &waystationv2.NoticeCreated{
			NoticeId: noticeID, Revision: revision, Kind: kind, Title: title, Body: body,
			Options: options, DetailsJson: detailsJSON, ExpiresAtUnixMs: expiresAtMS,
		}}})
	return event
}

// NewNoticeResolvedEvent builds a notice_resolved event.
func NewNoticeResolvedEvent(harnessKind, sessionID, noticeID string, revision int64, optionID, resolution string, ts int64) *waystationv2.ConversationEvent {
	key := fmt.Sprintf("notice_resolved:%s:%d", noticeID, revision)
	event := newEvent(nativeEventID(harnessKind, sessionID, "resolved:"+key), EventNoticeResolved, ts,
		&waystationv2.EventBody{Event: &waystationv2.EventBody_NoticeResolved{NoticeResolved: &waystationv2.NoticeResolved{
			NoticeId: noticeID, Revision: revision, OptionId: optionID, Resolution: resolution,
		}}})
	return event
}

// NewRuntimeStateEvent builds a runtime_state event for one turn.
func NewRuntimeStateEvent(sessionID, turnID, state, reason string, ts int64) *waystationv2.ConversationEvent {
	event := newEvent(nativeEventID("server", sessionID, "runtime:"+turnID+":"+state+":"+stableOrdinal(ts)), EventRuntimeState, ts,
		&waystationv2.EventBody{Event: &waystationv2.EventBody_RuntimeState{RuntimeState: &waystationv2.RuntimeState{State: state, Reason: reason}}})
	event.TurnId = turnID
	event.Ignorable = true
	return event
}

// NewSessionMetaEvent builds a session metadata change event.
func NewSessionMetaEvent(harnessKind, sessionID, nativeKey, title, cwd, model, effort, permission string, archived bool, ts int64) *waystationv2.ConversationEvent {
	event := newEvent(nativeEventID(harnessKind, sessionID, "meta:"+nativeKey), EventSessionMeta, ts,
		&waystationv2.EventBody{Event: &waystationv2.EventBody_SessionMeta{SessionMeta: &waystationv2.SessionMeta{Title: title, Cwd: cwd, Model: model, ReasoningEffort: effort, PermissionMode: permission, Archived: archived}}})
	event.Ignorable = true
	return event
}

// ValidateEvent enforces the v2 event invariants on the connector side. The
// server applies the same rules; failing here surfaces adapter bugs before a
// wire write.
func ValidateEvent(event *waystationv2.ConversationEvent) error {
	if event == nil {
		return fmt.Errorf("event is nil")
	}
	if event.GetEventId() == "" {
		return fmt.Errorf("event_id is required")
	}
	if event.GetTsUnixMs() <= 0 {
		return fmt.Errorf("event %s: ts_unix_ms must be > 0", event.GetEventId())
	}
	if event.GetType() == "" {
		return fmt.Errorf("event %s: type is required", event.GetEventId())
	}
	if event.GetBody() == nil {
		return fmt.Errorf("event %s: body is required", event.GetEventId())
	}
	enc, err := proto.Marshal(event)
	if err == nil && len(enc) > maxEventBytes {
		return fmt.Errorf("event %s: %d bytes exceeds %d", event.GetEventId(), len(enc), maxEventBytes)
	}
	if event.GetSeq() != 0 {
		return fmt.Errorf("event %s: connector must not assign seq", event.GetEventId())
	}
	switch event.GetType() {
	case EventTurnStart, EventTurnEnd, EventStepStart, EventStepEnd:
		if event.GetTurnId() == "" {
			return fmt.Errorf("event %s: turn_id is required", event.GetEventId())
		}
	case EventUserMessage:
		if event.GetBody().GetUserMessage() == nil {
			return fmt.Errorf("event %s: user/message body missing", event.GetEventId())
		}
		if event.GetClientMessageId() == "" && event.GetBody().GetUserMessage().GetRpcId() == "" {
			return fmt.Errorf("event %s: user/message requires client_message_id or rpc_id", event.GetEventId())
		}
		if len(event.GetBody().GetUserMessage().GetContent()) == 0 {
			return fmt.Errorf("event %s: user/message content is empty", event.GetEventId())
		}
	case EventAssistantDelta:
		if event.GetMessageId() == "" {
			return fmt.Errorf("event %s: assistant delta requires message_id", event.GetEventId())
		}
		if event.GetBody().GetAssistantDelta() == nil || event.GetBody().GetAssistantDelta().GetChunk() == nil {
			return fmt.Errorf("event %s: assistant delta chunk missing", event.GetEventId())
		}
	case EventAssistantMessage:
		if event.GetMessageId() == "" {
			return fmt.Errorf("event %s: assistant message requires message_id", event.GetEventId())
		}
		if event.GetBody().GetAssistantMessage() == nil {
			return fmt.Errorf("event %s: assistant message body missing", event.GetEventId())
		}
	case EventToolCall:
		if event.GetCallId() == "" {
			return fmt.Errorf("event %s: tool call requires call_id", event.GetEventId())
		}
		if event.GetBody().GetToolCall() == nil {
			return fmt.Errorf("event %s: tool call body missing", event.GetEventId())
		}
	case EventToolResult:
		if event.GetCallId() == "" {
			return fmt.Errorf("event %s: tool result requires call_id", event.GetEventId())
		}
		if event.GetBody().GetToolResult() == nil {
			return fmt.Errorf("event %s: tool result body missing", event.GetEventId())
		}
	case EventNoticeCreated, EventNoticeResolved, EventRuntimeState, EventSessionMeta, EventQueueState, EventAssistantAttempt:
		// No extra identity requirement beyond the envelope.
	case EventUnknownNative:
		if !event.GetIgnorable() {
			return fmt.Errorf("event %s: unknown native events must be ignorable", event.GetEventId())
		}
	case "":
		return fmt.Errorf("empty event type")
	default:
		if !event.GetIgnorable() {
			return fmt.Errorf("event %s: unknown type %q must be ignorable", event.GetEventId(), event.GetType())
		}
	}
	return nil
}

// SortEventDrafts orders drafts by their source ordinal (stable, numeric when
// adapters use stableOrdinal), then by event id as a deterministic tie break.
func SortEventDrafts(drafts []*EventDraft) {
	sort.SliceStable(drafts, func(i, j int) bool {
		left := strings.TrimSpace(drafts[i].Event.GetSourceOrdinal())
		right := strings.TrimSpace(drafts[j].Event.GetSourceOrdinal())
		if left != right {
			return left < right
		}
		return drafts[i].Event.GetEventId() < drafts[j].Event.GetEventId()
	})
}
