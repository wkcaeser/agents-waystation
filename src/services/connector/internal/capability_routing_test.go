package internal

import (
	"encoding/json"
	"testing"
)

func TestMergedACPDriverDoesNotEnableNativeClaudeCapabilities(t *testing.T) {
	native := &HarnessDescriptor{
		HarnessId: "claude-harness", Kind: "claude", DisplayName: "Claude Code", Enabled: true,
		Capabilities: []string{"discover", "read", "create", "send"},
	}
	driver := &HarnessDescriptor{
		HarnessId: "acp-claude-harness", Kind: "acp", RootHint: "acp:claude", Enabled: true,
		Capabilities: []string{"discover", "attachments", "approve"},
	}
	scan := ScanResult{
		Harnesses: []*HarnessDescriptor{native, driver},
		ByID:      map[string]*ParsedSession{},
	}
	resolveHarnessDrivers(&scan, "dev-1")
	if !harnessHasCapability(native, "attachments") || !harnessHasCapability(native, "approve") {
		t.Fatalf("merged descriptor missing ACP capabilities: %v", native.Capabilities)
	}
	if native.nativeHasCapability("attachments") || native.nativeHasCapability("approve") {
		t.Fatalf("native capability snapshot polluted by ACP merge: %v", native.NativeCapabilities)
	}
	runtime := &Runtime{scan: scan, claudeProbeObserved: true}
	if runtime.claudeAttachmentsAvailable() {
		t.Fatal("native Claude attachment path enabled by merged ACP capability")
	}
	if runtime.claudeApprovalAvailable() {
		t.Fatal("native Claude approval path enabled by merged ACP capability")
	}
	// Before a real probe ran, a fabricated descriptor is still honored through
	// the native capability list (no ACP merge involved).
	direct := &HarnessDescriptor{HarnessId: "claude-direct", Kind: "claude", Capabilities: []string{"attachments", "approve"}}
	directRuntime := &Runtime{scan: ScanResult{Harnesses: []*HarnessDescriptor{direct}}}
	if !directRuntime.claudeAttachmentsAvailable() {
		t.Fatal("fixture native Claude attachments capability rejected")
	}
	if !directRuntime.claudeApprovalAvailable() {
		t.Fatal("fixture native Claude approval capability rejected")
	}
	// A real probe result is authoritative even when a merged descriptor claims
	// approve from another driver.
	probed := &Runtime{scan: scan, claudeProbeObserved: true, claudeSupportsApproval: false}
	if probed.claudeApprovalAvailable() {
		t.Fatal("observed probe false overridden by merged descriptor approve")
	}
}

func TestDSHBridgeCatalogAdvertisesInterruptOnlyWhenBridgeCanInterrupt(t *testing.T) {
	probe := dshProbe{Available: true, Control: true, SupportsSessionID: true}
	interruptible, _ := buildDSHCatalog(Config{WorkspaceRoots: []string{t.TempDir()}}, probe,
		dshBridgeCapabilities{Configured: true, Available: true, Send: true, Interrupt: true})
	var bridged harnessCatalog
	if err := json.Unmarshal([]byte(interruptible), &bridged); err != nil {
		t.Fatal(err)
	}
	if !bridged.Capabilities["interrupt"] {
		t.Fatal("DSH bridge catalog did not advertise interrupt")
	}
	if !bridged.Capabilities["create"] || !bridged.Capabilities["send"] {
		t.Fatalf("DSH bridge catalog lost create/send: %+v", bridged.Capabilities)
	}
	if bridged.Capabilities["steer"] {
		t.Fatal("DSH bridge catalog advertised steer while the bridge owns prompts")
	}
	nonInterruptible, _ := buildDSHCatalog(Config{WorkspaceRoots: []string{t.TempDir()}}, probe,
		dshBridgeCapabilities{Configured: true, Available: true, Send: true})
	var blocked harnessCatalog
	if err := json.Unmarshal([]byte(nonInterruptible), &blocked); err != nil {
		t.Fatal(err)
	}
	if blocked.Capabilities["interrupt"] {
		t.Fatal("DSH bridge catalog advertised interrupt when the bridge cannot interrupt")
	}
	if !blocked.Capabilities["create"] || !blocked.Capabilities["send"] {
		t.Fatalf("DSH bridge catalog lost create/send: %+v", blocked.Capabilities)
	}
	headless, _ := buildDSHCatalog(Config{WorkspaceRoots: []string{t.TempDir()}}, probe)
	var plain harnessCatalog
	if err := json.Unmarshal([]byte(headless), &plain); err != nil {
		t.Fatal(err)
	}
	if !plain.Capabilities["interrupt"] {
		t.Fatal("headless DSH catalog lost interrupt")
	}
	if !containsString(capabilitySet{control: true}.list(), "interrupt") {
		t.Fatal("control capability set lost interrupt")
	}
	if containsString((capabilitySet{control: true, interruptDisabled: true}).list(), "interrupt") {
		t.Fatal("interruptDisabled capability set still advertised interrupt")
	}
}

func TestACPFallbackHelpersRespectDriverAndSelection(t *testing.T) {
	native := &HarnessDescriptor{Kind: "codex", Capabilities: []string{"create", "send", "selection"}}
	adapter := &ACPAdapter{}
	unavailable := &commandError{Code: "codex_unavailable", Err: errTestFallback}
	withSelection := sessionCreatePayload{Cwd: "/tmp", InitialText: "hi", Model: "gpt-5"}
	if shouldFallbackCreateToACP(native, withSelection, unavailable, adapter) {
		t.Fatal("create fallback dropped a native selection request")
	}
	if !shouldFallbackCreateToACP(native, sessionCreatePayload{Cwd: "/tmp", InitialText: "hi"}, unavailable, adapter) {
		t.Fatal("create fallback was not attempted for a no-selection Codex create")
	}
	if shouldFallbackCreateToACP(native, sessionCreatePayload{Cwd: "/tmp"}, unavailable, nil) {
		t.Fatal("create fallback attempted without a bound ACP adapter")
	}
	if shouldFallbackCreateToACP(native, sessionCreatePayload{Cwd: "/tmp"}, &commandError{Code: "session_busy", Err: errTestFallback}, adapter) {
		t.Fatal("create fallback attempted after a side-effecting error")
	}
	if !shouldFallbackSendToACP(adapter, unavailable) {
		t.Fatal("send fallback not attempted for pre-side-effect codex_unavailable")
	}
	if shouldFallbackSendToACP(adapter, &commandError{Code: "session_busy", Err: errTestFallback}) {
		t.Fatal("send fallback attempted for session_busy")
	}
	if shouldFallbackSendToACP(nil, unavailable) {
		t.Fatal("send fallback attempted without adapter")
	}
}

var errTestFallback = &fallbackTestError{}

type fallbackTestError struct{}

func (*fallbackTestError) Error() string { return "unavailable" }
