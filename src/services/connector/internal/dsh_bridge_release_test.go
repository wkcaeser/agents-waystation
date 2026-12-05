package internal

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// Owning the Router is the default, so the vendor rendezvous has to be
// restorable long after this process is gone: install replaces it, uninstall
// gives it back.
func TestDSHBridgeOwnedRouterKeepsDurableBackup(t *testing.T) {
	binary := requireDSHBridgeRouterBinary(t)
	directory := t.TempDir()
	rendezvous := filepath.Join(directory, "connector.json")
	original := `{"version":2,"protocol":"meshcall","instanceId":"vendor","pid":42,"endpoint":{"pipe":"agents-anywhere-router"},"key":"mk_dsh-bridge_original"}`
	if err := os.WriteFile(rendezvous, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	stateDir := t.TempDir()

	transport := newOwnedBridgeTransport(t, rendezvous, stateDir, binary)
	transport.Probe(context.Background(), true)

	backupPath := dshBridgeBackupPath(stateDir)
	backup, err := os.ReadFile(backupPath)
	if err != nil {
		t.Fatalf("no durable backup was kept: %v", err)
	}
	if saved := savedRendezvous(t, backup); saved != original {
		t.Fatalf("backup holds %q, want the vendor document", saved)
	}
	if info, statErr := os.Stat(backupPath); statErr == nil && runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("backup mode = %v, want owner-only", info.Mode().Perm())
	}

	transport.Close()
	restored, err := os.ReadFile(rendezvous)
	if err != nil || string(restored) != original {
		t.Fatalf("stop did not restore the vendor rendezvous: %v %s", err, restored)
	}

	// After a clean stop the file is already the vendor's again, so release has
	// nothing to write; it still drops the backup it no longer needs.
	result, err := releaseDSHBridgeRendezvous(Config{StateDir: stateDir, DSHBridgeRendezvous: rendezvous})
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	if !result.Backup || result.Restored {
		t.Fatalf("release result = %+v, want backup found and nothing restored", result)
	}
	if _, err := os.Stat(backupPath); !os.IsNotExist(err) {
		t.Fatalf("release kept the backup: %v", err)
	}
}

func TestDSHBridgeOwnedRouterBackupIsCapturedOnce(t *testing.T) {
	binary := requireDSHBridgeRouterBinary(t)
	directory := t.TempDir()
	rendezvous := filepath.Join(directory, "connector.json")
	first := `{"version":2,"protocol":"meshcall","instanceId":"vendor","pid":42,"endpoint":{"pipe":"aa-router"},"key":"mk_dsh-bridge_first"}`
	if err := os.WriteFile(rendezvous, []byte(first), 0o600); err != nil {
		t.Fatal(err)
	}
	stateDir := t.TempDir()
	backupPath := dshBridgeBackupPath(stateDir)

	firstTransport := newOwnedBridgeTransport(t, rendezvous, stateDir, binary)
	firstTransport.Probe(context.Background(), true)
	firstTransport.Close()

	// The vendor Connector republishes with a rotated key between takeovers.
	second := `{"version":2,"protocol":"meshcall","instanceId":"vendor","pid":43,"endpoint":{"pipe":"aa-router"},"key":"mk_dsh-bridge_second"}`
	if err := os.WriteFile(rendezvous, []byte(second), 0o600); err != nil {
		t.Fatal(err)
	}
	secondTransport := newOwnedBridgeTransport(t, rendezvous, stateDir, binary)
	secondTransport.Probe(context.Background(), true)
	secondTransport.Close()

	backup, err := os.ReadFile(backupPath)
	if err != nil {
		t.Fatal(err)
	}
	if saved := savedRendezvous(t, backup); saved != first {
		t.Fatalf("backup was overwritten by a later takeover: %q", saved)
	}
	if restored, _ := os.ReadFile(rendezvous); string(restored) != second {
		t.Fatalf("stop restored %s, want the most recent vendor document", restored)
	}
}

func TestDSHBridgeReleaseRestoresAfterUncleanExit(t *testing.T) {
	binary := requireDSHBridgeRouterBinary(t)
	directory := t.TempDir()
	rendezvous := filepath.Join(directory, "connector.json")
	original := `{"version":2,"protocol":"meshcall","instanceId":"vendor","pid":42,"endpoint":{"pipe":"aa-router"},"key":"mk_dsh-bridge_original"}`
	if err := os.WriteFile(rendezvous, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	stateDir := t.TempDir()

	// Simulate a Connector that never ran its stop path: the rendezvous still
	// points at Waystation's Router when uninstall releases it.
	transport := newOwnedBridgeTransport(t, rendezvous, stateDir, binary)
	transport.Probe(context.Background(), true)

	result, err := releaseDSHBridgeRendezvous(Config{StateDir: stateDir, DSHBridgeRendezvous: rendezvous})
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	if !result.Restored {
		t.Fatalf("release result = %+v, want a restore", result)
	}
	if restored, _ := os.ReadFile(rendezvous); string(restored) != original {
		t.Fatalf("release restored %s", restored)
	}
}

func TestDSHBridgeReleaseLeavesAnotherOwnersFileAlone(t *testing.T) {
	directory := t.TempDir()
	rendezvous := filepath.Join(directory, "connector.json")
	stateDir := t.TempDir()
	original := `{"version":2,"protocol":"meshcall","instanceId":"vendor","pid":42,"endpoint":{"pipe":"aa-router"},"key":"mk_dsh-bridge_original"}`
	if err := os.MkdirAll(filepath.Dir(dshBridgeBackupPath(stateDir)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dshBridgeBackupPath(stateDir), []byte(`{"version":1,"capturedAt":"2026-11-10T00:00:00Z","mode":384,"rendezvous":`+quoteJSON(original)+`}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// A different live owner published since; restoring a stale copy would
	// break its Router, so only the backup is dropped.
	other := `{"version":2,"protocol":"meshcall","instanceId":"other","pid":44,"endpoint":{"pipe":"other-router"},"key":"mk_dsh-bridge_other"}`
	if err := os.WriteFile(rendezvous, []byte(other), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := releaseDSHBridgeRendezvous(Config{StateDir: stateDir, DSHBridgeRendezvous: rendezvous})
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	if result.Restored {
		t.Fatal("release overwrote another owner's rendezvous")
	}
	if current, _ := os.ReadFile(rendezvous); string(current) != other {
		t.Fatalf("rendezvous = %s, want the other owner's document", current)
	}
	if _, err := os.Stat(dshBridgeBackupPath(stateDir)); !os.IsNotExist(err) {
		t.Fatal("release kept a stale backup")
	}
}

// savedRendezvous reads the document out of the on-disk backup wrapper.
func savedRendezvous(t *testing.T, raw []byte) string {
	t.Helper()
	var document dshBridgeBackupDocument
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatalf("backup is not valid JSON: %v", err)
	}
	return document.Rendezvous
}

func quoteJSON(value string) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return `""`
	}
	return string(encoded)
}
