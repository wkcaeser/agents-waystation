package internal

// This file is the executable conformance contract for Harness adapters. It pins the
// promises every Harness adapter must keep before it can ship: a stable entry
// name, an honest capability set, a catalog that can only veto or confirm
// declared capabilities, unknown events degrading to raw items, and cursors
// that never advance past an incomplete record. The tests drive the real
// adapter entry points (scanners, fake probes and the fake ACP server) instead
// of hand-built descriptors, so a new adapter cannot satisfy the contract on
// paper only.

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

const conformanceDeviceID = "dev-harness-conformance"

// conformanceCapabilityNames is the closed capability set. Pseudo
// capabilities such as "experimental" are UI state, not wire values.
var conformanceCapabilityNames = map[string]struct{}{
	"discover": {}, "read": {}, "tail": {}, "create": {}, "send": {},
	"interrupt": {}, "approve": {}, "catalog": {}, "attachments": {},
	"desktop_host": {}, "resume": {}, "selection": {}, "steer": {},
}

// conformanceEntryPatterns pins the entry encoding. Adding an
// entry is a shared-registry change, so it must update this contract.
var conformanceEntryPatterns = map[string]*regexp.Regexp{
	"codex":  regexp.MustCompile(`^codex-cli$`),
	"claude": regexp.MustCompile(`^claude-cli$`),
	"dsh":    regexp.MustCompile(`^dsh-cli$`),
	"acp":    regexp.MustCompile(`^acp-[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`),
}

func scanConformanceCodex(t *testing.T, cfg Config) *HarnessDescriptor {
	t.Helper()
	scanner, err := NewCodexScanner(cfg, State{DeviceID: conformanceDeviceID}, nil)
	if err != nil {
		t.Fatal(err)
	}
	result, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	harness := harnessByKind(result, "codex")
	if harness == nil {
		t.Fatalf("codex descriptor missing: %+v", result.Harnesses)
	}
	return harness
}

// conformanceCodexDescriptor builds the read/control capable Codex entry with
// no codex binary in PATH: app-server probes must fail closed while file-backed
// discovery stays usable.
func conformanceCodexDescriptor(t *testing.T, hostKind string) *HarnessDescriptor {
	t.Helper()
	t.Setenv("PATH", t.TempDir())
	return scanConformanceCodex(t, Config{CodexHome: t.TempDir(), HostKind: hostKind})
}

// conformanceProbedCodexDescriptor installs the existing fake Codex CLI so the
// catalog and approval paths run end to end without a real binary.
func conformanceProbedCodexDescriptor(t *testing.T) *HarnessDescriptor {
	t.Helper()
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
	return scanConformanceCodex(t, Config{CodexHome: t.TempDir(), HostKind: "server"})
}

func conformanceClaudeDescriptor(t *testing.T, probe claudeProbe) *HarnessDescriptor {
	t.Helper()
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "projects"), 0o755); err != nil {
		t.Fatal(err)
	}
	scanner, err := NewClaudeScanner(
		Config{ClaudeHome: home, WorkspaceRoots: []string{home}},
		State{DeviceID: conformanceDeviceID}, nil,
		func(context.Context, Config) claudeProbe { return probe },
	)
	if err != nil {
		t.Fatal(err)
	}
	result, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	harness := harnessByKind(result, "claude")
	if harness == nil {
		t.Fatalf("claude descriptor missing: %+v", result.Harnesses)
	}
	return harness
}

func conformanceDSHDescriptor(t *testing.T, probe dshProbe) *HarnessDescriptor {
	t.Helper()
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	scanner, err := NewDSHScanner(
		Config{DSHHome: home, WorkspaceRoots: []string{home}},
		State{DeviceID: conformanceDeviceID}, nil,
		func(context.Context, Config) dshProbe { return probe },
	)
	if err != nil {
		t.Fatal(err)
	}
	result, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	harness := harnessByKind(result, "dsh")
	if harness == nil {
		t.Fatalf("dsh descriptor missing: %+v", result.Harnesses)
	}
	return harness
}

// conformanceACPDescriptor reuses the fake ACP server from acp_fake_test.go;
// it deliberately does not repeat the large ACP normalization suite.
func conformanceACPDescriptor(t *testing.T, scenario string) *HarnessDescriptor {
	t.Helper()
	adapter, _ := newFakeACPAdapter(t, scenario, ACPAdapterOptions{})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return adapter.Probe(ctx)
}

func conformanceUnavailableACPDescriptor(t *testing.T) *HarnessDescriptor {
	t.Helper()
	t.Setenv("PATH", t.TempDir())
	adapter, err := NewACPAdapter(ACPAgentConfig{
		Name:    "missing",
		Command: []string{"waystation-conformance-missing-acp-agent"},
	}, ACPAdapterOptions{
		DeviceID:          conformanceDeviceID,
		WorkspaceRoots:    []string{t.TempDir()},
		Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
		InitializeTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adapter.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return adapter.Probe(ctx)
}

// assertConformanceDescriptor applies the universal descriptor rules. forbidden
// lists capabilities a specific fixture must never claim (for example approve
// without a permission path).
func assertConformanceDescriptor(t *testing.T, harness *HarnessDescriptor, wantKind string, forbidden ...string) {
	t.Helper()
	if harness == nil {
		t.Fatal("descriptor is nil")
	}
	if harness.GetHarnessId() == "" {
		t.Fatal("harness_id is empty")
	}
	if kind := harness.GetKind(); kind == "" || kind != wantKind {
		t.Fatalf("kind = %q, want %q", kind, wantKind)
	}
	entry := harness.GetEntry()
	if entry == "" {
		t.Fatal("entry is empty")
	}
	if strings.TrimSpace(entry) != entry {
		t.Fatalf("entry %q has surrounding whitespace", entry)
	}
	pattern := conformanceEntryPatterns[wantKind]
	if pattern == nil {
		t.Fatalf("no conformance entry pattern for kind %q", wantKind)
	}
	if !pattern.MatchString(entry) {
		t.Fatalf("%s entry %q does not match %s", wantKind, entry, pattern)
	}
	if harness.GetCatalogJson() == "" {
		t.Fatal("catalog_json is empty; use {} for an unavailable catalog")
	}

	declared := map[string]bool{}
	for _, capability := range harness.GetCapabilities() {
		if _, known := conformanceCapabilityNames[capability]; !known {
			t.Fatalf("%s advertises unknown capability %q", wantKind, capability)
		}
		if declared[capability] {
			t.Fatalf("%s advertises capability %q twice", wantKind, capability)
		}
		declared[capability] = true
	}
	for _, capability := range forbidden {
		if declared[capability] {
			t.Fatalf("%s must not advertise %q (capabilities=%v)", wantKind, capability, harness.GetCapabilities())
		}
	}

	// Catalog true entries may only confirm a descriptor capability; catalog
	// false entries are explicit vetoes.
	assertCatalogOnlyConfirmsDescriptor(t, harness)
	catalog := harnessCatalogForTest(t, harness)
	for name := range catalog.Capabilities {
		if _, known := conformanceCapabilityNames[name]; !known {
			t.Fatalf("%s catalog names unknown capability %q", wantKind, name)
		}
	}

	// selection.update is implemented only for Codex and Claude. A catalog
	// that has a capabilities map must still name selection explicitly so a
	// false value is a real veto.
	if declared["selection"] && wantKind != "codex" && wantKind != "claude" && wantKind != "dsh" {
		t.Fatalf("%s advertises selection without a selection.update implementation", wantKind)
	}
	if len(catalog.Capabilities) > 0 {
		if _, ok := catalog.Capabilities["selection"]; !ok {
			t.Fatalf("%s catalog must explicitly name selection (capabilities=%v)", wantKind, catalog.Capabilities)
		}
	}

	// catalog=true needs a usable revision and at least one field/default.
	if declared["catalog"] {
		if catalog.Revision == "" {
			t.Fatalf("%s advertises catalog but revision is empty", wantKind)
		}
		if len(catalog.Fields) == 0 && len(catalog.Defaults) == 0 {
			t.Fatalf("%s advertises catalog but has no fields or defaults", wantKind)
		}
	}
}

// conformanceDescriptorCase is one adapter fixture plus the capabilities the
// conformance kit expects it to report. wantEmpty is for an unavailable entry
// that is still represented by an honest empty-descriptor row.
type conformanceDescriptorCase struct {
	name      string
	kind      string
	forbidden []string
	build     func(*testing.T) *HarnessDescriptor
	want      map[string]bool
	wantEmpty bool
}

func runConformanceDescriptorCase(t *testing.T, tc conformanceDescriptorCase) {
	t.Helper()
	t.Run(tc.name, func(t *testing.T) {
		descriptor := tc.build(t)
		assertConformanceDescriptor(t, descriptor, tc.kind, tc.forbidden...)
		if tc.wantEmpty && len(descriptor.GetCapabilities()) != 0 {
			t.Fatalf("%s must report no capabilities while unavailable: %v", tc.kind, descriptor.GetCapabilities())
		}
		for capability, want := range tc.want {
			requireCapability(t, descriptor, capability, want)
		}
	})
}

// TestHarnessContractDescriptors covers one supported descriptor per adapter
// family with the universal contract rules.
func TestHarnessContractDescriptors(t *testing.T) {
	cases := []conformanceDescriptorCase{
		{
			name: "codex-cli", kind: "codex",
			forbidden: []string{"desktop_host", "approve", "resume", "catalog"},
			build: func(t *testing.T) *HarnessDescriptor {
				return conformanceCodexDescriptor(t, "server")
			},
			want: map[string]bool{
				"discover": true, "read": true, "tail": true,
				"create": true, "send": true, "interrupt": true,
				"attachments": true, "desktop_host": false, "selection": true,
			},
		},
		{
			name: "claude-cli", kind: "claude",
			forbidden: []string{"approve", "attachments", "desktop_host"},
			build: func(t *testing.T) *HarnessDescriptor {
				return conformanceClaudeDescriptor(t, claudeTestProbe(context.Background(), Config{}))
			},
			want: map[string]bool{
				"discover": true, "read": true, "tail": true,
				"create": true, "send": true, "interrupt": true,
				"catalog": true, "resume": true, "selection": true,
			},
		},
		{
			name: "dsh-cli", kind: "dsh",
			forbidden: []string{"approve", "attachments", "desktop_host"},
			build: func(t *testing.T) *HarnessDescriptor {
				return conformanceDSHDescriptor(t, dshTestProbe(context.Background(), Config{}))
			},
			want: map[string]bool{
				"discover": true, "read": true, "tail": true,
				"create": true, "send": true, "interrupt": true,
				"catalog": true, "resume": true, "selection": false,
			},
		},
		{
			name: "acp-pi", kind: "acp",
			forbidden: []string{"catalog", "attachments", "selection", "desktop_host"},
			build: func(t *testing.T) *HarnessDescriptor {
				return conformanceACPDescriptor(t, "full")
			},
			want: map[string]bool{
				"discover": true, "read": true, "tail": true,
				"create": true, "send": true, "interrupt": true,
				"approve": true, "resume": true,
			},
		},
	}
	for _, tc := range cases {
		runConformanceDescriptorCase(t, tc)
	}
}

// TestConformanceCapabilityConsistency checks the adapter-specific promises:
// host context decides desktop_host, probe state decides control capabilities,
// and unsupported features stay absent instead of being guessed.
func TestConformanceCapabilityConsistency(t *testing.T) {
	claudeReadOnly := claudeProbe{Error: "claude CLI is not installed or not in PATH"}
	dshReadOnly := dshProbe{Error: "dsh CLI is not installed or not in PATH"}
	cases := []conformanceDescriptorCase{
		{
			name: "codex-desktop-host-follows-host-kind", kind: "codex",
			forbidden: []string{"approve", "resume", "catalog"},
			build: func(t *testing.T) *HarnessDescriptor {
				return conformanceCodexDescriptor(t, "desktop")
			},
			want: map[string]bool{"desktop_host": true, "create": true, "send": true},
		},
		{
			name: "codex-probe-enables-approve-resume-catalog", kind: "codex",
			forbidden: []string{"desktop_host"},
			build: func(t *testing.T) *HarnessDescriptor {
				return conformanceProbedCodexDescriptor(t)
			},
			want: map[string]bool{
				"approve": true, "resume": true, "catalog": true,
				"attachments": true, "selection": true,
			},
		},
		{
			name: "claude-probe-failure-stays-read-only", kind: "claude",
			forbidden: []string{"approve", "attachments", "desktop_host"},
			build: func(t *testing.T) *HarnessDescriptor {
				return conformanceClaudeDescriptor(t, claudeReadOnly)
			},
			want: map[string]bool{
				"discover": true, "read": true, "tail": true, "catalog": true,
				"create": false, "send": false, "interrupt": false, "resume": false,
				"approve": false, "attachments": false, "desktop_host": false, "selection": false,
			},
		},
		{
			name: "dsh-probe-failure-stays-read-only", kind: "dsh",
			forbidden: []string{"approve", "attachments", "desktop_host", "selection"},
			build: func(t *testing.T) *HarnessDescriptor {
				return conformanceDSHDescriptor(t, dshReadOnly)
			},
			want: map[string]bool{
				"discover": true, "read": true, "tail": true, "catalog": true,
				"create": false, "send": false, "interrupt": false, "resume": false,
				"approve": false, "attachments": false, "desktop_host": false,
			},
		},
		{
			name: "dsh-session-id-without-control-does-not-claim-resume", kind: "dsh",
			forbidden: []string{"approve", "attachments", "desktop_host"},
			build: func(t *testing.T) *HarnessDescriptor {
				return conformanceDSHDescriptor(t, dshProbe{
					Available: true, Version: "0.2.2-rc.1", SupportsSessionID: true,
				})
			},
			want: map[string]bool{"create": false, "send": false, "interrupt": false, "resume": false},
		},
		{
			name: "acp-agent-vetoes-approve", kind: "acp",
			forbidden: []string{"catalog", "attachments", "selection", "desktop_host"},
			build: func(t *testing.T) *HarnessDescriptor {
				return conformanceACPDescriptor(t, "no_permission")
			},
			want: map[string]bool{"approve": false, "discover": true, "read": true, "resume": true},
		},
		{
			name: "acp-no-load-session-does-not-claim-read", kind: "acp",
			forbidden: []string{"catalog", "attachments", "selection", "desktop_host", "resume"},
			build: func(t *testing.T) *HarnessDescriptor {
				return conformanceACPDescriptor(t, "no_list")
			},
			want: map[string]bool{
				"discover": true, "read": false, "tail": true,
				"create": true, "send": true, "interrupt": true, "approve": true,
			},
		},
		{
			name: "acp-unavailable-agent-reports-no-capabilities", kind: "acp",
			forbidden: []string{
				"discover", "read", "tail", "create", "send", "interrupt",
				"approve", "catalog", "attachments", "desktop_host", "resume", "selection",
			},
			build:     conformanceUnavailableACPDescriptor,
			wantEmpty: true,
		},
	}
	for _, tc := range cases {
		runConformanceDescriptorCase(t, tc)
	}
}

func conformanceRawPayload(t *testing.T, item ParsedItem) map[string]json.RawMessage {
	t.Helper()
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(item.PayloadJSON, &payload); err != nil {
		t.Fatalf("raw item %q payload is not JSON: %v", item.ItemID, err)
	}
	return payload
}

// TestConformanceUnknownEventsBecomeRaw proves that an unknown event from a
// file-backed Harness or from ACP becomes one raw item instead of failing the
// batch or the timeline.
func TestConformanceUnknownEventsBecomeRaw(t *testing.T) {
	t.Run("claude", func(t *testing.T) {
		home, path := copyClaudeFixture(t, "unknown.jsonl")
		session, _, stats, err := parseClaudeSessionFile(conformanceDeviceID, home, path)
		if err != nil {
			t.Fatal(err)
		}
		if stats.Malformed != 1 {
			t.Fatalf("malformed lines = %d, want 1", stats.Malformed)
		}
		var sawUnknownEvent, sawUnknownBlock, sawRecovery bool
		for _, item := range session.Items {
			if item.Kind != "raw" {
				if strings.Contains(string(item.PayloadJSON), "Recovered after a malformed line") {
					sawRecovery = true
				}
				continue
			}
			payload := conformanceRawPayload(t, item)
			if length := len(payload["raw"]); length == 0 || string(payload["raw"]) == "null" {
				t.Fatalf("claude raw item %q has no payload", item.ItemID)
			}
			if string(payload["type"]) == `"mystery"` {
				sawUnknownEvent = true
			}
			if string(payload["blockType"]) == `"mystery_block"` {
				sawUnknownBlock = true
			}
		}
		if !sawUnknownEvent {
			t.Fatalf("unknown envelope event did not become a raw item: %+v", session.Items)
		}
		if !sawUnknownBlock {
			t.Fatalf("unknown content block did not become a raw item: %+v", session.Items)
		}
		if !sawRecovery {
			t.Fatalf("timeline did not recover after the malformed line: %+v", session.Items)
		}
	})

	t.Run("dsh", func(t *testing.T) {
		home := t.TempDir()
		compressDSHJSONL(t, home, "session-11111111-1111-7111-8111-111111111111", dshFixtureLines())
		scanner, _ := newTestDSHScanner(t, home)
		result, err := scanner.Scan(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Sessions) != 1 {
			t.Fatalf("sessions = %d, want 1", len(result.Sessions))
		}
		rawTypes := map[string]bool{}
		for _, item := range result.Sessions[0].Items {
			if item.Kind != "raw" {
				continue
			}
			payload := conformanceRawPayload(t, item)
			if len(payload["raw"]) == 0 {
				t.Fatalf("dsh raw item %q has no payload", item.ItemID)
			}
			var nativeType string
			if err := json.Unmarshal(payload["type"], &nativeType); err != nil {
				t.Fatalf("dsh raw item %q type: %v", item.ItemID, err)
			}
			rawTypes[nativeType] = true
		}
		for _, want := range []string{"mystery/event", "todo/write"} {
			if !rawTypes[want] {
				t.Fatalf("dsh unknown event %q did not become a raw item: %v", want, rawTypes)
			}
		}
	})

	t.Run("acp", func(t *testing.T) {
		adapter, root := newFakeACPAdapter(t, "full", ACPAdapterOptions{})
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		session, err := adapter.CreateSession(ctx, root, "conformance raw")
		if err != nil {
			t.Fatal(err)
		}
		result, err := adapter.Send(ctx, session.NativeSessionID, "conformance unknown event", "cm-conformance-raw")
		if err != nil {
			t.Fatalf("unknown events failed the turn: %v", err)
		}
		if result.Status != "completed" {
			t.Fatalf("send status = %q, want completed", result.Status)
		}
		snapshot := adapter.Session(session.NativeSessionID)
		if snapshot == nil {
			t.Fatal("session snapshot missing")
		}
		rawTypes := map[string]bool{}
		for _, item := range snapshot.Items {
			if item.Kind != "raw" {
				continue
			}
			payload := conformanceRawPayload(t, item)
			var nativeType string
			if err := json.Unmarshal(payload["nativeType"], &nativeType); err != nil {
				t.Fatalf("acp raw item %q nativeType: %v", item.ItemID, err)
			}
			if len(payload["redacted"]) == 0 {
				t.Fatalf("acp raw item %q has no redacted payload", item.ItemID)
			}
			rawTypes[nativeType] = true
		}
		for _, want := range []string{"session_update:future_update", "notification:agent/future_notification"} {
			if !rawTypes[want] {
				t.Fatalf("acp unknown event %q did not become a raw item: %v", want, rawTypes)
			}
		}
	})
}

// TestConformanceIncompleteRecordsDoNotAdvanceOffset covers conformance item 4:
// a half-written JSONL record produces no item and does not move the durable
// cursor; completing it yields the item exactly once.
func TestConformanceIncompleteRecordsDoNotAdvanceOffset(t *testing.T) {
	t.Run("codex", func(t *testing.T) {
		cfg, state, index, path := setupCodexFixture(t)
		defer index.Close()
		scanner, err := NewCodexScanner(cfg, state, index)
		if err != nil {
			t.Fatal(err)
		}
		first, err := scanner.Scan(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		session := singleSession(t, first)
		beforeItems := len(session.Items)
		beforeOffset := fileSize(t, path)

		appendFile(t, path, codexAgentMessageLine(99, "conformance-partial", "Incomplete"))
		second, err := scanner.Scan(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if got := len(second.ByID[session.SessionID].Items); got != beforeItems {
			t.Fatalf("partial line produced items: %d -> %d", beforeItems, got)
		}
		record, ok, err := index.FileOffset(path)
		if err != nil || !ok {
			t.Fatalf("file offset after partial line: ok=%v err=%v", ok, err)
		}
		if record.Offset != beforeOffset {
			t.Fatalf("offset advanced past a partial line: got %d, want %d", record.Offset, beforeOffset)
		}

		appendFile(t, path, "\n")
		third, err := scanner.Scan(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if got := len(third.ByID[session.SessionID].Items); got != beforeItems+1 {
			t.Fatalf("completed line items = %d, want %d", got, beforeItems+1)
		}
		record, _, err = index.FileOffset(path)
		if err != nil {
			t.Fatal(err)
		}
		if record.Offset != fileSize(t, path) {
			t.Fatalf("offset after completing the line = %d, want %d", record.Offset, fileSize(t, path))
		}
	})

	t.Run("claude", func(t *testing.T) {
		home, path := copyClaudeFixture(t, "plain.jsonl")
		scanner, index := newTestClaudeScanner(t, home)
		first, err := scanner.Scan(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		session := singleSession(t, first)
		beforeItems := len(session.Items)
		beforeOffset := fileSize(t, path)

		partial := `{"type":"assistant","uuid":"a-conformance-partial","parentUuid":"a-1","sessionId":"11111111-1111-7111-8111-111111111111","cwd":"/tmp/claude-project","timestamp":"2026-11-08T10:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"Incomplete."}]}}`
		appendFile(t, path, partial)
		second, err := scanner.Scan(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if got := len(second.ByID[session.SessionID].Items); got != beforeItems {
			t.Fatalf("partial line produced items: %d -> %d", beforeItems, got)
		}
		record, ok, err := index.FileOffset(path)
		if err != nil || !ok {
			t.Fatalf("file offset after partial line: ok=%v err=%v", ok, err)
		}
		if record.Offset != beforeOffset {
			t.Fatalf("offset advanced past a partial line: got %d, want %d", record.Offset, beforeOffset)
		}

		appendFile(t, path, "\n")
		third, err := scanner.Scan(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if got := len(third.ByID[session.SessionID].Items); got != beforeItems+1 {
			t.Fatalf("completed line items = %d, want %d", got, beforeItems+1)
		}
	})

	t.Run("codex-truncated-file-rebuilds", func(t *testing.T) {
		cfg, state, index, path := setupCodexFixture(t)
		defer index.Close()
		scanner, err := NewCodexScanner(cfg, state, index)
		if err != nil {
			t.Fatal(err)
		}
		first, err := scanner.Scan(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		session := singleSession(t, first)
		source, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.SplitAfter(string(source), "\n")
		if len(lines) < 3 {
			t.Fatalf("fixture has %d lines, want at least 3", len(lines))
		}
		truncated := strings.Join(lines[:2], "")
		if err := os.WriteFile(path, []byte(truncated), 0o600); err != nil {
			t.Fatal(err)
		}
		second, err := scanner.Scan(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		rebuilt := second.ByID[session.SessionID]
		if rebuilt == nil {
			t.Fatalf("session missing after truncate: %+v", second.ByID)
		}
		if len(rebuilt.Items) >= len(session.Items) {
			t.Fatalf("truncated file reused stale items: %d >= %d", len(rebuilt.Items), len(session.Items))
		}
		record, _, err := index.FileOffset(path)
		if err != nil {
			t.Fatal(err)
		}
		if record.Offset != int64(len(truncated)) {
			t.Fatalf("offset after truncate = %d, want %d", record.Offset, len(truncated))
		}
	})
}

// TestConformanceEmptyOrUnavailableHarness allows either a valid descriptor or
// an explicit absence, but never a panic, when a root is empty or a Harness is
// not installed.
func TestConformanceEmptyOrUnavailableHarness(t *testing.T) {
	t.Run("codex-empty-home-remains-discoverable", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		scanner, err := NewCodexScanner(Config{CodexHome: t.TempDir()}, State{DeviceID: conformanceDeviceID}, nil)
		if err != nil {
			t.Fatal(err)
		}
		result, err := scanner.Scan(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Harnesses) != 1 || len(result.Sessions) != 0 {
			t.Fatalf("empty Codex home: harnesses=%d sessions=%d", len(result.Harnesses), len(result.Sessions))
		}
		assertConformanceDescriptor(t, result.Harnesses[0], "codex", "desktop_host", "approve", "resume", "catalog")
		requireCapability(t, result.Harnesses[0], "discover", true)
	})

	t.Run("claude-empty-root-remains-discoverable", func(t *testing.T) {
		descriptor := conformanceClaudeDescriptor(t, claudeTestProbe(context.Background(), Config{}))
		assertConformanceDescriptor(t, descriptor, "claude", "approve", "attachments", "desktop_host")
		requireCapability(t, descriptor, "discover", true)
	})

	t.Run("claude-missing-root-stays-absent", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), "missing")
		scanner, err := NewClaudeScanner(
			Config{ClaudeHome: home}, State{DeviceID: conformanceDeviceID}, nil,
			func(context.Context, Config) claudeProbe {
				return claudeProbe{Error: "claude CLI is not installed or not in PATH"}
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		result, err := scanner.Scan(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Harnesses) != 0 || len(result.Sessions) != 0 {
			t.Fatalf("missing Claude root should be absent: %+v", result)
		}
	})

	t.Run("dsh-empty-root-remains-discoverable", func(t *testing.T) {
		descriptor := conformanceDSHDescriptor(t, dshTestProbe(context.Background(), Config{}))
		assertConformanceDescriptor(t, descriptor, "dsh", "approve", "attachments", "desktop_host")
		requireCapability(t, descriptor, "discover", true)
	})

	t.Run("dsh-missing-root-stays-absent", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), "missing")
		scanner, err := NewDSHScanner(
			Config{DSHHome: home}, State{DeviceID: conformanceDeviceID}, nil,
			func(context.Context, Config) dshProbe {
				return dshProbe{Error: "dsh CLI is not installed or not in PATH"}
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		result, err := scanner.Scan(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Harnesses) != 0 || len(result.Sessions) != 0 {
			t.Fatalf("missing DSH root should be absent: %+v", result)
		}
	})

	t.Run("acp-unconfigured-stays-absent", func(t *testing.T) {
		manager, err := LoadACPManager(Config{}, ACPAdapterOptions{DeviceID: conformanceDeviceID})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = manager.Close() })
		result, err := manager.Scan(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Harnesses) != 0 || len(result.Sessions) != 0 {
			t.Fatalf("unconfigured ACP should be absent: %+v", result)
		}
	})
}
