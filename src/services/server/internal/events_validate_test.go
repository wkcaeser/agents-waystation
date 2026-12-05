package internal

import (
	"errors"
	"strings"
	"testing"
	"time"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// ---- event builders shared by the v2 tests ----

func ev2Text(value string) *waystationv2.ContentBlock {
	return &waystationv2.ContentBlock{Block: &waystationv2.ContentBlock_Text{Text: &waystationv2.TextBlock{Text: value}}}
}

func ev2Event(eventID, eventType string, ts int64, body *waystationv2.EventBody) *waystationv2.ConversationEvent {
	return &waystationv2.ConversationEvent{
		EventId: eventID, TsUnixMs: ts, Type: eventType, Body: body,
		Surface: &waystationv2.SurfaceOp{Op: &waystationv2.SurfaceOp_Append{Append: &waystationv2.AppendSurface{}}},
	}
}

func ev2TurnStart(eventID, turnID string, turnIndex uint32, ts int64) *waystationv2.ConversationEvent {
	event := ev2Event(eventID, eventTurnStart, ts, &waystationv2.EventBody{Event: &waystationv2.EventBody_TurnStart{TurnStart: &waystationv2.TurnStart{TurnIndex: turnIndex}}})
	event.TurnId = turnID
	return event
}

func ev2TurnEnd(eventID, turnID string, turnIndex uint32, reason string, ts int64) *waystationv2.ConversationEvent {
	event := ev2Event(eventID, eventTurnEnd, ts, &waystationv2.EventBody{Event: &waystationv2.EventBody_TurnEnd{TurnEnd: &waystationv2.TurnEnd{TurnIndex: turnIndex, Reason: reason}}})
	event.TurnId = turnID
	return event
}

func ev2UserMessage(eventID, turnID, rpcID, text string, ts int64) *waystationv2.ConversationEvent {
	event := ev2Event(eventID, eventUserMessage, ts, &waystationv2.EventBody{Event: &waystationv2.EventBody_UserMessage{UserMessage: &waystationv2.UserMessage{
		Content: []*waystationv2.ContentBlock{ev2Text(text)}, RpcId: rpcID,
	}}})
	event.TurnId = turnID
	return event
}

func ev2AssistantMessage(eventID, turnID, messageID, text string, ts int64) *waystationv2.ConversationEvent {
	event := ev2Event(eventID, eventAssistantMessage, ts, &waystationv2.EventBody{Event: &waystationv2.EventBody_AssistantMessage{AssistantMessage: &waystationv2.AssistantMessage{
		Content: []*waystationv2.ContentBlock{ev2Text(text)}, StopReason: "stop",
	}}})
	event.TurnId = turnID
	event.MessageId = messageID
	return event
}

func ev2AssistantDelta(eventID, messageID, text string, ts int64) *waystationv2.ConversationEvent {
	event := ev2Event(eventID, eventAssistantDelta, ts, &waystationv2.EventBody{Event: &waystationv2.EventBody_AssistantDelta{AssistantDelta: &waystationv2.AssistantDelta{
		BlockIndex: 0, Chunk: &waystationv2.ContentDelta{Chunk: &waystationv2.ContentDelta_Text{Text: &waystationv2.TextDelta{Text: text}}},
	}}})
	event.MessageId = messageID
	event.Ignorable = true
	return event
}

func ev2ToolCall(eventID, callID, name string, ts int64) *waystationv2.ConversationEvent {
	event := ev2Event(eventID, eventToolCall, ts, &waystationv2.EventBody{Event: &waystationv2.EventBody_ToolCall{ToolCall: &waystationv2.ToolCall{Name: name, ArgumentsJson: "{}"}}})
	event.CallId = callID
	return event
}

func ev2ToolResult(eventID, callID string, isError bool, ts int64) *waystationv2.ConversationEvent {
	event := ev2Event(eventID, eventToolResult, ts, &waystationv2.EventBody{Event: &waystationv2.EventBody_ToolResult{ToolResult: &waystationv2.ToolResult{
		Content: []*waystationv2.ContentBlock{ev2Text("done")}, IsError: isError,
	}}})
	event.CallId = callID
	return event
}

func ev2RuntimeState(eventID, turnID, state string, ts int64) *waystationv2.ConversationEvent {
	event := ev2Event(eventID, eventRuntimeState, ts, &waystationv2.EventBody{Event: &waystationv2.EventBody_RuntimeState{RuntimeState: &waystationv2.RuntimeState{State: state}}})
	event.TurnId = turnID
	event.Ignorable = true
	return event
}

func ev2UnknownNative(eventID string, ts int64, ignorable bool) *waystationv2.ConversationEvent {
	event := ev2Event(eventID, eventUnknownNative, ts, &waystationv2.EventBody{Event: &waystationv2.EventBody_UnknownNative{UnknownNative: &waystationv2.UnknownNative{NativeType: "x", RawJson: "{}"}}})
	event.Ignorable = ignorable
	return event
}

// ---- validator tests ----

func TestValidateConversationEventAcceptsEveryKnownType(t *testing.T) {
	ts := int64(1_700_000_000_000)
	events := []*waystationv2.ConversationEvent{
		ev2TurnStart("e1", "turn-1", 0, ts),
		ev2TurnEnd("e2", "turn-1", 0, turnReasonCompleted, ts),
		ev2UserMessage("e3", "turn-1", "rpc-1", "hi", ts),
		ev2AssistantDelta("e4", "msg-1", "he", ts),
		ev2AssistantMessage("e5", "turn-1", "msg-1", "hello", ts),
		ev2ToolCall("e6", "call-1", "shell", ts),
		ev2ToolResult("e7", "call-1", false, ts),
		ev2RuntimeState("e8", "turn-1", stateRunning, ts),
		ev2UnknownNative("e9", ts, true),
	}
	for _, event := range events {
		if err := validateConversationEvent(event); err != nil {
			t.Fatalf("valid %s event rejected: %v", event.GetType(), err)
		}
	}
}

func TestValidateConversationEventRejectsInvalid(t *testing.T) {
	ts := int64(1_700_000_000_000)
	cases := []struct {
		name  string
		event *waystationv2.ConversationEvent
		want  error
	}{
		{name: "nil", event: nil, want: ErrEventInvalid},
		{name: "missing event id", event: func() *waystationv2.ConversationEvent {
			event := ev2TurnStart("", "turn-1", 0, ts)
			return event
		}(), want: ErrEventInvalid},
		{name: "zero timestamp", event: ev2TurnStart("e1", "turn-1", 0, 0), want: ErrEventInvalid},
		{name: "negative timestamp", event: ev2TurnStart("e1", "turn-1", 0, -5), want: ErrEventInvalid},
		{name: "missing type", event: ev2Event("e1", "", ts, &waystationv2.EventBody{Event: &waystationv2.EventBody_TurnStart{TurnStart: &waystationv2.TurnStart{}}}), want: ErrEventInvalid},
		{name: "missing body", event: ev2Event("e1", eventTurnStart, ts, nil), want: ErrEventInvalid},
		{name: "connector assigned seq", event: func() *waystationv2.ConversationEvent {
			event := ev2TurnStart("e1", "turn-1", 0, ts)
			event.Seq = 7
			return event
		}(), want: ErrEventInvalid},
		{name: "body type mismatch", event: ev2Event("e1", eventTurnStart, ts, &waystationv2.EventBody{Event: &waystationv2.EventBody_TurnEnd{TurnEnd: &waystationv2.TurnEnd{Reason: "completed"}}}), want: ErrEventInvalid},
		{name: "turn start without turn id", event: ev2TurnStart("e1", "", 0, ts), want: ErrEventInvalid},
		{name: "turn end bad reason", event: ev2TurnEnd("e1", "turn-1", 0, "exploded", ts), want: ErrEventInvalid},
		{name: "user message without ids", event: func() *waystationv2.ConversationEvent {
			event := ev2UserMessage("e1", "turn-1", "", "hi", ts)
			return event
		}(), want: ErrEventInvalid},
		{name: "user message empty content", event: func() *waystationv2.ConversationEvent {
			event := ev2UserMessage("e1", "turn-1", "rpc-1", "hi", ts)
			event.Body = &waystationv2.EventBody{Event: &waystationv2.EventBody_UserMessage{UserMessage: &waystationv2.UserMessage{}}}
			return event
		}(), want: ErrEventInvalid},
		{name: "delta without message id", event: func() *waystationv2.ConversationEvent {
			event := ev2AssistantDelta("e1", "", "he", ts)
			return event
		}(), want: ErrEventInvalid},
		{name: "delta without chunk", event: func() *waystationv2.ConversationEvent {
			event := ev2Event("e1", eventAssistantDelta, ts, &waystationv2.EventBody{Event: &waystationv2.EventBody_AssistantDelta{AssistantDelta: &waystationv2.AssistantDelta{}}})
			event.MessageId = "msg-1"
			return event
		}(), want: ErrEventInvalid},
		{name: "assistant message without message id", event: func() *waystationv2.ConversationEvent {
			event := ev2AssistantMessage("e1", "turn-1", "", "hello", ts)
			return event
		}(), want: ErrEventInvalid},
		{name: "tool call without call id", event: func() *waystationv2.ConversationEvent {
			event := ev2ToolCall("e1", "", "shell", ts)
			return event
		}(), want: ErrEventInvalid},
		{name: "tool result without call id", event: func() *waystationv2.ConversationEvent {
			event := ev2ToolResult("e1", "", false, ts)
			return event
		}(), want: ErrEventInvalid},
		{name: "unknown type not ignorable", event: ev2Event("e1", "future/type", ts, &waystationv2.EventBody{}), want: ErrEventInvalid},
		{name: "unknown native not ignorable", event: ev2UnknownNative("e1", ts, false), want: ErrEventInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateConversationEvent(tc.event)
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestValidateConversationEventAcceptsUnknownIgnorableType(t *testing.T) {
	event := ev2Event("e1", "future/type", 1_700_000_000_000, &waystationv2.EventBody{})
	event.Ignorable = true
	if err := validateConversationEvent(event); err != nil {
		t.Fatalf("ignorable additive event rejected: %v", err)
	}
}

func TestValidateConversationEventRejectsOversizedEvent(t *testing.T) {
	event := ev2UserMessage("e1", "turn-1", "rpc-1", strings.Repeat("x", maxEventBytes+1024), 1_700_000_000_000)
	err := validateConversationEvent(event)
	if !errors.Is(err, ErrEventTooLarge) {
		t.Fatalf("error = %v, want ErrEventTooLarge", err)
	}
}

func TestEventExpiredRuntimeState(t *testing.T) {
	for _, state := range []string{stateRunning, "streaming", stateWaitingApproval, stateWaitingInput} {
		if !eventExpiredRuntimeState(state) {
			t.Fatalf("%q should be expirable", state)
		}
	}
	for _, state := range []string{stateIdle, stateInterrupted, stateError, stateUnknown} {
		if eventExpiredRuntimeState(state) {
			t.Fatalf("%q must not expire", state)
		}
	}
}

func TestRuntimeStateForTurnEnd(t *testing.T) {
	cases := map[string]string{
		turnReasonCompleted:   stateIdle,
		turnReasonAborted:     stateInterrupted,
		turnReasonInterrupted: stateInterrupted,
		turnReasonError:       stateError,
		turnReasonMaxTokens:   stateError,
	}
	for reason, want := range cases {
		if got := runtimeStateForTurnEnd(reason); got != want {
			t.Fatalf("runtimeStateForTurnEnd(%q) = %q, want %q", reason, got, want)
		}
	}
}

func TestAcceptV2ProtocolVersion(t *testing.T) {
	accepted := []string{"", "2", "v2", "v2.0", "2.1", "V2"}
	for _, version := range accepted {
		if !acceptV2ProtocolVersion(version) {
			t.Fatalf("version %q should be accepted", version)
		}
	}
	rejected := []string{"1", "v1", "v1.9", "3", "vv2", "two"}
	for _, version := range rejected {
		if acceptV2ProtocolVersion(version) {
			t.Fatalf("version %q should be rejected", version)
		}
	}
}

// TestEventTimestampsAreAlwaysPositive guards INV-4: nothing with a zero
// timestamp can reach storage through the validator.
func TestEventTimestampsAreAlwaysPositive(t *testing.T) {
	event := ev2TurnStart("e1", "turn-1", 0, 0)
	if err := validateConversationEvent(event); !errors.Is(err, ErrEventInvalid) {
		t.Fatalf("zero ts accepted: %v", err)
	}
	event.TsUnixMs = time.Now().UnixMilli()
	if err := validateConversationEvent(event); err != nil {
		t.Fatalf("positive ts rejected: %v", err)
	}
}
