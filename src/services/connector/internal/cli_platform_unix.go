//go:build linux || darwin

package internal

import (
	"os"
	"syscall"
)

func stateDirOwnerMismatch(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return int(stat.Uid) != os.Geteuid()
}

func currentUserIsRoot() bool { return os.Geteuid() == 0 }
