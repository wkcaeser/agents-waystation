package internal

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

type pairData struct {
	DeviceID  string `json:"deviceId"`
	HostKind  string `json:"hostKind"`
	ServerURL string `json:"serverUrl"`
	Paired    bool   `json:"paired"`
}

func (c *CLI) runPair(ctx context.Context, args []string) int {
	const command = "pair"
	fs, values := newConfigFlagSet("waystation-connector pair", c.err())
	force := fs.Bool("force", false, "replace an existing pairing")
	deviceName := fs.String("device-name", "", "device name reported to the server")
	jsonOut := fs.Bool("json", false, "output JSON envelope")
	fs.Usage = func() {
		fmt.Fprintln(c.err(), "Usage: waystation-connector pair --pair-code <code> [--force] [--device-name name] [--json] [flags]")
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
	if strings.TrimSpace(cfg.PairCode) == "" {
		return c.finish(command, *jsonOut, nil, nil, &cliError{
			Code: "missing_pair_code", Message: "--pair-code is required",
		}, exitUsage)
	}
	state, exists, err := readStateFile(cfg.StateDir)
	if err != nil {
		return c.finish(command, *jsonOut, nil, nil, &cliError{
			Code: "invalid_state", Message: "state.json is not valid JSON",
		}, exitUsage)
	}
	alreadyPaired := exists && strings.TrimSpace(state.Token) != ""
	if alreadyPaired && !*force {
		return c.finish(command, *jsonOut, nil, nil, &cliError{
			Code: "already_paired", Message: "connector is already paired; use --force to replace the pairing",
		}, exitPrereq)
	}
	state = stateWithDefaults(cfg, state)
	// The pair code is valid for cfg.ServerURL, so the persisted server URL
	// must follow the flag/env value rather than a stale state value.
	state.ServerURL = cfg.ServerURL
	if strings.TrimSpace(*deviceName) != "" {
		state.Hostname = strings.TrimSpace(*deviceName)
	}
	pairedState, err := Pair(ctx, cfg, state)
	if err != nil {
		code, errorCode, message := pairFailure(ctx, err)
		return c.finish(command, *jsonOut, nil, nil, &cliError{Code: errorCode, Message: message}, code)
	}
	if err := SaveState(cfg, pairedState); err != nil {
		return c.finish(command, *jsonOut, nil, nil, &cliError{
			Code: "save_state_failed", Message: "pairing succeeded but state.json could not be saved",
		}, exitInternal)
	}
	warnings := make([]string, 0)
	if alreadyPaired {
		warnings = append(warnings, "existing pairing was replaced")
	}
	data := pairData{
		DeviceID: pairedState.DeviceID, HostKind: pairedState.HostKind,
		ServerURL: pairedState.ServerURL, Paired: pairedState.Token != "",
	}
	if !*jsonOut {
		fmt.Fprintf(c.out(), "paired device %s (%s) at %s\n", data.DeviceID, data.HostKind, data.ServerURL)
	}
	return c.finish(command, *jsonOut, data, warnings, nil, exitOK)
}

func pairFailure(ctx context.Context, err error) (int, string, string) {
	if ctx.Err() != nil {
		return exitInterrupted, "interrupted", "pairing interrupted"
	}
	var pairErr *PairError
	if errors.As(err, &pairErr) {
		if pairErr.StatusCode == http.StatusUnauthorized || pairErr.StatusCode == http.StatusForbidden {
			return exitAuth, "pairing_rejected", "pairing was rejected; the pair code may be invalid or expired"
		}
		return exitAuth, "pairing_rejected", fmt.Sprintf("pairing was rejected (HTTP %d)", pairErr.StatusCode)
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) || errors.Is(err, context.DeadlineExceeded) {
		return exitNetwork, "server_unreachable", "server is unreachable"
	}
	return exitInternal, "pairing_failed", "pairing failed"
}
