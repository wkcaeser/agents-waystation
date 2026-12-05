package internal

import (
	"path/filepath"
	"testing"
)

func TestAllowedHostFilePathRestrictsToWorkspaceRoots(t *testing.T) {
	root := t.TempDir()
	r := &Runtime{cfg: Config{WorkspaceRoots: []string{root}}}
	if _, err := r.allowedHostFilePath(filepath.Join(root, "report.txt"), ""); err != nil {
		t.Fatalf("root file rejected: %v", err)
	}
	if _, err := r.allowedHostFilePath("/etc/passwd", ""); err == nil {
		t.Fatal("path outside workspace root accepted")
	}
	if _, err := r.allowedHostFilePath("relative.txt", ""); err == nil {
		t.Fatal("relative path accepted")
	}
}
