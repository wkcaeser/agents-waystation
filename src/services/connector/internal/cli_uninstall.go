package internal

import (
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

// runSelfUninstall is the manual counterpart of the Server-driven uninstall.
// It is also the safe way to inspect what remote removal would do:
//
//	waystation-connector self-uninstall --dry-run
//	waystation-connector self-uninstall --yes
func (c *CLI) runSelfUninstall(args []string) int {
	fs := flag.NewFlagSet("waystation-connector self-uninstall", flag.ContinueOnError)
	fs.SetOutput(c.err())
	dryRun := fs.Bool("dry-run", false, "print what would be removed")
	yes := fs.Bool("yes", false, "actually remove the Connector")
	jsonOut := fs.Bool("json", false, "output JSON")
	stateDir := fs.String("state-dir", defaultStateDir(), "connector state directory")
	fs.Usage = func() {
		fmt.Fprintln(c.err(), "Usage: waystation-connector self-uninstall [--dry-run] [--yes] [--json] [--state-dir DIR]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	plan := buildSelfUninstallPlan(Config{StateDir: *stateDir})
	mode := "manual"
	if plan.Container {
		mode = "container"
	} else if len(plan.Units) > 0 {
		mode = "systemd"
	}
	if *jsonOut {
		payload := map[string]any{
			"mode": mode, "container": plan.Container, "containerId": plan.ContainerID,
			"stateDir": plan.StateDir, "binary": plan.Binary, "units": plan.Units,
			"willRemoveStateDir": removeConnectorStateDirWouldSucceed(plan.StateDir),
		}
		data, _ := json.Marshal(payload)
		fmt.Fprintln(c.out(), string(data))
	} else {
		fmt.Fprintf(c.out(), "mode:       %s\n", mode)
		if plan.ContainerID != "" {
			fmt.Fprintf(c.out(), "container:  %s\n", plan.ContainerID)
		}
		for _, unit := range plan.Units {
			fmt.Fprintf(c.out(), "unit:       %s\n", unit)
		}
		fmt.Fprintf(c.out(), "state dir:  %s\n", plan.StateDir)
		fmt.Fprintf(c.out(), "binary:     %s\n", plan.Binary)
	}
	if *dryRun {
		return exitOK
	}
	if !*yes {
		fmt.Fprintln(c.err(), "refusing to remove without --yes (use --dry-run to inspect)")
		return exitUsage
	}
	executeSelfUninstall(plan, slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))
	return exitOK
}

// removeConnectorStateDirWouldSucceed applies the same guards as the real
// removal so the dry-run reports whether the state directory is eligible.
func removeConnectorStateDirWouldSucceed(dir string) bool {
	clean := filepath.Clean(strings.TrimSpace(dir))
	if clean == "" || clean == "/" || clean == "." || clean == ".." {
		return false
	}
	return strings.Contains(clean, "waystation")
}
