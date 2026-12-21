package internal

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const (
	permissionReadOnly       = "read-only"
	permissionWorkspaceWrite = "workspace-write"
	permissionFullAccess     = "danger-full-access"
)

var (
	codexModelPattern      = regexp.MustCompile(`^[A-Za-z0-9._:/-]+$`)
	reasoningEffortPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	reasoningOrder         = map[string]int{"minimal": 0, "low": 1, "medium": 2, "high": 3, "xhigh": 4, "max": 5}
)

type catalogOption struct {
	Value                  string   `json:"value"`
	Label                  string   `json:"label"`
	Group                  string   `json:"group,omitempty"`
	Description            string   `json:"description,omitempty"`
	DefaultReasoningEffort string   `json:"defaultReasoningEffort,omitempty"`
	ReasoningEfforts       []string `json:"reasoningEfforts,omitempty"`
}

type catalogField struct {
	Type        string          `json:"type"`
	Label       string          `json:"label"`
	Required    bool            `json:"required,omitempty"`
	Placeholder string          `json:"placeholder,omitempty"`
	Roots       []string        `json:"roots,omitempty"`
	Options     []catalogOption `json:"options,omitempty"`
}

type harnessCatalog struct {
	Revision     string                  `json:"revision"`
	Defaults     map[string]string       `json:"defaults"`
	Fields       map[string]catalogField `json:"fields"`
	Capabilities map[string]bool         `json:"capabilities"`
}

// capabilitySet is the single place that turns probe results into the
// capability names a Harness reports. The descriptor allowlist and the
// catalog map are derived from the same set, so catalog true entries can only
// confirm capabilities the descriptor already declares. Catalog false entries
// are explicit vetoes and may name a capability the descriptor does not
// advertise, such as selection.
type capabilitySet struct {
	catalog     bool
	control     bool
	approve     bool
	attachments bool
	desktopHost bool
	resume      bool
	steer       bool
	selection   bool
	// interruptDisabled decouples interrupt from control for a Harness whose
	// active execution transport cannot cancel a turn (a configured DSH
	// Desktop Bridge whose capabilities do not include interrupt). create/send
	// can still be true while Stop is not advertised, instead of advertising
	// interrupt that would lie.
	interruptDisabled bool
}

// list returns the descriptor capability names in the canonical wire order.
// A Harness without a usable catalog does not advertise catalog.
func (s capabilitySet) list() []string {
	capabilities := []string{"discover", "read", "tail"}
	if s.control {
		capabilities = append(capabilities, "create", "send")
		if !s.interruptDisabled {
			capabilities = append(capabilities, "interrupt")
		}
	}
	if s.approve {
		capabilities = append(capabilities, "approve")
	}
	if s.catalog {
		capabilities = append(capabilities, "catalog")
	}
	if s.attachments {
		capabilities = append(capabilities, "attachments")
	}
	if s.desktopHost {
		capabilities = append(capabilities, "desktop_host")
	}
	if s.resume {
		capabilities = append(capabilities, "resume")
	}
	if s.selection {
		capabilities = append(capabilities, "selection")
	}
	if s.steer {
		capabilities = append(capabilities, "steer")
	}
	return capabilities
}

// catalogCapabilities returns the catalog confirmation/veto map.
func (s capabilitySet) catalogCapabilities() map[string]bool {
	return map[string]bool{
		"create": s.control, "send": s.control, "interrupt": s.control && !s.interruptDisabled,
		"approve": s.approve, "attachments": s.attachments,
		"resume": s.resume, "steer": s.steer, "selection": s.selection,
	}
}

type codexModelList struct {
	Models []codexModelEntry `json:"models"`
}

type codexModelEntry struct {
	Slug                     string `json:"slug"`
	DisplayName              string `json:"display_name"`
	Visibility               string `json:"visibility"`
	DefaultReasoningLevel    string `json:"default_reasoning_level"`
	SupportedReasoningLevels []struct {
		Effort      string `json:"effort"`
		Description string `json:"description"`
	} `json:"supported_reasoning_levels"`
}

type codexDefaults struct {
	Model           string
	ReasoningEffort string
	Provider        string
}

type commandError struct {
	Code string
	Err  error
}

func (e *commandError) Error() string { return e.Err.Error() }
func (e *commandError) Unwrap() error { return e.Err }

// buildCodexCatalog queries the local Codex CLI for its model catalog and
// combines it with the Connector's workspace policy. A failure is non-fatal:
// the caller keeps the Harness discoverable and retries on a later scan.
// approve is true only when a real app-server initialize handshake succeeded.
func buildCodexCatalog(ctx context.Context, cfg Config, version string) (string, string, bool, error) {
	binary, err := exec.LookPath("codex")
	if err != nil {
		return "", "", false, err
	}
	cmd := exec.CommandContext(ctx, binary, "debug", "models")
	cmd.Env = codexEnv(cfg.CodexHome)
	out, err := cmd.Output()
	if err != nil {
		return "", "", false, fmt.Errorf("codex debug models: %w", err)
	}
	var source codexModelList
	if err := json.Unmarshal(out, &source); err != nil {
		return "", "", false, fmt.Errorf("decode Codex model catalog: %w", err)
	}
	if source.Models == nil {
		return "", "", false, fmt.Errorf("Codex model catalog did not contain a models array")
	}
	approve := false
	if probeErr := probeCodexAppServer(ctx, cfg); probeErr != nil {
		slog.Warn("codex app-server approvals unavailable; approve capability is off", "error", probeErr)
	} else {
		approve = true
	}
	defaults := readCodexDefaults(cfg.CodexHome)
	catalog := makeCodexCatalog(source, defaults, cfg.WorkspaceRoots, approve)
	revisionInput, err := json.Marshal(catalog)
	if err != nil {
		return "", "", approve, err
	}
	// Hash only the advertised catalog: changes in unused raw CLI metadata
	// must not invalidate a model selection in progress.
	sum := sha256.Sum256(revisionInput)
	catalog.Revision = "codex-" + sanitizeRevisionPart(version) + "-" + hex.EncodeToString(sum[:6])
	encoded, err := json.Marshal(catalog)
	if err != nil {
		return "", "", approve, err
	}
	return string(encoded), catalog.Revision, approve, nil
}

func makeCodexCatalog(source codexModelList, defaults codexDefaults, roots []string, approve bool) harnessCatalog {
	group := strings.TrimSpace(defaults.Provider)
	if group == "" {
		group = "Codex CLI"
	}
	models := make([]catalogOption, 0, len(source.Models))
	modelSeen := map[string]struct{}{}
	effortSeen := map[string]catalogOption{}
	for _, entry := range source.Models {
		slug := strings.TrimSpace(entry.Slug)
		if slug == "" || (entry.Visibility != "" && entry.Visibility != "list") {
			continue
		}
		if _, ok := modelSeen[slug]; ok {
			continue
		}
		modelSeen[slug] = struct{}{}
		label := strings.TrimSpace(entry.DisplayName)
		if label == "" {
			label = slug
		}
		levels := make([]string, 0, len(entry.SupportedReasoningLevels))
		for _, level := range entry.SupportedReasoningLevels {
			value := strings.TrimSpace(level.Effort)
			if value == "" {
				continue
			}
			levels = append(levels, value)
			if _, ok := effortSeen[value]; !ok {
				effortSeen[value] = catalogOption{Value: value, Label: titleCase(value), Description: strings.TrimSpace(level.Description)}
			}
		}
		sort.SliceStable(levels, func(i, j int) bool {
			left, lok := reasoningOrder[levels[i]]
			right, rok := reasoningOrder[levels[j]]
			if lok && rok {
				return left < right
			}
			if lok != rok {
				return lok
			}
			return levels[i] < levels[j]
		})
		models = append(models, catalogOption{
			Value: slug, Label: label, Group: group, DefaultReasoningEffort: strings.TrimSpace(entry.DefaultReasoningLevel), ReasoningEfforts: levels,
		})
	}

	configuredModel := strings.TrimSpace(defaults.Model)
	if configuredModel != "" {
		if _, ok := modelSeen[configuredModel]; !ok {
			models = append(models, catalogOption{Value: configuredModel, Label: configuredModel, Group: group, DefaultReasoningEffort: strings.TrimSpace(defaults.ReasoningEffort), ReasoningEfforts: []string{}})
		}
	}
	defaultModel := configuredModel
	if defaultModel == "" && len(models) > 0 {
		defaultModel = models[0].Value
	}
	defaultEffort := strings.TrimSpace(defaults.ReasoningEffort)
	for _, model := range models {
		if model.Value == defaultModel && defaultEffort == "" {
			defaultEffort = model.DefaultReasoningEffort
			break
		}
	}

	efforts := make([]catalogOption, 0, len(effortSeen))
	for _, option := range effortSeen {
		efforts = append(efforts, option)
	}
	sort.SliceStable(efforts, func(i, j int) bool {
		left, lok := reasoningOrder[efforts[i].Value]
		right, rok := reasoningOrder[efforts[j].Value]
		if lok && rok {
			return left < right
		}
		if lok != rok {
			return lok
		}
		return efforts[i].Value < efforts[j].Value
	})

	workspaceRoots := make([]string, 0, len(roots))
	for _, root := range roots {
		if abs, err := filepath.Abs(root); err == nil {
			workspaceRoots = append(workspaceRoots, abs)
		}
	}

	return harnessCatalog{
		Defaults: map[string]string{
			"model": defaultModel, "reasoningEffort": defaultEffort, "permissionMode": permissionWorkspaceWrite,
		},
		Fields: map[string]catalogField{
			"cwd": {
				Type: "path", Label: "Working directory", Required: true, Placeholder: "/path/to/project", Roots: workspaceRoots,
			},
			"model": {
				Type: "select", Label: "Model", Options: models,
			},
			"reasoningEffort": {
				Type: "select", Label: "Reasoning effort", Options: efforts,
			},
			"permissionMode": {
				Type: "select", Label: "Permissions", Options: []catalogOption{
					{Value: permissionReadOnly, Label: "Read only", Description: "Agent can inspect the workspace but cannot write files."},
					{Value: permissionWorkspaceWrite, Label: "Workspace write", Description: "Agent can edit the selected workspace."},
					{Value: permissionFullAccess, Label: "Full access", Description: "Agent can read and write outside the workspace. Use with care."},
				},
			},
		},
		Capabilities: capabilitySet{
			control: true, approve: approve, attachments: true, resume: approve, steer: approve, selection: true,
		}.catalogCapabilities(),
	}
}

func codexHarnessRoot(codexHome string) string {
	if abs, err := filepath.Abs(codexHome); err == nil {
		return abs
	}
	return codexHome
}

func readCodexDefaults(codexHome string) codexDefaults {
	path := filepath.Join(codexHome, "config.toml")
	file, err := os.Open(path)
	if err != nil {
		return codexDefaults{}
	}
	defer file.Close()
	var defaults codexDefaults
	scanner := bufio.NewScanner(file)
	inTable := false
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			inTable = true
			continue
		}
		if inTable || !strings.Contains(line, "=") {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		key := strings.TrimSpace(parts[0])
		value := parseSimpleTOMLString(strings.TrimSpace(parts[1]))
		switch key {
		case "model":
			defaults.Model = value
		case "model_reasoning_effort":
			defaults.ReasoningEffort = value
		case "model_provider":
			defaults.Provider = value
		}
	}
	return defaults
}

func parseSimpleTOMLString(value string) string {
	if value == "" {
		return ""
	}
	if value[0] == '"' || value[0] == '\'' {
		quote := value[0]
		if end := strings.IndexByte(value[1:], quote); end >= 0 {
			return value[1 : end+1]
		}
		return ""
	}
	if comment := strings.Index(value, "#"); comment >= 0 {
		value = strings.TrimSpace(value[:comment])
	}
	return strings.Trim(value, "\"")
}

func sanitizeRevisionPart(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	var b strings.Builder
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '-' {
			b.WriteRune(r)
		} else if b.Len() > 0 && !strings.HasSuffix(b.String(), "-") {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 48 {
		out = out[:48]
	}
	if out == "" {
		out = "unknown"
	}
	return out
}

func titleCase(value string) string {
	if value == "" {
		return ""
	}
	return strings.ToUpper(value[:1]) + value[1:]
}

func validateCreateSelection(model, reasoningEffort, permissionMode string) error {
	model = strings.TrimSpace(model)
	if model != "" && (len(model) > 128 || !codexModelPattern.MatchString(model)) {
		return &commandError{Code: "invalid_model", Err: fmt.Errorf("invalid model id")}
	}
	reasoningEffort = strings.TrimSpace(reasoningEffort)
	if reasoningEffort != "" && (len(reasoningEffort) > 32 || !reasoningEffortPattern.MatchString(reasoningEffort)) {
		return &commandError{Code: "invalid_reasoning_effort", Err: fmt.Errorf("invalid reasoning effort")}
	}
	switch strings.TrimSpace(permissionMode) {
	case "", permissionReadOnly, permissionWorkspaceWrite, permissionFullAccess:
		return nil
	default:
		return &commandError{Code: "invalid_permission_mode", Err: fmt.Errorf("permissionMode must be read-only, workspace-write, or danger-full-access")}
	}
}

func buildCodexCreateArgs(cwd, model, reasoningEffort, permissionMode string, images ...string) []string {
	args := []string{"exec", "--json", "--skip-git-repo-check", "-C", cwd}
	args = appendCodexRuntimeArgs(args, model, reasoningEffort)
	if permissionMode = strings.TrimSpace(permissionMode); permissionMode != "" {
		args = append(args, "-s", permissionMode)
	}
	args = appendCodexImageArgs(args, images)
	return append(args, "-")
}

func buildCodexResumeArgs(nativeSessionID, model, reasoningEffort, permissionMode string, images ...string) []string {
	args := []string{"exec", "resume", nativeSessionID, "--json", "--skip-git-repo-check"}
	args = appendCodexRuntimeArgs(args, model, reasoningEffort)
	if permissionMode = strings.TrimSpace(permissionMode); permissionMode != "" {
		args = append(args, "-c", fmt.Sprintf("sandbox_mode=%q", permissionMode))
	}
	args = appendCodexImageArgs(args, images)
	return append(args, "-")
}

func appendCodexImageArgs(args []string, images []string) []string {
	for _, image := range images {
		if image = strings.TrimSpace(image); image != "" {
			args = append(args, "-i", image)
		}
	}
	return args
}

func appendCodexRuntimeArgs(args []string, model, reasoningEffort string) []string {
	if model = strings.TrimSpace(model); model != "" {
		args = append(args, "-m", model)
	}
	if reasoningEffort = strings.TrimSpace(reasoningEffort); reasoningEffort != "" {
		args = append(args, "-c", fmt.Sprintf("model_reasoning_effort=%q", reasoningEffort))
	}
	return args
}

// codexEnv pins Codex to the same CODEX_HOME the Connector scans even when the
// path came from --codex-home rather than the process environment.
func codexEnv(codexHome string) []string {
	env := childProcessEnv()
	if strings.TrimSpace(codexHome) == "" {
		return env
	}
	prefix := "CODEX_HOME="
	out := make([]string, 0, len(env)+1)
	for _, item := range env {
		if !strings.HasPrefix(item, prefix) {
			out = append(out, item)
		}
	}
	return append(out, prefix+codexHome)
}
