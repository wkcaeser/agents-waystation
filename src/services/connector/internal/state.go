package internal

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"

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
	if cfg.Token != "" {
		state.Token = cfg.Token
	}
	if err := saveState(filepath.Join(cfg.StateDir, "state.json"), state); err != nil {
		return State{}, err
	}
	return state, nil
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
