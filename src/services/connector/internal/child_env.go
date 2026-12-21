package internal

import (
	"os"
	"strings"
)

// waystationEnvPrefix marks the connector's own control-plane environment. The
// token, pair code and other deployment settings are read by this process; a
// child agent must never inherit them (a prompt-injected tool could read its
// own environment and exfiltrate the connector token).
const waystationEnvPrefix = "WAYSTATION_"

// filterControlPlaneEnv removes WAYSTATION_* variables from an environment
// slice while preserving everything else (PATH, HOME, user API keys, locale,
// proxies). It is the single filtering primitive behind childProcessEnv.
func filterControlPlaneEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, item := range env {
		key := item
		if index := strings.IndexByte(item, '='); index >= 0 {
			key = item[:index]
		}
		// Environment variable names are case-insensitive on Windows; match the
		// control-plane prefix case-insensitively on every platform so a
		// mixed/lower-case `WAYSTATION_*` entry cannot bypass the filter.
		if strings.HasPrefix(strings.ToUpper(key), waystationEnvPrefix) {
			continue
		}
		out = append(out, item)
	}
	return out
}

// childProcessEnv returns the environment for every spawned agent/ACP process:
// the connector's environment without WAYSTATION_* control-plane variables.
// Harness-specific helpers (codexEnv, claudeEnv, dshEnv, acpEnvironment, ...)
// layer their own overrides on top of this base.
func childProcessEnv() []string {
	return filterControlPlaneEnv(os.Environ())
}
