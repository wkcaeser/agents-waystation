package internal

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseCodexCatalogBuildsModelReasoningAndPermissionFields(t *testing.T) {
	raw := []byte(`{
	  "models": [
	    {
	      "slug": "deepseek-v4.1-flash",
	      "display_name": "DeepSeek V4.1 Flash",
	      "visibility": "list",
	      "default_reasoning_level": "max",
	      "supported_reasoning_levels": [
	        {"effort": "low", "description": "Fast"},
	        {"effort": "max", "description": "Deep"}
	      ]
	    },
	    {
	      "slug": "hidden-internal",
	      "display_name": "Hidden",
	      "visibility": "hide"
	    },
	    {
	      "slug": "qwen3.8-max",
	      "display_name": "Qwen3.8 Max",
	      "visibility": "list",
	      "default_reasoning_level": "high",
	      "supported_reasoning_levels": [
	        {"effort": "medium", "description": "Balanced"},
	        {"effort": "high", "description": "Deep"}
	      ]
	    }
	  ]
	}`)
	var source codexModelList
	if err := json.Unmarshal(raw, &source); err != nil {
		t.Fatal(err)
	}
	catalog := makeCodexCatalog(source, codexDefaults{
		Model: "deepseek-v4.1-flash", ReasoningEffort: "max", Provider: "Test Provider",
	}, []string{"/home/me/projects"}, false)

	if catalog.Defaults["model"] != "deepseek-v4.1-flash" || catalog.Defaults["reasoningEffort"] != "max" {
		t.Fatalf("defaults = %#v", catalog.Defaults)
	}
	if catalog.Defaults["permissionMode"] != permissionWorkspaceWrite {
		t.Fatalf("permission default = %q", catalog.Defaults["permissionMode"])
	}
	models := catalog.Fields["model"].Options
	if len(models) != 2 || models[0].Value != "deepseek-v4.1-flash" || models[1].Value != "qwen3.8-max" {
		t.Fatalf("models = %#v", models)
	}
	if models[0].Group != "Test Provider" || models[1].Group != "Test Provider" {
		t.Fatalf("model groups = %q, %q", models[0].Group, models[1].Group)
	}
	if got := models[0].ReasoningEfforts; len(got) != 2 || got[0] != "low" || got[1] != "max" {
		t.Fatalf("reasoning efforts = %#v", got)
	}
	if len(catalog.Fields["reasoningEffort"].Options) != 4 {
		t.Fatalf("reasoning options = %#v", catalog.Fields["reasoningEffort"].Options)
	}
	if got := catalog.Fields["cwd"].Roots; len(got) != 1 || got[0] != "/home/me/projects" {
		t.Fatalf("cwd roots = %#v", got)
	}
	if !catalog.Capabilities["create"] || catalog.Capabilities["approve"] || !catalog.Capabilities["attachments"] || catalog.Capabilities["resume"] {
		t.Fatalf("capabilities = %#v", catalog.Capabilities)
	}
	encoded, err := json.Marshal(catalog)
	if err != nil || !json.Valid(encoded) {
		t.Fatalf("catalog is not valid JSON: %v", err)
	}
}

func TestParseCodexCatalogAdvertisesApproveOnlyWhenProbed(t *testing.T) {
	enabled := makeCodexCatalog(codexModelList{}, codexDefaults{}, []string{"/tmp"}, true)
	if !enabled.Capabilities["approve"] {
		t.Fatalf("approve capability = %#v", enabled.Capabilities)
	}
	if !enabled.Capabilities["resume"] {
		t.Fatalf("resume capability = %#v", enabled.Capabilities)
	}
	disabled := makeCodexCatalog(codexModelList{}, codexDefaults{}, []string{"/tmp"}, false)
	if disabled.Capabilities["approve"] {
		t.Fatalf("approve capability = %#v", disabled.Capabilities)
	}
	if disabled.Capabilities["resume"] {
		t.Fatalf("resume capability = %#v", disabled.Capabilities)
	}
	if !disabled.Capabilities["attachments"] {
		t.Fatalf("attachments capability = %#v", disabled.Capabilities)
	}
}

func TestReadCodexDefaultsOnlyReadsTopLevelValues(t *testing.T) {
	home := t.TempDir()
	config := []byte(`model = "deepseek-v4.1-flash"
model_reasoning_effort = "high"
model_provider = "My Gateway"
[model_providers.example]
model = "nested-model"
model_reasoning_effort = "max"
model_provider = "nested-provider"
`)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), config, 0o600); err != nil {
		t.Fatal(err)
	}
	defaults := readCodexDefaults(home)
	if defaults.Model != "deepseek-v4.1-flash" || defaults.ReasoningEffort != "high" || defaults.Provider != "My Gateway" {
		t.Fatalf("defaults = %#v", defaults)
	}
}

func TestCodexScannerRefreshesCatalogWithoutRestart(t *testing.T) {
	binDir := writeFakeCodex(t, `#!/bin/sh
case "$1" in
  --version) echo "codex-cli test" ;;
  debug) exec /bin/cat "$CODEX_HOME/models.json" ;;
  app-server)
    IFS= read -r line
    printf '{"id":1,"result":{}}\n'
    IFS= read -r line
    ;;
  *) exit 1 ;;
esac
`)
	t.Setenv("PATH", binDir)
	home := t.TempDir()
	scanner, err := NewCodexScanner(Config{CodexHome: home}, State{DeviceID: "dev-1"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	writeModels := func(raw string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(home, "models.json"), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	scan := func() *HarnessDescriptor {
		t.Helper()
		result, err := scanner.Scan(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return harnessByKind(result, "codex")
	}
	writeModels(`{"models":[{"slug":"model-a"}]}`)
	baseline := scan()
	if !strings.HasPrefix(baseline.GetConfigRevision(), "codex-codex-cli-test-") {
		t.Fatalf("initial revision = %q", baseline.GetConfigRevision())
	}
	writeModels(`{"models":[{"slug":"model-a"},{"slug":"model-b","visibility":"list"}]}`)
	if current := scan(); current.GetConfigRevision() != baseline.GetConfigRevision() {
		t.Fatal("scan re-probed the CLI within the cache window")
	}
	scanner.catalogRefreshAt = time.Now().Add(-codexCatalogMaxAge)
	updated := scan()
	if !harnessDescriptorsChanged([]*HarnessDescriptor{baseline}, []*HarnessDescriptor{updated}) {
		t.Fatal("a new model should trigger metadata publication")
	}
	models := harnessCatalogForTest(t, updated).Fields["model"].Options
	if len(models) != 2 || models[1].Value != "model-b" || models[1].Group != "Codex CLI" {
		t.Fatalf("refreshed models = %#v", models)
	}
	writeModels(`{"models":[{"slug":"model-a"},{"slug":"model-b","visibility":"list","unused":true}]}`)
	scanner.catalogRefreshAt = time.Now().Add(-codexCatalogMaxAge)
	if current := scan(); harnessDescriptorsChanged([]*HarnessDescriptor{updated}, []*HarnessDescriptor{current}) {
		t.Fatal("unadvertised metadata changed the catalog revision")
	}
	writeModels(`{"models":null}`)
	scanner.catalogRefreshAt = time.Now().Add(-codexCatalogMaxAge)
	if current := scan(); harnessDescriptorsChanged([]*HarnessDescriptor{updated}, []*HarnessDescriptor{current}) {
		t.Fatal("failed refresh replaced the last good catalog")
	}
}

func TestCodexCreateArgsMapCatalogSelections(t *testing.T) {
	args := buildCodexCreateArgs("/workspace/project", "deepseek-v4.1-flash", "max", permissionReadOnly)
	want := []string{
		"exec", "--json", "--skip-git-repo-check", "-C", "/workspace/project",
		"-m", "deepseek-v4.1-flash", "-c", `model_reasoning_effort="max"`, "-s", "read-only", "-",
	}
	if strings.Join(args, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("args = %#v, want %#v", args, want)
	}
}

func TestCodexArgsIncludeImagePaths(t *testing.T) {
	create := buildCodexCreateArgs("/workspace/project", "deepseek-v4.1-flash", "max", permissionReadOnly, "/tmp/one.png", "/tmp/two.jpg")
	createWant := []string{
		"exec", "--json", "--skip-git-repo-check", "-C", "/workspace/project",
		"-m", "deepseek-v4.1-flash", "-c", `model_reasoning_effort="max"`, "-s", "read-only",
		"-i", "/tmp/one.png", "-i", "/tmp/two.jpg", "-",
	}
	if strings.Join(create, "\x00") != strings.Join(createWant, "\x00") {
		t.Fatalf("create args = %#v, want %#v", create, createWant)
	}
	resume := buildCodexResumeArgs("native-session", "deepseek-v4.1-flash", "low", permissionReadOnly, "/tmp/one.png")
	resumeWant := []string{
		"exec", "resume", "native-session", "--json", "--skip-git-repo-check",
		"-m", "deepseek-v4.1-flash", "-c", `model_reasoning_effort="low"`, "-c", `sandbox_mode="read-only"`,
		"-i", "/tmp/one.png", "-",
	}
	if strings.Join(resume, "\x00") != strings.Join(resumeWant, "\x00") {
		t.Fatalf("resume args = %#v, want %#v", resume, resumeWant)
	}
}

func TestValidateCreateSelectionRejectsUnsafeValues(t *testing.T) {
	if err := validateCreateSelection("model\ninjection", "max", "read-only"); commandFailureCode(err) != "invalid_model" {
		t.Fatalf("invalid model error = %v", err)
	}
	if err := validateCreateSelection("model", "ma x", "read-only"); commandFailureCode(err) != "invalid_reasoning_effort" {
		t.Fatalf("invalid effort error = %v", err)
	}
	if err := validateCreateSelection("model", "max", "root"); commandFailureCode(err) != "invalid_permission_mode" {
		t.Fatalf("invalid permission error = %v", err)
	}
	if err := validateCreateSelection("model:latest", "max", permissionWorkspaceWrite); err != nil {
		t.Fatalf("valid selection rejected: %v", err)
	}
}

func TestFindNewUserMessageItemID(t *testing.T) {
	oldItem := ParsedItem{ItemID: "old", Kind: "message", PayloadJSON: []byte(`{"role":"user","blocks":[{"text":"hello"}]}`)}
	session := &ParsedSession{Items: []ParsedItem{
		oldItem,
		{ItemID: "new", Kind: "message", PayloadJSON: []byte(`{"role":"user","blocks":[{"text":"hello"}]}`)},
	}}
	if got := findNewUserMessageItemID(session, map[string]struct{}{"old": {}}, "hello"); got != "new" {
		t.Fatalf("new user item = %q", got)
	}
	if got := findNewUserMessageItemID(session, map[string]struct{}{"old": {}, "new": {}}, "hello"); got != "" {
		t.Fatalf("already-seen item matched: %q", got)
	}
}

func TestCodexResumeArgsInheritSessionControlSettings(t *testing.T) {
	args := buildCodexResumeArgs("native-session", "deepseek-v4.1-flash", "low", permissionReadOnly)
	want := []string{
		"exec", "resume", "native-session", "--json", "--skip-git-repo-check",
		"-m", "deepseek-v4.1-flash", "-c", `model_reasoning_effort="low"`, "-c", `sandbox_mode="read-only"`, "-",
	}
	if strings.Join(args, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("args = %#v, want %#v", args, want)
	}
}
