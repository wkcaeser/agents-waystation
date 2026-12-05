package internal

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func acpConfigJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestACPParsesValidConfig(t *testing.T) {
	root := t.TempDir()
	inside := filepath.Join(root, "project")
	if err := os.MkdirAll(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	config, err := ParseACPConfig(acpConfigJSON(t, map[string]any{
		"agents": []map[string]any{
			{
				"name": "pi", "displayName": "Pi", "command": []string{"pi", "--acp"},
				"cwd": inside, "env": map[string]string{"PI_HOME": "/tmp/pi-home"},
			},
			{"name": "other", "command": []string{"other-acp"}},
		},
	}), []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if len(config.Agents) != 2 {
		t.Fatalf("agents = %d, want 2", len(config.Agents))
	}
	pi := config.Agents[0]
	if pi.Name != "pi" || pi.DisplayName != "Pi" || pi.Entry() != "acp-pi" {
		t.Fatalf("pi = %+v entry=%q", pi, pi.Entry())
	}
	if pi.Cwd != inside {
		t.Fatalf("pi cwd = %q, want %q", pi.Cwd, inside)
	}
	if !pi.IsEnabled() {
		t.Fatal("pi should default to enabled")
	}
	if got := config.Agents[1].Cwd; got != root {
		t.Fatalf("default cwd = %q, want first workspace root %q", got, root)
	}
	if got := strings.Join(config.Agents[0].Command, "\x00"); got != "pi\x00--acp" {
		t.Fatalf("command = %q", got)
	}
}

func TestACPConfigRejectsInvalidEntries(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	link := filepath.Join(root, "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	base := func() map[string]any {
		return map[string]any{"agents": []map[string]any{{"name": "pi", "command": []string{"pi", "--acp"}, "cwd": root}}}
	}
	cases := []struct {
		name   string
		mutate func(map[string]any)
		want   string
	}{
		{"no agents", func(c map[string]any) { c["agents"] = []any{} }, "at least one agent"},
		{"missing name", func(c map[string]any) { c["agents"].([]map[string]any)[0]["name"] = "" }, "name is required"},
		{"invalid name", func(c map[string]any) { c["agents"].([]map[string]any)[0]["name"] = "bad name" }, "must match"},
		{"duplicate name", func(c map[string]any) {
			c["agents"] = append(c["agents"].([]map[string]any), map[string]any{"name": "pi", "command": []string{"pi"}})
		}, "duplicate ACP agent name"},
		{"empty command", func(c map[string]any) { c["agents"].([]map[string]any)[0]["command"] = []string{} }, "non-empty array"},
		{"empty arg", func(c map[string]any) { c["agents"].([]map[string]any)[0]["command"] = []string{"pi", ""} }, "must not be empty"},
		{"shell c", func(c map[string]any) { c["agents"].([]map[string]any)[0]["command"] = []string{"/bin/sh", "-c", "pi"} }, "must not invoke a shell"},
		{"relative cwd", func(c map[string]any) { c["agents"].([]map[string]any)[0]["cwd"] = "project" }, "absolute path"},
		{"outside cwd", func(c map[string]any) { c["agents"].([]map[string]any)[0]["cwd"] = outside }, "outside the configured workspace roots"},
		{"symlink escape", func(c map[string]any) { c["agents"].([]map[string]any)[0]["cwd"] = link }, "outside the configured workspace roots"},
		{"denied env", func(c map[string]any) {
			c["agents"].([]map[string]any)[0]["env"] = map[string]string{"LD_PRELOAD": "/tmp/preload.so"}
		}, "is not allowed"},
		{"bad env name", func(c map[string]any) {
			c["agents"].([]map[string]any)[0]["env"] = map[string]string{"BAD-NAME": "x"}
		}, "not a valid environment variable name"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config := base()
			tc.mutate(config)
			_, err := ParseACPConfig(acpConfigJSON(t, config), []string{root})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestACPLoadConfigDisabledAndMissingFile(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(t.TempDir(), "acp.json")
	disabled := false
	data := acpConfigJSON(t, map[string]any{
		"agents": []map[string]any{
			{"name": "on", "command": []string{"on-acp"}, "cwd": root, "enabled": true},
			{"name": "off", "command": []string{"off-acp"}, "cwd": root, "enabled": disabled},
		},
	})
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{ACPConfig: path, WorkspaceRoots: []string{root}}
	agents, err := LoadConfiguredACPAgents(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 1 || agents[0].Name != "on" {
		t.Fatalf("enabled agents = %+v", agents)
	}
	if _, err := LoadACPConfig("", []string{root}); err != nil {
		t.Fatalf("empty path should be allowed: %v", err)
	}
	if _, err := LoadACPConfig(filepath.Join(t.TempDir(), "missing.json"), []string{root}); err == nil {
		t.Fatal("missing config should fail")
	}
}

func TestACPConfigFlagAndEnv(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(t.TempDir(), "acp.json")
	data := acpConfigJSON(t, map[string]any{
		"agents": []map[string]any{{"name": "pi", "command": []string{"pi", "--acp"}, "cwd": root}},
	})
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig([]string{"--server", "http://127.0.0.1", "--workspace-root", root, "--acp-config", path})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ACPConfig != path {
		t.Fatalf("ACPConfig = %q, want %q", cfg.ACPConfig, path)
	}
	t.Setenv("WAYSTATION_ACP_CONFIG", path)
	cfg, err = LoadConfig([]string{"--server", "http://127.0.0.1", "--workspace-root", root})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ACPConfig != path {
		t.Fatalf("ACPConfig from env = %q, want %q", cfg.ACPConfig, path)
	}
}
