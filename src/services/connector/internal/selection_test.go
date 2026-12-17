package internal

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
)

func selectionTestRuntime(t *testing.T, catalogJSON string, capabilities []string) *Runtime {
	t.Helper()
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = index.Close() })
	runtime := NewRuntime(Config{CodexHome: t.TempDir(), ClaudeHome: t.TempDir(), DSHHome: t.TempDir()},
		State{DeviceID: "dev-selection"}, index, slog.New(slog.NewTextHandler(io.Discard, nil)))
	harness := &HarnessDescriptor{
		HarnessId: "harness-codex", Kind: "codex", DisplayName: "Codex CLI", Enabled: true,
		Capabilities: capabilities, CatalogJson: catalogJSON, ConfigRevision: "cat-1",
	}
	session := &ParsedSession{
		SessionID: "session-1", NativeSessionID: "native-1", HarnessID: "harness-codex", HarnessKind: "codex",
		Title: "Selection", Cwd: t.TempDir(), SourceState: "available", Model: "model-a", ReasoningEffort: "low",
	}
	runtime.scan = ScanResult{
		Harness: harness, Harnesses: []*HarnessDescriptor{harness},
		ByID: map[string]*ParsedSession{session.SessionID: session}, Sessions: []*ParsedSession{session},
	}
	return runtime
}

const selectionCatalogJSON = `{
  "revision": "cat-1",
  "defaults": {"model": "model-a", "reasoningEffort": "low"},
  "fields": {
    "model": {"type": "select", "label": "Model", "options": [
      {"value": "model-a", "label": "Model A", "reasoningEfforts": ["low", "high"]},
      {"value": "model-b", "label": "Model B", "reasoningEfforts": ["low", "max"]}
    ]},
    "reasoningEffort": {"type": "select", "label": "Reasoning effort", "options": [
      {"value": "low", "label": "Low"}, {"value": "high", "label": "High"}, {"value": "max", "label": "Max"}
    ]},
    "permissionMode": {"type": "select", "label": "Permissions", "options": [
      {"value": "workspace-write", "label": "Workspace write"}
    ]}
  },
  "capabilities": {"selection": true}
}`

func TestSelectionUpdatePersistsAndApplies(t *testing.T) {
	runtime := selectionTestRuntime(t, selectionCatalogJSON, []string{"catalog", "send", "selection"})
	payload, _ := json.Marshal(map[string]any{
		"catalogRevision": "cat-1",
		"selectionJson":   `{"model":"model-b","reasoningEffort":"max","permissionMode":"workspace-write"}`,
	})
	state, raw, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-selection", SessionId: "session-1", Kind: "selection.update", PayloadJson: string(payload),
	})
	if err != nil || state != "succeeded" {
		t.Fatalf("selection = %s %s err=%v", state, raw, err)
	}
	var result map[string]any
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	if result["model"] != "model-b" || result["reasoningEffort"] != "max" {
		t.Fatalf("result = %s", raw)
	}
	session := runtime.scan.ByID["session-1"]
	if session.Model != "model-b" || session.ReasoningEffort != "max" || session.PermissionMode != "workspace-write" {
		t.Fatalf("session selection = %+v", session)
	}
	persisted, err := runtime.index.LoadSessionSelections()
	if err != nil {
		t.Fatal(err)
	}
	if persisted["session-1"].Model != "model-b" {
		t.Fatalf("persisted = %+v", persisted)
	}
	// A rescan that cannot read the native model must keep the override.
	rescanned := &ScanResult{Sessions: []*ParsedSession{{SessionID: "session-1", HarnessKind: "codex"}}}
	runtime.applySelectionOverrides(rescanned)
	if rescanned.Sessions[0].Model != "model-b" {
		t.Fatalf("override not applied: %+v", rescanned.Sessions[0])
	}
}

func TestSelectionUpdateRejectsStaleCatalogAndUnknownModel(t *testing.T) {
	runtime := selectionTestRuntime(t, selectionCatalogJSON, []string{"catalog", "send", "selection"})
	cases := []struct {
		name    string
		payload string
		code    string
	}{
		{name: "stale", payload: `{"catalogRevision":"cat-old","selectionJson":"{\"model\":\"model-b\"}"}`, code: "catalog_revision_conflict"},
		{name: "unknown-model", payload: `{"catalogRevision":"cat-1","selectionJson":"{\"model\":\"missing\"}"}`, code: "invalid_selection"},
		{name: "unknown-effort", payload: `{"catalogRevision":"cat-1","selectionJson":"{\"model\":\"model-b\",\"reasoningEffort\":\"medium\"}"}`, code: "invalid_selection"},
		{name: "empty", payload: `{"catalogRevision":"cat-1","selectionJson":"{}"}`, code: "invalid_selection"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state, _, err := runtime.executeCommand(context.Background(), &Command{
				CommandId: "cmd-" + tc.name, SessionId: "session-1", Kind: "selection.update", PayloadJson: tc.payload,
			})
			if state != "failed" {
				t.Fatalf("state = %s", state)
			}
			if commandFailureCode(err) != tc.code {
				t.Fatalf("code = %q, want %q (err=%v)", commandFailureCode(err), tc.code, err)
			}
		})
	}
}

func TestSelectionUpdateUnavailableWithoutCapability(t *testing.T) {
	runtime := selectionTestRuntime(t, selectionCatalogJSON, []string{"catalog", "send"})
	state, _, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-unsupported", SessionId: "session-1", Kind: "selection.update",
		PayloadJson: `{"catalogRevision":"cat-1","selectionJson":"{\"model\":\"model-b\"}"}`,
	})
	if state != "failed" || !strings.Contains(commandFailureCode(err), "unsupported_capability") {
		t.Fatalf("state=%s code=%s err=%v", state, commandFailureCode(err), err)
	}
}
