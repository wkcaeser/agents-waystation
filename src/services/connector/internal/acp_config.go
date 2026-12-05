package internal

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const maxACPAgents = 32

// ACPAgentConfig is one configured ACP agent. Command is always an argv array:
// the connector never goes through a shell, so an agent can only receive the
// arguments listed here.
type ACPAgentConfig struct {
	Name        string            `json:"name"`
	DisplayName string            `json:"displayName,omitempty"`
	Command     []string          `json:"command"`
	Cwd         string            `json:"cwd,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	Enabled     *bool             `json:"enabled,omitempty"`
}

func (c ACPAgentConfig) IsEnabled() bool {
	return c.Enabled == nil || *c.Enabled
}

func (c ACPAgentConfig) Entry() string {
	return "acp-" + c.Name
}

type ACPFileConfig struct {
	Agents []ACPAgentConfig `json:"agents"`
}

var (
	acpAgentNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	acpEnvNamePattern   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// acpDeniedEnvKeys are process-injection variables that would let an agent
// config change how the connector or the child runtime loads code. ACP only
// needs ordinary environment values (home directories, credentials).
var acpDeniedEnvKeys = map[string]struct{}{
	"LD_PRELOAD":            {},
	"LD_LIBRARY_PATH":       {},
	"DYLD_INSERT_LIBRARIES": {},
	"DYLD_LIBRARY_PATH":     {},
	"NODE_OPTIONS":          {},
	"BASH_ENV":              {},
	"ENV":                   {},
}

// LoadACPConfig reads the JSON config at path. An empty path means "ACP is not
// configured" and returns an empty config without touching the filesystem.
func LoadACPConfig(path string, workspaceRoots []string) (ACPFileConfig, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return ACPFileConfig{}, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ACPFileConfig{}, fmt.Errorf("read ACP config: %w", err)
	}
	return ParseACPConfig(data, workspaceRoots)
}

// ParseACPConfig validates the JSON document. Structural problems (empty
// command, duplicate name, out-of-workspace cwd, denied env key) fail the whole
// config: silently dropping one agent would make the reported capability set
// depend on which config entry happened to be broken.
func ParseACPConfig(data []byte, workspaceRoots []string) (ACPFileConfig, error) {
	var config ACPFileConfig
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&config); err != nil {
		return ACPFileConfig{}, fmt.Errorf("decode ACP config: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err == nil {
		return ACPFileConfig{}, errors.New("decode ACP config: trailing JSON value")
	}
	if len(config.Agents) == 0 {
		return ACPFileConfig{}, errors.New("ACP config must contain at least one agent")
	}
	if len(config.Agents) > maxACPAgents {
		return ACPFileConfig{}, fmt.Errorf("ACP config has %d agents; the maximum is %d", len(config.Agents), maxACPAgents)
	}
	seen := make(map[string]struct{}, len(config.Agents))
	for index := range config.Agents {
		agent := &config.Agents[index]
		agent.Name = strings.TrimSpace(agent.Name)
		agent.DisplayName = strings.TrimSpace(agent.DisplayName)
		if agent.Name == "" {
			return ACPFileConfig{}, fmt.Errorf("agents[%d].name is required", index)
		}
		if !acpAgentNamePattern.MatchString(agent.Name) {
			return ACPFileConfig{}, fmt.Errorf("agents[%d].name %q must match %s", index, agent.Name, acpAgentNamePattern)
		}
		if _, exists := seen[agent.Name]; exists {
			return ACPFileConfig{}, fmt.Errorf("duplicate ACP agent name %q", agent.Name)
		}
		seen[agent.Name] = struct{}{}
		if len(agent.Command) == 0 {
			return ACPFileConfig{}, fmt.Errorf("agents[%d] (%s).command must be a non-empty array", index, agent.Name)
		}
		for argIndex, arg := range agent.Command {
			if strings.TrimSpace(arg) == "" {
				return ACPFileConfig{}, fmt.Errorf("agents[%d] (%s).command[%d] must not be empty", index, agent.Name, argIndex)
			}
			if strings.ContainsRune(arg, 0) {
				return ACPFileConfig{}, fmt.Errorf("agents[%d] (%s).command[%d] contains a NUL byte", index, agent.Name, argIndex)
			}
		}
		if acpCommandUsesShell(agent.Command) {
			return ACPFileConfig{}, fmt.Errorf("agents[%d] (%s).command must not invoke a shell with -c", index, agent.Name)
		}
		cwd, err := resolveACPAgentCwd(agent.Cwd, workspaceRoots)
		if err != nil {
			return ACPFileConfig{}, fmt.Errorf("agents[%d] (%s).cwd: %w", index, agent.Name, err)
		}
		agent.Cwd = cwd
		for key, value := range agent.Env {
			if !acpEnvNamePattern.MatchString(key) {
				return ACPFileConfig{}, fmt.Errorf("agents[%d] (%s).env key %q is not a valid environment variable name", index, agent.Name, key)
			}
			if _, denied := acpDeniedEnvKeys[strings.ToUpper(key)]; denied {
				return ACPFileConfig{}, fmt.Errorf("agents[%d] (%s).env key %q is not allowed", index, agent.Name, key)
			}
			if strings.ContainsRune(value, 0) {
				return ACPFileConfig{}, fmt.Errorf("agents[%d] (%s).env[%q] contains a NUL byte", index, agent.Name, key)
			}
		}
	}
	return config, nil
}

// LoadConfiguredACPAgents is the runtime-facing entry point. It returns only
// enabled agents; disabled entries are validated but never spawn a process.
func LoadConfiguredACPAgents(cfg Config) ([]ACPAgentConfig, error) {
	file, err := LoadACPConfig(cfg.ACPConfig, cfg.WorkspaceRoots)
	if err != nil {
		return nil, err
	}
	agents := make([]ACPAgentConfig, 0, len(file.Agents))
	for _, agent := range file.Agents {
		if agent.IsEnabled() {
			agents = append(agents, agent)
		}
	}
	return agents, nil
}

func acpCommandUsesShell(command []string) bool {
	if len(command) == 0 {
		return false
	}
	switch strings.ToLower(filepath.Base(command[0])) {
	case "sh", "bash", "dash", "zsh", "ksh":
	default:
		return false
	}
	for _, arg := range command[1:] {
		if arg == "-c" {
			return true
		}
	}
	return false
}

// resolveACPAgentCwd defaults to the first workspace root and rejects paths
// outside every configured root after resolving symlinks. This mirrors the
// session create path validation so a config cannot escape WorkspaceRoots.
func resolveACPAgentCwd(cwd string, workspaceRoots []string) (string, error) {
	cwd = strings.TrimSpace(cwd)
	if cwd == "" {
		if len(workspaceRoots) == 0 {
			return "", errors.New("no workspace root is configured")
		}
		cwd = workspaceRoots[0]
	}
	if !filepath.IsAbs(cwd) {
		return "", errors.New("must be an absolute path")
	}
	resolved, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return "", errors.New("does not exist or cannot be resolved")
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return "", errors.New("must be an existing directory")
	}
	for _, root := range workspaceRoots {
		realRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(realRoot, resolved)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return resolved, nil
		}
	}
	return "", errors.New("is outside the configured workspace roots")
}

// validateWorkspacePathInRoots exists so ACP config validation and runtime
// command validation share exactly one containment rule.
func validateWorkspacePathInRoots(workspaceRoots []string, candidate string) error {
	info, err := os.Stat(candidate)
	if err != nil || !info.IsDir() {
		return errors.New("working directory does not exist or is not a directory")
	}
	realCandidate, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return errors.New("working directory cannot be resolved")
	}
	for _, root := range workspaceRoots {
		realRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(realRoot, realCandidate)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil
		}
	}
	return errors.New("working directory is outside configured workspace roots")
}
