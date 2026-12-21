package internal

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/google/uuid"
)

type State struct {
	DeviceID  string `json:"deviceId"`
	ServerURL string `json:"serverUrl"`
	Token     string `json:"token,omitempty"`
	HostKind  string `json:"hostKind"`
	Hostname  string `json:"hostname"`
}

func LoadOrCreateState(cfg Config) (State, error) {
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return State{}, err
	}
	state, _, err := readStateFile(cfg.StateDir)
	if err != nil {
		return State{}, err
	}
	rawOrigin := strings.TrimSpace(state.ServerURL)
	pairing := strings.TrimSpace(cfg.PairCode) != ""
	state = stateWithDefaults(cfg, state)
	// A stored token is bound to the server that issued the pairing. Refuse to
	// present it to a different explicitly configured server unless the operator
	// supplies a replacement token or a new pair code.
	skipSave := false
	if !pairing {
		if strings.TrimSpace(cfg.Token) != "" {
			state.Token = cfg.Token
			state.ServerURL = normalizedServerURL(cfg.ServerURL)
		} else if strings.TrimSpace(state.Token) != "" {
			if rawOrigin == "" {
				if configServerURLExplicit(cfg) {
					return State{}, fmt.Errorf(
						"state.json has no serverUrl; the stored connector token's origin is unknown; refusing to use it with explicitly configured server %s; re-pair with --pair-code or pass --token",
						cfg.ServerURL)
				}
				// Legacy state without an origin may keep using the default for
				// an unpinned run, but do not record a guessed origin.
				skipSave = true
			} else if normalizedServerURL(rawOrigin) != normalizedServerURL(cfg.ServerURL) {
				return State{}, fmt.Errorf(
					"stored connector token belongs to %s; refusing to use it with server %s; re-pair with --pair-code or pass --token",
					rawOrigin, cfg.ServerURL)
			}
		} else if normalizedServerURL(state.ServerURL) != normalizedServerURL(cfg.ServerURL) {
			state.ServerURL = normalizedServerURL(cfg.ServerURL)
		}
	}
	if pairing {
		// Pair() will update origin+token and its caller persists the result; no
		// pre-pair rewrite may claim the old token belongs to the new server.
		return state, nil
	}
	if skipSave {
		return state, nil
	}
	if err := saveState(filepath.Join(cfg.StateDir, "state.json"), state); err != nil {
		return State{}, err
	}
	return state, nil
}

func normalizedServerURL(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}

func configServerURLExplicit(cfg Config) bool {
	if cfg.ServerURLExplicit {
		return true
	}
	// Direct Config users (embedders/tests) do not set the runtime-only flag;
	// a non-default server is still an explicit origin choice.
	return normalizedServerURL(cfg.ServerURL) != normalizedServerURL(defaultConnectorServerURL)
}

// readStateFile reads state.json without creating the state directory or
// writing a default state. Read-only commands (status/doctor/pair preflight)
// use it so a typo in --state-dir cannot mutate the filesystem.
func readStateFile(stateDir string) (State, bool, error) {
	path := filepath.Join(stateDir, "state.json")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return State{}, false, nil
	}
	if err != nil {
		return State{}, false, err
	}
	var state State
	if err := json.Unmarshal(data, &state); err != nil {
		return State{}, true, err
	}
	return state, true, nil
}

func stateWithDefaults(cfg Config, state State) State {
	if state.DeviceID == "" {
		state.DeviceID = uuid.Must(uuid.NewV7()).String()
	}
	if state.ServerURL == "" {
		state.ServerURL = cfg.ServerURL
	}
	if state.HostKind == "" {
		state.HostKind = cfg.HostKind
	}
	if state.Hostname == "" {
		state.Hostname, _ = os.Hostname()
		if state.Hostname == "" {
			state.Hostname = runtime.GOOS + "-host"
		}
	}
	return state
}

func SaveState(cfg Config, state State) error {
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return err
	}
	return saveState(filepath.Join(cfg.StateDir, "state.json"), state)
}

func saveState(path string, state State) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
