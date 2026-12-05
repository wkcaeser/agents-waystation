//go:build !linux && !darwin

package internal

import "os"

// Platforms without a portable stdlib file identity fall back to the
// prefix/tail content fingerprints persisted in file_offsets.
func fileIdentity(info os.FileInfo) string { return "" }
