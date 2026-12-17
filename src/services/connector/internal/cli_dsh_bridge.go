package internal

import (
	"fmt"
	"os"
	"strings"
)

// dshBridgeReleaseData is the JSON envelope for `dsh-bridge release`.
type dshBridgeReleaseData struct {
	DryRun   bool   `json:"dryRun"`
	Backup   bool   `json:"backup"`
	Restored bool   `json:"restored"`
	Path     string `json:"path"`
}

// runDSHBridgeRelease hands the DSH Desktop rendezvous back to whichever plugin
// owner was there before Waystation installed. Owning the Router is the default,
// so uninstall needs a path that works when the Connector is already gone: it
// restores the durable copy taken at the first takeover.
func (c *CLI) runDSHBridgeRelease(args []string) int {
	const command = "dsh-bridge release"
	fs, values := newConfigFlagSet("waystation-connector dsh-bridge release", c.err())
	dryRun := fs.Bool("dry-run", false, "report what would be restored without writing")
	jsonOut := fs.Bool("json", false, "output JSON envelope")
	fs.Usage = func() {
		fmt.Fprintln(c.err(), "Usage: waystation-connector dsh-bridge release [--dry-run] [--json] [flags]")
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
	path := dshBridgeReleasePath(cfg)
	data := dshBridgeReleaseData{DryRun: *dryRun, Path: path}
	if _, statErr := os.Stat(dshBridgeBackupPath(cfg.StateDir)); statErr == nil {
		data.Backup = true
	}
	if *dryRun {
		if !*jsonOut {
			if data.Backup {
				fmt.Fprintf(c.out(), "would restore %s from %s\n", path, dshBridgeBackupPath(cfg.StateDir))
			} else {
				fmt.Fprintf(c.out(), "no saved vendor rendezvous for %s\n", path)
			}
		}
		return c.finish(command, *jsonOut, data, nil, nil, exitOK)
	}
	result, releaseErr := releaseDSHBridgeRendezvous(cfg)
	data.Backup, data.Restored, data.Path = result.Backup, result.Restored, result.Path
	if releaseErr != nil {
		return c.finish(command, *jsonOut, data, nil, &cliError{
			Code: "release_failed", Message: releaseErr.Error(),
		}, exitInternal)
	}
	if !*jsonOut {
		switch {
		case result.Restored:
			fmt.Fprintf(c.out(), "restored the previous DSH Desktop rendezvous: %s\n", result.Path)
		case result.Backup:
			fmt.Fprintf(c.out(), "another owner already published %s; kept its file and dropped the saved copy\n", result.Path)
		default:
			fmt.Fprintf(c.out(), "no saved vendor rendezvous; nothing to restore\n")
		}
	}
	return c.finish(command, *jsonOut, data, nil, nil, exitOK)
}

// dshBridgeReleasePath mirrors the rendezvous path an owned Router would use.
func dshBridgeReleasePath(cfg Config) string {
	if path := strings.TrimSpace(cfg.DSHBridgeRendezvous); path != "" {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	return dshBridgeDefaultRendezvousPath(home)
}
