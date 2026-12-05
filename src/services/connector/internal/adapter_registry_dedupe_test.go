package internal

import "testing"

// TestDedupeACPClaudeSessions hides the Claude-file projection of a native
// session owned by an ACP adapter while keeping unrelated Claude sessions.
func TestDedupeACPClaudeSessions(t *testing.T) {
	scan := ScanResult{
		Sessions: []*ParsedSession{
			{SessionID: "acp-1", NativeSessionID: "native-shared", HarnessKind: "acp"},
			{SessionID: "claude-1", NativeSessionID: "native-shared", HarnessKind: "claude", Items: []ParsedItem{{ItemID: "file-item", Ordinal: 1}}},
			{SessionID: "claude-2", NativeSessionID: "native-other", HarnessKind: "claude"},
		},
		ByID: map[string]*ParsedSession{
			"acp-1":    {SessionID: "acp-1", NativeSessionID: "native-shared", HarnessKind: "acp"},
			"claude-1": {SessionID: "claude-1", NativeSessionID: "native-shared", HarnessKind: "claude", Items: []ParsedItem{{ItemID: "file-item", Ordinal: 1}}},
			"claude-2": {SessionID: "claude-2", NativeSessionID: "native-other", HarnessKind: "claude"},
		},
	}
	dedupeACPClaudeSessions(&scan)
	if len(scan.Sessions) != 2 {
		t.Fatalf("sessions after dedupe = %d, want 2", len(scan.Sessions))
	}
	if _, exists := scan.ByID["claude-1"]; exists {
		t.Fatal("duplicate Claude projection is still in ByID")
	}
	if _, exists := scan.ByID["claude-2"]; !exists {
		t.Fatal("unrelated Claude session was removed")
	}
	acp := scan.ByID["acp-1"]
	if acp.EventDialect != "claude" || len(acp.Items) != 1 || acp.Items[0].ItemID != "file-item" {
		t.Fatalf("ACP projection not bound to Claude history: dialect=%q items=%+v", acp.EventDialect, acp.Items)
	}
}
