package internal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const serviceUnitName = "waystation-connector.service"

type serviceInstallData struct {
	Platform string   `json:"platform"`
	Path     string   `json:"path"`
	Content  string   `json:"content"`
	DryRun   bool     `json:"dryRun"`
	System   bool     `json:"system"`
	Written  bool     `json:"written"`
	Commands []string `json:"commands"`
	StateDir string   `json:"stateDir"`
}

type serviceUninstallData struct {
	Platform string `json:"platform"`
	Path     string `json:"path"`
	DryRun   bool   `json:"dryRun"`
	System   bool   `json:"system"`
	Existed  bool   `json:"existed"`
	Removed  bool   `json:"removed"`
	// DSHBridgeRestored reports that uninstall handed the DSH Desktop
	// rendezvous back to the owner Waystation replaced.
	DSHBridgeRestored bool     `json:"dshBridgeRestored"`
	Commands          []string `json:"commands"`
	StateDir          string   `json:"stateDir"`
}

func (c *CLI) runServiceInstall(ctx context.Context, args []string) int {
	const command = "service install"
	fs, values := newConfigFlagSet("waystation-connector service install", c.err())
	dryRun := fs.Bool("dry-run", false, "print the unit without writing it")
	now := fs.Bool("now", false, "run systemctl daemon-reload and enable --now")
	system := fs.Bool("system", false, "install a system unit (requires root)")
	jsonOut := fs.Bool("json", false, "output JSON envelope")
	fs.Usage = func() {
		fmt.Fprintln(c.err(), "Usage: waystation-connector service install [--dry-run] [--now] [--system] [--json] [flags]")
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
	platform := c.goos()
	if platform != "linux" {
		return c.finish(command, *jsonOut, nil, nil, &cliError{
			Code: "unsupported_platform", Message: servicePlatformHint(platform, "install"),
		}, exitUnsupported)
	}
	if *system && !currentUserIsRoot() {
		return c.finish(command, *jsonOut, nil, nil, &cliError{
			Code: "requires_root", Message: "system-level install requires root; use the default user-level install",
		}, exitUnsupported)
	}
	binary, err := c.serviceBinary()
	if err != nil {
		return c.finish(command, *jsonOut, nil, nil, &cliError{
			Code: "executable_error", Message: "could not determine the connector executable path",
		}, exitInternal)
	}
	path, err := serviceUnitPath(*system)
	if err != nil {
		return c.finish(command, *jsonOut, nil, nil, &cliError{
			Code: "unit_path_error", Message: "could not determine the systemd user unit directory",
		}, exitInternal)
	}
	content := renderSystemdUnit(cfg, binary, *system)
	commands := []string{
		strings.Join(systemctlCommand(*system, "daemon-reload"), " "),
		strings.Join(systemctlCommand(*system, "enable", "--now", serviceUnitName), " "),
	}
	data := serviceInstallData{
		Platform: platform, Path: path, Content: content, DryRun: *dryRun,
		System: *system, Commands: commands, StateDir: cfg.StateDir,
	}
	if *dryRun {
		if !*jsonOut {
			fmt.Fprintf(c.out(), "unit path: %s\n", path)
			fmt.Fprintln(c.out(), "unit content:")
			fmt.Fprint(c.out(), content)
			fmt.Fprintln(c.out(), "enable commands:")
			for _, command := range commands {
				fmt.Fprintf(c.out(), "  %s\n", command)
			}
		}
		return c.finish(command, *jsonOut, data, nil, nil, exitOK)
	}
	warnings, written, err := writeServiceUnit(path, content)
	if err != nil {
		return c.finish(command, *jsonOut, data, warnings, &cliError{
			Code: "write_unit_failed", Message: "could not write " + path,
		}, exitInternal)
	}
	data.Written = written
	if *now {
		for _, call := range [][]string{
			systemctlCommand(*system, "daemon-reload"),
			systemctlCommand(*system, "enable", "--now", serviceUnitName),
		} {
			if err := c.runSystemctl(ctx, call); err != nil {
				return c.finish(command, *jsonOut, data, warnings, &cliError{
					Code: "systemctl_failed", Message: "systemctl failed: " + err.Error(),
				}, exitInternal)
			}
		}
	}
	if !*jsonOut {
		fmt.Fprintf(c.out(), "wrote %s\n", path)
		fmt.Fprintln(c.out(), "systemctl commands:")
		for _, command := range commands {
			fmt.Fprintf(c.out(), "  %s\n", command)
		}
	}
	return c.finish(command, *jsonOut, data, warnings, nil, exitOK)
}

func (c *CLI) runServiceUninstall(ctx context.Context, args []string) int {
	const command = "service uninstall"
	fs, values := newConfigFlagSet("waystation-connector service uninstall", c.err())
	dryRun := fs.Bool("dry-run", false, "print what would be removed")
	now := fs.Bool("now", false, "run systemctl disable --now")
	system := fs.Bool("system", false, "remove a system unit (requires root)")
	jsonOut := fs.Bool("json", false, "output JSON envelope")
	fs.Usage = func() {
		fmt.Fprintln(c.err(), "Usage: waystation-connector service uninstall [--dry-run] [--now] [--system] [--json] [flags]")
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
	platform := c.goos()
	if platform != "linux" {
		return c.finish(command, *jsonOut, nil, nil, &cliError{
			Code: "unsupported_platform", Message: servicePlatformHint(platform, "uninstall"),
		}, exitUnsupported)
	}
	if *system && !currentUserIsRoot() {
		return c.finish(command, *jsonOut, nil, nil, &cliError{
			Code: "requires_root", Message: "system-level uninstall requires root; use the default user-level uninstall",
		}, exitUnsupported)
	}
	path, err := serviceUnitPath(*system)
	if err != nil {
		return c.finish(command, *jsonOut, nil, nil, &cliError{
			Code: "unit_path_error", Message: "could not determine the systemd user unit directory",
		}, exitInternal)
	}
	_, statErr := os.Stat(path)
	existed := statErr == nil
	commands := []string{strings.Join(systemctlCommand(*system, "disable", "--now", serviceUnitName), " ")}
	data := serviceUninstallData{
		Platform: platform, Path: path, DryRun: *dryRun, System: *system,
		Existed: existed, Commands: commands, StateDir: cfg.StateDir,
	}
	if *dryRun {
		if !*jsonOut {
			if existed {
				fmt.Fprintf(c.out(), "would remove %s\n", path)
			} else {
				fmt.Fprintf(c.out(), "unit not found: %s\n", path)
			}
			fmt.Fprintf(c.out(), "would keep state directory %s\n", cfg.StateDir)
		}
		return c.finish(command, *jsonOut, data, nil, nil, exitOK)
	}
	warnings := make([]string, 0)
	if *now {
		if err := c.runSystemctl(ctx, systemctlCommand(*system, "disable", "--now", serviceUnitName)); err != nil {
			warnings = append(warnings, "systemctl disable failed: "+err.Error())
		}
	}
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			warnings = append(warnings, "unit file was already absent")
		} else {
			return c.finish(command, *jsonOut, data, warnings, &cliError{
				Code: "remove_unit_failed", Message: "could not remove " + path,
			}, exitInternal)
		}
	} else {
		data.Removed = true
	}
	// Owning the DSH Desktop Bridge Router is the default, so uninstall has to
	// hand the plugin rendezvous back; the service is stopped above, which
	// leaves only the durable copy Waystation took at the first takeover.
	release, releaseErr := releaseDSHBridgeRendezvous(cfg)
	if releaseErr != nil {
		warnings = append(warnings, "DSH Desktop rendezvous was not released: "+releaseErr.Error())
	} else if release.Restored {
		data.DSHBridgeRestored = true
	}
	if !*jsonOut {
		if data.Removed {
			fmt.Fprintf(c.out(), "removed %s\n", path)
		} else {
			fmt.Fprintf(c.out(), "unit not found: %s\n", path)
		}
		fmt.Fprintf(c.out(), "systemctl command: %s\n", commands[0])
		fmt.Fprintf(c.out(), "state directory kept: %s\n", cfg.StateDir)
		if data.DSHBridgeRestored {
			fmt.Fprintln(c.out(), "restored the previous DSH Desktop Bridge rendezvous")
		}
	}
	return c.finish(command, *jsonOut, data, warnings, nil, exitOK)
}

func (c *CLI) serviceBinary() (string, error) {
	if strings.TrimSpace(c.ExecutablePath) != "" {
		return filepath.Abs(c.ExecutablePath)
	}
	binary, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.Abs(binary)
}

func serviceUnitPath(system bool) (string, error) {
	if system {
		return filepath.Join("/etc/systemd/system", serviceUnitName), nil
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
		return filepath.Join(xdg, "systemd", "user", serviceUnitName), nil
	}
	configDir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(configDir, "systemd", "user", serviceUnitName), nil
}

func renderSystemdUnit(cfg Config, binary string, system bool) string {
	wantedBy := "default.target"
	if system {
		wantedBy = "multi-user.target"
	}
	args := []string{
		binary, "run",
		"--state-dir", cfg.StateDir,
		"--server", cfg.ServerURL,
		"--host-kind", cfg.HostKind,
	}
	quoted := make([]string, 0, len(args))
	for _, arg := range args {
		quoted = append(quoted, systemdQuote(arg))
	}
	var builder strings.Builder
	builder.WriteString("[Unit]\n")
	builder.WriteString("Description=Agents Waystation Connector\n")
	builder.WriteString("After=network-online.target\n")
	builder.WriteString("Wants=network-online.target\n\n")
	builder.WriteString("[Service]\n")
	builder.WriteString("Type=simple\n")
	builder.WriteString("ExecStart=")
	builder.WriteString(strings.Join(quoted, " "))
	builder.WriteString("\nRestart=on-failure\n")
	builder.WriteString("RestartSec=5s\n")
	builder.WriteString("KillSignal=SIGTERM\n")
	builder.WriteString("TimeoutStopSec=30s\n\n")
	builder.WriteString("[Install]\n")
	builder.WriteString("WantedBy=")
	builder.WriteString(wantedBy)
	builder.WriteString("\n")
	return builder.String()
}

func systemdQuote(value string) string {
	if value == "" {
		return `""`
	}
	safe := true
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case strings.ContainsRune("/._-:@+", r):
		default:
			safe = false
		}
		if !safe {
			break
		}
	}
	if safe {
		return value
	}
	escaped := strings.ReplaceAll(value, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	escaped = strings.ReplaceAll(escaped, "%", `%%`)
	escaped = strings.ReplaceAll(escaped, "$", "$$")
	return `"` + escaped + `"`
}

func writeServiceUnit(path, content string) (warnings []string, written bool, err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, false, err
	}
	if existing, readErr := os.ReadFile(path); readErr == nil {
		if bytes.Equal(existing, []byte(content)) {
			return []string{"unit file is unchanged"}, false, nil
		}
		if backupErr := os.WriteFile(path+".bak", existing, 0o644); backupErr != nil {
			return nil, false, backupErr
		}
		warnings = append(warnings, "existing unit backed up to "+path+".bak")
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return nil, false, readErr
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
		return warnings, false, err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return warnings, false, err
	}
	return warnings, true, nil
}

func systemctlCommand(system bool, action ...string) []string {
	args := []string{"systemctl"}
	if !system {
		args = append(args, "--user")
	}
	return append(args, action...)
}

func (c *CLI) runSystemctl(ctx context.Context, command []string) error {
	if len(command) == 0 {
		return nil
	}
	if c.RunCommand != nil {
		return c.RunCommand(ctx, command[0], command[1:]...)
	}
	return defaultRunCommand(ctx, command[0], command[1:]...)
}

func defaultRunCommand(ctx context.Context, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		message := strings.TrimSpace(string(out))
		if message == "" {
			return fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
		}
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, message)
	}
	return nil
}

func servicePlatformHint(platform, action string) string {
	switch platform {
	case "darwin":
		return fmt.Sprintf("service %s is not implemented on macOS; create a launchd agent under ~/Library/LaunchAgents (target)", action)
	case "windows":
		return fmt.Sprintf("service %s is not implemented on Windows; use sc.exe (target)", action)
	default:
		return fmt.Sprintf("service %s is only supported on Linux", action)
	}
}
