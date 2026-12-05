package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	doctorPass = "pass"
	doctorWarn = "warn"
	doctorFail = "fail"
)

type doctorCheck struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Code    string `json:"code"`
	Message string `json:"message"`

	network bool
	auth    bool
}

type doctorSummary struct {
	Pass int `json:"pass"`
	Warn int `json:"warn"`
	Fail int `json:"fail"`
}

type doctorData struct {
	StateDir         string        `json:"stateDir"`
	ServerURL        string        `json:"serverUrl"`
	ConnectorVersion string        `json:"connectorVersion"`
	Offline          bool          `json:"offline"`
	Checks           []doctorCheck `json:"checks"`
	Summary          doctorSummary `json:"summary"`
}

func (c *CLI) runDoctor(ctx context.Context, args []string) int {
	const command = "doctor"
	fs, values := newConfigFlagSet("waystation-connector doctor", c.err())
	offline := fs.Bool("offline", false, "skip network checks")
	jsonOut := fs.Bool("json", false, "output JSON envelope")
	timeout := fs.Duration("timeout", 5*time.Second, "network probe timeout")
	fs.Usage = func() {
		fmt.Fprintln(c.err(), "Usage: waystation-connector doctor [--offline] [--json] [--timeout 5s] [flags]")
		fs.PrintDefaults()
	}
	jsonRequested := wantsJSON(args)
	if code := c.parseFlags(fs, args, command, jsonRequested); code >= 0 {
		return code
	}
	if *timeout <= 0 {
		return c.finish(command, *jsonOut, nil, nil, &cliError{
			Code: "usage", Message: "--timeout must be greater than zero",
		}, exitUsage)
	}
	cfg, err := values.finalize()
	if err != nil {
		return c.configError(command, *jsonOut, err)
	}
	data, exit := c.runDoctorChecks(ctx, cfg, *offline, *timeout)
	warnings := make([]string, 0)
	for _, check := range data.Checks {
		if check.Status == doctorWarn {
			warnings = append(warnings, fmt.Sprintf("%s: %s", check.Name, check.Message))
		}
	}
	if !*jsonOut {
		for _, check := range data.Checks {
			fmt.Fprintf(c.out(), "%-4s  %-14s  %s\n", strings.ToUpper(check.Status), check.Name, check.Message)
		}
		fmt.Fprintf(c.out(), "summary: %d pass, %d warn, %d fail\n",
			data.Summary.Pass, data.Summary.Warn, data.Summary.Fail)
	}
	if exit == exitOK {
		return c.finish(command, *jsonOut, data, warnings, nil, exitOK)
	}
	errInfo := doctorError(data, exit)
	return c.finish(command, *jsonOut, data, warnings, errInfo, exit)
}

func (c *CLI) runDoctorChecks(ctx context.Context, cfg Config, offline bool, timeout time.Duration) (doctorData, int) {
	checks := make([]doctorCheck, 0, 12)
	add := func(check doctorCheck) { checks = append(checks, check) }

	configCheck := doctorConfigCheck(cfg)
	add(configCheck)
	if configCheck.Status == doctorFail {
		return finishDoctorData(cfg, offline, checks), exitUsage
	}

	add(c.doctorStateDirCheck(cfg.StateDir))
	tokenCheck, token := c.doctorTokenCheck(cfg)
	add(tokenCheck)

	if outbox, _, err := indexReadOnlyCheck(cfg.StateDir); err != nil {
		code := "sqlite_error"
		if errors.Is(err, errIndexNotInitialized) {
			code = "not_initialized"
		}
		add(doctorCheck{Name: "sqlite", Status: doctorFail, Code: code, Message: err.Error()})
	} else if outbox > 0 {
		add(doctorCheck{Name: "sqlite", Status: doctorWarn, Code: "outbox_pending",
			Message: fmt.Sprintf("index.db is readable but outbox has %d pending frame(s)", outbox)})
	} else {
		add(doctorCheck{Name: "sqlite", Status: doctorPass, Code: "ok", Message: "index.db is readable and quick_check passed"})
	}

	for _, kind := range probeHarnessKinds() {
		info := c.probeHarness(ctx, cfg, kind)
		if info.Available {
			add(doctorCheck{Name: "harness_" + kind, Status: doctorPass, Code: "ok",
				Message: fmt.Sprintf("%s %s at %s", kind, info.Version, info.Entry)})
		} else {
			add(doctorCheck{Name: "harness_" + kind, Status: doctorWarn, Code: "unavailable",
				Message: info.Reason})
		}
	}

	if offline {
		add(doctorCheck{Name: "network", Status: doctorWarn, Code: "offline", Message: "network checks skipped (--offline)"})
		return finishDoctorData(cfg, offline, checks), doctorExitCode(checks)
	}

	add(c.doctorHealthCheck(ctx, cfg, timeout))
	add(c.doctorReadyCheck(ctx, cfg, timeout))
	if token != "" {
		add(c.doctorTokenVerifyCheck(ctx, cfg, token, timeout))
	}
	add(c.doctorVersionCheck(ctx, cfg, timeout))
	return finishDoctorData(cfg, offline, checks), doctorExitCode(checks)
}

func finishDoctorData(cfg Config, offline bool, checks []doctorCheck) doctorData {
	data := doctorData{
		StateDir: cfg.StateDir, ServerURL: cfg.ServerURL,
		ConnectorVersion: ConnectorVersion, Offline: offline, Checks: checks,
	}
	for _, check := range checks {
		switch check.Status {
		case doctorPass:
			data.Summary.Pass++
		case doctorWarn:
			data.Summary.Warn++
		case doctorFail:
			data.Summary.Fail++
		}
	}
	return data
}

func doctorExitCode(checks []doctorCheck) int {
	configFailed := false
	networkFailed := false
	authFailed := false
	failed := false
	for _, check := range checks {
		if check.Status != doctorFail {
			continue
		}
		failed = true
		switch {
		case check.Name == "config":
			configFailed = true
		case check.network:
			networkFailed = true
		case check.auth:
			authFailed = true
		}
	}
	switch {
	case configFailed:
		return exitUsage
	case networkFailed:
		return exitNetwork
	case authFailed:
		return exitAuth
	case failed:
		return exitDoctor
	default:
		return exitOK
	}
}

func doctorError(data doctorData, exit int) *cliError {
	switch exit {
	case exitUsage:
		return &cliError{Code: "invalid_config", Message: "configuration check failed"}
	case exitNetwork:
		return &cliError{Code: "network_unreachable", Message: "server network check failed"}
	case exitAuth:
		return &cliError{Code: "unauthorized", Message: "connector token was rejected"}
	default:
		return &cliError{Code: "doctor_failed", Message: fmt.Sprintf("%d doctor check(s) failed", data.Summary.Fail)}
	}
}

func doctorConfigCheck(cfg Config) doctorCheck {
	parsed, err := url.Parse(cfg.ServerURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return doctorCheck{Name: "config", Status: doctorFail, Code: "invalid_server_url",
			Message: "server URL must be an absolute http(s) URL"}
	}
	return doctorCheck{Name: "config", Status: doctorPass, Code: "ok",
		Message: "server URL " + parsed.Redacted() + " is valid"}
}

func (c *CLI) doctorStateDirCheck(stateDir string) doctorCheck {
	info, err := os.Lstat(stateDir)
	if errors.Is(err, os.ErrNotExist) {
		return doctorCheck{Name: "state_dir", Status: doctorFail, Code: "state_dir_missing",
			Message: "state directory does not exist; run the connector once or pass --state-dir"}
	}
	if err != nil {
		return doctorCheck{Name: "state_dir", Status: doctorFail, Code: "state_dir_error", Message: err.Error()}
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return doctorCheck{Name: "state_dir", Status: doctorFail, Code: "state_dir_symlink",
			Message: "state directory is a symlink; use a real directory with mode 0700"}
	}
	if !info.IsDir() {
		return doctorCheck{Name: "state_dir", Status: doctorFail, Code: "state_dir_not_dir",
			Message: "state path is not a directory"}
	}
	if c.goos() != "windows" {
		if perm := info.Mode().Perm(); perm&0o077 != 0 {
			return doctorCheck{Name: "state_dir", Status: doctorFail, Code: "state_dir_permissions",
				Message: fmt.Sprintf("state directory mode is %04o; expected 0700", perm)}
		}
		if stateDirOwnerMismatch(info) {
			return doctorCheck{Name: "state_dir", Status: doctorFail, Code: "state_dir_owner",
				Message: "state directory is owned by another user"}
		}
		if info.Mode().Perm()&0o200 == 0 {
			return doctorCheck{Name: "state_dir", Status: doctorFail, Code: "state_dir_readonly",
				Message: "state directory is not writable by its owner"}
		}
	}
	return doctorCheck{Name: "state_dir", Status: doctorPass, Code: "ok",
		Message: fmt.Sprintf("%s is a directory with mode %04o", stateDir, info.Mode().Perm())}
}

func (c *CLI) doctorTokenCheck(cfg Config) (doctorCheck, string) {
	path := filepath.Join(cfg.StateDir, "state.json")
	info, statErr := os.Lstat(path)
	if statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return doctorCheck{Name: "token", Status: doctorFail, Code: "token_state_symlink",
				Message: "state.json is a symlink; expected a regular 0600 file"}, ""
		}
		if c.goos() != "windows" && info.Mode().Perm() != 0o600 {
			return doctorCheck{Name: "token", Status: doctorFail, Code: "token_state_permissions",
				Message: fmt.Sprintf("state.json mode is %04o; expected 0600", info.Mode().Perm())}, ""
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return doctorCheck{Name: "token", Status: doctorFail, Code: "token_state_error",
			Message: "state.json could not be inspected"}, ""
	}
	state, exists, err := readStateFile(cfg.StateDir)
	if err != nil {
		return doctorCheck{Name: "token", Status: doctorFail, Code: "token_state_invalid",
			Message: "state.json is not valid JSON"}, ""
	}
	token := cfg.Token
	source := "flag/env"
	if token == "" {
		token = state.Token
		source = "state.json"
	}
	if strings.TrimSpace(token) == "" {
		if exists {
			return doctorCheck{Name: "token", Status: doctorFail, Code: "not_paired",
				Message: "state.json has no token; run waystation-connector pair"}, ""
		}
		return doctorCheck{Name: "token", Status: doctorFail, Code: "not_paired",
			Message: "connector is not paired; run waystation-connector pair"}, ""
	}
	return doctorCheck{Name: "token", Status: doctorPass, Code: "ok",
		Message: "connector token is present (source: " + source + ")"}, token
}

func (c *CLI) doctorHealthCheck(ctx context.Context, cfg Config, timeout time.Duration) doctorCheck {
	status, _, err := c.httpGet(ctx, timeout, cfg.ServerURL+"/healthz", "")
	if err != nil {
		return doctorCheck{Name: "server_health", Status: doctorFail, Code: "server_unreachable",
			Message: "GET /healthz failed: " + redactURLInText(err.Error(), cfg.ServerURL), network: true}
	}
	if status != 200 {
		return doctorCheck{Name: "server_health", Status: doctorFail, Code: "health_status",
			Message: fmt.Sprintf("GET /healthz returned HTTP %d", status)}
	}
	return doctorCheck{Name: "server_health", Status: doctorPass, Code: "ok", Message: "GET /healthz returned HTTP 200"}
}

func (c *CLI) doctorReadyCheck(ctx context.Context, cfg Config, timeout time.Duration) doctorCheck {
	status, body, err := c.httpGet(ctx, timeout, cfg.ServerURL+"/readyz", "")
	if err != nil {
		return doctorCheck{Name: "server_ready", Status: doctorFail, Code: "server_unreachable",
			Message: "GET /readyz failed: " + redactURLInText(err.Error(), cfg.ServerURL), network: true}
	}
	if status != 200 {
		return doctorCheck{Name: "server_ready", Status: doctorFail, Code: "not_ready",
			Message: fmt.Sprintf("GET /readyz returned HTTP %d", status)}
	}
	var payload struct {
		Database *bool `json:"database"`
		Redis    *bool `json:"redis"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return doctorCheck{Name: "server_ready", Status: doctorWarn, Code: "readyz_unparseable",
			Message: "GET /readyz returned a body that is not valid JSON"}
	}
	if payload.Database != nil && !*payload.Database {
		return doctorCheck{Name: "server_ready", Status: doctorFail, Code: "database_unavailable",
			Message: "GET /readyz reports database:false"}
	}
	if payload.Redis != nil && !*payload.Redis {
		return doctorCheck{Name: "server_ready", Status: doctorWarn, Code: "redis_unavailable",
			Message: "GET /readyz reports redis:false (durable state is still available)"}
	}
	return doctorCheck{Name: "server_ready", Status: doctorPass, Code: "ok", Message: "GET /readyz returned HTTP 200"}
}

func (c *CLI) doctorTokenVerifyCheck(ctx context.Context, cfg Config, token string, timeout time.Duration) doctorCheck {
	status, _, err := c.httpGet(ctx, timeout, cfg.ServerURL+"/api/v1/connector/me", token)
	if err != nil {
		return doctorCheck{Name: "token_verify", Status: doctorFail, Code: "server_unreachable",
			Message: "GET /api/v1/connector/me failed: " + redactURLInText(err.Error(), cfg.ServerURL), network: true}
	}
	switch status {
	case 200:
		return doctorCheck{Name: "token_verify", Status: doctorPass, Code: "ok", Message: "connector token was accepted"}
	case 401, 403:
		return doctorCheck{Name: "token_verify", Status: doctorFail, Code: "token_rejected",
			Message: "connector token was rejected; re-pair or provide a valid --token", auth: true}
	case 404, 405:
		return doctorCheck{Name: "token_verify", Status: doctorWarn, Code: "token_unverified",
			Message: "server does not expose /api/v1/connector/me; token could not be verified"}
	default:
		return doctorCheck{Name: "token_verify", Status: doctorWarn, Code: "token_unverified",
			Message: fmt.Sprintf("GET /api/v1/connector/me returned HTTP %d; token could not be verified", status)}
	}
}

func (c *CLI) doctorVersionCheck(ctx context.Context, cfg Config, timeout time.Duration) doctorCheck {
	status, body, err := c.httpGet(ctx, timeout, cfg.ServerURL+"/api/v1/meta", "")
	if err != nil {
		return doctorCheck{Name: "server_version", Status: doctorFail, Code: "server_unreachable",
			Message: "GET /api/v1/meta failed: " + redactURLInText(err.Error(), cfg.ServerURL), network: true}
	}
	if status != 200 {
		return doctorCheck{Name: "server_version", Status: doctorFail, Code: "version_unavailable",
			Message: fmt.Sprintf("GET /api/v1/meta returned HTTP %d", status)}
	}
	var meta struct {
		APIVersion      string `json:"apiVersion"`
		ProtocolVersion string `json:"protocolVersion"`
	}
	if err := json.Unmarshal(body, &meta); err != nil {
		return doctorCheck{Name: "server_version", Status: doctorWarn, Code: "version_unavailable",
			Message: "GET /api/v1/meta returned a body that is not valid JSON"}
	}
	if meta.APIVersion == "" {
		return doctorCheck{Name: "server_version", Status: doctorWarn, Code: "version_unavailable",
			Message: "server did not report apiVersion"}
	}
	if meta.APIVersion != "v1" || (meta.ProtocolVersion != "" && meta.ProtocolVersion != "v1") {
		return doctorCheck{Name: "server_version", Status: doctorFail, Code: "version_incompatible",
			Message: fmt.Sprintf("connector %s requires API/protocol v1; server reports api=%s protocol=%s",
				ConnectorVersion, meta.APIVersion, meta.ProtocolVersion)}
	}
	return doctorCheck{Name: "server_version", Status: doctorPass, Code: "ok",
		Message: fmt.Sprintf("connector %s is compatible with server API/protocol v1", ConnectorVersion)}
}
