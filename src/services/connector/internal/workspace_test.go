package internal

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEnsureWorkspaceForCreate(t *testing.T) {
	root := t.TempDir()
	runtime := &Runtime{cfg: Config{WorkspaceRoots: []string{root}}}

	created := filepath.Join(root, "new-workspace")
	if err := runtime.ensureWorkspaceForCreate(created); err != nil {
		t.Fatalf("create inside root: %v", err)
	}
	if info, err := os.Stat(created); err != nil || !info.IsDir() {
		t.Fatalf("workspace not created: %v", err)
	}
	if err := runtime.ensureWorkspaceForCreate(filepath.Join(root, "parent", "nested")); err != nil {
		t.Fatalf("recursive create inside root: %v", err)
	}
	outside := filepath.Join(filepath.Dir(root), "outside-workspace")
	if err := runtime.ensureWorkspaceForCreate(outside); err == nil {
		t.Fatal("create outside configured roots should be rejected")
	}
}
