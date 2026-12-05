package internal

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	// The Desktop Bridge is opt-in. There is deliberately no default path to
	// Agents Anywhere's rendezvous file: reading another product's token
	// silently would both violate least surprise and let Waystation drive a
	// plugin the user did not connect to it.
	defaultDSHBridgeRequestTimeout = 30 * time.Second
	maxDSHBridgeRequestTimeout     = 5 * time.Minute
	dshBridgeProbeTimeout          = 3 * time.Second
	dshBridgeHandshakeTimeout      = 5 * time.Second
	dshBridgeRendezvousMaxBytes    = 64 << 10
)

// dshBridgeOptions is the validated, secret-bearing bridge configuration. It
// stays inside the connector process; Config (passed to scanners) only holds
// the explicit paths/flags.
type dshBridgeOptions struct {
	enabled        bool
	optional       bool
	rendezvousPath string
	endpoint       string
	token          string
	stagingDir     string
	namespace      string
	requestTimeout time.Duration
	// ownRouter makes the Connector host the MeshCall Router itself instead of
	// reading a rendezvous another Connector published.
	ownRouter    bool
	routerBinary string
	stateDir     string
}

type dshBridgeTarget struct {
	endpoint  string
	token     string
	staging   string
	instance  string
	ownerPID  int
	ownerInfo bool
}

type dshBridgeRendezvousFile struct {
	Version    int             `json:"version"`
	Protocol   string          `json:"protocol"`
	InstanceID string          `json:"instanceId"`
	PID        int             `json:"pid"`
	Endpoint   json.RawMessage `json:"endpoint"`
	Key        string          `json:"key"`
}

type dshBridgeEndpointObject struct {
	UnixPath string `json:"unixPath"`
	Pipe     string `json:"pipe"`
	URL      string `json:"url"`
	WSURL    string `json:"wsUrl"`
}

func validateDSHBridgeOptions(cfg Config) (Config, error) {
	cfg.DSHBridgeRendezvous = strings.TrimSpace(cfg.DSHBridgeRendezvous)
	cfg.DSHBridgeURL = strings.TrimSpace(cfg.DSHBridgeURL)
	cfg.DSHBridgeTokenFile = strings.TrimSpace(cfg.DSHBridgeTokenFile)
	cfg.DSHBridgeStagingDir = strings.TrimSpace(cfg.DSHBridgeStagingDir)
	if cfg.DSHBridgeRendezvous != "" && cfg.DSHBridgeURL != "" {
		return cfg, errors.New("dsh bridge: configure either --dsh-bridge-rendezvous or --dsh-bridge-url, not both")
	}
	// An explicit endpoint is the documented "I already have a Router" escape
	// hatch: it turns the owned Router off rather than contradicting the
	// default, which would otherwise make --dsh-bridge-url unusable.
	if cfg.DSHBridgeURL != "" {
		cfg.DSHBridgeOwnRouter = false
	}
	cfg.DSHBridgeRouterBinary = strings.TrimSpace(cfg.DSHBridgeRouterBinary)
	if cfg.DSHBridgeRouterBinary != "" {
		if !cfg.DSHBridgeOwnRouter {
			return cfg, errors.New("dsh bridge: --dsh-bridge-router-binary requires --dsh-bridge-own-router")
		}
		if !filepath.IsAbs(cfg.DSHBridgeRouterBinary) {
			return cfg, errors.New("dsh bridge: --dsh-bridge-router-binary must be an absolute path")
		}
	}
	if cfg.DSHBridgeURL == "" {
		if cfg.DSHBridgeTokenFile != "" {
			return cfg, errors.New("dsh bridge: --dsh-bridge-token-file requires --dsh-bridge-url")
		}
		if cfg.DSHBridgeStagingDir != "" {
			return cfg, errors.New("dsh bridge: --dsh-bridge-staging-dir requires --dsh-bridge-url (the rendezvous file locates the plugin staging directory)")
		}
	}
	if cfg.DSHBridgeRendezvous != "" {
		if !filepath.IsAbs(cfg.DSHBridgeRendezvous) {
			return cfg, errors.New("dsh bridge: --dsh-bridge-rendezvous must be an absolute path")
		}
	}
	if cfg.DSHBridgeURL != "" {
		if _, err := normalizeDSHBridgeEndpoint(cfg.DSHBridgeURL); err != nil {
			return cfg, fmt.Errorf("dsh bridge: --dsh-bridge-url: %w", err)
		}
	}
	if cfg.DSHBridgeTokenFile != "" {
		if !filepath.IsAbs(cfg.DSHBridgeTokenFile) {
			return cfg, errors.New("dsh bridge: --dsh-bridge-token-file must be an absolute path")
		}
	}
	if cfg.DSHBridgeStagingDir != "" {
		if !filepath.IsAbs(cfg.DSHBridgeStagingDir) {
			return cfg, errors.New("dsh bridge: --dsh-bridge-staging-dir must be an absolute path")
		}
	}
	if cfg.DSHBridgeRequestTimeout <= 0 {
		cfg.DSHBridgeRequestTimeout = defaultDSHBridgeRequestTimeout
	}
	if cfg.DSHBridgeRequestTimeout > maxDSHBridgeRequestTimeout {
		cfg.DSHBridgeRequestTimeout = maxDSHBridgeRequestTimeout
	}
	return cfg, nil
}

func newDSHBridgeOptions(cfg Config, namespace string) (dshBridgeOptions, error) {
	options := dshBridgeOptions{
		rendezvousPath: strings.TrimSpace(cfg.DSHBridgeRendezvous),
		namespace:      namespace,
		requestTimeout: cfg.DSHBridgeRequestTimeout,
	}
	if options.requestTimeout <= 0 {
		options.requestTimeout = defaultDSHBridgeRequestTimeout
	}
	if options.requestTimeout > maxDSHBridgeRequestTimeout {
		options.requestTimeout = maxDSHBridgeRequestTimeout
	}
	if cfg.DSHBridgeOwnRouter {
		// Owning the Router is the only supported way to reach the plugin: the
		// keys another Connector publishes cannot call aa.dsh.v2.Bridge.
		options.ownRouter = true
		options.enabled = true
		options.stateDir = cfg.StateDir
		options.routerBinary = strings.TrimSpace(cfg.DSHBridgeRouterBinary)
		if options.rendezvousPath == "" {
			home, err := os.UserHomeDir()
			if err != nil || strings.TrimSpace(home) == "" {
				return dshBridgeOptions{}, errors.New("dsh bridge: the home directory is unknown; pass --dsh-bridge-rendezvous")
			}
			// The plugin watches this exact path; it is not ours to choose.
			options.rendezvousPath = dshBridgeDefaultRendezvousPath(home)
		}
		return options, nil
	}
	if options.rendezvousPath != "" {
		options.enabled = true
		return options, nil
	}
	rawURL := strings.TrimSpace(cfg.DSHBridgeURL)
	if rawURL == "" && cfg.DSHBridgeAuto {
		// The vendor-neutral rendezvous of another desktop product is only
		// consulted when the operator explicitly opts in with
		// --dsh-bridge-auto. The default configuration never probes it, never
		// publishes over it and never needs a Router binary.
		if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
			autoPath := filepath.Join(home, ".agents-anywhere", "dsh-bridge", "connector.json")
			if info, statErr := os.Lstat(autoPath); statErr == nil && info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
				options.rendezvousPath = autoPath
				options.enabled = true
				options.optional = true
				return options, nil
			}
		}
		return options, nil
	}
	if rawURL == "" {
		return options, nil
	}
	endpoint, err := normalizeDSHBridgeEndpoint(rawURL)
	if err != nil {
		return dshBridgeOptions{}, err
	}
	options.enabled = true
	options.endpoint = endpoint
	options.stagingDir = strings.TrimSpace(cfg.DSHBridgeStagingDir)
	if options.stagingDir != "" {
		options.stagingDir = filepath.Clean(options.stagingDir)
	}
	if tokenFile := strings.TrimSpace(cfg.DSHBridgeTokenFile); tokenFile != "" {
		token, err := readDSHBridgeSecretFile(tokenFile, "DSH bridge token")
		if err != nil {
			return dshBridgeOptions{}, err
		}
		options.token = token
	}
	return options, nil
}

// load resolves the current bridge endpoint. A rendezvous file is re-read so
// a restarted Agents Anywhere Connector (which rotates its router key) becomes
// usable without restarting Waystation. The file must be explicitly named in
// config; no well-known path is ever probed.
//
// An owned Router does not go through this path: its endpoint and connector
// key come from the Router we started, and the rendezvous file only advertises
// the plugin role.
func (o dshBridgeOptions) load() (dshBridgeTarget, error) {
	if o.ownRouter {
		return dshBridgeTarget{}, errors.New("DSH Desktop Bridge is owned by this Connector; resolve it through the router")
	}
	if !o.enabled {
		return dshBridgeTarget{}, errors.New("DSH Desktop Bridge is not configured")
	}
	if o.rendezvousPath == "" {
		return dshBridgeTarget{endpoint: o.endpoint, token: o.token, staging: o.stagingDir}, nil
	}
	raw, info, err := readDSHBridgePrivateFile(o.rendezvousPath, "DSH bridge rendezvous")
	if err != nil {
		return dshBridgeTarget{}, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return dshBridgeTarget{}, errors.New("DSH bridge rendezvous is empty")
	}
	var file dshBridgeRendezvousFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return dshBridgeTarget{}, errors.New("DSH bridge rendezvous is not valid JSON")
	}
	if file.Version != 2 {
		return dshBridgeTarget{}, fmt.Errorf("DSH bridge rendezvous version %d is not supported (want 2)", file.Version)
	}
	if !strings.EqualFold(strings.TrimSpace(file.Protocol), "meshcall") {
		return dshBridgeTarget{}, errors.New("DSH bridge rendezvous does not use the MeshCall protocol")
	}
	key := strings.TrimSpace(file.Key)
	if key == "" || len(key) > 4096 || hasControlByte(key) {
		return dshBridgeTarget{}, errors.New("DSH bridge rendezvous does not contain a usable key")
	}
	endpoint, err := parseDSHBridgeRendezvousEndpoint(file.Endpoint)
	if err != nil {
		return dshBridgeTarget{}, err
	}
	// Agents Anywhere's plugin derives its staging root from the directory that
	// contains connector.json. The rendezvous file therefore also locates the
	// shared staging directory; it is never inferred from a well-known home.
	staging := filepath.Join(filepath.Dir(o.rendezvousPath), "attachments", "staging")
	return dshBridgeTarget{
		endpoint: endpoint, token: key, staging: staging,
		instance: strings.TrimSpace(file.InstanceID), ownerPID: file.PID,
		ownerInfo: info != nil && file.PID > 0,
	}, nil
}

func parseDSHBridgeRendezvousEndpoint(raw json.RawMessage) (string, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return "", errors.New("DSH bridge rendezvous has no endpoint")
	}
	var asString string
	if err := json.Unmarshal(raw, &asString); err == nil {
		return normalizeDSHBridgeEndpoint(asString)
	}
	var object dshBridgeEndpointObject
	if err := json.Unmarshal(raw, &object); err != nil {
		return "", errors.New("DSH bridge rendezvous endpoint is invalid")
	}
	set := 0
	for _, candidate := range []string{object.UnixPath, object.Pipe, object.URL, object.WSURL} {
		if strings.TrimSpace(candidate) != "" {
			set++
		}
	}
	if set != 1 {
		return "", errors.New("DSH bridge rendezvous endpoint must name exactly one unix socket, pipe or URL")
	}
	switch {
	case strings.TrimSpace(object.UnixPath) != "":
		path := strings.TrimSpace(object.UnixPath)
		if !filepath.IsAbs(path) {
			return "", errors.New("DSH bridge unix socket path must be absolute")
		}
		return normalizeDSHBridgeEndpoint("unix://" + path)
	case strings.TrimSpace(object.Pipe) != "":
		return normalizeDSHBridgeEndpoint("pipe://" + strings.TrimSpace(object.Pipe))
	case strings.TrimSpace(object.URL) != "":
		return normalizeDSHBridgeEndpoint(object.URL)
	default:
		return normalizeDSHBridgeEndpoint(object.WSURL)
	}
}

// normalizeDSHBridgeEndpoint keeps the transport address exact. MeshCall's
// Go client supports WebSocket, Unix sockets and Windows named pipes; HTTP
// transport is deliberately not accepted because the bridge transport only
// makes unary calls and must not grow a second network stack.
func normalizeDSHBridgeEndpoint(raw string) (string, error) {
	endpoint := strings.TrimSpace(raw)
	if endpoint == "" {
		return "", errors.New("endpoint is empty")
	}
	if len(endpoint) > 2048 || hasControlByte(endpoint) {
		return "", errors.New("endpoint contains invalid characters")
	}
	switch {
	case strings.HasPrefix(endpoint, "ws://"), strings.HasPrefix(endpoint, "wss://"):
		parsed, err := url.Parse(endpoint)
		if err != nil || parsed.Host == "" || parsed.User != nil {
			return "", errors.New("WebSocket endpoint must have a host and no embedded credentials")
		}
		return endpoint, nil
	case strings.HasPrefix(endpoint, "unix://"):
		path := strings.TrimPrefix(endpoint, "unix://")
		if path == "" || !filepath.IsAbs(path) {
			return "", errors.New("unix endpoint must be unix:///absolute/path")
		}
		return "unix://" + filepath.Clean(path), nil
	case strings.HasPrefix(endpoint, "pipe://"):
		name := strings.TrimPrefix(endpoint, "pipe://")
		name = strings.TrimPrefix(name, `\\.\pipe\`)
		if name == "" || strings.ContainsAny(name, `/\`) || len(name) > 256 {
			return "", errors.New("pipe endpoint must be pipe://NAME with no path separators")
		}
		return "pipe://" + name, nil
	case strings.HasPrefix(endpoint, "http://"), strings.HasPrefix(endpoint, "https://"):
		return "", errors.New("HTTP endpoints are not supported by this transport; use the MeshCall router's ws:// or unix:// endpoint")
	default:
		return "", errors.New("endpoint must be ws://, wss://, unix:// or pipe://")
	}
}

func readDSHBridgeSecretFile(path, label string) (string, error) {
	raw, _, err := readDSHBridgePrivateFile(path, label)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(raw))
	if token == "" || len(token) > 4096 || hasControlByte(token) {
		return "", fmt.Errorf("%s is empty or invalid", label)
	}
	return token, nil
}

// readDSHBridgePrivateFile refuses symlinks and group/world-readable files.
// The bridge key grants calls into the DSH plugin, so accidentally loosened
// permissions must fail closed rather than silently expose it.
func readDSHBridgePrivateFile(path, label string) ([]byte, os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, nil, fmt.Errorf("%s is unavailable", label)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%s must be a regular file, not a symlink", label)
	}
	if info.Size() < 0 || info.Size() > dshBridgeRendezvousMaxBytes {
		return nil, nil, fmt.Errorf("%s is too large", label)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return nil, nil, fmt.Errorf("%s must not be group/world readable (chmod 600)", label)
	}
	raw, err := os.ReadFile(path)
	if err != nil || int64(len(raw)) > dshBridgeRendezvousMaxBytes {
		return nil, nil, fmt.Errorf("%s could not be read", label)
	}
	return raw, info, nil
}

func hasControlByte(value string) bool {
	for index := 0; index < len(value); index++ {
		if value[index] < 0x20 || value[index] == 0x7f {
			return true
		}
	}
	return false
}
