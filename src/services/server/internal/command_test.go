package internal

import (
	"encoding/json"
	"testing"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func TestCommandToConnectorSendMessage(t *testing.T) {
	kind, payload, err := commandToConnector(&waystationv2.CommandFrame{
		CommandId: "cmd-1",
		SessionId: "ses-1",
		Command:   &waystationv2.CommandFrame_SendMessage{SendMessage: &waystationv2.SendMessage{Text: "hello", Mode: "steer"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if kind != "session.send" {
		t.Fatalf("kind = %q", kind)
	}
	var decoded map[string]any
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["text"] != "hello" {
		t.Fatalf("payload = %s", payload)
	}
	if decoded["mode"] != "steer" {
		t.Fatalf("mode payload = %s", payload)
	}
}

func TestCommandToConnectorRejectsEmpty(t *testing.T) {
	if _, _, err := commandToConnector(&waystationv2.CommandFrame{}); err == nil {
		t.Fatal("expected unsupported command error")
	}
}

func TestCommandResultFrameCarriesClientMessageID(t *testing.T) {
	frame := commandResultFrame(Command{ID: "cmd-1", State: commandSucceeded, ClientMessageID: "msg-1"})
	if frame.GetClientMessageId() != "msg-1" {
		t.Fatalf("clientMessageId = %q", frame.GetClientMessageId())
	}
}
