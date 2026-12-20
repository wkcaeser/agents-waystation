package internal

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	ServerURL string
	// ServerURLExplicit records whether --server or WAYSTATION_SERVER_URL
	// supplied the URL for this run (as opposed to falling back to state.json or
	// the built-in default). It is runtime-only and never persisted.
	ServerURLExplicit       bool
	Token                   string
	PairCode                string
	StateDir                string
	CodexHome               string
	ClaudeHome              string
	DSHHome                 string
	DSHWebURL               string
	DSHWebTokenLog          string
	DSHBridgeRendezvous     string
	DSHBridgeURL            string
	DSHBridgeTokenFile      string
	DSHBridgeStagingDir     string
	DSHBridgeAuto           bool
	DSHBridgeOwnRouter      bool
	DSHBridgeRouterBinary   string
	DSHBridgeRequestTimeout time.Duration
	ACPConfig               string
	// MockHarness enables the E1 extensibility harness.
	MockHarness             bool
	HostKind                string
	DeviceID                string
	IntervalSec             int
	WorkspaceRoots          []string
	AttachmentMaxBytes      int64
	AttachmentImageMaxBytes int64
	AttachmentAllowedMIME   string
	OutboxMaxRows           int
	OutboxMaxBytes          int64
	// MetricsInterval controls the host resource summary cadence. Metrics are
	// enabled by default for every connector; --metrics-disabled opts out.
	MetricsInterval time.Duration
	MetricsDisabled bool
	// HostRoot is an optional read-only host filesystem mount (for example
	// /host inside a Docker connector). It makes disk collection report the
	// host's mounts instead of the container's overlay root.
	HostRoot string
	// NoticeMaxWait optionally caps how long a NoNoticeTTL approval/question
	// notice stays open. Zero (the default) preserves wait-until-answered.
	NoticeMaxWait time.Duration
}

const defaultConnectorServerURL = "http://127.0.0.1:8080"

// configFlags owns the flag values shared by run and the finite CLI
// subcommands. Keeping one definition guarantees that a flag accepted by one
// command has the same env/default precedence everywhere.
type configFlags struct {
	cfg          Config
	roots        stringList
	serverURLSet bool
}

// serverURLValue records whether --server was supplied explicitly so a paired
// connector can fall back to the URL persisted in state.json instead of always
// dialing the built-in default.
type serverURLValue struct {
	value *string
	set   *bool
}

func (v serverURLValue) String() string { return *v.value }

func (v serverURLValue) Set(raw string) error {
	*v.value = raw
	*v.set = true
	return nil
}

func newConfigFlagSet(name string, output io.Writer) (*flag.FlagSet, *configFlags) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	if output != nil {
		fs.SetOutput(output)
	}
	values := &configFlags{}
	cfg := &values.cfg
	cfg.ServerURL = envOr("WAYSTATION_SERVER_URL", defaultConnectorServerURL)
	if strings.TrimSpace(os.Getenv("WAYSTATION_SERVER_URL")) != "" {
		values.serverURLSet = true
	}
	fs.Var(serverURLValue{value: &cfg.ServerURL, set: &values.serverURLSet}, "server", "Waystation server URL")
	fs.StringVar(&cfg.Token, "token", os.Getenv("WAYSTATION_CONNECTOR_TOKEN"), "connector token")
	fs.StringVar(&cfg.PairCode, "pair-code", os.Getenv("WAYSTATION_PAIR_CODE"), "one-time pairing code")
	fs.StringVar(&cfg.StateDir, "state-dir", envOr("WAYSTATION_STATE_DIR", defaultStateDir()), "connector state directory")
	fs.StringVar(&cfg.CodexHome, "codex-home", envOr("CODEX_HOME", defaultCodexHome()), "Codex home directory")
	fs.StringVar(&cfg.ClaudeHome, "claude-home", envOr("CLAUDE_CONFIG_DIR", defaultClaudeHome()), "Claude Code config directory")
	fs.StringVar(&cfg.DSHHome, "dsh-home", envOr("DSH_HOME", defaultDSHHome()), "DeepSeek Harness home directory")
	fs.StringVar(&cfg.DSHWebURL, "dsh-web-url", envOr("WAYSTATION_DSH_WEB_URL", "http://127.0.0.1:3080"), "loopback DSH Web base URL for model selection (empty disables)")
	fs.StringVar(&cfg.DSHWebTokenLog, "dsh-web-token-log", strings.TrimSpace(os.Getenv("WAYSTATION_DSH_WEB_TOKEN_LOG")), "DSH Web log containing the launch token (default: $DSH_HOME/web.log)")
	// DSH Desktop Bridge is opt-in. Nothing is derived from Agents Anywhere's
	// well-known rendezvous and no secret is read unless one of these explicit
	// settings points at it. Router ownership is retired as a product default:
	// it replaces the vendor rendezvous and needs a separately installed
	// meshcall-router, which the Connector no longer ships or looks up on its
	// own.
	fs.BoolVar(&cfg.DSHBridgeAuto, "dsh-bridge-auto", false, "explicitly probe the local DSH Desktop vendor bridge rendezvous (default: false; off unless this flag is set)")
	fs.BoolVar(&cfg.DSHBridgeOwnRouter, "dsh-bridge-own-router", false, "explicitly host the MeshCall Router for the DSH Desktop plugin and take over its rendezvous (default: false; requires a separately installed meshcall-router)")
	fs.StringVar(&cfg.DSHBridgeRouterBinary, "dsh-bridge-router-binary", "", "meshcall-router executable for the explicit --dsh-bridge-own-router (default: $MESHCALL_ROUTER_BINARY, then PATH)")
	fs.StringVar(&cfg.DSHBridgeRendezvous, "dsh-bridge-rendezvous", strings.TrimSpace(os.Getenv("WAYSTATION_DSH_BRIDGE_RENDEZVOUS")), "explicit MeshCall rendezvous JSON for the DSH Desktop Bridge (default: auto-detected)")
	fs.StringVar(&cfg.DSHBridgeURL, "dsh-bridge-url", strings.TrimSpace(os.Getenv("WAYSTATION_DSH_BRIDGE_URL")), "explicit MeshCall endpoint URL (ws://, wss://, unix://, pipe://) for the DSH Desktop Bridge")
	fs.StringVar(&cfg.DSHBridgeTokenFile, "dsh-bridge-token-file", strings.TrimSpace(os.Getenv("WAYSTATION_DSH_BRIDGE_TOKEN_FILE")), "explicit 0600 file containing the DSH Bridge token for --dsh-bridge-url")
	fs.StringVar(&cfg.DSHBridgeStagingDir, "dsh-bridge-staging-dir", strings.TrimSpace(os.Getenv("WAYSTATION_DSH_BRIDGE_STAGING_DIR")), "explicit plugin attachment staging directory for --dsh-bridge-url (required for image attachments)")
	fs.DurationVar(&cfg.DSHBridgeRequestTimeout, "dsh-bridge-request-timeout", defaultDSHBridgeRequestTimeout, "bounded timeout for one DSH Bridge startTurn/create RPC")
	fs.BoolVar(&cfg.MockHarness, "mock-harness", envBool("WAYSTATION_MOCK_HARNESS", false), "enable the deterministic mock harness (E1 extensibility proof)")
	fs.StringVar(&cfg.ACPConfig, "acp-config", strings.TrimSpace(os.Getenv("WAYSTATION_ACP_CONFIG")), "path to the ACP agent JSON configuration")
	fs.StringVar(&cfg.HostKind, "host-kind", envOr("WAYSTATION_HOST_KIND", defaultHostKind()), "desktop or server")
	fs.IntVar(&cfg.IntervalSec, "interval", 30, "reconcile interval in seconds (fsnotify provides immediate triggers)")
	fs.Int64Var(&cfg.AttachmentMaxBytes, "attachment-max-bytes", envInt64("WAYSTATION_CONNECTOR_ATTACHMENT_MAX_BYTES", defaultAttachmentMaxBytes), "maximum attachment size in bytes")
	fs.Int64Var(&cfg.AttachmentImageMaxBytes, "attachment-image-max-bytes", envInt64("WAYSTATION_CONNECTOR_ATTACHMENT_IMAGE_MAX_BYTES", defaultAttachmentImageMaxBytes), "maximum image attachment size in bytes")
	fs.StringVar(&cfg.AttachmentAllowedMIME, "attachment-allowed-mime", envOr("WAYSTATION_CONNECTOR_ATTACHMENT_ALLOWED_MIME", defaultAttachmentAllowedMIME), "comma-separated attachment MIME allowlist")
	fs.IntVar(&cfg.OutboxMaxRows, "outbox-max-rows", defaultOutboxMaxRows, "maximum pending outbox frames (default 10000)")
	fs.Int64Var(&cfg.OutboxMaxBytes, "outbox-max-bytes", envInt64("WAYSTATION_CONNECTOR_OUTBOX_MAX_BYTES", defaultOutboxMaxBytes), "maximum pending outbox payload bytes (default 128 MiB)")
	fs.DurationVar(&cfg.MetricsInterval, "metrics-interval", envDuration("WAYSTATION_METRICS_INTERVAL", 5*time.Second), "host resource summary interval")
	fs.BoolVar(&cfg.MetricsDisabled, "metrics-disabled", envBool("WAYSTATION_METRICS_DISABLED", false), "disable host resource monitoring")
	fs.StringVar(&cfg.HostRoot, "host-root", strings.TrimSpace(os.Getenv("WAYSTATION_HOST_ROOT")), "read-only host filesystem root for Docker deployments (e.g. /host)")
	cfg.NoticeMaxWait = envDuration("WAYSTATION_NOTICE_MAX_WAIT", 0)
	fs.DurationVar(&cfg.NoticeMaxWait, "notice-max-wait", cfg.NoticeMaxWait, "optional maximum wait for approval/question notices without a harness TTL (0 = wait until answered)")
	fs.Var(&values.roots, "workspace-root", "allowed working directory root (repeatable; default: user home)")
	return fs, values
}

func LoadConfig(args []string) (Config, error) {
	fs, values := newConfigFlagSet("waystation-connector", nil)
	if err := fs.Parse(args); err != nil {
		return values.cfg, err
	}
	return values.finalize()
}

func (v *configFlags) finalize() (Config, error) {
	cfg := v.cfg
	roots := v.roots
	if cfg.StateDir == "" {
		return cfg, errors.New("state directory is required")
	}
	if !v.serverURLSet {
		// Reuse the URL a previous pairing persisted; otherwise a paired host
		// would dial the default :8080 with a token issued by another server.
		if state, ok, err := readStateFile(cfg.StateDir); err == nil && ok && strings.TrimSpace(state.ServerURL) != "" {
			cfg.ServerURL = state.ServerURL
		}
	}
	cfg.ServerURLExplicit = v.serverURLSet
	cfg.ServerURL = strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/")
	if cfg.ServerURL == "" {
		return cfg, errors.New("server URL is required")
	}
	if cfg.IntervalSec < 1 {
		cfg.IntervalSec = 30
	}
	if cfg.AttachmentMaxBytes <= 0 {
		cfg.AttachmentMaxBytes = defaultAttachmentMaxBytes
	}
	if cfg.AttachmentImageMaxBytes <= 0 {
		cfg.AttachmentImageMaxBytes = defaultAttachmentImageMaxBytes
	}
	if cfg.AttachmentImageMaxBytes > cfg.AttachmentMaxBytes {
		cfg.AttachmentImageMaxBytes = cfg.AttachmentMaxBytes
	}
	cfg.AttachmentAllowedMIME = normalizeAttachmentMIMEList(cfg.AttachmentAllowedMIME)
	if cfg.AttachmentAllowedMIME == "" {
		cfg.AttachmentAllowedMIME = defaultAttachmentAllowedMIME
	}
	if cfg.OutboxMaxRows <= 0 {
		cfg.OutboxMaxRows = defaultOutboxMaxRows
	}
	if cfg.OutboxMaxBytes <= 0 {
		cfg.OutboxMaxBytes = defaultOutboxMaxBytes
	}
	if cfg.NoticeMaxWait < 0 {
		cfg.NoticeMaxWait = 0
	}
	if cfg.MetricsInterval <= 0 {
		cfg.MetricsInterval = 5 * time.Second
	}
	if cfg.MetricsInterval < time.Second {
		cfg.MetricsInterval = time.Second
	}
	if cfg.MetricsInterval > time.Minute {
		cfg.MetricsInterval = time.Minute
	}
	if len(roots) == 0 {
		if home, err := os.UserHomeDir(); err == nil {
			cfg.WorkspaceRoots = []string{home}
		}
	} else {
		for _, root := range roots {
			if expanded, err := filepath.Abs(os.ExpandEnv(root)); err == nil {
				cfg.WorkspaceRoots = append(cfg.WorkspaceRoots, expanded)
			}
		}
	}
	if len(cfg.WorkspaceRoots) == 0 {
		return cfg, errors.New("at least one workspace root is required")
	}
	var err error
	if cfg, err = validateDSHBridgeOptions(cfg); err != nil {
		return cfg, err
	}
	if strings.TrimSpace(cfg.ACPConfig) != "" {
		if _, err := LoadACPConfig(cfg.ACPConfig, cfg.WorkspaceRoots); err != nil {
			return cfg, fmt.Errorf("ACP config: %w", err)
		}
	}
	return cfg, nil
}

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(value string) error {
	*s = append(*s, value)
	return nil
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envBool(key string, fallback bool) bool {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return fallback
	}
	return parsed
}

func envDuration(key string, fallback time.Duration) time.Duration {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback
	}
	parsed, err := time.ParseDuration(value)
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}

func envInt64(key string, fallback int64) int64 {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}

func defaultStateDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".waystation", "connector")
}

func defaultCodexHome() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".codex")
}

func defaultClaudeHome() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude")
}

func defaultDSHHome() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".dsh")
}

func defaultHostKind() string {
	switch runtime.GOOS {
	case "windows", "darwin":
		return "desktop"
	default:
		return "server"
	}
}
