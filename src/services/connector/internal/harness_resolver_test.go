package internal

import (
	"reflect"
	"testing"
)

func TestResolveHarnessDriversFoldsACPIntoNativeStore(t *testing.T) {
	const (
		deviceID      = "device-1"
		claudeHarness = "claude-harness"
		acpClaude     = "acp-claude-harness"
		acpGemini     = "acp-gemini-harness"
	)
	nativeSharedID := SessionID(deviceID, claudeHarness, "native-shared")
	scan := ScanResult{
		Harnesses: []*HarnessDescriptor{
			{
				HarnessId: claudeHarness, Kind: "claude", DisplayName: "Claude Code",
				Enabled: true, ConfigRevision: "native-rev",
				Capabilities: []string{"discover", "read", "create", "send", "approve", "catalog", "selection"},
			},
			{
				HarnessId: acpClaude, Kind: "acp", DisplayName: "Claude Code (ACP)",
				RootHint: "acp:claude", Enabled: true, ConfigRevision: "acp-claude-rev",
				Capabilities: []string{"discover", "read", "create", "send", "attachments", "resume", "approve"},
			},
			{
				HarnessId: acpGemini, Kind: "acp", DisplayName: "Gemini (ACP)",
				RootHint: "acp:gemini", Enabled: true, ConfigRevision: "acp-gemini-rev",
				Capabilities: []string{"discover", "read", "create", "send"},
			},
		},
		Sessions: []*ParsedSession{
			{
				SessionID: nativeSharedID, NativeSessionID: "native-shared",
				HarnessID: claudeHarness, HarnessKind: "claude", Path: "/home/test/.claude/native-shared.jsonl",
				Items: []ParsedItem{{ItemID: "file-item", Ordinal: 1}},
			},
			{
				SessionID: "acp-shared", NativeSessionID: "native-shared",
				HarnessID: acpClaude, HarnessKind: "acp",
				Items: []ParsedItem{{ItemID: "acp-shared-item", Ordinal: 1}},
			},
			{
				SessionID: "acp-only", NativeSessionID: "native-only",
				HarnessID: acpClaude, HarnessKind: "acp", Title: "ACP only",
				Items: []ParsedItem{{ItemID: "acp-item", Ordinal: 1}},
			},
			{
				SessionID: "gemini-session", NativeSessionID: "gemini-native",
				HarnessID: acpGemini, HarnessKind: "acp",
			},
		},
		ByID: map[string]*ParsedSession{},
	}
	for _, session := range scan.Sessions {
		scan.ByID[session.SessionID] = session
	}

	resolveHarnessDrivers(&scan, deviceID)

	if len(scan.Harnesses) != 2 {
		t.Fatalf("harnesses after resolve = %d, want native Claude + standalone Gemini ACP", len(scan.Harnesses))
	}
	if scan.Harness == nil || scan.Harness.HarnessId != claudeHarness {
		t.Fatalf("primary harness = %+v, want canonical Claude", scan.Harness)
	}
	var claude, gemini *HarnessDescriptor
	for _, harness := range scan.Harnesses {
		switch harness.HarnessId {
		case claudeHarness:
			claude = harness
		case acpGemini:
			gemini = harness
		case acpClaude:
			t.Fatalf("bound ACP Claude harness %q must not be exposed", harness.HarnessId)
		}
	}
	if claude == nil || gemini == nil {
		t.Fatalf("missing resolved harnesses: claude=%v gemini=%v", claude, gemini)
	}
	wantCaps := []string{"discover", "read", "create", "send", "approve", "catalog", "selection", "attachments", "resume"}
	if !reflect.DeepEqual(claude.Capabilities, wantCaps) {
		t.Fatalf("union capabilities = %v, want %v", claude.Capabilities, wantCaps)
	}
	if claude.ConfigRevision != "native-rev+driver:acp-claude-harness:acp-claude-rev" {
		t.Fatalf("config revision = %q", claude.ConfigRevision)
	}

	if len(scan.Sessions) != 2 {
		t.Fatalf("sessions after resolve = %d, want native shared + standalone Gemini", len(scan.Sessions))
	}
	if got := scan.ByID[nativeSharedID]; got == nil || got.Items[0].ItemID != "file-item" {
		t.Fatalf("native Claude session lost or overwritten: %+v", got)
	}
	if _, stale := scan.ByID["acp-shared"]; stale {
		t.Fatal("ACP duplicate of a native session remained in ByID")
	}
	if _, stale := scan.ByID["acp-only"]; stale {
		t.Fatal("bound ACP session should be dropped in favor of the native file parser")
	}
	if _, synthetic := scan.ByID[SessionID(deviceID, claudeHarness, "native-only")]; synthetic {
		t.Fatal("bound ACP session was synthesized without a native file")
	}
	if got := scan.ByID["gemini-session"]; got == nil || got.HarnessKind != "acp" {
		t.Fatalf("standalone ACP session was modified: %+v", got)
	}
}

func TestResolveHarnessDriversKeepsStandaloneACPWithoutNativeStore(t *testing.T) {
	scan := ScanResult{
		Harnesses: []*HarnessDescriptor{
			{HarnessId: "acp-claude", Kind: "acp", DisplayName: "Claude Code (ACP)", RootHint: "acp:claude", Enabled: true, Capabilities: []string{"discover", "read", "create", "send"}},
		},
		Sessions: []*ParsedSession{
			{SessionID: "acp-session", NativeSessionID: "native-1", HarnessID: "acp-claude", HarnessKind: "acp"},
		},
		ByID: map[string]*ParsedSession{
			"acp-session": {SessionID: "acp-session", NativeSessionID: "native-1", HarnessID: "acp-claude", HarnessKind: "acp"},
		},
	}
	resolveHarnessDrivers(&scan, "device-1")
	if len(scan.Harnesses) != 1 || scan.Harnesses[0].HarnessId != "acp-claude" {
		t.Fatalf("standalone ACP harness changed: %+v", scan.Harnesses)
	}
	if len(scan.Sessions) != 1 || scan.Sessions[0].SessionID != "acp-session" {
		t.Fatalf("standalone ACP session changed: %+v", scan.Sessions)
	}
	if len(scan.Harnesses[0].Capabilities) != 4 {
		t.Fatalf("standalone ACP capabilities mutated: %v", scan.Harnesses[0].Capabilities)
	}
}
