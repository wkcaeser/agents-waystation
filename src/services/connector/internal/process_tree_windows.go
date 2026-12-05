//go:build windows

package internal

import (
	"context"
	"os/exec"
	"time"
)

// configureProcessTree is a no-op: taskkill /T walks the child tree from the
// parent pid and does not need a job object or a new process group.
func configureProcessTree(cmd *exec.Cmd) {}

// interruptProcessTree asks Windows to close the tree without forcing it. Most
// console children ignore WM_CLOSE, so callers that need a guarantee follow up
// with terminateProcessTree after their own grace period.
func interruptProcessTree(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	return taskkillExec(context.Background(), taskkillArgs(cmd.Process.Pid, false)...)
}

// terminateProcessTree performs the bounded graceful → forced tree kill and
// falls back to Kill for the direct child.
func terminateProcessTree(cmd *exec.Cmd, grace time.Duration) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	terminateTreeTaskkill(cmd.Process.Pid, grace, taskkillExec, time.Sleep, cmd.Process.Kill)
}
