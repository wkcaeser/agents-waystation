//go:build !linux && !darwin

package internal

import "os/exec"

func configureACPProcess(cmd *exec.Cmd) {}

func terminateACPProcess(cmd *exec.Cmd) {
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func killACPProcess(cmd *exec.Cmd) {
	terminateACPProcess(cmd)
}
