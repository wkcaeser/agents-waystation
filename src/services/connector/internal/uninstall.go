package internal

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// Remote self-uninstall (design: Host maintenance).
//
// When a Host is removed from the account, the Server asks the Connector to
// remove itself from the machine: stop and delete its service, delete the local
// state (which holds the bearer token) and, when running in a container, remove
// that container. The Connector acks before acting so the Server can tell
// "offline/old Connector" apart from "uninstalled".
//
// Operators can disable this entirely with WAYSTATION_CONNECTOR_SELF_UNINSTALL=0.

const selfUninstallEnvVar = "WAYSTATION_CONNECTOR_SELF_UNINSTALL"

func (r *Runtime) handleUninstall(ctx context.Context, peer *wsPeer, requestID string, request *waystationv2.ConnectorUninstallRequest) {
	reason := ""
	if request != nil {
		reason = request.GetReason()
	}
	if !envBool(selfUninstallEnvVar, true) {
		r.logger.Warn("remote uninstall refused by configuration", "reason", reason)
		peer.enqueue(&waystationv2.ConnectorFrame{RequestId: requestID,
			Body: &waystationv2.ConnectorFrame_Ack{Ack: &waystationv2.ConnectorAckFrame{
				BatchId: requestID, State: "rejected", ErrorCode: "uninstall_disabled",
				ErrorMessage: "WAYSTATION_CONNECTOR_SELF_UNINSTALL=0",
			}}})
		return
	}
	r.logger.Info("remote uninstall accepted", "reason", reason)
	peer.enqueue(&waystationv2.ConnectorFrame{RequestId: requestID,
		Body: &waystationv2.ConnectorFrame_Ack{Ack: &waystationv2.ConnectorAckFrame{
			BatchId: requestID, State: "accepted",
		}}})
	go func() {
		// Let the ack leave the writer before the socket/process disappears.
		time.Sleep(400 * time.Millisecond)
		r.selfUninstall()
	}()
}

// selfUninstallPlan describes what removing this Connector will do.
type selfUninstallPlan struct {
	Container   bool     `json:"container"`
	ContainerID string   `json:"containerId,omitempty"`
	StateDir    string   `json:"stateDir"`
	Binary      string   `json:"binary"`
	Units       []string `json:"units,omitempty"`
}

func buildSelfUninstallPlan(cfg Config) selfUninstallPlan {
	plan := selfUninstallPlan{StateDir: cfg.StateDir}
	if exe, err := os.Executable(); err == nil {
		plan.Binary = exe
	}
	for _, unit := range connectorUnitFiles() {
		plan.Units = append(plan.Units, unit.path)
	}
	if insideContainer() {
		plan.Container = true
		plan.ContainerID = selfContainerID()
	}
	return plan
}

// selfUninstall removes the Connector from this machine. It is destructive by
// design and only removes artifacts that belong to this Connector.
func (r *Runtime) selfUninstall() {
	plan := buildSelfUninstallPlan(r.cfg)
	r.logger.Info("self-uninstall plan", "container", plan.Container, "container_id", plan.ContainerID,
		"state_dir", plan.StateDir, "units", plan.Units)
	executeSelfUninstall(plan, r.logger)
}

// executeSelfUninstall performs the plan and exits the process (or lets Docker
// kill it). Kept separate from planning so `self-uninstall --dry-run` can print
// the same decision without touching anything.
func executeSelfUninstall(plan selfUninstallPlan, logger *slog.Logger) {
	if plan.Container {
		if err := removeConnectorStateDir(plan.StateDir); err != nil {
			logger.Warn("self-uninstall: state directory", "error", err)
		}
		if plan.ContainerID == "" {
			logger.Error("self-uninstall: cannot identify the container; remove it manually")
			os.Exit(1)
		}
		logger.Info("self-uninstall: removing container", "container", plan.ContainerID)
		cmd := exec.Command("docker", "rm", "-f", plan.ContainerID)
		if output, err := cmd.CombinedOutput(); err != nil {
			// The rm command kills this process, so an error here usually means
			// the Docker socket is not writable.
			logger.Error("self-uninstall: docker rm failed; a writable docker socket is required",
				"error", err, "output", strings.TrimSpace(string(output)))
			os.Exit(1)
		}
		time.Sleep(2 * time.Second)
		os.Exit(0)
	}

	units := connectorUnitFiles()
	for _, unit := range units {
		if err := runSystemctl(unit.system, "disable", "waystation-connector.service"); err != nil {
			logger.Warn("self-uninstall: systemctl disable", "unit", unit.path, "error", err)
		}
	}
	for _, unit := range units {
		if err := os.Remove(unit.path); err != nil && !os.IsNotExist(err) {
			logger.Warn("self-uninstall: remove unit", "unit", unit.path, "error", err)
		}
	}
	for _, unit := range units {
		_ = runSystemctl(unit.system, "daemon-reload")
	}
	if err := removeConnectorStateDir(plan.StateDir); err != nil {
		logger.Warn("self-uninstall: state directory", "error", err)
	}
	removeSelfBinary(logger)
	if len(units) > 0 {
		// Stopping the unit terminates this process; it was already disabled.
		_ = runSystemctl(units[0].system, "stop", "waystation-connector.service")
		time.Sleep(time.Second)
	}
	os.Exit(0)
}

type connectorUnit struct {
	path   string
	system bool
}

func connectorUnitFiles() []connectorUnit {
	var units []connectorUnit
	if configDir, err := os.UserConfigDir(); err == nil {
		units = append(units, connectorUnit{path: filepath.Join(configDir, "systemd", "user", "waystation-connector.service")})
	}
	units = append(units, connectorUnit{path: "/etc/systemd/system/waystation-connector.service", system: true})
	found := units[:0]
	for _, unit := range units {
		if _, err := os.Stat(unit.path); err == nil {
			found = append(found, unit)
		}
	}
	return found
}

func runSystemctl(system bool, args ...string) error {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return err
	}
	base := []string{}
	if !system {
		base = append(base, "--user")
	}
	base = append(base, args...)
	cmd := exec.Command("systemctl", base...)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd = exec.CommandContext(ctx, cmd.Path, cmd.Args[1:]...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

// removeConnectorStateDir deletes the Connector state (including the token),
// with guards so a misconfigured --state-dir cannot delete an arbitrary tree.
func removeConnectorStateDir(dir string) error {
	clean := filepath.Clean(strings.TrimSpace(dir))
	if clean == "" || clean == "/" || clean == "." || clean == ".." {
		return fmt.Errorf("refusing to remove %q", dir)
	}
	home, _ := os.UserHomeDir()
	if home != "" && clean == filepath.Clean(home) {
		return fmt.Errorf("refusing to remove the home directory")
	}
	if !strings.Contains(clean, "waystation") {
		return fmt.Errorf("refusing to remove %q: not a waystation state directory", clean)
	}
	return os.RemoveAll(clean)
}

func removeSelfBinary(logger interface{ Warn(string, ...any) }) {
	exe, err := os.Executable()
	if err != nil || exe == "" {
		return
	}
	if runtime.GOOS == "windows" {
		// A running executable cannot be deleted on Windows; schedule it.
		_ = exec.Command("cmd", "/c", "ping", "-n", "3", "127.0.0.1", ">nul", "&", "del", "/f", "/q", exe).Start()
		return
	}
	if err := os.Remove(exe); err != nil && !os.IsNotExist(err) {
		logger.Warn("self-uninstall: remove binary", "path", exe, "error", err)
	}
}

func insideContainer() bool {
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("WAYSTATION_CONTAINER")), "1") {
		return true
	}
	return false
}

// selfContainerID finds the container this process runs in by matching the
// container's host PID with this process or one of its ancestors. With
// `pid: host` (the compose connector) the main PID is our own PID; without it
// the container init is an ancestor.
func selfContainerID() string {
	docker, err := exec.LookPath("docker")
	if err != nil {
		return ""
	}
	output, err := exec.Command(docker, "ps", "-q", "--no-trunc").Output()
	if err != nil {
		return ""
	}
	ancestors := processAncestors()
	var named []string
	for _, id := range strings.Fields(string(output)) {
		inspectOutput, err := exec.Command(docker, "inspect", "-f", "{{.State.Pid}} {{.Name}} {{.Config.Image}}", id).Output()
		if err != nil {
			continue
		}
		fields := strings.Fields(string(inspectOutput))
		if len(fields) < 2 {
			continue
		}
		if pid, err := strconv.Atoi(fields[0]); err == nil && ancestors[pid] {
			return id
		}
		// A `docker exec` CLI process is not an ancestor of the container's main
		// process; fall back to the single container that looks like a Connector.
		if strings.Contains(strings.Join(fields[1:], " "), "waystation-connector") {
			named = append(named, id)
		}
	}
	if len(named) == 1 {
		return named[0]
	}
	return ""
}

func processAncestors() map[int]bool {
	ancestors := map[int]bool{os.Getpid(): true}
	pid := os.Getpid()
	for depth := 0; depth < 32 && pid > 1; depth++ {
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			break
		}
		text := string(data)
		close := strings.LastIndex(text, ")")
		if close < 0 || close+2 >= len(text) {
			break
		}
		fields := strings.Fields(text[close+2:])
		if len(fields) < 2 {
			break
		}
		ppid, err := strconv.Atoi(fields[1])
		if err != nil || ppid <= 1 || ancestors[ppid] {
			break
		}
		ancestors[ppid] = true
		pid = ppid
	}
	return ancestors
}
