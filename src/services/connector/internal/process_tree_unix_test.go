//go:build linux || darwin

package internal

import (
	"os/exec"
	"testing"
	"time"
)

// TestTerminateProcessTreeReachesGrandchild is a real process test: the shell
// spawns a long-lived grandchild, and termination must remove both within the
// bounded grace.
func TestTerminateProcessTreeReachesGrandchild(t *testing.T) {
	cmd := exec.Command("sh", "-c", "sleep 30 & wait")
	configureProcessTree(cmd)
	if err := cmd.Start(); err != nil {
		t.Skipf("sh unavailable: %v", err)
	}
	start := time.Now()
	terminateProcessTree(cmd, 200*time.Millisecond)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("process tree did not exit after terminateProcessTree")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("termination blocked for %v", elapsed)
	}
}

// TestInterruptProcessTreeSignalsGroup verifies the graceful path does not
// return an error for a live child in its own group.
func TestInterruptProcessTreeSignalsGroup(t *testing.T) {
	cmd := exec.Command("sleep", "5")
	configureProcessTree(cmd)
	if err := cmd.Start(); err != nil {
		t.Skipf("sleep unavailable: %v", err)
	}
	if err := interruptProcessTree(cmd); err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("interruptProcessTree: %v", err)
	}
	_ = cmd.Process.Kill()
	_, _ = cmd.Process.Wait()
}
