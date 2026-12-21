package internal

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRuntimeMaintainsStatusFileAtomically(t *testing.T) {
	stateDir := t.TempDir()
	index, err := OpenIndex(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	cfg := Config{
		StateDir: stateDir, ServerURL: "http://example.test", HostKind: "server",
		CodexHome: t.TempDir(), ClaudeHome: t.TempDir(), DSHHome: t.TempDir(),
		WorkspaceRoots: []string{t.TempDir()},
	}
	runtime := NewRuntime(cfg, State{DeviceID: "dev-status"}, index, faultLogger())
	defer runtime.Close()
	if err := index.EnqueueOutbox(OutboxRecord{ID: "out-status", Kind: "event_batch", SessionID: "s", Payload: []byte("x"), CreatedAtMS: nowMS() - 1000}); err != nil {
		t.Fatal(err)
	}
	runtime.statusSetRunning(true)
	runtime.statusConnected()
	runtime.statusScanCompleted()
	runtime.statusSetWatchers(map[string]string{"codex": "active", "dsh": "active"})
	runtime.refreshOutboxStatus()

	statusPath := filepath.Join(stateDir, "status.json")
	info, err := os.Stat(statusPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("status.json mode = %04o, want 0600", info.Mode().Perm())
	}
	status, ok := readStatusFile(stateDir)
	if !ok {
		t.Fatal("status.json unreadable")
	}
	if status.Running == nil || !*status.Running {
		t.Fatalf("running = %v", status.Running)
	}
	if status.LastConnectedAt == "" || status.LastScanAt == "" || status.OutboxOldestAt == "" {
		t.Fatalf("timestamps missing: %+v", status)
	}
	if status.OutboxPending == nil || *status.OutboxPending != 1 {
		t.Fatalf("outboxPending = %v", status.OutboxPending)
	}
	if status.Watchers["codex"] != "active" || status.Watchers["dsh"] != "active" {
		t.Fatalf("watchers = %v", status.Watchers)
	}
	if status.DeviceID != "dev-status" || status.ServerURL != "http://example.test" {
		t.Fatalf("identity = %+v", status)
	}
	if entries, _ := filepath.Glob(filepath.Join(stateDir, ".status-*.tmp")); len(entries) != 0 {
		t.Fatalf("temporary status files left behind: %v", entries)
	}
	runtime.statusSetRunning(false)
	status, _ = readStatusFile(stateDir)
	if status.Running == nil || *status.Running {
		t.Fatalf("running after stop = %v", status.Running)
	}
	// The file stays valid JSON after atomic replacement.
	data, err := os.ReadFile(statusPath)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("status.json invalid: %v", err)
	}
}

func TestDoctorConfigurationChecks(t *testing.T) {
	if check := doctorDSHWebCheck(Config{}); check.Status != doctorPass {
		t.Fatalf("empty DSH Web config = %+v", check)
	}
	if check := doctorDSHWebCheck(Config{DSHWebURL: "http://example.com"}); check.Status != doctorFail || check.Code != "dsh_web_invalid_url" {
		t.Fatalf("non-loopback DSH Web URL = %+v", check)
	}
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "web.log"), []byte("token=x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if check := doctorDSHWebCheck(Config{DSHWebURL: "http://127.0.0.1:3080", DSHHome: home}); check.Status != doctorPass {
		t.Fatalf("valid DSH Web config = %+v", check)
	}
	if check := doctorDSHWebCheck(Config{DSHWebURL: "http://127.0.0.1:3080", DSHHome: t.TempDir()}); check.Status != doctorWarn || check.Code != "dsh_web_token_log_missing" {
		t.Fatalf("missing token log = %+v", check)
	}

	if check := doctorDSHBridgeCheck(Config{}); check.Status != doctorPass || check.Code != "disabled" {
		t.Fatalf("disabled bridge = %+v", check)
	}
	if check := doctorDSHBridgeCheck(Config{DSHBridgeURL: "ws://127.0.0.1:1", DSHBridgeRendezvous: "/tmp/r"}); check.Status != doctorFail {
		t.Fatalf("invalid bridge config = %+v", check)
	}

	if check := doctorACPCheck(Config{}); check.Status != doctorPass {
		t.Fatalf("empty ACP config = %+v", check)
	}
	if check := doctorACPCheck(Config{ACPConfig: filepath.Join(t.TempDir(), "missing.json")}); check.Status != doctorFail {
		t.Fatalf("missing ACP config = %+v", check)
	}

	dshHome := t.TempDir()
	dir := filepath.Join(dshHome, "sessions", "project", "session-future")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "session.v5.jsonl.zstd"), []byte("future"), 0o600); err != nil {
		t.Fatal(err)
	}
	if check := doctorDSHVersionCheck(Config{DSHHome: dshHome}); check.Status != doctorWarn || check.Code != "dsh_unsupported_version" {
		t.Fatalf("unsupported DSH version check = %+v", check)
	}

	stateDir := t.TempDir()
	if check := doctorWatcherCheck(stateDir); check.Status != doctorWarn || check.Code != "watcher_status_missing" {
		t.Fatalf("watcher missing status = %+v", check)
	}
	if err := writeStatusFileAtomically(stateDir, `{"watchers":{"codex":"active"}}`); err != nil {
		t.Fatal(err)
	}
	if check := doctorWatcherCheck(stateDir); check.Status != doctorPass {
		t.Fatalf("watcher active = %+v", check)
	}
	if err := writeStatusFileAtomically(stateDir, `{"watchers":{"codex":"active","dsh":"unavailable: no permission"}}`); err != nil {
		t.Fatal(err)
	}
	if check := doctorWatcherCheck(stateDir); check.Status != doctorWarn || check.Code != "watcher_unavailable" || !strings.Contains(check.Message, "dsh") {
		t.Fatalf("watcher unavailable = %+v", check)
	}

	outboxDir := t.TempDir()
	index, err := OpenIndex(outboxDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := index.EnqueueOutbox(OutboxRecord{ID: "stale-outbox", Kind: "event_batch", SessionID: "s", Payload: []byte("x"), CreatedAtMS: nowMS() - int64((time.Hour).Milliseconds())}); err != nil {
		t.Fatal(err)
	}
	_ = index.Close()
	if check := doctorOutboxAgeCheck(outboxDir); check.Status != doctorWarn || check.Code != "outbox_stale" {
		t.Fatalf("stale outbox check = %+v", check)
	}
}

func TestStatusDataCarriesRuntimeStatusFields(t *testing.T) {
	stateDir := t.TempDir()
	writeTestState(t, stateDir, State{DeviceID: "dev-1", ServerURL: "http://example.test", Token: "token", HostKind: "server"})
	createTestIndex(t, stateDir)
	status := statusFile{
		LastConnectedAt: "2026-01-01T00:00:00Z",
		LastScanAt:      "2026-01-01T00:01:00Z",
		OutboxOldestAt:  "2026-01-01T00:02:00Z",
		Watchers:        map[string]string{"codex": "active", "dsh": "active"},
		Running:         boolPointer(true),
		OutboxPending:   intPointer(2),
	}
	encoded, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "status.json"), encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	cli := &CLI{Goos: "linux"}
	data, _, _, errInfo := cli.collectStatus(context.Background(), Config{StateDir: stateDir, ServerURL: "http://example.test", Token: "token", HostKind: "server"}, false)
	if errInfo != nil {
		t.Fatalf("collectStatus error: %+v", errInfo)
	}
	if data.LastScanAt != "2026-01-01T00:01:00Z" || data.OutboxOldestAt != "2026-01-01T00:02:00Z" {
		t.Fatalf("status timestamps missing: %+v", data)
	}
	if data.Watchers["codex"] != "active" || data.Watchers["dsh"] != "active" {
		t.Fatalf("status watchers = %v", data.Watchers)
	}
	if data.Running == nil || !*data.Running {
		t.Fatalf("status running = %v", data.Running)
	}
	if data.OutboxPending == nil || *data.OutboxPending != 0 {
		// The live index outbox count (0) takes precedence over status.json.
		t.Fatalf("status outbox pending = %v", data.OutboxPending)
	}
}

func boolPointer(value bool) *bool { return &value }
func intPointer(value int) *int    { return &value }

func TestOutboxQuarantineVisibleInStatsDoctorAndStatus(t *testing.T) {
	stateDir := t.TempDir()
	index, err := OpenIndex(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte(`{"event":"bad"}`)
	if err := index.EnqueueOutbox(OutboxRecord{
		ID: "quarantine-visible", Kind: "event_batch", SessionID: "session-q", Payload: payload, CreatedAtMS: nowMS(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := index.QuarantineOutbox("quarantine-visible"); err != nil {
		t.Fatal(err)
	}
	index.SetOutboxLimits(1, 1<<20)
	if err := index.EnqueueOutbox(OutboxRecord{
		ID: "active-visible", Kind: "command_result", SessionID: "session-q", Payload: []byte("x"), CreatedAtMS: nowMS(),
	}); err != nil {
		t.Fatal(err)
	}
	active, quarantined, _, err := index.OutboxCounts()
	if err != nil || active != 1 || quarantined != 1 {
		t.Fatalf("OutboxCounts = %d/%d err=%v, want 1/1", active, quarantined, err)
	}
	if err := index.Close(); err != nil {
		t.Fatal(err)
	}
	active, quarantined, _, ok := outboxStatsReadOnly(stateDir)
	if !ok || active != 1 || quarantined != 1 {
		t.Fatalf("outboxStatsReadOnly = %d/%d ok=%v", active, quarantined, ok)
	}
	active, quarantined, ok = readOutboxCounts(stateDir)
	if !ok || active != 1 || quarantined != 1 {
		t.Fatalf("readOutboxCounts = %d/%d ok=%v", active, quarantined, ok)
	}
	check := doctorOutboxAgeCheck(stateDir)
	if check.Status != doctorWarn || check.Code != "outbox_quarantined" || !strings.Contains(check.Message, "1 quarantined") {
		t.Fatalf("doctor outbox check = %+v", check)
	}
	// Runtime status exposes the quarantined count too.
	index, err = OpenIndex(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := NewRuntime(Config{StateDir: stateDir}, State{DeviceID: "dev-q"}, index, faultLogger())
	runtime.refreshOutboxStatus()
	status, ok := readStatusFile(stateDir)
	if !ok || status.OutboxQuarantined == nil || *status.OutboxQuarantined != 1 {
		t.Fatalf("status outbox quarantined = %+v ok=%v", status.OutboxQuarantined, ok)
	}
}

func TestReadOnlyOutboxHandlesOldIndexWithoutQuarantinedColumn(t *testing.T) {
	stateDir := t.TempDir()
	index, err := OpenIndex(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := index.EnqueueOutbox(OutboxRecord{
		ID: "legacy-row", Kind: "event_batch", SessionID: "legacy-session",
		Payload: []byte(`{"legacy":true}`), CreatedAtMS: nowMS(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := index.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(stateDir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`ALTER TABLE outbox DROP COLUMN quarantined`); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	active, quarantined, ok := readOutboxCounts(stateDir)
	if !ok || active != 1 || quarantined != 0 {
		t.Fatalf("readOutboxCounts old schema = %d/%d ok=%v, want 1/0", active, quarantined, ok)
	}
	count, quarantined, oldestMS, ok := outboxStatsReadOnly(stateDir)
	if !ok || count != 1 || quarantined != 0 || oldestMS <= 0 {
		t.Fatalf("outboxStatsReadOnly old schema = count:%d quar:%d oldest:%d ok=%v", count, quarantined, oldestMS, ok)
	}
	check := doctorOutboxAgeCheck(stateDir)
	if check.Status != doctorPass || strings.Contains(check.Message, "not initialized") || !strings.Contains(check.Message, "1 pending frame") {
		t.Fatalf("doctor old schema outbox check = %+v", check)
	}
	outboxCount, warnings, err := indexReadOnlyCheck(stateDir)
	if err != nil || outboxCount != 1 || len(warnings) == 0 {
		t.Fatalf("indexReadOnlyCheck old schema = count:%d warnings:%v err=%v", outboxCount, warnings, err)
	}
}
