//go:build linux || darwin

package internal

import (
	"os/exec"
	"syscall"
	"time"
)

// configureProcessTree puts the child in its own process group so a later
// signal reaches every helper it spawns. It must be called before Start.
func configureProcessTree(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// interruptProcessTree delivers a graceful interrupt to the whole group,
// falling back to the direct child when the group signal cannot be delivered.
func interruptProcessTree(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	pid := cmd.Process.Pid
	if err := syscall.Kill(-pid, syscall.SIGINT); err == nil {
		return nil
	}
	return cmd.Process.Signal(syscall.SIGINT)
}

// terminateProcessTree sends SIGTERM to the group, waits up to grace for it to
// exit, then SIGKILLs the group and finally calls Kill as a last resort. The
// wait is bounded by processTreeMaxGrace.
func terminateProcessTree(cmd *exec.Cmd, grace time.Duration) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	grace = clampProcessGrace(grace)
	pid := cmd.Process.Pid
	if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil {
		_ = cmd.Process.Signal(syscall.SIGTERM)
	}
	waitProcessGroupGone(pid, grace)
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	_ = cmd.Process.Kill()
}

// waitProcessGroupGone polls the process group until it disappears or the
// bounded grace elapses.
func waitProcessGroupGone(pgid int, grace time.Duration) {
	if grace <= 0 {
		return
	}
	deadline := time.Now().Add(grace)
	for {
		if err := syscall.Kill(-pgid, 0); err != nil {
			return
		}
		if time.Now().After(deadline) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
}
