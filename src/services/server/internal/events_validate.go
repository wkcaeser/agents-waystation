package internal

import (
	"errors"
	"fmt"

	"google.golang.org/protobuf/proto"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// Conversation Event Protocol v2 constants shared by the ingest validator and
// the WTP v2 handlers. The vocabulary mirrors
// src/packages/protocol/proto/waystation/v2/conversation.proto; the connector
// applies the same rules before putting an event in its outbox, and the server
// re-applies them because a connector bug must not poison the durable log.
const (
	eventSchemaVersion  = "1"
	wireProtocolVersion = "v2"

	// maxEventBytes bounds one stored/served event. The connector splits large
	// deltas or references attachments above this size.
	maxEventBytes = 200 * 1024

	eventTurnStart        = "turn/start"
	eventTurnEnd          = "turn/end"
	eventStepStart        = "step/start"
	eventStepEnd          = "step/end"
	eventUserMessage      = "user/message"
	eventAssistantDelta   = "assistant/delta"
	eventAssistantMessage = "assistant/message"
	eventAssistantAttempt = "assistant/attempt"
	eventToolCall         = "tool/call"
	eventToolResult       = "tool/result"
	eventNoticeCreated    = "notice_created"
	eventNoticeResolved   = "notice_resolved"
	eventRuntimeState     = "runtime_state"
	eventSessionMeta      = "session_meta"
	eventQueueState       = "queue_state"
	eventUnknownNative    = "unknown_native"

	turnReasonCompleted   = "completed"
	turnReasonAborted     = "aborted"
	turnReasonInterrupted = "interrupted"
	turnReasonError       = "error"
	turnReasonMaxTokens   = "max_tokens"
)

var (
	// ErrEventInvalid marks an event that violates the v2 envelope contract
	// (missing id, ts<=0, unknown type, missing identity field, ...).
	ErrEventInvalid = errors.New("event_invalid")
	// ErrEventTooLarge marks an event above the per-event wire/storage limit.
	ErrEventTooLarge = errors.New("event_too_large")
)

// knownEventTypes is the complete v2 vocabulary this server understands. A new
// event type is additive only when it is ignorable, so an old reader can skip
// it instead of silently dropping conversation content.
var knownEventTypes = map[string]struct{}{
	eventTurnStart:        {},
	eventTurnEnd:          {},
	eventStepStart:        {},
	eventStepEnd:          {},
	eventUserMessage:      {},
	eventAssistantDelta:   {},
	eventAssistantMessage: {},
	eventAssistantAttempt: {},
	eventToolCall:         {},
	eventToolResult:       {},
	eventNoticeCreated:    {},
	eventNoticeResolved:   {},
	eventRuntimeState:     {},
	eventSessionMeta:      {},
	eventQueueState:       {},
	eventUnknownNative:    {},
}

// knownTurnEndReasons is the closed set accepted for turn/end.reason.
var knownTurnEndReasons = map[string]struct{}{
	turnReasonCompleted:   {},
	turnReasonAborted:     {},
	turnReasonInterrupted: {},
	turnReasonError:       {},
	turnReasonMaxTokens:   {},
}

// eventTypeKnown reports whether the server models one event type.
func eventTypeKnown(eventType string) bool {
	_, ok := knownEventTypes[eventType]
	return ok
}

func eventInvalid(eventID, format string, args ...any) error {
	detail := fmt.Sprintf(format, args...)
	if eventID == "" {
		return fmt.Errorf("%w: %s", ErrEventInvalid, detail)
	}
	return fmt.Errorf("%w: event %q: %s", ErrEventInvalid, eventID, detail)
}

// validateConversationEvent enforces the v2 envelope invariants that the
// server relies on:
//
//   - event_id is required (it is the idempotency key);
//   - ts_unix_ms > 0 (a missing timestamp must be fixed by the adapter, never
//     stored as 0, so "1970" is structurally impossible for clients);
//   - type is required, body must match the announced type, and an unknown
//     type is only accepted when the event is marked ignorable;
//   - identity fields required by the type: turn/start|end -> turn_id,
//     user/message -> client_message_id or rpc_id, assistant/delta and
//     assistant/message -> message_id, tool/call and tool/result -> call_id;
//   - a connector must not pre-assign seq (the server owns it);
//   - one encoded event must stay under maxEventBytes.
func validateConversationEvent(event *waystationv2.ConversationEvent) error {
	if event == nil {
		return eventInvalid("", "event is nil")
	}
	eventID := event.GetEventId()
	if eventID == "" {
		return eventInvalid("", "event_id is required")
	}
	if event.GetTsUnixMs() <= 0 {
		return eventInvalid(eventID, "ts_unix_ms must be > 0")
	}
	eventType := event.GetType()
	if eventType == "" {
		return eventInvalid(eventID, "type is required")
	}
	if event.GetBody() == nil {
		return eventInvalid(eventID, "body is required")
	}
	if event.GetSeq() != 0 {
		return eventInvalid(eventID, "connector must not assign seq; the server assigns it")
	}
	if !eventBodyMatchesType(eventType, event.GetBody()) {
		return eventInvalid(eventID, "body does not match type %q", eventType)
	}
	if !eventTypeKnown(eventType) && !event.GetIgnorable() {
		return eventInvalid(eventID, "unknown type %q must be marked ignorable", eventType)
	}
	switch eventType {
	case eventTurnStart, eventTurnEnd:
		if event.GetTurnId() == "" {
			return eventInvalid(eventID, "turn_id is required for %s", eventType)
		}
		if eventType == eventTurnEnd {
			reason := event.GetBody().GetTurnEnd().GetReason()
			if _, ok := knownTurnEndReasons[reason]; !ok {
				return eventInvalid(eventID, "turn/end reason %q is not supported", reason)
			}
		}
	case eventStepStart, eventStepEnd:
		if event.GetTurnId() == "" || event.GetStepId() == "" {
			return eventInvalid(eventID, "turn_id and step_id are required for %s", eventType)
		}
	case eventUserMessage:
		userMessage := event.GetBody().GetUserMessage()
		if event.GetClientMessageId() == "" && userMessage.GetRpcId() == "" {
			return eventInvalid(eventID, "user/message requires client_message_id or rpc_id")
		}
		if len(userMessage.GetContent()) == 0 {
			return eventInvalid(eventID, "user/message content is empty")
		}
	case eventAssistantDelta:
		if event.GetMessageId() == "" {
			return eventInvalid(eventID, "assistant/delta requires message_id")
		}
		if event.GetBody().GetAssistantDelta().GetChunk() == nil {
			return eventInvalid(eventID, "assistant/delta chunk is missing")
		}
	case eventAssistantMessage:
		if event.GetMessageId() == "" {
			return eventInvalid(eventID, "assistant/message requires message_id")
		}
	case eventToolCall, eventToolResult:
		if event.GetCallId() == "" {
			return eventInvalid(eventID, "%s requires call_id", eventType)
		}
	case eventUnknownNative:
		if !event.GetIgnorable() {
			return eventInvalid(eventID, "unknown_native events must be ignorable")
		}
	}
	if encoded, err := proto.Marshal(event); err != nil {
		return eventInvalid(eventID, "could not encode event: %v", err)
	} else if len(encoded) > maxEventBytes {
		return fmt.Errorf("%w: event %q is %d bytes (limit %d)", ErrEventTooLarge, eventID, len(encoded), maxEventBytes)
	}
	return nil
}

// eventBodyMatchesType verifies that the typed body slot matches the announced
// type. A mismatch would make clients render one thing while the log says
// another, so it is rejected instead of guessed around.
func eventBodyMatchesType(eventType string, body *waystationv2.EventBody) bool {
	if body == nil {
		return false
	}
	switch eventType {
	case eventTurnStart:
		return body.GetTurnStart() != nil
	case eventTurnEnd:
		return body.GetTurnEnd() != nil
	case eventStepStart:
		return body.GetStepStart() != nil
	case eventStepEnd:
		return body.GetStepEnd() != nil
	case eventUserMessage:
		return body.GetUserMessage() != nil
	case eventAssistantDelta:
		return body.GetAssistantDelta() != nil
	case eventAssistantMessage:
		return body.GetAssistantMessage() != nil
	case eventAssistantAttempt:
		return body.GetAssistantAttempt() != nil
	case eventToolCall:
		return body.GetToolCall() != nil
	case eventToolResult:
		return body.GetToolResult() != nil
	case eventNoticeCreated:
		return body.GetNoticeCreated() != nil
	case eventNoticeResolved:
		return body.GetNoticeResolved() != nil
	case eventRuntimeState:
		return body.GetRuntimeState() != nil
	case eventSessionMeta:
		return body.GetSessionMeta() != nil
	case eventQueueState:
		return body.GetQueueState() != nil
	case eventUnknownNative:
		return body.GetUnknownNative() != nil
	default:
		// Unknown additive types cannot be matched against a known slot; the
		// ignorable rule is enforced by the caller.
		return true
	}
}

// eventExpiredRuntimeState reports whether a persisted runtime state must be
// surfaced as unknown because its owner stopped updating it. Terminal states
// are authoritative forever; only "busy" states expire.
func eventExpiredRuntimeState(state string) bool {
	switch state {
	case stateRunning, "working", "active", "busy", "streaming", "in_progress", "pending", stateWaitingApproval, stateWaitingInput:
		return true
	default:
		return false
	}
}
