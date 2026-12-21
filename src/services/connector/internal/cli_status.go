package internal

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const statusOnlineTimeout = 5 * time.Second

type statusFile struct {
	Version           string            `json:"version"`
	State             string            `json:"state"`
	Paired            *bool             `json:"paired"`
	DeviceID          string            `json:"deviceId"`
	ServerURL         string            `json:"serverUrl"`
	HostKind          string            `json:"hostKind"`
	LastConnectedAt   string            `json:"lastConnectedAt"`
	OutboxPending     *int              `json:"outboxPending"`
	OutboxQuarantined *int              `json:"outboxQuarantined,omitempty"`
	OutboxOldestAt    string            `json:"outboxOldestAt,omitempty"`
	LastScanAt        string            `json:"lastScanAt,omitempty"`
	Watchers          map[string]string `json:"watchers,omitempty"`
	LastError         string            `json:"lastError"`
	Running           *bool             `json:"running"`
}

type statusOnline struct {
	Reachable  bool   `json:"reachable"`
	StatusCode int    `json:"statusCode"`
	Error      string `json:"error"`
}

type statusData struct {
	Version           string            `json:"version"`
	StateDir          string            `json:"stateDir"`
	State             string            `json:"state"`
	Paired            bool              `json:"paired"`
	DeviceID          string            `json:"deviceId"`
	ServerURL         string            `json:"serverUrl"`
	HostKind          string            `json:"hostKind"`
	Hostname          string            `json:"hostname"`
	OutboxPending     *int              `json:"outboxPending"`
	OutboxQuarantined *int              `json:"outboxQuarantined,omitempty"`
	OutboxOldestAt    string            `json:"outboxOldestAt,omitempty"`
	LastScanAt        string            `json:"lastScanAt,omitempty"`
	Watchers          map[string]string `json:"watchers,omitempty"`
	Running           *bool             `json:"running"`
	LastConnectedAt   string            `json:"lastConnectedAt"`
	LastError         string            `json:"lastError"`
	Online            *statusOnline     `json:"online,omitempty"`
}

func (c *CLI) runStatus(ctx context.Context, args []string) int {
	const command = "status"
	fs, values := newConfigFlagSet("waystation-connector status", c.err())
	online := fs.Bool("online", false, "check server /healthz (read-only GET)")
	jsonOut := fs.Bool("json", false, "output JSON envelope")
	fs.Usage = func() {
		fmt.Fprintln(c.err(), "Usage: waystation-connector status [--online] [--json] [flags]")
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
	data, warnings, exit, errInfo := c.collectStatus(ctx, cfg, *online)
	if !*jsonOut {
		c.printStatus(data)
	}
	return c.finish(command, *jsonOut, data, warnings, errInfo, exit)
}

func (c *CLI) collectStatus(ctx context.Context, cfg Config, online bool) (statusData, []string, int, *cliError) {
	warnings := make([]string, 0)
	state, exists, err := readStateFile(cfg.StateDir)
	if err != nil {
		return statusData{}, nil, exitUsage, &cliError{Code: "invalid_state", Message: "state.json is not valid JSON"}
	}
	token := cfg.Token
	if token == "" {
		token = state.Token
	}
	paired := strings.TrimSpace(token) != ""
	stateLabel := "missing"
	switch {
	case paired:
		stateLabel = "paired"
	case exists:
		stateLabel = "unpaired"
	}
	serverURL := state.ServerURL
	if serverURL == "" {
		serverURL = cfg.ServerURL
	}
	hostKind := state.HostKind
	if hostKind == "" {
		hostKind = cfg.HostKind
	}
	data := statusData{
		Version: ConnectorVersion, StateDir: cfg.StateDir, State: stateLabel,
		Paired: paired, DeviceID: state.DeviceID, ServerURL: serverURL,
		HostKind: hostKind, Hostname: state.Hostname,
	}
	status, statusOK := readStatusFile(cfg.StateDir)
	if statusOK {
		data.LastConnectedAt = status.LastConnectedAt
		data.LastError = status.LastError
		data.Running = status.Running
		data.LastScanAt = status.LastScanAt
		data.OutboxOldestAt = status.OutboxOldestAt
		data.OutboxQuarantined = status.OutboxQuarantined
		data.Watchers = status.Watchers
	} else if _, statErr := os.Stat(filepath.Join(cfg.StateDir, "status.json")); statErr == nil {
		warnings = append(warnings, "status.json is not valid JSON")
	}
	if count, quarantined, ok := readOutboxCounts(cfg.StateDir); ok {
		data.OutboxPending = &count
		data.OutboxQuarantined = &quarantined
	} else if statusOK {
		data.OutboxPending = status.OutboxPending
		data.OutboxQuarantined = status.OutboxQuarantined
	}
	if online {
		status := c.statusOnlineCheck(ctx, cfg)
		data.Online = &status
		if !status.Reachable || status.StatusCode != 200 {
			return data, warnings, exitNetwork, &cliError{Code: "network_unreachable", Message: "GET /healthz failed"}
		}
	}
	if !paired {
		return data, warnings, exitPrereq, &cliError{Code: "not_paired", Message: "connector is not paired; run waystation-connector pair"}
	}
	return data, warnings, exitOK, nil
}

func (c *CLI) statusOnlineCheck(ctx context.Context, cfg Config) statusOnline {
	status, _, err := c.httpGet(ctx, statusOnlineTimeout, cfg.ServerURL+"/healthz", "")
	if err != nil {
		return statusOnline{Reachable: false, Error: redactURLInText(err.Error(), cfg.ServerURL)}
	}
	return statusOnline{Reachable: true, StatusCode: status}
}

func readStatusFile(stateDir string) (statusFile, bool) {
	data, err := os.ReadFile(filepath.Join(stateDir, "status.json"))
	if err != nil {
		return statusFile{}, false
	}
	var status statusFile
	if err := json.Unmarshal(data, &status); err != nil {
		return statusFile{}, false
	}
	return status, true
}

func (c *CLI) printStatus(data statusData) {
	fmt.Fprintf(c.out(), "version: %s\n", data.Version)
	fmt.Fprintf(c.out(), "state dir: %s\n", data.StateDir)
	fmt.Fprintf(c.out(), "state: %s\n", data.State)
	if data.DeviceID != "" {
		fmt.Fprintf(c.out(), "device id: %s\n", data.DeviceID)
	}
	fmt.Fprintf(c.out(), "server url: %s\n", data.ServerURL)
	fmt.Fprintf(c.out(), "host kind: %s\n", data.HostKind)
	if data.Hostname != "" {
		fmt.Fprintf(c.out(), "hostname: %s\n", data.Hostname)
	}
	if data.OutboxPending != nil {
		fmt.Fprintf(c.out(), "outbox pending: %d\n", *data.OutboxPending)
	} else {
		fmt.Fprintln(c.out(), "outbox pending: unknown (index.db not found)")
	}
	if data.OutboxQuarantined != nil {
		fmt.Fprintf(c.out(), "outbox quarantined: %d\n", *data.OutboxQuarantined)
	}
	if data.Running != nil {
		fmt.Fprintf(c.out(), "running: %t\n", *data.Running)
	} else {
		fmt.Fprintln(c.out(), "running: unknown (status.json not found)")
	}
	if data.LastConnectedAt != "" {
		fmt.Fprintf(c.out(), "last connected: %s\n", data.LastConnectedAt)
	}
	if data.LastScanAt != "" {
		fmt.Fprintf(c.out(), "last scan: %s\n", data.LastScanAt)
	}
	if data.OutboxOldestAt != "" {
		fmt.Fprintf(c.out(), "outbox oldest: %s\n", data.OutboxOldestAt)
	}
	if len(data.Watchers) > 0 {
		names := make([]string, 0, len(data.Watchers))
		for name := range data.Watchers {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			fmt.Fprintf(c.out(), "watcher %s: %s\n", name, data.Watchers[name])
		}
	}
	if data.LastError != "" {
		fmt.Fprintf(c.out(), "last error: %s\n", data.LastError)
	}
	if data.Online != nil {
		if data.Online.Reachable {
			fmt.Fprintf(c.out(), "server online: true (HTTP %d)\n", data.Online.StatusCode)
		} else {
			fmt.Fprintln(c.out(), "server online: false")
		}
	}
}
