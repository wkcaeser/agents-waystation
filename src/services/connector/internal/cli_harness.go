package internal

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const harnessProbeTimeout = 5 * time.Second

// harnessInfo is the stable `harness list` item. The order of the slice is
// always codex, claude, dsh so scripts can rely on it.
type harnessInfo struct {
	Kind       string `json:"kind"`
	Entry      string `json:"entry"`
	ConfigRoot string `json:"configRoot"`
	Version    string `json:"version"`
	Available  bool   `json:"available"`
	Reason     string `json:"reason"`
}

func (c *CLI) probeHarness(ctx context.Context, cfg Config, kind string) harnessInfo {
	if c.ProbeHarness != nil {
		return c.ProbeHarness(ctx, cfg, kind)
	}
	return defaultHarnessProbe(ctx, cfg, kind)
}

// defaultHarnessProbe only runs `<binary> --version` with a short timeout. It
// never starts a harness, logs in, or executes a control command.
func defaultHarnessProbe(ctx context.Context, cfg Config, kind string) harnessInfo {
	adapter := adapterForKind(kind)
	if adapter == nil || adapter.Probe == nil {
		return harnessInfo{Kind: kind, Reason: "unsupported harness kind"}
	}
	return adapter.Probe(ctx, cfg)
}

// probeBinaryHarness is the shared `<binary> --version` probe used by every
// CLI-backed adapter. It never starts a harness, logs in, or executes control.
func probeBinaryHarness(ctx context.Context, cfg Config, kind, name, configRoot string, env []string) harnessInfo {
	info := harnessInfo{Kind: kind, ConfigRoot: configRoot}
	binary, err := exec.LookPath(name)
	if err != nil {
		info.Reason = name + " CLI is not installed or not in PATH"
		return info
	}
	info.Entry = binary
	probeCtx, cancel := context.WithTimeout(ctx, harnessProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, binary, "--version")
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		if errors.Is(probeCtx.Err(), context.DeadlineExceeded) {
			info.Reason = name + " --version timed out"
		} else {
			info.Reason = name + " --version failed"
		}
		return info
	}
	info.Available = true
	info.Version = strings.TrimSpace(string(out))
	if info.Version == "" {
		info.Version = "unknown"
	}
	return info
}

func (c *CLI) runHarnessList(ctx context.Context, args []string) int {
	const command = "harness list"
	fs, values := newConfigFlagSet("waystation-connector harness list", c.err())
	jsonOut := fs.Bool("json", false, "output JSON envelope")
	filter := fs.String("harness", "", "comma-separated harness kinds to probe")
	fs.Usage = func() {
		fmt.Fprintln(c.err(), "Usage: waystation-connector harness list [--json] [--harness codex,claude,dsh] [flags]")
		fs.PrintDefaults()
	}
	jsonRequested := wantsJSON(args)
	if code := c.parseFlags(fs, args, command, jsonRequested); code >= 0 {
		return code
	}
	cfg, err := values.finalize()
	if err != nil {
		return c.configError(command, *jsonOut, err)
	}
	kinds, err := parseHarnessFilter(*filter)
	if err != nil {
		return c.finish(command, *jsonOut, nil, nil, &cliError{Code: "usage", Message: err.Error()}, exitUsage)
	}
	infos := make([]harnessInfo, 0, len(kinds))
	warnings := make([]string, 0)
	for _, kind := range kinds {
		info := c.probeHarness(ctx, cfg, kind)
		infos = append(infos, info)
		if !info.Available {
			warnings = append(warnings, fmt.Sprintf("%s: %s", info.Kind, info.Reason))
		}
	}
	if !*jsonOut {
		for _, info := range infos {
			status := "missing"
			if info.Available {
				status = "available"
			}
			fmt.Fprintf(c.out(), "%-6s  %-9s  %-20s  %-24s  %s\n",
				info.Kind, status, emptyDash(info.Version), emptyDash(info.Entry), emptyDash(info.ConfigRoot))
			if !info.Available && info.Reason != "" {
				fmt.Fprintf(c.out(), "        %s\n", info.Reason)
			}
		}
	}
	return c.finish(command, *jsonOut, infos, warnings, nil, exitOK)
}

func parseHarnessFilter(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return probeHarnessKinds(), nil
	}
	known := map[string]struct{}{}
	for _, kind := range probeHarnessKinds() {
		known[kind] = struct{}{}
	}
	seen := map[string]struct{}{}
	kinds := make([]string, 0)
	for _, item := range strings.Split(raw, ",") {
		kind := strings.ToLower(strings.TrimSpace(item))
		if kind == "" {
			continue
		}
		if _, ok := known[kind]; !ok {
			return nil, fmt.Errorf("unknown harness %q (expected %s)", kind, strings.Join(probeHarnessKinds(), ", "))
		}
		if _, ok := seen[kind]; ok {
			continue
		}
		seen[kind] = struct{}{}
		kinds = append(kinds, kind)
	}
	if len(kinds) == 0 {
		return nil, errors.New("at least one harness kind is required")
	}
	return kinds, nil
}

func emptyDash(value string) string {
	if strings.TrimSpace(value) == "" {
		return "-"
	}
	return value
}

// configRootExists is a read-only hint used by doctor. It intentionally does
// not create the directory.
func configRootExists(root string) bool {
	if strings.TrimSpace(root) == "" {
		return false
	}
	info, err := os.Stat(filepath.Clean(root))
	return err == nil && info.IsDir()
}
