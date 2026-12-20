package internal

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func envValue(env []string, key string) (string, bool) {
	prefix := key + "="
	for _, item := range env {
		if strings.HasPrefix(item, prefix) {
			return strings.TrimPrefix(item, prefix), true
		}
	}
	return "", false
}

func TestFilterControlPlaneEnvRemovesWaystationAndKeepsUserValues(t *testing.T) {
	input := []string{
		"PATH=/usr/bin",
		"HOME=/home/user",
		"WAYSTATION_CONNECTOR_TOKEN=secret-token",
		"WAYSTATION_PAIR_CODE=pair-code",
		"WAYSTATION_DSH_WEB_URL=http://127.0.0.1:3080",
		"WAYSTATION_CONNECTOR_SECRET=shh",
		"WAYSTATION_STATE_DIR=/tmp/state",
		"Waystation_Token=mixed-case-secret",
		"waystation_pair_code=lower-case-secret",
		"OPENCODE_GO_API_KEY=user-key",
		"ANTHROPIC_API_KEY=sk-ant",
		"DEEPSEEK_API_KEY=deep",
		"CODEX_HOME=/home/user/.codex",
	}
	filtered := filterControlPlaneEnv(input)
	for _, item := range filtered {
		if strings.HasPrefix(strings.ToUpper(item), "WAYSTATION_") {
			t.Fatalf("control-plane variable leaked into child env: %q", item)
		}
	}
	for key, want := range map[string]string{
		"PATH": "/usr/bin", "HOME": "/home/user",
		"OPENCODE_GO_API_KEY": "user-key", "ANTHROPIC_API_KEY": "sk-ant",
		"DEEPSEEK_API_KEY": "deep", "CODEX_HOME": "/home/user/.codex",
	} {
		got, ok := envValue(filtered, key)
		if !ok || got != want {
			t.Fatalf("%s = %q (ok=%v), want %q", key, got, ok, want)
		}
	}
}

func TestHarnessEnvBuildersRemoveControlPlaneSecrets(t *testing.T) {
	t.Setenv("WAYSTATION_CONNECTOR_TOKEN", "connector-secret")
	t.Setenv("WAYSTATION_PAIR_CODE", "pair-secret")
	t.Setenv("WAYSTATION_CONNECTOR_ATTACHMENT_ALLOWED_MIME", "image/png")
	t.Setenv("WAYSTATION_TEST_USER_API_KEY", "should-not-matter")
	t.Setenv("OPENCODE_GO_API_KEY", "kept-api-key")

	environments := map[string][]string{
		"codex":   codexEnv("/tmp/codex-home"),
		"claude":  claudeEnv("/tmp/claude-home"),
		"dsh":     dshEnv("/tmp/dsh-home"),
		"acp":     acpEnvironment(map[string]string{"ACP_X": "1"}),
		"claudeP": claudeProbeEnv("http://127.0.0.1:1", "/tmp/claude-probe", "/tmp/probe-tmp"),
	}
	for name, env := range environments {
		if value, ok := envValue(env, "WAYSTATION_CONNECTOR_TOKEN"); ok {
			t.Fatalf("%s env leaked token: %q", name, value)
		}
		if value, ok := envValue(env, "WAYSTATION_PAIR_CODE"); ok {
			t.Fatalf("%s env leaked pair code: %q", name, value)
		}
		if _, ok := envValue(env, "WAYSTATION_TEST_USER_API_KEY"); ok {
			t.Fatalf("%s env leaked a WAYSTATION_* variable", name)
		}
	}
	if value, _ := envValue(environments["dsh"], "DSH_HOME"); value != "/tmp/dsh-home" {
		t.Fatalf("dsh DSH_HOME = %q", value)
	}
	if value, _ := envValue(environments["codex"], "CODEX_HOME"); value != "/tmp/codex-home" {
		t.Fatalf("codex CODEX_HOME = %q", value)
	}
	if value, _ := envValue(environments["claude"], "CLAUDE_CONFIG_DIR"); value != "/tmp/claude-home" {
		t.Fatalf("claude CLAUDE_CONFIG_DIR = %q", value)
	}
	if value, _ := envValue(environments["acp"], "ACP_X"); value != "1" {
		t.Fatalf("acp override missing: %q", value)
	}
	acpWithSecret := acpEnvironment(map[string]string{
		"ACP_X":                        "1",
		"WAYSTATION_CONNECTOR_TOKEN":   "leaked-sentinel",
		"WAYSTATION_PAIR_CODE":         "leaked-pair",
		"WAYSTATION_DSH_WEB_TOKEN_LOG": "/tmp/x",
		"Waystation_Token":             "mixed-case-sentinel",
	})
	for _, item := range acpWithSecret {
		if strings.HasPrefix(strings.ToUpper(item), "WAYSTATION_") {
			t.Fatalf("acp env override leaked control-plane variable: %q", item)
		}
	}
	if value, _ := envValue(acpWithSecret, "ACP_X"); value != "1" {
		t.Fatalf("acp non-secret override missing: %q", value)
	}
}

// TestOnlyChildEnvHelperReadsProcessEnvironment ensures every spawned agent
// process goes through the filtered helper instead of inheriting os.Environ()
// directly.
func TestOnlyChildEnvHelperReadsProcessEnvironment(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate test file")
	}
	dir := filepath.Dir(file)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if name == "child_env.go" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "os.Environ()") {
			t.Fatalf("%s reads os.Environ() directly; use childProcessEnv() so WAYSTATION_* secrets never reach child processes", name)
		}
	}
}
