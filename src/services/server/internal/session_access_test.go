package internal

import (
	"testing"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func TestSessionAccessKeepsStatusAndTakeoverDistinct(t *testing.T) {
	const token = "019abcde-1234-7abc-8abc-112233445566"
	for _, tc := range []struct{ token, kind, payload, audit string }{
		{"", "session.access", `{}`, ""},
		{token, "session.takeover", `{"takeoverToken":"` + token + `"}`, auditActionCommandTakeover},
		{"invalid", "", "", ""},
	} {
		cmd := &waystationv2.CommandFrame{Command: &waystationv2.CommandFrame_SessionAccess{
			SessionAccess: &waystationv2.SessionAccess{TakeoverToken: tc.token},
		}}
		kind, payload, err := commandToConnector(cmd)
		if (err != nil) != (tc.kind == "") || kind != tc.kind || string(payload) != tc.payload || auditActionForCommand(kind) != tc.audit {
			t.Fatalf("request for %q = %q, %s, %v", tc.token, kind, payload, err)
		}
	}
}
