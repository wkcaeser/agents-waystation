//go:build !linux

package internal

import "errors"

// codexExternalWriter has no verifiable identity on platforms without the
// Linux procfs, pidfd, and flock semantics used by the takeover path. The zero
// value always means that no external writer was verified.
type codexExternalWriter struct{}

func probeCodexWriter(codexHome, threadID string) (sessionAccessResult, codexExternalWriter) {
	return sessionAccessResult{Status: "unknown"}, codexExternalWriter{}
}

func releaseCodexWriter(writer codexExternalWriter) error {
	return errors.New("codex external writer takeover is unsupported on this platform")
}
