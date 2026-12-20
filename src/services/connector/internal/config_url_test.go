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
