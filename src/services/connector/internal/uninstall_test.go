package internal

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRemoveConnectorStateDirRefusesUnsafePaths(t *testing.T) {
	for _, dir := range []string{"", "/", ".", "..", "/home"} {
		if err := removeConnectorStateDir(dir); err == nil {
			t.Fatalf("removeConnectorStateDir(%q) = nil, want refusal", dir)
		}
	}
}

func TestRemoveConnectorStateDirRemovesWaystationState(t *testing.T) {
	base := t.TempDir()
	stateDir := filepath.Join(base, ".waystation", "connector")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "state.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := removeConnectorStateDir(stateDir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
		t.Fatalf("state dir still exists: %v", err)
	}
}

func TestProcessAncestorsIncludesSelf(t *testing.T) {
	ancestors := processAncestors()
	if !ancestors[os.Getpid()] {
		t.Fatal("processAncestors must include the current process")
	}
}
