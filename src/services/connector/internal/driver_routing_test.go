package internal

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

func TestRewriteACPRunResultUsesCanonicalSessionID(t *testing.T) {
	raw := []byte(`{"sessionId":"acp-session","nativeSessionId":"native-1","status":"completed","runtime":"acp","lastMessage":"hi"}`)
	rewritten := rewriteACPRunResult(raw, "canonical-session", "native-1")
	var result ACPRunResult
	if err := json.Unmarshal(rewritten, &result); err != nil {
		t.Fatal(err)
	}
	if result.SessionID != "canonical-session" || result.NativeSessionID != "native-1" ||
		result.Status != "completed" || result.LastMessage != "hi" {
		t.Fatalf("rewritten result = %+v", result)
	}
}

func TestIsDriverFallbackErrorOnlyAllowsPreDeliveryFailures(t *testing.T) {
	for _, code := range []string{
		"unsupported_capability", "harness_not_found", "agent_not_available",
		"claude_unavailable", "codex_unavailable", "dsh_unavailable", "session_not_found",
	} {
		if !isDriverFallbackError(&commandError{Code: code, Err: errors.New("test")}) {
			t.Fatalf("code %q should allow ACP fallback", code)
		}
	}
	for _, code := range []string{
		"session_busy", "agent_protocol_error", "invalid_payload", "invalid_workspace",
		"session/steer-unavailable", "agent_timeout",
	} {
		if isDriverFallbackError(&commandError{Code: code, Err: errors.New("test")}) {
			t.Fatalf("code %q must not replay through ACP after a possible side effect", code)
		}
	}
	if isDriverFallbackError(errors.New("plain error")) {
		t.Fatal("non-command error must not trigger ACP fallback")
	}
}

func TestCanonicalizeACPSnapshotFoldsBoundAgentOnly(t *testing.T) {
	const deviceID = "device-1"
	const claudeHarnessID = "claude-harness"
	runtime := &Runtime{
		state: State{DeviceID: deviceID},
	}
	runtime.scan.Harnesses = []*HarnessDescriptor{
		{HarnessId: claudeHarnessID, Kind: "claude", Enabled: true},
	}
	claudeACP, err := NewACPAdapter(ACPAgentConfig{Name: "claude", Command: []string{"true"}}, ACPAdapterOptions{DeviceID: deviceID})
	if err != nil {
		t.Fatal(err)
	}
	raw := &ParsedSession{
		SessionID: "acp-wtp-id", NativeSessionID: "native-1",
		HarnessID: "acp-harness", HarnessKind: "acp", Title: "ACP snapshot",
	}
	canonical := runtime.canonicalizeACPSnapshot(claudeACP, raw)
	wantID := SessionID(deviceID, claudeHarnessID, "native-1")
	if canonical.SessionID != wantID || canonical.HarnessID != claudeHarnessID ||
		canonical.HarnessKind != "claude" || canonical.EventDialect != "acp" || canonical.Title != "ACP snapshot" {
		t.Fatalf("canonical ACP snapshot = %+v, want session %q under Claude harness", canonical, wantID)
	}
	if raw.SessionID != "acp-wtp-id" || raw.HarnessKind != "acp" {
		t.Fatalf("raw ACP snapshot was mutated: %+v", raw)
	}

	standalone, err := NewACPAdapter(ACPAgentConfig{Name: "gemini", Command: []string{"true"}}, ACPAdapterOptions{DeviceID: deviceID})
	if err != nil {
		t.Fatal(err)
	}
	unchanged := runtime.canonicalizeACPSnapshot(standalone, raw)
	if unchanged != raw {
		t.Fatalf("standalone ACP snapshot was folded: %+v", unchanged)
	}
}

func TestBoundACPClaudeDriverCreatesAndSendsWithCanonicalSessionID(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	configPath := filepath.Join(t.TempDir(), "acp.json")
	config := map[string]any{
		"agents": []map[string]any{{
			"name": "claude", "displayName": "Claude Code (ACP)",
			"command": []string{executable, "-test.run=^$"},
			"cwd":     root,
			"env": map[string]string{
				"WAYSTATION_ACP_FAKE_SERVER": "1",
				"ACP_FAKE_SCENARIO":          "full",
			},
		}},
	}
	encoded, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	const (
		deviceID        = "dev-bound-claude"
		claudeHarnessID = "claude-harness"
	)
	runtime := NewRuntime(Config{ACPConfig: configPath, WorkspaceRoots: []string{root}, IntervalSec: 1},
		State{DeviceID: deviceID}, nil, logger)
	manager := runtime.acpManagerFor()
	if manager == nil {
		t.Fatal("ACP manager was not loaded")
	}
	t.Cleanup(func() {
		_ = manager.Close()
		runtime.notices.Close()
	})
	runtime.mu.Lock()
	runtime.scan = ScanResult{
		Harnesses: []*HarnessDescriptor{
			{HarnessId: claudeHarnessID, Kind: "claude", DisplayName: "Claude Code", Enabled: true,
				Capabilities: []string{"discover", "read", "tail", "create", "send", "interrupt", "attachments", "resume"}},
		},
		ByID: map[string]*ParsedSession{},
	}
	runtime.scan.Harness = runtime.scan.Harnesses[0]
	runtime.claudeControl = false
	runtime.mu.Unlock()

	createPayload := acpConfigJSON(t, map[string]any{
		"cwd": root, "initialText": "hello through bound ACP", "harnessId": claudeHarnessID,
	})
	state, raw, err := acpRuntimeCommand(t, runtime, "session.create", "", string(createPayload))
	if err != nil || state != "succeeded" {
		t.Fatalf("claude create fallback = %q %s err=%v", state, raw, err)
	}
	var created ACPRunResult
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatal(err)
	}
	wantSessionID := SessionID(deviceID, claudeHarnessID, created.NativeSessionID)
	if created.SessionID != wantSessionID {
		t.Fatalf("bound ACP create sessionId = %q, want canonical %q", created.SessionID, wantSessionID)
	}
	runtime.mu.Lock()
	scanSession := runtime.scan.ByID[wantSessionID]
	runtime.mu.Unlock()
	if scanSession == nil || scanSession.HarnessKind != "claude" || scanSession.HarnessID != claudeHarnessID {
		t.Fatalf("bound ACP session was not merged as canonical Claude session: %+v", scanSession)
	}

	sendPayload := acpConfigJSON(t, map[string]any{"text": "second through bound ACP"})
	state, raw, err = acpRuntimeCommand(t, runtime, "session.send", wantSessionID, string(sendPayload))
	if err != nil || state != "succeeded" {
		t.Fatalf("claude send fallback = %q %s err=%v", state, raw, err)
	}
	var sent ACPRunResult
	if err := json.Unmarshal(raw, &sent); err != nil {
		t.Fatal(err)
	}
	if sent.SessionID != wantSessionID || sent.NativeSessionID != created.NativeSessionID {
		t.Fatalf("bound ACP send result = %+v, want canonical session %q", sent, wantSessionID)
	}
}
