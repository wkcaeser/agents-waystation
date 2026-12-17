//go:build !linux && !darwin && !windows

package internal

import "os"

func stateDirOwnerMismatch(os.FileInfo) bool { return false }

func currentUserIsRoot() bool { return false }
