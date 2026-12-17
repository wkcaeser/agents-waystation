package internal

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/t4wefan/meshcall/meshcall-go"
)

// The DSH Desktop plugin that Waystation drives is published by Agents
// Anywhere, but the Router it serves on belongs to whoever publishes the
// rendezvous file: the plugin only reads `~/.agents-anywhere/dsh-bridge/
// connector.json` and mounts `aa.dsh.v2.Bridge` on the endpoint it names.
//
// Agents Anywhere's Connector publishes a *plugin-role* key there. That key may
// register the Bridge and call `aa.dsh.v2.Sync`, but it may not call
// `aa.dsh.v2.Bridge`; the connector-role key that may is never published. The
// only supported way to drive the plugin without reading another product's
// secrets is therefore to own the Router ourselves: we mint both roles, we
// publish the plugin key, and we call the Bridge with our own connector key.
//
// Both sides only ever use the Bridge's unary methods. We never open the `sync`
// stream, so no DSH history or event feed reaches the viewer queues, and no
// `aa.dsh.v2.Sync` server is needed here.

const (
	dshBridgeRouterBinaryEnv = "MESHCALL_ROUTER_BINARY"
	dshBridgeRendezvousDir   = "dsh-bridge"
	// The durable copy of whatever advertises the plugin before us, so an
	// uninstall can restore it even if this Connector never runs again.
	dshBridgeBackupName = "agents-anywhere-rendezvous.json"
	// Which instance currently owns the plugin rendezvous, recorded while it is
	// still knowable so an uninstall can tell our file from another owner's.
	dshBridgeOwnershipName = "owned-instance.json"

	// The plugin polls the rendezvous file; rewriting it more often than this
	// only adds disk churn without reconnecting sooner.
	dshBridgeRepublishInterval = 2 * time.Second

	// Starting the Router is a subprocess handshake. It is bounded by the
	// caller's budget, but a hung binary must never hold a probe open forever.
	dshBridgeRouterStartTimeout = 30 * time.Second

	// Roles are MeshCall's vocabulary, not another product's private data: the
	// scope lists mirror what the plugin needs to serve a Bridge we may call.
	dshBridgeConnectorRole = "connector"
	dshBridgePluginRole    = "dsh-bridge"

	dshBridgeBridgeService = "aa.dsh.v2.Bridge"
	dshBridgeSyncService   = "aa.dsh.v2.Sync"
	dshBridgeLogsService   = "aa.local.v2.Logs"
	dshBridgeRegistry      = "meshcall.router.v1.Registry"
)

// dshBridgeRouterOptions is what the transport passes down; the zero value of
// every field is a usable default, so tests can omit all of it.
type dshBridgeRouterOptions struct {
	// rendezvousPath is the file the plugin watches. It is fixed by the plugin,
	// not by us, so taking it over is the whole point of owning the Router.
	rendezvousPath string
	// stateDir holds the Router's socket and the short-lived auth file.
	stateDir string
	// binaryPath overrides the meshcall-router executable.
	binaryPath string
	logger     *slog.Logger
}

// dshBridgeRouter is one owned Router plus the rendezvous file that advertises
// it. Close puts the machine back the way it was: the previous rendezvous is
// restored, so a later Agents Anywhere Connector is not silently orphaned.
type dshBridgeRouter struct {
	router      *meshcall.LocalRouter
	connector   string
	instanceID  string
	endpoint    string
	pipe        string
	unixPath    string
	authPath    string
	directory   string
	rendezvous  string
	previous    []byte
	previousMod os.FileMode
	stateDir    string
	logger      *slog.Logger
	// The plugin re-reads the rendezvous file only when it changes, and its
	// Mesh connection is not self-healing: after a DSH-side restart it stays
	// unregistered until the file changes again. Republishing the same document
	// is therefore the supported nudge, and it is rate limited so a broken link
	// cannot spin on disk writes.
	publishMu   sync.Mutex
	published   *dshBridgePublishedRendezvous
	publishedAt time.Time
}

// dshBridgePublishedRendezvous is the exact v2 document written for the plugin.
type dshBridgePublishedRendezvous struct {
	Version    int               `json:"version"`
	Protocol   string            `json:"protocol"`
	InstanceID string            `json:"instanceId"`
	PID        int               `json:"pid"`
	Endpoint   map[string]string `json:"endpoint"`
	Key        string            `json:"key"`
}

type dshBridgeRouterAuthDocument struct {
	APIKeys []dshBridgeRouterAPIKey `json:"api_keys"`
}

type dshBridgeRouterAPIKey struct {
	ID       string   `json:"id"`
	KeyHash  string   `json:"key_hash"`
	Roles    []string `json:"roles"`
	Register []string `json:"register"`
	Call     []string `json:"call"`
}

// startDSHBridgeRouter mints the two role keys, writes the Router's one-shot
// auth file, starts the Router subprocess and publishes the rendezvous.
//
// Order matters: the auth file is read once at Router startup and then deleted,
// so a stale file cannot outlive the process, and the rendezvous is published
// only after the Router is listening, so the plugin never dials a dead endpoint.
func startDSHBridgeRouter(ctx context.Context, options dshBridgeRouterOptions) (*dshBridgeRouter, error) {
	logger := options.logger
	if logger == nil {
		logger = slog.Default()
	}
	rendezvousPath := strings.TrimSpace(options.rendezvousPath)
	if rendezvousPath == "" {
		return nil, errors.New("dsh bridge: owning the Router requires a rendezvous path")
	}
	if !filepath.IsAbs(rendezvousPath) {
		return nil, errors.New("dsh bridge: the rendezvous path must be absolute")
	}
	stateDir := strings.TrimSpace(options.stateDir)
	if stateDir == "" {
		return nil, errors.New("dsh bridge: owning the Router requires a state directory")
	}
	directory := filepath.Join(stateDir, dshBridgeRendezvousDir)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, fmt.Errorf("dsh bridge: the Router state directory is unusable: %w", err)
	}

	instanceID, err := dshBridgeRandomHex(8)
	if err != nil {
		return nil, err
	}
	connectorKey, connectorDigest, err := dshBridgeAPIKey(dshBridgeConnectorRole)
	if err != nil {
		return nil, err
	}
	pluginKey, pluginDigest, err := dshBridgeAPIKey(dshBridgePluginRole)
	if err != nil {
		return nil, err
	}

	owned := &dshBridgeRouter{
		connector:   connectorKey,
		instanceID:  instanceID,
		directory:   directory,
		rendezvous:  rendezvousPath,
		authPath:    filepath.Join(directory, instanceID+".auth.json"),
		previousMod: 0o600,
		stateDir:    stateDir,
		logger:      logger,
	}
	authDocument := dshBridgeRouterAuthDocument{APIKeys: []dshBridgeRouterAPIKey{
		{
			ID:      dshBridgeConnectorRole,
			KeyHash: connectorDigest,
			// We serve nothing on this Router; the connector role only calls out.
			Roles:    []string{"client"},
			Register: []string{},
			Call: []string{
				dshBridgeBridgeService + "/*",
				dshBridgeSyncService + "/*",
				dshBridgeLogsService + "/*",
				dshBridgeRegistry + "/*",
			},
		},
		{
			ID:       dshBridgePluginRole,
			KeyHash:  pluginDigest,
			Roles:    []string{"client", "server"},
			Register: []string{dshBridgeBridgeService},
			Call: []string{
				dshBridgeSyncService + "/*",
				dshBridgeLogsService + "/write",
				dshBridgeLogsService + "/read",
				dshBridgeLogsService + "/tail",
			},
		},
	}}
	if err := writeDSHBridgePrivateJSON(owned.authPath, authDocument); err != nil {
		return nil, fmt.Errorf("dsh bridge: the Router auth file could not be written: %w", err)
	}

	routerOptions := []meshcall.LocalRouterOption{meshcall.WithAuthFile(owned.authPath)}
	if binary := strings.TrimSpace(options.binaryPath); binary != "" {
		if _, statErr := os.Stat(binary); statErr != nil {
			_ = os.Remove(owned.authPath)
			return nil, fmt.Errorf("dsh bridge: the meshcall-router executable %q is unusable", binary)
		}
		routerOptions = append(routerOptions, meshcall.WithRouterBinary(binary))
	}
	// Windows must use a named pipe: the plugin's rendezvous parser accepts only
	// {unixPath} or {pipe}, never a ws:// URL, so a loopback TCP Router would be
	// unreachable for the plugin no matter how correct our own client is.
	if socket, pipe, endpointErr := owned.listen(); endpointErr != nil {
		_ = os.Remove(owned.authPath)
		return nil, endpointErr
	} else if pipe != "" {
		owned.pipe = pipe
		owned.endpoint = "pipe://" + pipe
		routerOptions = append(routerOptions, meshcall.WithPipe(pipe))
	} else {
		owned.unixPath = socket
		owned.endpoint = "unix://" + socket
		routerOptions = append(routerOptions, meshcall.WithUnixSocket(socket))
	}

	router, startErr := meshcall.StartLocalRouter(ctx, routerOptions...)
	// The Router reads its accounts once at startup; the file must not linger.
	_ = os.Remove(owned.authPath)
	if startErr != nil {
		return nil, fmt.Errorf("dsh bridge: the owned MeshCall Router did not start: %w", startErr)
	}
	owned.router = router
	if resolved := strings.TrimSpace(router.URL()); resolved != "" {
		owned.endpoint = resolved
	}

	if publishErr := owned.publish(pluginKey); publishErr != nil {
		_ = owned.Close()
		return nil, publishErr
	}
	logger.Info("DSH Desktop Bridge owns its MeshCall Router",
		"endpoint", owned.endpoint, "rendezvous", owned.rendezvous, "routerPid", router.PID())
	return owned, nil
}

// endpointURL is the MeshCall address our own client dials; it is not the
// address published to the plugin (that one carries the plugin role key).
func (r *dshBridgeRouter) endpointURL() string { return r.endpoint }

// connectorToken is the connector-role key, which may call aa.dsh.v2.Bridge.
func (r *dshBridgeRouter) connectorToken() string { return r.connector }

func (r *dshBridgeRouter) instance() string { return r.instanceID }

// listen decides where the Router binds. Named pipes on Windows, a socket file
// under our own state directory everywhere else.
func (r *dshBridgeRouter) listen() (socket, pipe string, err error) {
	if runtime.GOOS == "windows" {
		return "", "waystation-dsh-bridge-" + r.instanceID, nil
	}
	socket = filepath.Join(r.directory, r.instanceID+".sock")
	if len(socket) > 100 {
		// Unix socket paths are short; fall back to the system temporary
		// directory rather than failing the whole feature.
		socket = filepath.Join(os.TempDir(), "waystation-dsh-bridge-"+r.instanceID+".sock")
	}
	return socket, "", nil
}

// publish backs up whatever advertised this path before, then writes the v2
// rendezvous with the plugin-role key. The plugin re-reads it on change.
func (r *dshBridgeRouter) publish(pluginKey string) error {
	directory := filepath.Dir(r.rendezvous)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return fmt.Errorf("dsh bridge: the rendezvous directory is unusable: %w", err)
	}
	if raw, info, readErr := readDSHBridgePrivateFile(r.rendezvous, "DSH bridge rendezvous"); readErr == nil {
		r.previous = raw
		if info != nil && info.Mode().Perm() != 0 {
			r.previousMod = info.Mode().Perm()
		}
	}
	r.backupOriginal()
	endpoint := map[string]string{"pipe": r.pipe}
	if r.pipe == "" {
		endpoint = map[string]string{"unixPath": r.unixPath}
	}
	document := dshBridgePublishedRendezvous{
		Version: 2, Protocol: "meshcall", InstanceID: r.instanceID, PID: os.Getpid(), Endpoint: endpoint, Key: pluginKey,
	}
	if err := writeDSHBridgePrivateJSON(r.rendezvous, document); err != nil {
		return fmt.Errorf("dsh bridge: the rendezvous could not be published: %w", err)
	}
	r.writeOwnershipMarker()
	r.publishMu.Lock()
	r.published = &document
	r.publishedAt = time.Now()
	r.publishMu.Unlock()
	r.logger.Warn("DSH Desktop Bridge took over the plugin rendezvous; Agents Anywhere's DSH Bridge is inactive until this Connector stops",
		"rendezvous", r.rendezvous)
	return nil
}

// dshBridgeOwnershipMarker records which instance currently owns the plugin
// rendezvous. A release after a crash cannot look at a live process, so the
// owner has to be written down while it is still known.
type dshBridgeOwnershipMarker struct {
	Version     int    `json:"version"`
	InstanceID  string `json:"instanceId"`
	PID         int    `json:"pid"`
	PublishedAt string `json:"publishedAt"`
}

func dshBridgeOwnershipPath(stateDir string) string {
	return filepath.Join(stateDir, dshBridgeRendezvousDir, dshBridgeOwnershipName)
}

func (r *dshBridgeRouter) writeOwnershipMarker() {
	if r.stateDir == "" {
		return
	}
	document := dshBridgeOwnershipMarker{Version: 1, InstanceID: r.instanceID, PID: os.Getpid(),
		PublishedAt: time.Now().UTC().Format(time.RFC3339)}
	if err := writeDSHBridgePrivateJSON(dshBridgeOwnershipPath(r.stateDir), document); err != nil {
		r.logger.Warn("DSH Desktop Bridge could not record which instance owns the rendezvous", "error", err)
	}
}

// ownedByUs reports whether the current rendezvous file is the one this
// installation published, using the recorded owner instance id.
func ownedByUs(current []byte, owner string) bool {
	if owner == "" {
		return false
	}
	var document dshBridgeRendezvousFile
	if json.Unmarshal(current, &document) != nil {
		return false
	}
	return document.InstanceID == owner
}

// readDSHBridgeOwner returns the instance id that last published the rendezvous
// for this state directory, or an empty string when that is unknown.
func readDSHBridgeOwner(stateDir string) string {
	raw, err := os.ReadFile(dshBridgeOwnershipPath(stateDir))
	if err != nil {
		return ""
	}
	var marker dshBridgeOwnershipMarker
	if json.Unmarshal(raw, &marker) != nil {
		return ""
	}
	return marker.InstanceID
}

// republish rewrites the same rendezvous to make the plugin look at it again.
// It is the only recovery the plugin offers: it reconnects on file change, not
// on connection loss, so after a DSH-side plugin restart an unchanged file
// leaves the Bridge unregistered indefinitely.
func (r *dshBridgeRouter) republish() {
	if r == nil {
		return
	}
	r.publishMu.Lock()
	defer r.publishMu.Unlock()
	if r.published == nil || time.Since(r.publishedAt) < dshBridgeRepublishInterval {
		return
	}
	if err := writeDSHBridgePrivateJSON(r.rendezvous, *r.published); err != nil {
		r.logger.Warn("DSH Desktop Bridge could not republish its rendezvous", "error", err)
		return
	}
	r.publishedAt = time.Now()
	r.logger.Info("DSH Desktop Bridge republished its rendezvous to re-register the plugin")
}

// backupOriginal keeps the pre-Waystation rendezvous on disk. The in-memory
// copy only lives as long as this process, but an uninstall can happen days
// later, after a crash or a reinstall, and still has to hand the file back.
// The first capture wins: later takeovers must not overwrite the original with
// one of our own documents.
func (r *dshBridgeRouter) backupOriginal() {
	if len(r.previous) == 0 || r.stateDir == "" {
		return
	}
	path := dshBridgeBackupPath(r.stateDir)
	if _, err := os.Stat(path); err == nil {
		return
	}
	document := dshBridgeBackupDocument{
		Version: 1, CapturedAt: time.Now().UTC().Format(time.RFC3339),
		Mode: int(r.previousMod), Rendezvous: string(r.previous),
	}
	if err := writeDSHBridgePrivateJSON(path, document); err != nil {
		r.logger.Warn("DSH Desktop Bridge could not keep a durable copy of the vendor rendezvous; uninstall will not be able to restore it", "error", err)
	}
}

// dshBridgeBackupDocument is the durable copy of the rendezvous Waystation
// replaced, together with the mode it had.
type dshBridgeBackupDocument struct {
	Version    int    `json:"version"`
	CapturedAt string `json:"capturedAt"`
	Mode       int    `json:"mode"`
	Rendezvous string `json:"rendezvous"`
}

// dshBridgeBackupPath is where the pre-Waystation rendezvous is kept. It lives
// next to the Router state, not next to the plugin, so a released rendezvous
// can be restored without needing the plugin's directory to be writable.
func dshBridgeBackupPath(stateDir string) string {
	return filepath.Join(stateDir, dshBridgeRendezvousDir, dshBridgeBackupName)
}

// dshBridgeReleaseResult reports what an explicit release did, so a scripted
// uninstall can tell "restored", "nothing to restore" and "already restored"
// apart without parsing messages.
type dshBridgeReleaseResult struct {
	Backup   bool   `json:"backup"`
	Restored bool   `json:"restored"`
	Path     string `json:"path"`
}

// releaseDSHBridgeRendezvous hands the DSH Desktop rendezvous back and forgets
// the durable backup. It is the uninstall path: the Connector may be gone, so
// nothing else can put the file back. Run it while Waystation is not running
// (service uninstall stops the unit first); if another owner has already
// republished, its document is left alone and only the backup is dropped.
func releaseDSHBridgeRendezvous(cfg Config) (dshBridgeReleaseResult, error) {
	path := strings.TrimSpace(cfg.DSHBridgeRendezvous)
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil || strings.TrimSpace(home) == "" {
			return dshBridgeReleaseResult{}, errors.New("dsh bridge: the home directory is unknown; pass --dsh-bridge-rendezvous")
		}
		path = dshBridgeDefaultRendezvousPath(home)
	}
	result := dshBridgeReleaseResult{Path: path}
	backupPath := dshBridgeBackupPath(cfg.StateDir)
	raw, err := os.ReadFile(backupPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return result, nil
		}
		return result, fmt.Errorf("dsh bridge: the saved vendor rendezvous could not be read: %w", err)
	}
	result.Backup = true
	var document dshBridgeBackupDocument
	if err := json.Unmarshal(raw, &document); err != nil || strings.TrimSpace(document.Rendezvous) == "" {
		return result, errors.New("dsh bridge: the saved vendor rendezvous is not usable")
	}
	mode := os.FileMode(document.Mode)
	if mode == 0 {
		mode = 0o600
	}
	current, readErr := os.ReadFile(path)
	switch {
	case readErr == nil && string(current) == document.Rendezvous:
		// Already the vendor's own document again: nothing to restore.
	case readErr == nil && !ownedByUs(current, readDSHBridgeOwner(cfg.StateDir)):
		// Someone else published in the meantime (the vendor Connector on its
		// next start, or another owner). Do not fight them: keep their file.
		_ = os.Remove(backupPath)
		return result, nil
	default:
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return result, fmt.Errorf("dsh bridge: the rendezvous directory is unusable: %w", err)
		}
		if err := os.WriteFile(path, []byte(document.Rendezvous), mode); err != nil {
			return result, fmt.Errorf("dsh bridge: the vendor rendezvous could not be restored: %w", err)
		}
		result.Restored = true
	}
	_ = os.Remove(backupPath)
	_ = os.Remove(dshBridgeOwnershipPath(cfg.StateDir))
	return result, nil
}

// sameDSHBridgeKey reports whether two rendezvous documents belong to the same
// owner. A different key means a different live Connector, which must not be
// overwritten by a stale backup.
func sameDSHBridgeKey(left, right []byte) bool {
	var a, b dshBridgeRendezvousFile
	if json.Unmarshal(left, &a) != nil || json.Unmarshal(right, &b) != nil {
		return false
	}
	return a.Key != "" && a.Key == b.Key
}

// Close restores the machine: the previous rendezvous comes back, our socket
// and auth file are removed, and the Router subprocess is stopped.
func (r *dshBridgeRouter) Close() error {
	if r == nil {
		return nil
	}
	_ = os.Remove(r.authPath)
	if r.unixPath != "" {
		_ = os.Remove(r.unixPath)
	}
	var restoreErr error
	switch {
	case len(r.previous) > 0:
		mode := r.previousMod
		if mode == 0 {
			mode = 0o600
		}
		restoreErr = os.WriteFile(r.rendezvous, r.previous, mode)
	default:
		// Only remove the file if it is still ours; another owner may have
		// replaced it while we were running.
		if raw, readErr := os.ReadFile(r.rendezvous); readErr == nil {
			var document dshBridgeRendezvousFile
			if json.Unmarshal(raw, &document) == nil && document.InstanceID == r.instanceID {
				restoreErr = os.Remove(r.rendezvous)
			}
		}
	}
	var stopErr error
	if r.router != nil {
		stopErr = r.router.Stop()
		r.router = nil
	}
	if restoreErr != nil || stopErr != nil {
		return fmt.Errorf("dsh bridge: the owned Router did not shut down cleanly: %v %v", restoreErr, stopErr)
	}
	return nil
}

func dshBridgeAPIKey(role string) (key, digest string, err error) {
	secret, err := dshBridgeRandomHex(32)
	if err != nil {
		return "", "", fmt.Errorf("dsh bridge: a Router key could not be generated: %w", err)
	}
	id := strings.ReplaceAll(role, "_", "-")
	key = "mk_" + id + "_" + secret
	sum := sha256.Sum256([]byte(key))
	return key, hex.EncodeToString(sum[:]), nil
}

func dshBridgeRandomHex(size int) (string, error) {
	buffer := make([]byte, size)
	if _, err := rand.Read(buffer); err != nil {
		return "", fmt.Errorf("dsh bridge: the system random source failed: %w", err)
	}
	return hex.EncodeToString(buffer), nil
}

// writeDSHBridgePrivateJSON replaces the target atomically with a file only
// this user may read: it holds either the Router's key digests or the plugin
// key, and neither may be group/world readable.
func writeDSHBridgePrivateJSON(path string, payload any) error {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	temporary := path + ".tmp"
	if err := os.WriteFile(temporary, encoded, 0o600); err != nil {
		return err
	}
	if err := os.Rename(temporary, path); err != nil {
		_ = os.Remove(temporary)
		return err
	}
	return nil
}

// dshBridgeDefaultRendezvousPath is the plugin's own location. It is not a
// configuration we invented: the plugin hard-codes it, so owning the Router
// means publishing here.
func dshBridgeDefaultRendezvousPath(home string) string {
	return filepath.Join(home, ".agents-anywhere", "dsh-bridge", "connector.json")
}
