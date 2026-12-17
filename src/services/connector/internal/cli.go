package internal

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"time"
)

// cliSchema is the stable JSON envelope version for every finite CLI command.
const cliSchema = "waystation.cli/v1"

// Exit codes are part of the headless contract. They must not
// change without updating scripts and documentation.
const (
	exitOK          = 0
	exitInternal    = 1
	exitUsage       = 2
	exitPrereq      = 3
	exitNetwork     = 4
	exitAuth        = 5
	exitDoctor      = 6
	exitUnsupported = 7
	exitInterrupted = 130
)

// CLI owns process-level dependencies so tests can run finite commands
// without touching the network, systemd, or a real Harness installation.
type CLI struct {
	Stdout io.Writer
	Stderr io.Writer
	// Goos overrides runtime.GOOS for platform-gated commands (service).
	Goos string
	// HTTPClient is used by doctor/status network probes. Nil means a client
	// with the command timeout.
	HTTPClient *http.Client
	// ProbeHarness is injected by tests; nil uses the safe --version probe.
	ProbeHarness func(context.Context, Config, string) harnessInfo
	// RunConnector is injected by tests to verify dispatch without starting a
	// long-running connector. Nil uses the real run loop.
	RunConnector func(context.Context, []string) int
	// RunCommand is injected by tests to avoid invoking systemctl. Nil uses
	// exec.CommandContext.
	RunCommand func(context.Context, string, ...string) error
	// ExecutablePath overrides os.Executable for deterministic unit tests.
	ExecutablePath string
}

func NewCLI() *CLI {
	return &CLI{Stdout: os.Stdout, Stderr: os.Stderr, Goos: runtime.GOOS}
}

func (c *CLI) out() io.Writer {
	if c.Stdout != nil {
		return c.Stdout
	}
	return io.Discard
}

func (c *CLI) err() io.Writer {
	if c.Stderr != nil {
		return c.Stderr
	}
	return io.Discard
}

func (c *CLI) goos() string {
	if c.Goos != "" {
		return c.Goos
	}
	return runtime.GOOS
}

func (c *CLI) Run(ctx context.Context, args []string) int {
	code := c.dispatch(ctx, args)
	if code != exitOK && ctx.Err() != nil {
		return exitInterrupted
	}
	return code
}

func (c *CLI) dispatch(ctx context.Context, args []string) int {
	command, rest := splitCLICommand(args)
	switch command {
	case "run":
		runner := c.RunConnector
		if runner == nil {
			runner = c.defaultRunConnector
		}
		return runner(ctx, rest)
	case "pair":
		return c.runPair(ctx, rest)
	case "doctor":
		return c.runDoctor(ctx, rest)
	case "status":
		return c.runStatus(ctx, rest)
	case "harness list":
		return c.runHarnessList(ctx, rest)
	case "session list":
		return c.runSessionList(ctx, rest)
	case "service install":
		return c.runServiceInstall(ctx, rest)
	case "service uninstall":
		return c.runServiceUninstall(ctx, rest)
	case "self-uninstall":
		return c.runSelfUninstall(rest)
	case "dsh-bridge release":
		return c.runDSHBridgeRelease(rest)
	default:
		message := fmt.Sprintf("unknown command %q", command)
		if command == "harness" || command == "session" || command == "service" || command == "dsh-bridge" {
			message = fmt.Sprintf("missing subcommand for %q (expected list or install/uninstall)", command)
		}
		return c.usageError(command, args, message)
	}
}

// splitCLICommand only treats a leading non-flag argument as a subcommand.
// Everything else is the historical run invocation, including bare flags and
// --pair-code. This keeps old scripts working byte for byte.
func splitCLICommand(args []string) (string, []string) {
	if len(args) == 0 {
		return "run", nil
	}
	first := args[0]
	if strings.HasPrefix(first, "-") {
		return "run", args
	}
	switch first {
	case "run", "pair", "doctor", "status":
		return first, args[1:]
	case "harness", "session", "service", "dsh-bridge":
		if len(args) < 2 || strings.HasPrefix(args[1], "-") {
			return first, args[1:]
		}
		return first + " " + args[1], args[2:]
	default:
		return first, args[1:]
	}
}

func (c *CLI) usageError(command string, args []string, message string) int {
	jsonOut := wantsJSON(args)
	fmt.Fprintf(c.err(), "waystation-connector: %s\n", message)
	c.printUsage()
	if jsonOut {
		if command == "" {
			command = "unknown"
		}
		c.writeEnvelope(command, nil, nil, &cliError{Code: "usage", Message: message})
	}
	return exitUsage
}

func (c *CLI) printUsage() {
	fmt.Fprint(c.err(), `Usage:
  waystation-connector [flags]                              run (default)
  waystation-connector run [flags]
  waystation-connector pair --pair-code <code> [--force] [--json] [flags]
  waystation-connector doctor [--offline] [--json] [--timeout 5s] [flags]
  waystation-connector status [--online] [--json] [flags]
  waystation-connector harness list [--json] [--harness codex,claude,dsh] [flags]
  waystation-connector session list [--limit N] [--harness kind] [--json] [flags]
  waystation-connector service install [--dry-run] [--now] [--system] [--json] [flags]
  waystation-connector service uninstall [--dry-run] [--now] [--json] [flags]
`)
}

type cliError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type cliEnvelope struct {
	Schema   string    `json:"schema"`
	Command  string    `json:"command"`
	OK       bool      `json:"ok"`
	Data     any       `json:"data"`
	Warnings []string  `json:"warnings"`
	Error    *cliError `json:"error"`
}

func (c *CLI) writeEnvelope(command string, data any, warnings []string, errInfo *cliError) {
	if warnings == nil {
		warnings = []string{}
	}
	envelope := cliEnvelope{
		Schema: cliSchema, Command: command, OK: errInfo == nil,
		Data: data, Warnings: warnings, Error: errInfo,
	}
	encoder := json.NewEncoder(c.out())
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	_ = encoder.Encode(envelope)
}

// finish centralizes the envelope/diagnostic contract. stdout is reserved for
// the result (human or JSON); stderr carries diagnostics and errors.
func (c *CLI) finish(command string, jsonOut bool, data any, warnings []string, errInfo *cliError, exit int) int {
	if warnings == nil {
		warnings = []string{}
	}
	if errInfo != nil {
		fmt.Fprintf(c.err(), "Error: %s\n", errInfo.Message)
	}
	if jsonOut {
		c.writeEnvelope(command, data, warnings, errInfo)
	} else if errInfo == nil {
		for _, warning := range warnings {
			fmt.Fprintf(c.err(), "Warning: %s\n", warning)
		}
	}
	return exit
}

func (c *CLI) configError(command string, jsonOut bool, err error) int {
	return c.finish(command, jsonOut, nil, nil, &cliError{Code: "invalid_config", Message: err.Error()}, exitUsage)
}

// parseFlags applies the shared error contract to a subcommand flag set. It
// returns -1 when parsing succeeded, otherwise the process exit code.
func (c *CLI) parseFlags(fs *flag.FlagSet, args []string, command string, jsonOut bool) int {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		if jsonOut {
			c.writeEnvelope(command, nil, nil, &cliError{Code: "usage", Message: err.Error()})
		}
		return exitUsage
	}
	if fs.NArg() > 0 {
		message := fmt.Sprintf("unexpected argument %q", fs.Arg(0))
		fmt.Fprintf(c.err(), "Error: %s\n", message)
		if jsonOut {
			c.writeEnvelope(command, nil, nil, &cliError{Code: "usage", Message: message})
		}
		return exitUsage
	}
	return -1
}

func wantsJSON(args []string) bool {
	for _, arg := range args {
		if arg == "--" {
			return false
		}
		switch arg {
		case "--json", "-json", "--json=true", "-json=true":
			return true
		}
	}
	return false
}

func (c *CLI) httpGet(ctx context.Context, timeout time.Duration, rawURL, token string) (int, []byte, error) {
	requestCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := c.HTTPClient
	if client == nil {
		client = &http.Client{}
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, body, nil
}

// redactURLInText masks userinfo in diagnostics. Tokens never travel in the
// URL, but an operator can put credentials there and errors must not echo them.
func redactURLInText(text, rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.User == nil {
		return text
	}
	return strings.ReplaceAll(text, rawURL, parsed.Redacted())
}
