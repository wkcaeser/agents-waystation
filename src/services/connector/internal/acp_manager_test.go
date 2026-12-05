package internal

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestACPManagerMultipleAgentsUniqueDescriptors(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	configPath := filepath.Join(t.TempDir(), "acp.json")
	data := acpConfigJSON(t, map[string]any{
		"agents": []map[string]any{
			{"name": "pi", "displayName": "Pi", "command": []string{executable, "-test.run=^$"}, "cwd": root,
				"env": map[string]string{"WAYSTATION_ACP_FAKE_SERVER": "1", "ACP_FAKE_SCENARIO": "full"}},
			{"name": "other", "displayName": "Other", "command": []string{executable, "-test.run=^$"}, "cwd": root,
				"env": map[string]string{"WAYSTATION_ACP_FAKE_SERVER": "1", "ACP_FAKE_SCENARIO": "no_list"}},
		},
	})
	if err := os.WriteFile(configPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	manager, err := LoadACPManager(Config{ACPConfig: configPath, WorkspaceRoots: []string{root}},
		ACPAdapterOptions{DeviceID: "dev-manager", Logger: logger, Notices: NewNoticeManager()})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	descriptors := manager.Descriptors(ctx)
	if len(descriptors) != 2 {
		t.Fatalf("descriptors = %d, want 2", len(descriptors))
	}
	ids := map[string]struct{}{}
	roots := map[string]struct{}{}
	for index, descriptor := range descriptors {
		if _, duplicate := ids[descriptor.GetHarnessId()]; duplicate {
			t.Fatalf("duplicate harness id %q", descriptor.GetHarnessId())
		}
		ids[descriptor.GetHarnessId()] = struct{}{}
		if _, duplicate := roots[descriptor.GetRootHint()]; duplicate {
			t.Fatalf("duplicate root hint %q", descriptor.GetRootHint())
		}
		roots[descriptor.GetRootHint()] = struct{}{}
		adapters := manager.Adapters()
		if adapters[index].Entry() != "acp-"+adapters[index].Name() {
			t.Fatalf("entry = %q name=%q", adapters[index].Entry(), adapters[index].Name())
		}
	}
	if manager.AdapterForHarness(descriptors[0].GetHarnessId()) == nil {
		t.Fatal("harness lookup failed")
	}
	scan, err := manager.Scan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.Harnesses) != 2 || len(scan.Sessions) < 2 {
		t.Fatalf("scan = %d harnesses, %d sessions", len(scan.Harnesses), len(scan.Sessions))
	}
}
