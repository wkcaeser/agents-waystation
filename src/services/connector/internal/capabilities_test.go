package internal

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func harnessCapabilityNames(harness *HarnessDescriptor) map[string]bool {
	capabilities := make(map[string]bool, len(harness.GetCapabilities()))
	for _, name := range harness.GetCapabilities() {
		capabilities[name] = true
	}
	return capabilities
}

func requireCapability(t *testing.T, harness *HarnessDescriptor, name string, want bool) {
	t.Helper()
	if got := harnessCapabilityNames(harness)[name]; got != want {
		t.Fatalf("%s capability %q = %v, want %v (capabilities=%v)", harness.GetKind(), name, got, want, harness.GetCapabilities())
	}
}

func harnessCatalogForTest(t *testing.T, harness *HarnessDescriptor) harnessCatalog {
	t.Helper()
	var catalog harnessCatalog
	if err := json.Unmarshal([]byte(harness.GetCatalogJson()), &catalog); err != nil {
		t.Fatalf("%s catalog JSON = %q: %v", harness.GetKind(), harness.GetCatalogJson(), err)
	}
	return catalog
}

func requireCatalogCapability(t *testing.T, catalog harnessCatalog, name string, want bool) {
	t.Helper()
	if got := catalog.Capabilities[name]; got != want {
		t.Fatalf("catalog capability %q = %v, want %v (capabilities=%v)", name, got, want, catalog.Capabilities)
	}
}

// assertCatalogOnlyConfirmsDescriptor enforces the rule that a
// catalog true entry can only confirm a capability the descriptor declares.
// Explicit false entries are vetoes and may name capabilities the descriptor
// does not advertise (selection).
func assertCatalogOnlyConfirmsDescriptor(t *testing.T, harness *HarnessDescriptor) {
	t.Helper()
	declared := harnessCapabilityNames(harness)
	catalog := harnessCatalogForTest(t, harness)
	for name, enabled := range catalog.Capabilities {
		if enabled && !declared[name] {
			t.Fatalf("%s catalog confirms %q but descriptor does not declare it (capabilities=%v)", harness.GetKind(), name, harness.GetCapabilities())
		}
	}
}

func writeFakeCodex(t *testing.T, script string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake Codex CLI script is Unix-only")
	}
	binDir := t.TempDir()
	path := filepath.Join(binDir, "codex")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return binDir
}

func TestCodexCapabilitiesDesktopHostFollowsHostKind(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	cases := []struct {
		hostKind string
		want     bool
	}{
		{hostKind: "", want: false},
		{hostKind: "server", want: false},
		{hostKind: "desktop", want: true},
	}
	for _, tc := range cases {
		name := tc.hostKind
		if name == "" {
			name = "unset"
		}
		t.Run(name, func(t *testing.T) {
			cfg := Config{CodexHome: t.TempDir(), HostKind: tc.hostKind}
			scanner, err := NewCodexScanner(cfg, State{DeviceID: "dev-1"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			result, err := scanner.Scan(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			harness := harnessByKind(result, "codex")
			if harness == nil {
				t.Fatalf("codex harness missing: %+v", result.Harnesses)
			}
			requireCapability(t, harness, "desktop_host", tc.want)
			// No codex binary: the app-server probe cannot pass, so approve,
			// resume, and catalog must all stay off.
			requireCapability(t, harness, "approve", false)
			requireCapability(t, harness, "resume", false)
			requireCapability(t, harness, "catalog", false)
			requireCapability(t, harness, "attachments", true)
			requireCapability(t, harness, "create", true)
			requireCapability(t, harness, "send", true)
			requireCapability(t, harness, "interrupt", true)
		})
	}
}

func TestCodexCapabilitiesReportApproveResumeAndCatalogAfterProbe(t *testing.T) {
	binDir := writeFakeCodex(t, `#!/bin/sh
if [ "$1" = "--version" ]; then echo "codex-cli 0.167.0"; exit 0; fi
if [ "$1" = "debug" ] && [ "$2" = "models" ]; then echo '{"models":[]}'; exit 0; fi
if [ "$1" = "app-server" ]; then
  IFS= read -r line
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  id=${id:-1}
  printf '{"id":%s,"result":{}}\n' "$id"
  IFS= read -r line
  exit 0
fi
exit 0
`)
	t.Setenv("PATH", binDir)
	cfg := Config{CodexHome: t.TempDir(), HostKind: "server"}
	scanner, err := NewCodexScanner(cfg, State{DeviceID: "dev-1"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	result, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	harness := harnessByKind(result, "codex")
	if harness == nil {
		t.Fatalf("codex harness missing: %+v", result.Harnesses)
	}
	requireCapability(t, harness, "approve", true)
	requireCapability(t, harness, "resume", true)
	requireCapability(t, harness, "catalog", true)
	requireCapability(t, harness, "attachments", true)
	requireCapability(t, harness, "desktop_host", false)
	catalog := harnessCatalogForTest(t, harness)
	requireCatalogCapability(t, catalog, "approve", true)
	requireCatalogCapability(t, catalog, "resume", true)
	requireCatalogCapability(t, catalog, "attachments", true)
	requireCapability(t, harness, "selection", true)
	requireCatalogCapability(t, catalog, "selection", true)
	assertCatalogOnlyConfirmsDescriptor(t, harness)
}

func TestClaudeCapabilitiesFollowControlProbe(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "projects"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := Config{ClaudeHome: home, WorkspaceRoots: []string{home}}
	cases := []struct {
		name            string
		probe           claudeProbe
		want            bool
		wantAttachments bool
	}{
		{name: "probe failed", probe: claudeProbe{Error: "claude CLI is not installed"}, want: false},
		{name: "control available", probe: claudeProbe{Available: true, Version: "2.1.319", Control: true, SupportsSessionID: true}, want: true},
		{
			name: "control and image forwarding available",
			probe: claudeProbe{
				Available: true, Version: "2.1.319", Control: true,
				SupportsSessionID: true, SupportsAttachments: true,
			},
			want: true, wantAttachments: true,
		},
		{
			name: "attachments need control",
			probe: claudeProbe{
				Available: true, Version: "2.1.319", Control: false, SupportsAttachments: true,
			},
			want: false, wantAttachments: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scanner, err := NewClaudeScanner(cfg, State{DeviceID: "dev-1"}, nil, func(context.Context, Config) claudeProbe {
				return tc.probe
			})
			if err != nil {
				t.Fatal(err)
			}
			result, err := scanner.Scan(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			harness := harnessByKind(result, "claude")
			if harness == nil {
				t.Fatalf("claude harness missing: %+v", result.Harnesses)
			}
			for _, capability := range []string{"create", "send", "interrupt", "resume"} {
				requireCapability(t, harness, capability, tc.want)
			}
			requireCapability(t, harness, "selection", tc.want)
			requireCapability(t, harness, "attachments", tc.wantAttachments)
			for _, capability := range []string{"approve", "desktop_host"} {
				requireCapability(t, harness, capability, false)
			}
			requireCapability(t, harness, "catalog", true)
			catalog := harnessCatalogForTest(t, harness)
			for _, capability := range []string{"create", "send", "interrupt", "resume"} {
				requireCatalogCapability(t, catalog, capability, tc.want)
			}
			requireCatalogCapability(t, catalog, "attachments", tc.wantAttachments)
			requireCatalogCapability(t, catalog, "selection", tc.want)
			requireCatalogCapability(t, catalog, "approve", false)
			assertCatalogOnlyConfirmsDescriptor(t, harness)
		})
	}
}

func TestDSHCapabilitiesFollowControlAndSessionIDProbes(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := Config{DSHHome: home, WorkspaceRoots: []string{home}}
	cases := []struct {
		name        string
		probe       dshProbe
		wantControl bool
		wantResume  bool
	}{
		{
			name:        "probe failed",
			probe:       dshProbe{Error: "dsh CLI is not installed"},
			wantControl: false, wantResume: false,
		},
		{
			name:        "session id without full control",
			probe:       dshProbe{Available: true, Version: "0.2.2-rc.1", SupportsSessionID: true},
			wantControl: false, wantResume: false,
		},
		{
			name:        "control available",
			probe:       dshProbe{Available: true, Version: "0.2.2-rc.1", Control: true, SupportsSessionID: true, SupportsApprovalPolicy: true},
			wantControl: true, wantResume: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scanner, err := NewDSHScanner(cfg, State{DeviceID: "dev-1"}, nil, func(context.Context, Config) dshProbe {
				return tc.probe
			})
			if err != nil {
				t.Fatal(err)
			}
			result, err := scanner.Scan(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			harness := harnessByKind(result, "dsh")
			if harness == nil {
				t.Fatalf("dsh harness missing: %+v", result.Harnesses)
			}
			for _, capability := range []string{"create", "send", "interrupt"} {
				requireCapability(t, harness, capability, tc.wantControl)
			}
			requireCapability(t, harness, "resume", tc.wantResume)
			for _, capability := range []string{"approve", "attachments", "desktop_host"} {
				requireCapability(t, harness, capability, false)
			}
			requireCapability(t, harness, "catalog", true)
			catalog := harnessCatalogForTest(t, harness)
			for _, capability := range []string{"create", "send", "interrupt"} {
				requireCatalogCapability(t, catalog, capability, tc.wantControl)
			}
			requireCatalogCapability(t, catalog, "resume", tc.wantResume)
			for _, capability := range []string{"approve", "attachments"} {
				requireCatalogCapability(t, catalog, capability, false)
			}
			assertCatalogOnlyConfirmsDescriptor(t, harness)
		})
	}
}

func TestCapabilitySetCatalogOnlyConfirmsDescriptor(t *testing.T) {
	sets := []capabilitySet{
		{},
		{catalog: true},
		{control: true},
		{control: true, resume: true},
		{approve: true, resume: true, attachments: true},
		{desktopHost: true},
		{catalog: true, control: true, approve: true, attachments: true, desktopHost: true, resume: true},
		{selection: true},
		{catalog: true, control: true, selection: true},
	}
	for _, set := range sets {
		declared := make(map[string]bool)
		for _, name := range set.list() {
			declared[name] = true
		}
		catalog := set.catalogCapabilities()
		for name, enabled := range catalog {
			if enabled && !declared[name] {
				t.Fatalf("capability set %+v confirms %q without declaring it (descriptor=%v)", set, name, set.list())
			}
		}
		if catalog["selection"] != set.selection {
			t.Fatalf("capability set %+v catalog selection=%v", set, catalog["selection"])
		}
	}
}
