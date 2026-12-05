package internal

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	meshcall "github.com/t4wefan/meshcall/meshcall-go"
)

// The owned Router is the mechanism that lets Waystation reach the DSH Desktop
// plugin without reading Agents Anywhere's key: we mint both roles, publish the
// plugin one and call the Bridge with our own. These tests pin that mechanism,
// which no unit test on the config can observe.
//
// They need a real meshcall-router executable, because the Router is an OS
// process in both production and here. Without one they skip instead of
// pretending the path works.
func requireDSHBridgeRouterBinary(t *testing.T) string {
	t.Helper()
	binary := os.Getenv(dshBridgeRouterBinaryEnv)
	if binary == "" {
		binary = os.Getenv("MESHCALL_ROUTER_BINARY")
	}
	if binary == "" {
		if found, err := exec.LookPath("meshcall-router"); err == nil {
			binary = found
		}
	}
	if binary == "" {
		t.Skip("meshcall-router is not installed; set MESHCALL_ROUTER_BINARY to run the owned-Router tests")
	}
	if _, err := os.Stat(binary); err != nil {
		t.Skipf("meshcall-router at %q is unusable: %v", binary, err)
	}
	return binary
}

func TestDSHBridgeOwnedRouterPublishesPluginRoleKeyAndServesBridge(t *testing.T) {
	binary := requireDSHBridgeRouterBinary(t)
	rendezvous := filepath.Join(t.TempDir(), "dsh-bridge", "connector.json")
	stateDir := t.TempDir()
	staging := filepath.Join(filepath.Dir(rendezvous), "attachments", "staging")
	if err := os.MkdirAll(staging, 0o700); err != nil {
		t.Fatal(err)
	}

	transport := newOwnedBridgeTransport(t, rendezvous, stateDir, binary)

	// The first probe starts the Router and publishes the rendezvous, but no
	// plugin is listening yet; that must be reported as unavailable rather than
	// as a crash or as attachment support.
	if probe := transport.Probe(context.Background(), true); probe.Available {
		t.Fatalf("probe before the plugin connected = %+v, want unavailable", probe)
	}

	document := readOwnedRendezvous(t, rendezvous)
	if document.Version != 2 || document.Protocol != "meshcall" {
		t.Fatalf("rendezvous = %+v, want version 2 meshcall", document)
	}
	if len(document.Endpoint.Pipe) == 0 && len(document.Endpoint.UnixPath) == 0 {
		t.Fatalf("rendezvous endpoint is empty: %+v", document.Endpoint)
	}
	if runtime.GOOS == "windows" && document.Endpoint.Pipe == "" {
		t.Fatalf("Windows rendezvous must use a named pipe, got %+v", document.Endpoint)
	}
	if !strings.HasPrefix(document.Key, "mk_dsh-bridge_") {
		t.Fatalf("published key is not the plugin role key")
	}
	// The published key may serve the Bridge but must not be the connector key
	// we call with; leaking that one would let the plugin act as us.
	if document.Key == transport.router.connectorToken() {
		t.Fatal("rendezvous published the connector role key")
	}

	fake := attachFakePlugin(t, document)

	probe := transport.Probe(context.Background(), true)
	if !probe.Available || !probe.Attachments {
		t.Fatalf("probe after the plugin connected = %+v, want available with attachments", probe)
	}
	if len(fake.methodsSeen()) == 0 {
		t.Fatal("the plugin never saw initialize/getRuntimeCapabilities")
	}

	result, err := transport.StartTurn(context.Background(), dshBridgeTurnRequest{
		PlatformSessionID: "sess-1", NativeSessionID: "session-abc", Content: "hello",
	})
	if err != nil {
		t.Fatalf("startTurn through the owned Router: %v", err)
	}
	if !result.Accepted {
		t.Fatalf("startTurn result = %+v, want accepted", result)
	}
	if got := fake.request("startTurn"); got.Content != "hello" {
		t.Fatalf("plugin received %q, want %q", got.Content, "hello")
	}
}

func TestDSHBridgeOwnedRouterCloseRestoresPreviousRendezvous(t *testing.T) {
	binary := requireDSHBridgeRouterBinary(t)
	directory := t.TempDir()
	rendezvous := filepath.Join(directory, "connector.json")
	previous := []byte(`{"version":2,"protocol":"meshcall","instanceId":"agents-anywhere","pid":42,"endpoint":{"pipe":"agents-anywhere-router"},"key":"mk_dsh-bridge_previous"}`)
	if err := os.WriteFile(rendezvous, previous, 0o600); err != nil {
		t.Fatal(err)
	}

	transport := newOwnedBridgeTransport(t, rendezvous, t.TempDir(), binary)
	transport.Probe(context.Background(), true)
	if document := readOwnedRendezvous(t, rendezvous); document.InstanceID == "agents-anywhere" {
		t.Fatal("the owned Router did not take over the rendezvous")
	}

	transport.Close()

	// Whoever owned DSH Bridge before must get the file back, otherwise
	// stopping Waystation silently breaks Agents Anywhere.
	restored, err := os.ReadFile(rendezvous)
	if err != nil {
		t.Fatalf("rendezvous was not restored: %v", err)
	}
	if string(restored) != string(previous) {
		t.Fatalf("restored rendezvous = %s, want the previous document", restored)
	}
}

func TestDSHBridgeOwnedRouterFailureFallsBackWithoutFailingStartup(t *testing.T) {
	// A missing or unusable Router binary must degrade to headless DSH, not stop
	// the Connector: the plugin is an optional capability.
	transport, err := newDSHBridgeTransport(Config{
		DSHBridgeOwnRouter:    true,
		DSHBridgeRendezvous:   filepath.Join(t.TempDir(), "connector.json"),
		StateDir:              t.TempDir(),
		DSHBridgeRouterBinary: filepath.Join(t.TempDir(), "missing-meshcall-router"),
	}, "waystation:test", nil, nil)
	if err != nil {
		t.Fatalf("an unusable router binary must not fail transport construction: %v", err)
	}
	if transport == nil {
		t.Fatal("bridge transport was not created")
	}
	probe := transport.Probe(context.Background(), true)
	if probe.Available {
		t.Fatalf("probe = %+v, want unavailable without a Router", probe)
	}
}

type ownedRendezvousDocument struct {
	Version    int    `json:"version"`
	Protocol   string `json:"protocol"`
	InstanceID string `json:"instanceId"`
	PID        int    `json:"pid"`
	Endpoint   struct {
		Pipe     string `json:"pipe"`
		UnixPath string `json:"unixPath"`
	} `json:"endpoint"`
	Key string `json:"key"`
}

func readOwnedRendezvous(t *testing.T, path string) ownedRendezvousDocument {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("rendezvous was not published: %v", err)
	}
	var document ownedRendezvousDocument
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatalf("rendezvous is not valid JSON: %v", err)
	}
	return document
}

func newOwnedBridgeTransport(t *testing.T, rendezvous, stateDir, binary string) *dshBridgeTransport {
	t.Helper()
	transport, err := newDSHBridgeTransport(Config{
		DSHBridgeOwnRouter:      true,
		DSHBridgeRendezvous:     rendezvous,
		DSHBridgeRouterBinary:   binary,
		DSHBridgeRequestTimeout: 5 * time.Second,
		StateDir:                stateDir,
	}, "waystation:test", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	concrete, ok := transport.(*dshBridgeTransport)
	if !ok {
		t.Fatalf("bridge transport is %T, want *dshBridgeTransport", transport)
	}
	t.Cleanup(concrete.Close)
	return concrete
}

// attachFakePlugin behaves like the DSH Desktop plugin: it reads the published
// rendezvous, authenticates with the published key and mounts
// aa.dsh.v2.Bridge on our Router.
func attachFakePlugin(t *testing.T, document ownedRendezvousDocument) *fakeDSHBridge {
	t.Helper()
	endpoint := "pipe://" + document.Endpoint.Pipe
	if document.Endpoint.Pipe == "" {
		endpoint = "unix://" + document.Endpoint.UnixPath
	}
	fake := &fakeDSHBridge{requests: map[string]fakeBridgeRequest{}, attachments: true}
	mesh := meshcall.NewMesh(meshcall.NewRouter(endpoint), meshcall.WithToken(document.Key))
	mesh.Mount(fake.service())
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := mesh.StartServing(ctx, meshcall.WithInstanceID("fake-dsh-plugin")); err != nil {
		cancel()
		t.Fatalf("the fake plugin could not mount on the owned Router: %v", err)
	}
	t.Cleanup(func() { cancel(); _ = mesh.Close() })
	return fake
}

func (f *fakeDSHBridge) methodsSeen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.methods...)
}
