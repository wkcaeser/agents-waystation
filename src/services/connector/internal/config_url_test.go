package internal

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestServerURLFallsBackToPersistedState guards self-hosted pairings: after
// `pair --server http://127.0.0.1:18081`, `run` without --server must reuse the
// persisted URL instead of dialing the built-in :8080 default with a token that
// belongs to another origin.
func TestServerURLFallsBackToPersistedState(t *testing.T) {
	t.Setenv("WAYSTATION_SERVER_URL", "")
	dir := t.TempDir()
	state := []byte(`{"deviceId":"dev-1","serverUrl":"http://127.0.0.1:18081","token":"tok"}`)
	if err := os.WriteFile(filepath.Join(dir, "state.json"), state, 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig([]string{"--state-dir", dir})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ServerURL != "http://127.0.0.1:18081" {
		t.Fatalf("run without --server resolved %q, want the persisted URL", cfg.ServerURL)
	}

	cfg, err = LoadConfig([]string{"--state-dir", dir, "--server", "http://127.0.0.1:9999/"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ServerURL != "http://127.0.0.1:9999" {
		t.Fatalf("explicit --server resolved %q, want http://127.0.0.1:9999", cfg.ServerURL)
	}
}

func TestStoredTokenRefusedForDifferentExplicitServer(t *testing.T) {
	t.Setenv("WAYSTATION_SERVER_URL", "")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "state.json"),
		[]byte(`{"deviceId":"dev-1","serverUrl":"http://old.test","token":"old-token"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig([]string{"--state-dir", dir, "--server", "http://new.test"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreateState(cfg); err == nil || !strings.Contains(err.Error(), "refusing to use") {
		t.Fatalf("LoadOrCreateState with mismatched explicit server = %v, want refusal", err)
	}
	// Unpinned runs keep using the persisted origin.
	cfg, err = LoadConfig([]string{"--state-dir", dir})
	if err != nil {
		t.Fatal(err)
	}
	state, err := LoadOrCreateState(cfg)
	if err != nil {
		t.Fatalf("unpinned load: %v", err)
	}
	if state.Token != "old-token" || state.ServerURL != "http://old.test" {
		t.Fatalf("unpinned state = %+v", state)
	}
}

func TestPairPinUpdatesServerURLAndExplicitPairCodeAllowsMigration(t *testing.T) {
	t.Setenv("WAYSTATION_SERVER_URL", "")
	dir := t.TempDir()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/connectors/pair" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"deviceId":"dev-new","token":"new-token","hostKind":"server"}`)
	}))
	defer server.Close()
	if err := os.WriteFile(filepath.Join(dir, "state.json"),
		[]byte(`{"deviceId":"dev-old","serverUrl":"http://old.test","token":"old-token"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig([]string{"--state-dir", dir, "--server", server.URL, "--pair-code", "code"})
	if err != nil {
		t.Fatal(err)
	}
	state, err := LoadOrCreateState(cfg)
	if err != nil {
		t.Fatalf("load before re-pair: %v", err)
	}
	state, err = Pair(context.Background(), cfg, state)
	if err != nil {
		t.Fatal(err)
	}
	if state.Token != "new-token" || state.ServerURL != server.URL {
		t.Fatalf("paired state = %+v", state)
	}
}

func TestDoctorRefusesStoredTokenAcrossExplicitServer(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "state.json"),
		[]byte(`{"deviceId":"dev-1","serverUrl":"http://old.test","token":"old-token"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	check, token := (&CLI{Goos: "linux"}).doctorTokenCheck(Config{
		StateDir: dir, ServerURL: "http://new.test",
	})
	if check.Status != doctorFail || check.Code != "token_origin_mismatch" || token != "" {
		t.Fatalf("doctor token check = %+v token=%q", check, token)
	}
}

func TestStoredTokenWithoutServerURLRefusedForExplicitServer(t *testing.T) {
	t.Setenv("WAYSTATION_SERVER_URL", "")
	t.Setenv("WAYSTATION_PAIR_CODE", "")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "state.json"),
		[]byte(`{"deviceId":"dev-1","token":"old-token"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig([]string{"--state-dir", dir, "--server", "http://new.test"})
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.ServerURLExplicit {
		t.Fatal("--server did not mark ServerURLExplicit")
	}
	if _, err := LoadOrCreateState(cfg); err == nil || !strings.Contains(err.Error(), "no serverUrl") {
		t.Fatalf("explicit server with origin-less token = %v, want refusal", err)
	}
	raw, _, err := readStateFile(dir)
	if err != nil {
		t.Fatal(err)
	}
	if raw.ServerURL != "" || raw.Token != "old-token" {
		t.Fatalf("refusal rewrote state: %+v", raw)
	}
	// Explicitly naming the built-in default server must also refuse.
	cfg, err = LoadConfig([]string{"--state-dir", dir, "--server", "http://127.0.0.1:8080"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreateState(cfg); err == nil {
		t.Fatal("explicit default server reused an origin-less stored token")
	}
	// Unpinned run may use it with the default but must not rewrite the file.
	cfg, err = LoadConfig([]string{"--state-dir", dir})
	if err != nil {
		t.Fatal(err)
	}
	state, err := LoadOrCreateState(cfg)
	if err != nil {
		t.Fatalf("unpinned load: %v", err)
	}
	if state.Token != "old-token" {
		t.Fatalf("unpinned state = %+v", state)
	}
	raw, _, _ = readStateFile(dir)
	if raw.ServerURL != "" || raw.Token != "old-token" {
		t.Fatalf("unpinned load rewrote origin: %+v", raw)
	}
	// Replacement token is allowed and pins the new pair.
	cfg, err = LoadConfig([]string{"--state-dir", dir, "--server", "http://new.test", "--token", "new-token"})
	if err != nil {
		t.Fatal(err)
	}
	state, err = LoadOrCreateState(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if state.ServerURL != "http://new.test" || state.Token != "new-token" {
		t.Fatalf("explicit token state = %+v", state)
	}
	check, token := (&CLI{Goos: "linux"}).doctorTokenCheck(Config{
		StateDir: dir, ServerURL: "http://other.test", ServerURLExplicit: true,
	})
	if check.Status != doctorFail || check.Code != "token_origin_mismatch" || token != "" {
		t.Fatalf("doctor mismatch = %+v token=%q", check, token)
	}
}

func TestPairCodeDoesNotRewriteOriginBeforePairSucceeds(t *testing.T) {
	t.Setenv("WAYSTATION_SERVER_URL", "")
	t.Setenv("WAYSTATION_PAIR_CODE", "")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "state.json"),
		[]byte(`{"deviceId":"dev-1","token":"old-token"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"deviceId":"dev-new","token":"new-token","hostKind":"server"}`)
	}))
	defer server.Close()
	cfg, err := LoadConfig([]string{"--state-dir", dir, "--server", server.URL, "--pair-code", "code"})
	if err != nil {
		t.Fatal(err)
	}
	state, err := LoadOrCreateState(cfg)
	if err != nil {
		t.Fatalf("pre-pair load: %v", err)
	}
	raw, _, _ := readStateFile(dir)
	if raw.ServerURL != "" || raw.Token != "old-token" {
		t.Fatalf("pre-pair load rewrote state: %+v", raw)
	}
	paired, err := Pair(context.Background(), cfg, state)
	if err != nil {
		t.Fatal(err)
	}
	if paired.ServerURL != server.URL || paired.Token != "new-token" {
		t.Fatalf("paired state = %+v", paired)
	}
}

func TestDoctorRefusesOriginlessStoredTokenForExplicitServer(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "state.json"),
		[]byte(`{"deviceId":"dev-1","token":"old-token"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	check, token := (&CLI{Goos: "linux"}).doctorTokenCheck(Config{
		StateDir: dir, ServerURL: "http://new.test", ServerURLExplicit: true,
	})
	if check.Status != doctorFail || check.Code != "token_origin_mismatch" || token != "" {
		t.Fatalf("doctor token check = %+v token=%q", check, token)
	}
}
