package internal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

type testCLIError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type testCLIEnvelope struct {
	Schema   string          `json:"schema"`
	Command  string          `json:"command"`
	OK       bool            `json:"ok"`
	Data     json.RawMessage `json:"data"`
	Warnings []string        `json:"warnings"`
	Error    *testCLIError   `json:"error"`
}

func executeCLI(t *testing.T, cli *CLI, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cli.Stdout = &stdout
	cli.Stderr = &stderr
	if cli.Goos == "" {
		cli.Goos = "linux"
	}
	code := cli.Run(context.Background(), args)
	return code, stdout.String(), stderr.String()
}

func parseEnvelope(t *testing.T, output string) testCLIEnvelope {
	t.Helper()
	var envelope testCLIEnvelope
	if err := json.Unmarshal([]byte(output), &envelope); err != nil {
		t.Fatalf("output is not a JSON envelope: %v\n%s", err, output)
	}
	if envelope.Schema != cliSchema {
		t.Fatalf("schema = %q, want %q", envelope.Schema, cliSchema)
	}
	return envelope
}

func writeTestState(t *testing.T, stateDir string, state State) {
	t.Helper()
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(stateDir, "state.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
}

func createTestIndex(t *testing.T, stateDir string, sessions ...*ParsedSession) {
	t.Helper()
	index, err := OpenIndex(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	for _, session := range sessions {
		if err := index.SaveSession(session); err != nil {
			t.Fatal(err)
		}
	}
}

func availableTestProbe(_ context.Context, cfg Config, kind string) harnessInfo {
	root := cfg.CodexHome
	switch kind {
	case "claude":
		root = cfg.ClaudeHome
	case "dsh":
		root = cfg.DSHHome
	}
	return harnessInfo{
		Kind: kind, Entry: "/usr/bin/" + kind, ConfigRoot: root,
		Version: kind + " 1.0.0", Available: true,
	}
}

func closedServerURL(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := server.URL
	server.Close()
	return url
}

func TestCLIDispatchDefaultsToRun(t *testing.T) {
	var got []string
	cli := &CLI{RunConnector: func(_ context.Context, args []string) int {
		got = append([]string(nil), args...)
		return 0
	}}
	legacy := []string{"--server", "http://example.test", "--pair-code", "abc", "--state-dir", "/tmp/state"}
	code, _, _ := executeCLI(t, cli, legacy...)
	if code != exitOK {
		t.Fatalf("legacy invocation exit = %d, want 0", code)
	}
	if !reflect.DeepEqual(got, legacy) {
		t.Fatalf("run args = %#v, want %#v", got, legacy)
	}

	explicit := []string{"--server", "http://example.test"}
	code, _, _ = executeCLI(t, cli, append([]string{"run"}, explicit...)...)
	if code != exitOK {
		t.Fatalf("explicit run exit = %d, want 0", code)
	}
	if !reflect.DeepEqual(got, explicit) {
		t.Fatalf("explicit run args = %#v, want %#v", got, explicit)
	}
}

func TestCLIUnknownCommandUsageError(t *testing.T) {
	cli := &CLI{}
	code, stdout, stderr := executeCLI(t, cli, "bogus", "--json")
	if code != exitUsage {
		t.Fatalf("exit = %d, want %d", code, exitUsage)
	}
	envelope := parseEnvelope(t, stdout)
	if envelope.OK || envelope.Error == nil || envelope.Error.Code != "usage" {
		t.Fatalf("unexpected envelope: %+v", envelope)
	}
	if !strings.Contains(stderr, "unknown command") {
		t.Fatalf("stderr = %q", stderr)
	}
}

func TestCLIJSONUsageError(t *testing.T) {
	cli := &CLI{}
	code, stdout, _ := executeCLI(t, cli, "doctor", "--not-a-flag", "--json")
	if code != exitUsage {
		t.Fatalf("exit = %d, want %d", code, exitUsage)
	}
	envelope := parseEnvelope(t, stdout)
	if envelope.Command != "doctor" || envelope.Error == nil || envelope.Error.Code != "usage" {
		t.Fatalf("unexpected envelope: %+v", envelope)
	}
}

func TestCLIPairSuccess(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/connectors/pair" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"deviceId":"dev-1","hostKind":"server","token":"secret-token"}`)
	}))
	defer server.Close()
	stateDir := t.TempDir()
	cli := &CLI{Goos: "linux"}
	code, stdout, stderr := executeCLI(t, cli,
		"pair", "--pair-code", "secret-code", "--server", server.URL, "--state-dir", stateDir, "--json")
	if code != exitOK {
		t.Fatalf("exit = %d, want 0; stderr=%s", code, stderr)
	}
	combined := stdout + stderr
	if strings.Contains(combined, "secret-token") || strings.Contains(combined, "secret-code") {
		t.Fatalf("pair output leaked a secret:\n%s", combined)
	}
	envelope := parseEnvelope(t, stdout)
	if !envelope.OK {
		t.Fatalf("pair failed: %+v", envelope.Error)
	}
	var data pairData
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		t.Fatal(err)
	}
	if !data.Paired || data.DeviceID != "dev-1" || data.HostKind != "server" || data.ServerURL != server.URL {
		t.Fatalf("unexpected pair data: %+v", data)
	}
	state, exists, err := readStateFile(stateDir)
	if err != nil || !exists {
		t.Fatalf("state exists=%v err=%v", exists, err)
	}
	if state.Token != "secret-token" || state.DeviceID != "dev-1" || state.ServerURL != server.URL {
		t.Fatalf("unexpected persisted state: %+v", state)
	}
	info, err := os.Stat(filepath.Join(stateDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("state.json mode = %04o, want 0600", perm)
	}
}

func TestCLIPairAlreadyPairedExit3(t *testing.T) {
	stateDir := t.TempDir()
	writeTestState(t, stateDir, State{DeviceID: "dev-old", ServerURL: "http://old.test", Token: "existing-secret", HostKind: "server"})
	cli := &CLI{Goos: "linux"}
	code, stdout, stderr := executeCLI(t, cli,
		"pair", "--pair-code", "new-code", "--server", "http://127.0.0.1:1", "--state-dir", stateDir, "--json")
	if code != exitPrereq {
		t.Fatalf("exit = %d, want %d", code, exitPrereq)
	}
	envelope := parseEnvelope(t, stdout)
	if envelope.Error == nil || envelope.Error.Code != "already_paired" {
		t.Fatalf("unexpected envelope: %+v", envelope)
	}
	if strings.Contains(stdout+stderr, "existing-secret") || strings.Contains(stdout+stderr, "new-code") {
		t.Fatalf("already-paired output leaked a secret")
	}
	state, _, err := readStateFile(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if state.Token != "existing-secret" {
		t.Fatalf("state was modified: %+v", state)
	}
}

func TestCLIPairForceReplaces(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"deviceId":"dev-old","hostKind":"server","token":"new-token"}`)
	}))
	defer server.Close()
	stateDir := t.TempDir()
	writeTestState(t, stateDir, State{DeviceID: "dev-old", ServerURL: server.URL, Token: "old-token", HostKind: "server"})
	cli := &CLI{Goos: "linux"}
	code, stdout, stderr := executeCLI(t, cli,
		"pair", "--pair-code", "code", "--force", "--server", server.URL, "--state-dir", stateDir, "--json")
	if code != exitOK {
		t.Fatalf("exit = %d, want 0; stderr=%s", code, stderr)
	}
	envelope := parseEnvelope(t, stdout)
	if len(envelope.Warnings) == 0 || !strings.Contains(strings.Join(envelope.Warnings, ","), "replaced") {
		t.Fatalf("expected replacement warning, got %+v", envelope.Warnings)
	}
	state, _, err := readStateFile(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if state.Token != "new-token" {
		t.Fatalf("token = %q, want new-token", state.Token)
	}
}

func TestCLIPairNetworkFailureExit4(t *testing.T) {
	stateDir := t.TempDir()
	cli := &CLI{Goos: "linux"}
	code, stdout, _ := executeCLI(t, cli,
		"pair", "--pair-code", "code", "--server", closedServerURL(t), "--state-dir", stateDir, "--json")
	if code != exitNetwork {
		t.Fatalf("exit = %d, want %d", code, exitNetwork)
	}
	envelope := parseEnvelope(t, stdout)
	if envelope.Error == nil || envelope.Error.Code != "server_unreachable" {
		t.Fatalf("unexpected envelope: %+v", envelope)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "state.json")); !os.IsNotExist(err) {
		t.Fatalf("failed pair wrote state.json: %v", err)
	}
}

func TestCLIPairRejectedExit5(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"error":"bad code secret-code and server-body-secret"}`)
	}))
	defer server.Close()
	stateDir := t.TempDir()
	cli := &CLI{Goos: "linux"}
	code, stdout, stderr := executeCLI(t, cli,
		"pair", "--pair-code", "secret-code", "--server", server.URL, "--state-dir", stateDir, "--json")
	if code != exitAuth {
		t.Fatalf("exit = %d, want %d", code, exitAuth)
	}
	envelope := parseEnvelope(t, stdout)
	if envelope.Error == nil || envelope.Error.Code != "pairing_rejected" {
		t.Fatalf("unexpected envelope: %+v", envelope)
	}
	combined := stdout + stderr
	if strings.Contains(combined, "secret-code") || strings.Contains(combined, "server-body-secret") {
		t.Fatalf("pair rejection leaked the server body or code:\n%s", combined)
	}
}

func TestDoctorOnlineChecks(t *testing.T) {
	const token = "doctor-secret-token"
	stateDir := t.TempDir()
	createTestIndex(t, stateDir)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			fmt.Fprint(w, `{"ok":true}`)
		case "/readyz":
			fmt.Fprint(w, `{"ok":true,"database":true,"redis":false}`)
		case "/api/v1/meta":
			fmt.Fprint(w, `{"apiVersion":"v1","protocolVersion":"v1"}`)
		case "/api/v1/connector/me":
			if r.Header.Get("Authorization") != "Bearer "+token {
				t.Errorf("missing bearer token on /connector/me")
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	writeTestState(t, stateDir, State{DeviceID: "dev-1", ServerURL: server.URL, Token: token, HostKind: "server"})

	cli := &CLI{Goos: "linux", ProbeHarness: availableTestProbe}
	code, stdout, stderr := executeCLI(t, cli,
		"doctor", "--server", server.URL, "--state-dir", stateDir, "--json", "--timeout", "2s")
	if code != exitOK {
		t.Fatalf("exit = %d, want 0; stdout=%s stderr=%s", code, stdout, stderr)
	}
	envelope := parseEnvelope(t, stdout)
	if !envelope.OK {
		t.Fatalf("doctor failed: %+v", envelope.Error)
	}
	if strings.Contains(stdout+stderr, token) {
		t.Fatalf("doctor output leaked the token")
	}
	var data doctorData
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		t.Fatal(err)
	}
	checks := map[string]doctorCheck{}
	for _, check := range data.Checks {
		checks[check.Name] = check
	}
	if checks["server_ready"].Status != doctorWarn || checks["server_ready"].Code != "redis_unavailable" {
		t.Fatalf("readyz check = %+v", checks["server_ready"])
	}
	if checks["token_verify"].Status != doctorWarn || checks["token_verify"].Code != "token_unverified" {
		t.Fatalf("token_verify check = %+v", checks["token_verify"])
	}
	if data.Summary.Fail != 0 {
		t.Fatalf("doctor summary = %+v", data.Summary)
	}
}

func TestDoctorNetworkFailureExit4(t *testing.T) {
	stateDir := t.TempDir()
	closed := closedServerURL(t)
	writeTestState(t, stateDir, State{DeviceID: "dev-1", ServerURL: closed, Token: "token", HostKind: "server"})
	createTestIndex(t, stateDir)
	cli := &CLI{Goos: "linux", ProbeHarness: availableTestProbe}
	code, stdout, _ := executeCLI(t, cli,
		"doctor", "--server", closed, "--state-dir", stateDir, "--json")
	if code != exitNetwork {
		t.Fatalf("exit = %d, want %d", code, exitNetwork)
	}
	envelope := parseEnvelope(t, stdout)
	if envelope.Error == nil || envelope.Error.Code != "network_unreachable" {
		t.Fatalf("unexpected envelope: %+v", envelope)
	}
}

func TestDoctorTokenRejectedExit5(t *testing.T) {
	stateDir := t.TempDir()
	createTestIndex(t, stateDir)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			fmt.Fprint(w, `{"ok":true}`)
		case "/readyz":
			fmt.Fprint(w, `{"ok":true,"database":true,"redis":true}`)
		case "/api/v1/meta":
			fmt.Fprint(w, `{"apiVersion":"v1","protocolVersion":"v1"}`)
		case "/api/v1/connector/me":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	writeTestState(t, stateDir, State{DeviceID: "dev-1", ServerURL: server.URL, Token: "token", HostKind: "server"})
	cli := &CLI{Goos: "linux", ProbeHarness: availableTestProbe}
	code, stdout, _ := executeCLI(t, cli,
		"doctor", "--server", server.URL, "--state-dir", stateDir, "--json")
	if code != exitAuth {
		t.Fatalf("exit = %d, want %d", code, exitAuth)
	}
	envelope := parseEnvelope(t, stdout)
	if envelope.Error == nil || envelope.Error.Code != "unauthorized" {
		t.Fatalf("unexpected envelope: %+v", envelope)
	}
}

func TestDoctorOfflineSkipsNetwork(t *testing.T) {
	stateDir := t.TempDir()
	writeTestState(t, stateDir, State{DeviceID: "dev-1", ServerURL: "http://example.test", Token: "token", HostKind: "server"})
	createTestIndex(t, stateDir)
	cli := &CLI{
		Goos: "linux", ProbeHarness: availableTestProbe,
		HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Fatalf("doctor --offline made a network request")
			return nil, fmt.Errorf("unexpected network request")
		})},
	}
	code, stdout, _ := executeCLI(t, cli,
		"doctor", "--offline", "--state-dir", stateDir, "--json")
	if code != exitOK {
		t.Fatalf("exit = %d, want 0; stdout=%s", code, stdout)
	}
	var data doctorData
	envelope := parseEnvelope(t, stdout)
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, check := range data.Checks {
		if check.Name == "network" && check.Status == doctorWarn && check.Code == "offline" {
			found = true
		}
	}
	if !found {
		t.Fatalf("offline network check missing: %+v", data.Checks)
	}
}

func TestDoctorInvalidConfigExit2(t *testing.T) {
	stateDir := t.TempDir()
	cli := &CLI{Goos: "linux", ProbeHarness: availableTestProbe}
	code, stdout, _ := executeCLI(t, cli,
		"doctor", "--server", "ftp://example.test", "--state-dir", stateDir, "--json")
	if code != exitUsage {
		t.Fatalf("exit = %d, want %d", code, exitUsage)
	}
	envelope := parseEnvelope(t, stdout)
	if envelope.Error == nil || envelope.Error.Code != "invalid_config" {
		t.Fatalf("unexpected envelope: %+v", envelope)
	}
}

func TestDoctorMissingStateDirExit6(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "missing")
	cli := &CLI{Goos: "linux", ProbeHarness: availableTestProbe}
	code, stdout, _ := executeCLI(t, cli,
		"doctor", "--offline", "--state-dir", stateDir, "--json")
	if code != exitDoctor {
		t.Fatalf("exit = %d, want %d", code, exitDoctor)
	}
	envelope := parseEnvelope(t, stdout)
	if envelope.Error == nil || envelope.Error.Code != "doctor_failed" {
		t.Fatalf("unexpected envelope: %+v", envelope)
	}
	if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
		t.Fatalf("doctor created the state directory")
	}
}

func TestDoctorStateDirPermissionsExit6(t *testing.T) {
	stateDir := t.TempDir()
	writeTestState(t, stateDir, State{DeviceID: "dev-1", ServerURL: "http://example.test", Token: "token", HostKind: "server"})
	if err := os.Chmod(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	createTestIndex(t, stateDir)
	cli := &CLI{Goos: "linux", ProbeHarness: availableTestProbe}
	code, stdout, _ := executeCLI(t, cli, "doctor", "--offline", "--state-dir", stateDir, "--json")
	if code != exitDoctor {
		t.Fatalf("exit = %d, want %d", code, exitDoctor)
	}
	var data doctorData
	envelope := parseEnvelope(t, stdout)
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		t.Fatal(err)
	}
	for _, check := range data.Checks {
		if check.Name == "state_dir" && check.Status == doctorFail && check.Code == "state_dir_permissions" {
			return
		}
	}
	t.Fatalf("state_dir permission failure missing: %+v", data.Checks)
}

func TestDoctorStateTokenPermissionsExit6(t *testing.T) {
	stateDir := t.TempDir()
	writeTestState(t, stateDir, State{DeviceID: "dev-1", ServerURL: "http://example.test", Token: "token", HostKind: "server"})
	if err := os.Chmod(filepath.Join(stateDir, "state.json"), 0o644); err != nil {
		t.Fatal(err)
	}
	createTestIndex(t, stateDir)
	cli := &CLI{Goos: "linux", ProbeHarness: availableTestProbe}
	code, stdout, _ := executeCLI(t, cli, "doctor", "--offline", "--state-dir", stateDir, "--json")
	if code != exitDoctor {
		t.Fatalf("exit = %d, want %d", code, exitDoctor)
	}
	var data doctorData
	envelope := parseEnvelope(t, stdout)
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		t.Fatal(err)
	}
	for _, check := range data.Checks {
		if check.Name == "token" && check.Status == doctorFail && check.Code == "token_state_permissions" {
			return
		}
	}
	t.Fatalf("token permission failure missing: %+v", data.Checks)
}

func TestDoctorSQLiteCorruptExit6(t *testing.T) {
	stateDir := t.TempDir()
	writeTestState(t, stateDir, State{DeviceID: "dev-1", ServerURL: "http://example.test", Token: "token", HostKind: "server"})
	if err := os.WriteFile(filepath.Join(stateDir, "index.db"), []byte("this is not sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	cli := &CLI{Goos: "linux", ProbeHarness: availableTestProbe}
	code, stdout, _ := executeCLI(t, cli,
		"doctor", "--offline", "--state-dir", stateDir, "--json")
	if code != exitDoctor {
		t.Fatalf("exit = %d, want %d", code, exitDoctor)
	}
	var data doctorData
	envelope := parseEnvelope(t, stdout)
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		t.Fatal(err)
	}
	for _, check := range data.Checks {
		if check.Name == "sqlite" && check.Status == doctorFail {
			return
		}
	}
	t.Fatalf("sqlite failure missing: %+v", data.Checks)
}

func TestStatusReportsStateReadOnly(t *testing.T) {
	stateDir := t.TempDir()
	writeTestState(t, stateDir, State{
		DeviceID: "dev-1", ServerURL: "http://example.test", Token: "status-secret",
		HostKind: "server", Hostname: "host-1",
	})
	createTestIndex(t, stateDir)
	cli := &CLI{
		Goos: "linux",
		HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Fatalf("status without --online made a network request")
			return nil, fmt.Errorf("unexpected network request")
		})},
	}
	code, stdout, stderr := executeCLI(t, cli, "status", "--state-dir", stateDir, "--json")
	if code != exitOK {
		t.Fatalf("exit = %d, want 0; stderr=%s", code, stderr)
	}
	if strings.Contains(stdout+stderr, "status-secret") {
		t.Fatalf("status leaked the token")
	}
	envelope := parseEnvelope(t, stdout)
	var data statusData
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		t.Fatal(err)
	}
	if !data.Paired || data.State != "paired" || data.DeviceID != "dev-1" ||
		data.ServerURL != "http://example.test" || data.HostKind != "server" ||
		data.StateDir != stateDir || data.Version != ConnectorVersion {
		t.Fatalf("unexpected status: %+v", data)
	}
	if data.OutboxPending == nil || *data.OutboxPending != 0 {
		t.Fatalf("outboxPending = %v", data.OutboxPending)
	}
}

func TestStatusUnpairedExit3(t *testing.T) {
	stateDir := t.TempDir()
	cli := &CLI{Goos: "linux"}
	code, stdout, _ := executeCLI(t, cli, "status", "--state-dir", stateDir, "--json")
	if code != exitPrereq {
		t.Fatalf("exit = %d, want %d", code, exitPrereq)
	}
	envelope := parseEnvelope(t, stdout)
	if envelope.Error == nil || envelope.Error.Code != "not_paired" {
		t.Fatalf("unexpected envelope: %+v", envelope)
	}
	var data statusData
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		t.Fatal(err)
	}
	if data.Paired || data.State != "missing" {
		t.Fatalf("unexpected status: %+v", data)
	}

	writeTestState(t, stateDir, State{DeviceID: "dev-1", ServerURL: "http://example.test", HostKind: "server"})
	code, stdout, _ = executeCLI(t, cli, "status", "--state-dir", stateDir, "--json")
	if code != exitPrereq {
		t.Fatalf("unpaired exit = %d, want %d", code, exitPrereq)
	}
	envelope = parseEnvelope(t, stdout)
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		t.Fatal(err)
	}
	if data.Paired || data.State != "unpaired" {
		t.Fatalf("unexpected unpaired status: %+v", data)
	}
}

func TestStatusOnline(t *testing.T) {
	stateDir := t.TempDir()
	writeTestState(t, stateDir, State{DeviceID: "dev-1", ServerURL: "http://example.test", Token: "token", HostKind: "server"})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer server.Close()
	cli := &CLI{Goos: "linux"}
	code, stdout, _ := executeCLI(t, cli, "status", "--online", "--server", server.URL, "--state-dir", stateDir, "--json")
	if code != exitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	var data statusData
	envelope := parseEnvelope(t, stdout)
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		t.Fatal(err)
	}
	if data.Online == nil || !data.Online.Reachable || data.Online.StatusCode != 200 {
		t.Fatalf("online status = %+v", data.Online)
	}

	badServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer badServer.Close()
	code, stdout, _ = executeCLI(t, cli, "status", "--online", "--server", badServer.URL, "--state-dir", stateDir, "--json")
	if code != exitNetwork {
		t.Fatalf("bad health exit = %d, want %d", code, exitNetwork)
	}
	envelope = parseEnvelope(t, stdout)
	if envelope.Error == nil || envelope.Error.Code != "network_unreachable" {
		t.Fatalf("unexpected envelope: %+v", envelope)
	}
}

func TestHarnessListJSON(t *testing.T) {
	cli := &CLI{Goos: "linux", ProbeHarness: availableTestProbe}
	code, stdout, _ := executeCLI(t, cli, "harness", "list", "--json")
	if code != exitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	envelope := parseEnvelope(t, stdout)
	var infos []harnessInfo
	if err := json.Unmarshal(envelope.Data, &infos); err != nil {
		t.Fatal(err)
	}
	if len(infos) != 3 {
		t.Fatalf("harness count = %d, want 3", len(infos))
	}
	for i, kind := range probeHarnessKinds() {
		if infos[i].Kind != kind || !infos[i].Available || infos[i].Version == "" {
			t.Fatalf("harness[%d] = %+v", i, infos[i])
		}
	}

	missingProbe := func(_ context.Context, cfg Config, kind string) harnessInfo {
		info := availableTestProbe(context.Background(), cfg, kind)
		if kind == "dsh" {
			info.Available = false
			info.Version = ""
			info.Reason = "dsh CLI is not installed or not in PATH"
		}
		return info
	}
	cli = &CLI{Goos: "linux", ProbeHarness: missingProbe}
	code, stdout, _ = executeCLI(t, cli, "harness", "list", "--json")
	if code != exitOK {
		t.Fatalf("missing harness exit = %d, want 0", code)
	}
	envelope = parseEnvelope(t, stdout)
	if len(envelope.Warnings) == 0 || !strings.Contains(strings.Join(envelope.Warnings, ","), "dsh") {
		t.Fatalf("expected dsh warning, got %+v", envelope.Warnings)
	}

	code, stdout, _ = executeCLI(t, cli, "harness", "list", "--harness", "claude", "--json")
	if code != exitOK {
		t.Fatalf("filtered exit = %d, want 0", code)
	}
	envelope = parseEnvelope(t, stdout)
	if err := json.Unmarshal(envelope.Data, &infos); err != nil {
		t.Fatal(err)
	}
	if len(infos) != 1 || infos[0].Kind != "claude" {
		t.Fatalf("filtered harnesses = %+v", infos)
	}

	code, _, _ = executeCLI(t, cli, "harness", "list", "--harness", "nope", "--json")
	if code != exitUsage {
		t.Fatalf("unknown filter exit = %d, want %d", code, exitUsage)
	}
}

func TestHarnessListFakePath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fake harnesses are POSIX-only")
	}
	binDir := t.TempDir()
	for _, kind := range probeHarnessKinds() {
		script := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo \"" + kind + " 9.9.9\"; exit 0; fi\nexit 1\n"
		if err := os.WriteFile(filepath.Join(binDir, kind), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", binDir)
	codexHome := t.TempDir()
	claudeHome := t.TempDir()
	dshHome := t.TempDir()
	cli := &CLI{Goos: "linux"}
	code, stdout, stderr := executeCLI(t, cli, "harness", "list", "--json",
		"--codex-home", codexHome, "--claude-home", claudeHome, "--dsh-home", dshHome)
	if code != exitOK {
		t.Fatalf("exit = %d, want 0; stderr=%s", code, stderr)
	}
	var infos []harnessInfo
	envelope := parseEnvelope(t, stdout)
	if err := json.Unmarshal(envelope.Data, &infos); err != nil {
		t.Fatal(err)
	}
	for _, info := range infos {
		if !info.Available || info.Version != info.Kind+" 9.9.9" {
			t.Fatalf("fake probe = %+v", info)
		}
	}
}

func TestSessionListJSON(t *testing.T) {
	stateDir := t.TempDir()
	createTestIndex(t, stateDir,
		&ParsedSession{SessionID: "s-old", NativeSessionID: "n-old", HarnessKind: "codex", Path: "/tmp/old", Title: "Old", Cwd: "/work/old", UpdatedAtMS: 1000, SourceState: "available"},
		&ParsedSession{SessionID: "s-mid", NativeSessionID: "n-mid", HarnessKind: "claude", Path: "/tmp/mid", Title: "Mid", Cwd: "/work/mid", UpdatedAtMS: 2000, SourceState: "available"},
		&ParsedSession{SessionID: "s-new", NativeSessionID: "n-new", HarnessKind: "codex", Path: "/tmp/new", Title: "New", Cwd: "/work/new", UpdatedAtMS: 3000, SourceState: "available"},
	)
	cli := &CLI{Goos: "linux"}
	code, stdout, stderr := executeCLI(t, cli, "session", "list", "--state-dir", stateDir, "--limit", "2", "--json")
	if code != exitOK {
		t.Fatalf("exit = %d, want 0; stderr=%s", code, stderr)
	}
	envelope := parseEnvelope(t, stdout)
	var data sessionListData
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		t.Fatal(err)
	}
	if data.Limit != 2 || len(data.Sessions) != 2 {
		t.Fatalf("session list = %+v", data)
	}
	if data.Sessions[0].ID != "s-new" || data.Sessions[1].ID != "s-mid" {
		t.Fatalf("session order = %+v", data.Sessions)
	}
	if data.Sessions[0].UpdatedAt == "" || data.Sessions[0].UpdatedAtMS != 3000 {
		t.Fatalf("session timestamp = %+v", data.Sessions[0])
	}

	code, stdout, _ = executeCLI(t, cli, "session", "list", "--state-dir", stateDir, "--harness", "claude", "--json")
	if code != exitOK {
		t.Fatalf("filtered exit = %d, want 0", code)
	}
	envelope = parseEnvelope(t, stdout)
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		t.Fatal(err)
	}
	if len(data.Sessions) != 1 || data.Sessions[0].Harness != "claude" {
		t.Fatalf("filtered sessions = %+v", data.Sessions)
	}

	code, _, _ = executeCLI(t, cli, "session", "list", "--state-dir", stateDir, "--limit", "0", "--json")
	if code != exitUsage {
		t.Fatalf("limit 0 exit = %d, want %d", code, exitUsage)
	}
}

func TestSessionListMissingDBExit3(t *testing.T) {
	stateDir := t.TempDir()
	cli := &CLI{Goos: "linux"}
	code, stdout, _ := executeCLI(t, cli, "session", "list", "--state-dir", stateDir, "--json")
	if code != exitPrereq {
		t.Fatalf("exit = %d, want %d", code, exitPrereq)
	}
	envelope := parseEnvelope(t, stdout)
	if envelope.Error == nil || envelope.Error.Code != "not_initialized" {
		t.Fatalf("unexpected envelope: %+v", envelope)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "index.db")); !os.IsNotExist(err) {
		t.Fatalf("session list created index.db")
	}
}

func TestSessionListOpensReadOnly(t *testing.T) {
	stateDir := t.TempDir()
	createTestIndex(t, stateDir)
	db, err := openIndexReadOnly(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := verifyIndexReadOnly(db); err == nil {
		t.Fatal("read-only index accepted a write")
	}
}

func TestCLIReadOnlyCommandsDoNotWriteState(t *testing.T) {
	stateDir := t.TempDir()
	writeTestState(t, stateDir, State{DeviceID: "dev-1", ServerURL: "http://example.test", Token: "token", HostKind: "server"})
	createTestIndex(t, stateDir,
		&ParsedSession{SessionID: "s-1", NativeSessionID: "n-1", HarnessKind: "codex", Path: "/tmp/1", Title: "One", Cwd: "/work", UpdatedAtMS: 1000, SourceState: "available"},
	)
	if err := os.WriteFile(filepath.Join(stateDir, "status.json"), []byte(`{"running":true,"outboxPending":0}`), 0o600); err != nil {
		t.Fatal(err)
	}
	before := snapshotTree(t, stateDir)
	cli := &CLI{Goos: "linux", ProbeHarness: availableTestProbe}
	for _, args := range [][]string{
		{"doctor", "--offline", "--state-dir", stateDir, "--json"},
		{"status", "--state-dir", stateDir, "--json"},
		{"harness", "list", "--json"},
		{"session", "list", "--state-dir", stateDir, "--json"},
	} {
		code, stdout, stderr := executeCLI(t, cli, args...)
		if code != exitOK {
			t.Fatalf("%v exit = %d, want 0; stdout=%s stderr=%s", args, code, stdout, stderr)
		}
	}
	after := snapshotTree(t, stateDir)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("read-only commands changed the state directory:\nbefore=%+v\nafter=%+v", before, after)
	}
}

func TestCLIServiceInstallDryRun(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	cli := &CLI{Goos: "linux", ExecutablePath: "/opt/waystation/bin/waystation-connector"}
	code, stdout, stderr := executeCLI(t, cli, "service", "install", "--dry-run", "--json",
		"--state-dir", "/var/lib/waystation connector", "--server", "http://example.test", "--host-kind", "server")
	if code != exitOK {
		t.Fatalf("exit = %d, want 0; stderr=%s", code, stderr)
	}
	envelope := parseEnvelope(t, stdout)
	var data serviceInstallData
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		t.Fatal(err)
	}
	wantPath := filepath.Join(xdg, "systemd", "user", serviceUnitName)
	if data.Path != wantPath || !data.DryRun || data.Written {
		t.Fatalf("service data = %+v", data)
	}
	for _, fragment := range []string{
		"ExecStart=/opt/waystation/bin/waystation-connector run",
		`--state-dir "/var/lib/waystation connector"`,
		"Restart=on-failure",
		"--server http://example.test",
	} {
		if !strings.Contains(data.Content, fragment) {
			t.Fatalf("unit missing %q:\n%s", fragment, data.Content)
		}
	}
	if strings.Contains(data.Content, "token") {
		t.Fatalf("unit contains a token field:\n%s", data.Content)
	}
	if len(data.Commands) != 2 || !strings.Contains(data.Commands[1], "systemctl --user enable --now") {
		t.Fatalf("commands = %+v", data.Commands)
	}
	if _, err := os.Stat(wantPath); !os.IsNotExist(err) {
		t.Fatalf("dry-run wrote the unit file")
	}
}

func TestCLIServiceInstallWritesAndUninstall(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	stateDir := t.TempDir()
	cli := &CLI{
		Goos: "linux", ExecutablePath: "/opt/waystation/bin/waystation-connector",
		RunCommand: func(context.Context, string, ...string) error {
			t.Fatalf("service install without --now called systemctl")
			return nil
		},
	}
	unitPath := filepath.Join(xdg, "systemd", "user", serviceUnitName)
	code, stdout, stderr := executeCLI(t, cli, "service", "install", "--json", "--state-dir", stateDir)
	if code != exitOK {
		t.Fatalf("install exit = %d, want 0; stderr=%s", code, stderr)
	}
	envelope := parseEnvelope(t, stdout)
	var data serviceInstallData
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		t.Fatal(err)
	}
	if !data.Written {
		t.Fatalf("install did not report a write")
	}
	info, err := os.Stat(unitPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("unit mode = %04o, want 0644", info.Mode().Perm())
	}

	code, stdout, _ = executeCLI(t, cli, "service", "install", "--json", "--state-dir", stateDir)
	if code != exitOK {
		t.Fatalf("idempotent install exit = %d, want 0", code)
	}
	envelope = parseEnvelope(t, stdout)
	if len(envelope.Warnings) == 0 || !strings.Contains(strings.Join(envelope.Warnings, ","), "unchanged") {
		t.Fatalf("expected unchanged warning, got %+v", envelope.Warnings)
	}

	sentinel := filepath.Join(stateDir, "keep-me")
	if err := os.WriteFile(sentinel, []byte("state"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, _ = executeCLI(t, cli, "service", "uninstall", "--dry-run", "--json", "--state-dir", stateDir)
	if code != exitOK {
		t.Fatalf("uninstall dry-run exit = %d, want 0", code)
	}
	if _, err := os.Stat(unitPath); err != nil {
		t.Fatalf("dry-run removed the unit: %v", err)
	}
	envelope = parseEnvelope(t, stdout)
	var uninstallData serviceUninstallData
	if err := json.Unmarshal(envelope.Data, &uninstallData); err != nil {
		t.Fatal(err)
	}
	if !uninstallData.Existed || uninstallData.Removed || !uninstallData.DryRun {
		t.Fatalf("uninstall dry-run data = %+v", uninstallData)
	}

	code, stdout, _ = executeCLI(t, cli, "service", "uninstall", "--json", "--state-dir", stateDir)
	if code != exitOK {
		t.Fatalf("uninstall exit = %d, want 0", code)
	}
	envelope = parseEnvelope(t, stdout)
	if err := json.Unmarshal(envelope.Data, &uninstallData); err != nil {
		t.Fatal(err)
	}
	if !uninstallData.Removed {
		t.Fatalf("uninstall did not remove the unit")
	}
	if _, err := os.Stat(unitPath); !os.IsNotExist(err) {
		t.Fatalf("unit still exists after uninstall")
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("uninstall removed state: %v", err)
	}
}

func TestCLIServiceInstallNow(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	var calls [][]string
	cli := &CLI{
		Goos: "linux", ExecutablePath: "/opt/waystation/bin/waystation-connector",
		RunCommand: func(_ context.Context, name string, args ...string) error {
			calls = append(calls, append([]string{name}, args...))
			return nil
		},
	}
	code, _, stderr := executeCLI(t, cli, "service", "install", "--now", "--json", "--state-dir", t.TempDir())
	if code != exitOK {
		t.Fatalf("exit = %d, want 0; stderr=%s", code, stderr)
	}
	if len(calls) != 2 {
		t.Fatalf("systemctl calls = %+v", calls)
	}
	if !reflect.DeepEqual(calls[0], []string{"systemctl", "--user", "daemon-reload"}) {
		t.Fatalf("daemon-reload call = %+v", calls[0])
	}
	if !reflect.DeepEqual(calls[1], []string{"systemctl", "--user", "enable", "--now", serviceUnitName}) {
		t.Fatalf("enable call = %+v", calls[1])
	}
}

func TestCLIServiceUnsupportedPlatform(t *testing.T) {
	cli := &CLI{Goos: "darwin"}
	code, stdout, stderr := executeCLI(t, cli, "service", "install", "--dry-run", "--json")
	if code != exitUnsupported {
		t.Fatalf("exit = %d, want %d", code, exitUnsupported)
	}
	envelope := parseEnvelope(t, stdout)
	if envelope.Error == nil || envelope.Error.Code != "unsupported_platform" {
		t.Fatalf("unexpected envelope: %+v", envelope)
	}
	if !strings.Contains(stderr, "launchd") {
		t.Fatalf("stderr = %q, want launchd hint", stderr)
	}
}

func TestConfigLoadKeepsLegacyFlags(t *testing.T) {
	t.Setenv("WAYSTATION_SERVER_URL", "")
	t.Setenv("WAYSTATION_CONNECTOR_TOKEN", "")
	t.Setenv("WAYSTATION_PAIR_CODE", "")
	t.Setenv("WAYSTATION_STATE_DIR", "")
	t.Setenv("WAYSTATION_HOST_KIND", "")
	workspace := t.TempDir()
	cfg, err := LoadConfig([]string{
		"--server", "http://127.0.0.1:9090/",
		"--pair-code", "pair-123",
		"--token", "token-123",
		"--state-dir", "/tmp/waystation-state",
		"--host-kind", "desktop",
		"--workspace-root", workspace,
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ServerURL != "http://127.0.0.1:9090" {
		t.Fatalf("server = %q", cfg.ServerURL)
	}
	if cfg.PairCode != "pair-123" || cfg.Token != "token-123" || cfg.StateDir != "/tmp/waystation-state" || cfg.HostKind != "desktop" {
		t.Fatalf("legacy flags changed: %+v", cfg)
	}
	if !reflect.DeepEqual(cfg.WorkspaceRoots, []string{workspace}) {
		t.Fatalf("workspace roots = %+v", cfg.WorkspaceRoots)
	}
}

func TestStateReadFileDoesNotCreate(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "missing")
	state, exists, err := readStateFile(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if exists || state.DeviceID != "" {
		t.Fatalf("unexpected state: %+v exists=%v", state, exists)
	}
	if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
		t.Fatalf("readStateFile created the state directory")
	}
	writeTestState(t, stateDir, State{DeviceID: "dev-1", ServerURL: "http://example.test", Token: "token", HostKind: "server"})
	state, exists, err = readStateFile(stateDir)
	if err != nil || !exists || state.DeviceID != "dev-1" {
		t.Fatalf("read state = %+v exists=%v err=%v", state, exists, err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

type treeEntry struct {
	Mode    os.FileMode
	Size    int64
	ModTime int64
	Hash    string
}

func snapshotTree(t *testing.T, root string) map[string]treeEntry {
	t.Helper()
	snapshot := map[string]treeEntry{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		item := treeEntry{Mode: info.Mode(), Size: info.Size(), ModTime: info.ModTime().UnixNano()}
		if !info.IsDir() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(data)
			item.Hash = hex.EncodeToString(sum[:])
		}
		snapshot[relative] = item
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}
