package internal

import "strings"

// A Native Store is the durable source of truth for one agent family: for
// example ~/.claude for Claude Code, ~/.codex/sessions for Codex, or
// ~/.dsh/sessions for DSH. Drivers (CLI/app-server, ACP, Web control) execute
// operations against that store but never publish a second Harness or a second
// session projection.
//
// resolveHarnessDrivers folds ACP drivers whose agent name maps to a native
// Harness family (claude/codex/dsh) into that native Harness:
//   - the ACP descriptor disappears from the host catalog;
//   - the native descriptor advertises the union of the native and ACP
//     capabilities;
//   - ACP sessions are dropped from the scan: the native file parser owns the
//     canonical session catalog, so ACP session/list never creates a second
//     session id or a file-less projection that could later switch dialect.
//
// ACP agents without a native file-backed Harness (for example a standalone
// Gemini ACP agent) stay exposed as their own ACP Harness.
func resolveHarnessDrivers(scan *ScanResult, deviceID string) {
	if scan == nil {
		return
	}
	nativeByKind := make(map[string]*HarnessDescriptor)
	for _, harness := range scan.Harnesses {
		if harness == nil || harness.Kind == "acp" {
			continue
		}
		kind := strings.ToLower(strings.TrimSpace(harness.Kind))
		if kind == "" {
			continue
		}
		if _, exists := nativeByKind[kind]; !exists {
			nativeByKind[kind] = harness
		}
	}
	if len(nativeByKind) == 0 {
		return
	}

	boundACP := make(map[string]*HarnessDescriptor)
	for _, harness := range scan.Harnesses {
		if harness == nil || harness.Kind != "acp" || harness.HarnessId == "" {
			continue
		}
		agentName := strings.TrimPrefix(strings.TrimSpace(harness.RootHint), "acp:")
		native := nativeByKind[acpFamilyKind(agentName)]
		if native == nil {
			continue
		}
		mergeDriverCapabilities(native, harness)
		boundACP[harness.HarnessId] = native
	}
	if len(boundACP) == 0 {
		return
	}

	harnesses := make([]*HarnessDescriptor, 0, len(scan.Harnesses))
	for _, harness := range scan.Harnesses {
		if harness != nil && harness.Kind == "acp" {
			if _, bound := boundACP[harness.HarnessId]; bound {
				continue
			}
		}
		harnesses = append(harnesses, harness)
	}
	scan.Harnesses = harnesses
	if len(harnesses) > 0 {
		scan.Harness = harnesses[0]
		// Prefer the native family descriptor as the legacy single-harness
		// pointer when it is present.
		for _, harness := range harnesses {
			if harness != nil && harness.Kind != "acp" {
				scan.Harness = harness
				break
			}
		}
	}

	sessions := make([]*ParsedSession, 0, len(scan.Sessions))
	byID := make(map[string]*ParsedSession, len(scan.ByID))
	for _, session := range scan.Sessions {
		if session == nil {
			continue
		}
		if session.HarnessKind != "acp" {
			sessions = append(sessions, session)
			if session.SessionID != "" {
				if previous := scan.ByID[session.SessionID]; previous != nil {
					byID[session.SessionID] = previous
				} else {
					byID[session.SessionID] = session
				}
			}
			continue
		}
		if _, bound := boundACP[session.HarnessID]; bound {
			// The native file parser owns this family's sessions; drop the ACP
			// projection rather than inventing a second session identity.
			continue
		}
		// Standalone ACP agent: keep its own session identity.
		sessions = append(sessions, session)
		byID[session.SessionID] = session
	}
	scan.Sessions = sessions
	scan.ByID = byID
}

func acpFamilyKind(agentName string) string {
	name := strings.ToLower(strings.TrimSpace(agentName))
	switch name {
	case "claude", "claude-code", "claude_code":
		return "claude"
	case "codex", "codex-cli", "codex_cli":
		return "codex"
	case "dsh", "deepseek", "deepseek-harness", "deepseek_harness":
		return "dsh"
	default:
		return name
	}
}

func mergeDriverCapabilities(native, driver *HarnessDescriptor) {
	if native == nil || driver == nil {
		return
	}
	if native.NativeCapabilities == nil {
		native.NativeCapabilities = append([]string(nil), native.Capabilities...)
	}
	seen := make(map[string]struct{}, len(native.Capabilities)+len(driver.Capabilities))
	merged := make([]string, 0, len(native.Capabilities)+len(driver.Capabilities))
	for _, capability := range native.Capabilities {
		if capability == "" {
			continue
		}
		if _, ok := seen[capability]; ok {
			continue
		}
		seen[capability] = struct{}{}
		merged = append(merged, capability)
	}
	for _, capability := range driver.Capabilities {
		if capability == "" {
			continue
		}
		if _, ok := seen[capability]; ok {
			continue
		}
		seen[capability] = struct{}{}
		merged = append(merged, capability)
	}
	native.Capabilities = merged
	if driver.ConfigRevision != "" {
		driverRevision := "driver:" + driver.HarnessId + ":" + driver.ConfigRevision
		if native.ConfigRevision == "" {
			native.ConfigRevision = driverRevision
		} else if !strings.Contains(native.ConfigRevision, driverRevision) {
			native.ConfigRevision += "+" + driverRevision
		}
	}
}
