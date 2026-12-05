package internal

import (
	"os"
	"path/filepath"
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
