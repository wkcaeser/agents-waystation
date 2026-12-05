package internal

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/proto"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func writeCodexFixture(t *testing.T, home string) string {
	t.Helper()
	dir := filepath.Join(home, "sessions", "2026", "11", "08")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "rollout-2026-11-08T10-00-00-aaaaaaaa-aaaa-7aaa-8aaa-aaaaaaaaaaaa.jsonl")
	body := `{"timestamp":"2026-11-08T10:00:00Z","ordinal":1,"type":"session_meta","payload":{"session_id":"aaaaaaaa-aaaa-7aaa-8aaa-aaaaaaaaaaaa","timestamp":"2026-11-08T10:00:00Z","cwd":"/tmp/codex-project"}}
{"timestamp":"2026-11-08T10:00:01Z","ordinal":2,"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","id":"codex-msg-1","content":[{"type":"text","text":"hello codex"}]}}}
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestMultiHarnessScanReportsCodexClaudeAndDSH(t *testing.T) {
	// Keep the Codex CLI probe out of this test; the scanner must still report
	// and read the file-backed session without the binary.
	t.Setenv("PATH", t.TempDir())
	codexHome := t.TempDir()
	claudeHome, _ := copyClaudeFixture(t, "plain.jsonl")
	dshHome := t.TempDir()
	compressDSHJSONL(t, dshHome, "session-11111111-1111-7111-8111-111111111111", dshFixtureLines())
	writeCodexFixture(t, codexHome)
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := NewRuntime(Config{
		CodexHome: codexHome, ClaudeHome: claudeHome, DSHHome: dshHome,
		WorkspaceRoots: []string{codexHome, claudeHome, dshHome},
	}, State{DeviceID: "dev-1"}, index, slog.New(slog.NewTextHandler(io.Discard, nil)))
	runtime.claudeProbeFn = claudeTestProbe
	runtime.dshProbeFn = dshTestProbe

	scan, err := runtime.scanAll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.Harnesses) != 3 {
		t.Fatalf("harnesses = %+v", scan.Harnesses)
	}
	wantEntries := map[string]string{"codex": "codex-cli", "claude": "claude-cli", "dsh": "dsh-cli"}
	kinds := map[string]bool{}
	for _, harness := range scan.Harnesses {
		kinds[harness.GetKind()] = true
		if want := wantEntries[harness.GetKind()]; harness.GetEntry() != want {
			t.Fatalf("harness %q entry = %q, want %q", harness.GetKind(), harness.GetEntry(), want)
		}
	}
	if !kinds["codex"] || !kinds["claude"] || !kinds["dsh"] {
		t.Fatalf("harness kinds = %v", kinds)
	}
	codexHarness := harnessByKind(scan, "codex")
	claudeHarness := harnessByKind(scan, "claude")
	dshHarness := harnessByKind(scan, "dsh")
	if codexHarness == nil || claudeHarness == nil || dshHarness == nil {
		t.Fatalf("harness lookup failed: %+v", scan.Harnesses)
	}
	// Codex keeps its CLI read/control and image attachment capabilities, but
	// this Connector has no app-server probe and no desktop host kind.
	for _, capability := range []string{"create", "send", "interrupt", "attachments"} {
		requireCapability(t, codexHarness, capability, true)
	}
	for _, capability := range []string{"approve", "resume", "catalog", "desktop_host"} {
		requireCapability(t, codexHarness, capability, false)
	}
	// Claude/DSH control is probe-gated; both probes pass in this fixture.
	for _, harness := range []*HarnessDescriptor{claudeHarness, dshHarness} {
		for _, capability := range []string{"create", "send", "interrupt", "resume", "catalog"} {
			requireCapability(t, harness, capability, true)
		}
		for _, capability := range []string{"approve", "attachments", "desktop_host"} {
			requireCapability(t, harness, capability, false)
		}
		assertCatalogOnlyConfirmsDescriptor(t, harness)
	}
	if len(scan.Sessions) != 3 || len(scan.ByID) != 3 {
		t.Fatalf("sessions = %d byID=%d", len(scan.Sessions), len(scan.ByID))
	}
	sessionKinds := map[string]bool{}
	for _, session := range scan.Sessions {
		sessionKinds[session.HarnessKind] = true
	}
	if !sessionKinds["codex"] || !sessionKinds["claude"] || !sessionKinds["dsh"] {
		t.Fatalf("session kinds = %v", sessionKinds)
	}
	if !runtime.claudeControlAvailable() {
		t.Fatal("Claude control was not enabled from the probe")
	}

	runtime.mu.Lock()
	runtime.scan = scan
	runtime.mu.Unlock()
	runtime.sendMetadata(context.Background(), nil)
	records, err := index.PendingOutbox(20)
	if err != nil {
		t.Fatal(err)
	}
	var harnessCount, sessionCount int
	for _, record := range records {
		var frame waystationv2.ConnectorFrame
		if err := proto.Unmarshal(record.Payload, &frame); err != nil {
			t.Fatal(err)
		}
		if snapshot := frame.GetHarnesses(); snapshot != nil {
			harnessCount = len(snapshot.GetHarnesses())
		}
		if snapshot := frame.GetSessions(); snapshot != nil {
			sessionCount = len(snapshot.GetSessions())
		}
	}
	if harnessCount != 3 || sessionCount != 3 {
		t.Fatalf("metadata frames = harnesses %d sessions %d", harnessCount, sessionCount)
	}
}
