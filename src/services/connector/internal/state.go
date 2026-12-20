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
	state = stateWithDefaults(cfg, state)
	// A stored token is bound to the server that issued the pairing. Refuse to
	// present it to a different explicitly configured server unless the operator
	// supplies a replacement token or a new pair code.
	if strings.TrimSpace(cfg.PairCode) == "" {
		if strings.TrimSpace(cfg.Token) != "" {
			state.Token = cfg.Token
			state.ServerURL = normalizedServerURL(cfg.ServerURL)
		} else if strings.TrimSpace(state.Token) != "" {
			if normalizedServerURL(state.ServerURL) != normalizedServerURL(cfg.ServerURL) {
				return State{}, fmt.Errorf(
					"stored connector token belongs to %s; refusing to use it with server %s; re-pair with --pair-code or pass --token",
					state.ServerURL, cfg.ServerURL)
			}
		} else if normalizedServerURL(state.ServerURL) != normalizedServerURL(cfg.ServerURL) {
			state.ServerURL = normalizedServerURL(cfg.ServerURL)
		}
	}
	if err := saveState(filepath.Join(cfg.StateDir, "state.json"), state); err != nil {
		return State{}, err
	}
	return state, nil
}

func normalizedServerURL(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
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
