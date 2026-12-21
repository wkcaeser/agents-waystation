package internal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const dshProbeTimeout = 15 * time.Second

var dshPermissionValues = []string{"read-only", "workspace-write", "danger-full-access"}

type dshProbe struct {
	Available              bool
	Version                string
	Control                bool
	SupportsSessionID      bool
	SupportsApprovalPolicy bool
	WebAttachments         bool
	Error                  string
}

type dshProbeFunc func(context.Context, Config) dshProbe

func probeDSHCLI(ctx context.Context, cfg Config) dshProbe {
	binary, err := exec.LookPath("dsh")
	if err != nil {
		return dshProbe{Error: "dsh CLI is not installed or not in PATH"}
	}
	probe := dshProbe{Available: true, Version: "unknown"}
	versionCtx, cancel := context.WithTimeout(ctx, dshProbeTimeout)
	version, versionErr := runDSHProbeCommand(versionCtx, binary, cfg, "--version")
	cancel()
	if versionErr != nil {
		probe.Error = "dsh --version failed"
		return probe
	}
	if trimmed := strings.TrimSpace(version); trimmed != "" {
		probe.Version = trimmed
	}
	helpCtx, cancel := context.WithTimeout(ctx, dshProbeTimeout)
	help, helpErr := runDSHProbeCommand(helpCtx, binary, cfg, "--profile", "headless", "--help")
	cancel()
	if helpErr != nil {
		probe.Error = "dsh headless --help failed"
		return probe
	}
	probe.Control = strings.Contains(help, "--json") &&
		strings.Contains(help, "--session-id") &&
		strings.Contains(help, "--permission-mode")
	probe.SupportsSessionID = strings.Contains(help, "--session-id")
	probe.SupportsApprovalPolicy = strings.Contains(help, "--approval-policy")
	if strings.TrimSpace(os.Getenv("DEEPSEEK_API_KEY")) == "" &&
		strings.TrimSpace(os.Getenv("OPENCODE_API_KEY")) == "" &&
		strings.TrimSpace(os.Getenv("OPENCODE_GO_API_KEY")) == "" {
		// The shipped headless profile routes through llm-pi-ai's opencode-go
		// provider (`apiKeyEnv: OPENCODE_GO_API_KEY`), so a key under that name
		// is as valid as the older two. Without any key the CLI exposes
		// help/session flags but every turn fails MISSING_CREDENTIAL.
		probe.Control = false
		probe.SupportsSessionID = false
		probe.SupportsApprovalPolicy = false
		probe.Error = "dsh headless credential is not configured; sessions remain read-only"
	}
	return probe
}

func runDSHProbeCommand(ctx context.Context, binary string, cfg Config, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = dshEnv(cfg.DSHHome)
	out, err := cmd.Output()
	return string(out), err
}

func buildDSHCatalog(cfg Config, probe dshProbe, bridgeCaps ...dshBridgeCapabilities) (string, string) {
	bridge := dshBridgeCapabilities{}
	if len(bridgeCaps) > 0 {
		bridge = bridgeCaps[0]
	}
	roots := make([]string, 0, len(cfg.WorkspaceRoots))
	for _, root := range cfg.WorkspaceRoots {
		if absolute, err := filepath.Abs(root); err == nil {
			roots = append(roots, absolute)
		}
	}
	permissions := make([]catalogOption, 0, len(dshPermissionValues))
	for _, value := range dshPermissionValues {
		permissions = append(permissions, catalogOption{Value: value, Label: dshPermissionLabel(value)})
	}
	control := probe.Control || bridge.Send
	resume := control && probe.SupportsSessionID
	if bridge.Configured && !bridge.Optional {
		control = bridge.Send
		resume = bridge.Send
	}
	catalog := harnessCatalog{
		Revision: dshCatalogRevision(roots, probe, bridge),
		Defaults: map[string]string{"permissionMode": "workspace-write"},
		Fields: map[string]catalogField{
			"cwd": {
				Type: "path", Label: "Working directory", Required: true, Placeholder: "/path/to/project", Roots: roots,
			},
			"permissionMode": {
				Type: "select", Label: "Permissions", Options: permissions,
			},
		},
		Capabilities: capabilitySet{
			control: control, resume: resume, steer: control && !bridge.Configured,
			interruptDisabled: bridge.Configured && !bridge.Interrupt,
			attachments:       (bridge.Configured && bridge.Attachments && bridge.Send) || probe.WebAttachments,
		}.catalogCapabilities(),
	}
	encoded, err := json.Marshal(catalog)
	if err != nil {
		return "{}", ""
	}
	return string(encoded), catalog.Revision
}

func dshCatalogRevision(roots []string, probe dshProbe, bridge dshBridgeCapabilities) string {
	input := strings.Join([]string{
		probe.Version, fmt.Sprintf("control=%t", probe.Control),
		fmt.Sprintf("sessionId=%t", probe.SupportsSessionID),
		fmt.Sprintf("approvalPolicy=%t", probe.SupportsApprovalPolicy),
		fmt.Sprintf("bridgeConfigured=%t", bridge.Configured),
		fmt.Sprintf("bridgeSend=%t", bridge.Send),
		fmt.Sprintf("bridgeInterrupt=%t", bridge.Interrupt),
		fmt.Sprintf("bridgeAttachments=%t", bridge.Attachments),
		fmt.Sprintf("webAttachments=%t", probe.WebAttachments),
		strings.Join(roots, "\x00"),
	}, "\x00")
	sum := sha256.Sum256([]byte(input))
	return "dsh-" + sanitizeRevisionPart(probe.Version) + "-" + hex.EncodeToString(sum[:6])
}

func dshPermissionLabel(value string) string {
	switch value {
	case "read-only":
		return "Read only"
	case "workspace-write":
		return "Workspace write"
	case "danger-full-access":
		return "Full access"
	default:
		return titleCase(value)
	}
}

func validateDSHSelection(permissionMode string) error {
	permissionMode = strings.TrimSpace(permissionMode)
	if permissionMode != "" && !containsString(dshPermissionValues, permissionMode) {
		return &commandError{Code: "invalid_permission_mode", Err: errors.New("permissionMode must be read-only, workspace-write, or danger-full-access")}
	}
	return nil
}

func buildDSHArgs(prompt, sessionID, permissionMode string, supportsApprovalPolicy bool, resume bool) []string {
	return append(buildDSHBaseArgs(sessionID, permissionMode, supportsApprovalPolicy, resume), prompt)
}

// buildDSHStdinArgs feeds the task through stdin instead of argv. On Windows
// the `dsh` launcher is a .cmd wrapper, and os/exec's cmd.exe quoting mangles a
// task argument that contains spaces (the resulting error splits the launcher
// path at "DeepSeek Harness"). Stdin is documented by `dsh headless --help`
// and keeps every argv element space-free.
func buildDSHStdinArgs(sessionID, permissionMode string, supportsApprovalPolicy bool, resume bool) []string {
	return append(buildDSHBaseArgs(sessionID, permissionMode, supportsApprovalPolicy, resume), "-")
}

func buildDSHBaseArgs(sessionID, permissionMode string, supportsApprovalPolicy bool, resume bool) []string {
	args := []string{"--profile", "headless", "--json"}
	if resume && strings.TrimSpace(sessionID) != "" {
		args = append(args, "--session-id", sessionID)
	}
	if permissionMode = strings.TrimSpace(permissionMode); permissionMode != "" {
		args = append(args, "--permission-mode", permissionMode)
	}
	if supportsApprovalPolicy {
		// The connector cannot answer DSH approvals (approve:false): headless
		// has no live approval-response channel, so never is the only policy
		// that cannot hang the run.
		args = append(args, "--approval-policy", "never")
	}
	return args
}

type dshHeadlessEvent struct {
	Type      string `json:"type"`
	SessionID string `json:"sessionId"`
	Cwd       string `json:"cwd"`
	Text      string `json:"text"`
	Reason    struct {
		Kind  string `json:"kind"`
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	} `json:"reason"`
	Data json.RawMessage `json:"data"`
}

// parseDSHHeadlessOutput extracts session id/result/error from
// `dsh --profile headless --json` NDJSON. The 0.2.2-rc.1 schema emits
// `session`, `status`, and `final` events; older/variant assistant events are
// accepted defensively.
func parseDSHHeadlessOutput(output string) (sessionID, lastMessage string, isError bool, errorMessage string) {
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var event dshHeadlessEvent
		if json.Unmarshal([]byte(line), &event) != nil {
			continue
		}
		if event.SessionID != "" {
			sessionID = event.SessionID
		}
		switch event.Type {
		case "final":
			if event.Text != "" {
				lastMessage = event.Text
			}
			if event.Reason.Kind == "error" || event.Reason.Error.Message != "" {
				isError = true
				errorMessage = event.Reason.Error.Message
			}
		case "assistant/message":
			var data dshAssistantData
			if json.Unmarshal(event.Data, &data) == nil {
				text := dshBlocksText(data.Message.Content)
				if text != "" {
					lastMessage = text
				}
			}
		case "error":
			isError = true
			errorMessage = event.Reason.Error.Message
			if errorMessage == "" {
				errorMessage = event.Text
			}
		}
	}
	return sessionID, lastMessage, isError, errorMessage
}

func dshEnv(dshHome string) []string {
	env := childProcessEnv()
	if strings.TrimSpace(dshHome) == "" {
		return env
	}
	prefix := "DSH_HOME="
	out := make([]string, 0, len(env)+1)
	for _, item := range env {
		if !strings.HasPrefix(item, prefix) {
			out = append(out, item)
		}
	}
	return append(out, prefix+dshHome)
}
