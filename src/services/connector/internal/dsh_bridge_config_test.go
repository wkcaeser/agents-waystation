package internal

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func writePrivateFile(t *testing.T, path string, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
}

func minimalRendezvous(endpoint any) string {
	raw, _ := json.Marshal(map[string]any{
		"version": 2, "protocol": "meshcall", "instanceId": "inst-1", "pid": 4242,
		"endpoint": endpoint, "key": "mk_dsh-bridge_test",
	})
	return string(raw)
}

// The CLI flags now default to off (the takeover is retired); these
// cases pin the options layer, which must still stay off unless a Config asks
// for something explicitly.
func TestDSHBridgeConfigStaysOffForZeroConfigAndRejectsMixedSources(t *testing.T) {
	if options, err := newDSHBridgeOptions(Config{}, "waystation:dev"); err != nil || options.enabled {
		t.Fatalf("bridge without auto must be disabled: %+v %v", options, err)
	}
	t.Setenv("HOME", t.TempDir())
	options, err := newDSHBridgeOptions(Config{DSHBridgeAuto: true}, "waystation:dev")
	if err != nil || options.enabled {
		t.Fatalf("auto bridge without a rendezvous must remain disabled: %+v %v", options, err)
	}
	cases := []struct {
		name string
		cfg  Config
		want string
	}{
		{"both sources", Config{DSHBridgeRendezvous: "/tmp/r.json", DSHBridgeURL: "unix:///tmp/router.sock"}, "not both"},
		{"token without url", Config{DSHBridgeTokenFile: "/tmp/token"}, "requires --dsh-bridge-url"},
		{"staging without url", Config{DSHBridgeStagingDir: "/tmp/staging"}, "requires --dsh-bridge-url"},
		{"relative rendezvous", Config{DSHBridgeRendezvous: "r.json"}, "absolute path"},
		{"http url", Config{DSHBridgeURL: "http://127.0.0.1:9/"}, "HTTP endpoints"},
		{"url credentials", Config{DSHBridgeURL: "ws://user:pass@127.0.0.1:9/"}, "embedded credentials"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := validateDSHBridgeOptions(tc.cfg)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
	normalized, err := validateDSHBridgeOptions(Config{DSHBridgeRequestTimeout: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if normalized.DSHBridgeRequestTimeout != maxDSHBridgeRequestTimeout {
		t.Fatalf("timeout = %v, want capped %v", normalized.DSHBridgeRequestTimeout, maxDSHBridgeRequestTimeout)
	}
}

func TestDSHBridgeRendezvousDerivesPluginStaging(t *testing.T) {
	dir := t.TempDir()
	rendezvous := filepath.Join(dir, "bridge", "connector.json")
	writePrivateFile(t, rendezvous, minimalRendezvous(map[string]string{"unixPath": "/tmp/router.sock"}), 0o600)
	options, err := newDSHBridgeOptions(Config{DSHBridgeRendezvous: rendezvous}, "waystation:dev-1")
	if err != nil {
		t.Fatal(err)
	}
	target, err := options.load()
	if err != nil {
		t.Fatal(err)
	}
	if target.endpoint != "unix:///tmp/router.sock" {
		t.Fatalf("endpoint = %q", target.endpoint)
	}
	if target.token != "mk_dsh-bridge_test" {
		t.Fatal("rendezvous key was not loaded")
	}
	wantStaging := filepath.Join(dir, "bridge", "attachments", "staging")
	if target.staging != wantStaging {
		t.Fatalf("staging = %q, want %q", target.staging, wantStaging)
	}
	if target.instance != "inst-1" || target.ownerPID != 4242 || !target.ownerInfo {
		t.Fatalf("owner info = %+v", target)
	}
	if options.stagingDirOrEmpty() != wantStaging {
		t.Fatalf("probe staging = %q", options.stagingDirOrEmpty())
	}
}

func TestDSHBridgeRendezvousAcceptsURLAndRejectsLooseSecrets(t *testing.T) {
	dir := t.TempDir()
	rendezvous := filepath.Join(dir, "connector.json")
	writePrivateFile(t, rendezvous, minimalRendezvous("ws://127.0.0.1:8765"), 0o644)
	options, _ := newDSHBridgeOptions(Config{DSHBridgeRendezvous: rendezvous}, "ns")
	if _, err := options.load(); err == nil || !strings.Contains(err.Error(), "group/world") {
		t.Fatalf("loose rendezvous permissions error = %v", err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(rendezvous, 0o600); err != nil {
			t.Fatal(err)
		}
		target, err := options.load()
		if err != nil {
			t.Fatal(err)
		}
		if target.endpoint != "ws://127.0.0.1:8765" {
			t.Fatalf("url endpoint = %q", target.endpoint)
		}
	}

	versioned := filepath.Join(dir, "v1.json")
	writePrivateFile(t, versioned, `{"version":1,"protocol":"meshcall","endpoint":{"unixPath":"/tmp/r.sock"},"key":"k"}`, 0o600)
	options, _ = newDSHBridgeOptions(Config{DSHBridgeRendezvous: versioned}, "ns")
	if _, err := options.load(); err == nil || !strings.Contains(err.Error(), "version 1") {
		t.Fatalf("version error = %v", err)
	}

	unknownFields := filepath.Join(dir, "extra.json")
	writePrivateFile(t, unknownFields, `{"version":2,"protocol":"meshcall","endpoint":{"unixPath":"/tmp/r.sock"},"key":"k","future":true}`, 0o600)
	options, _ = newDSHBridgeOptions(Config{DSHBridgeRendezvous: unknownFields}, "ns")
	if _, err := options.load(); err != nil {
		t.Fatalf("forward-compatible extra field was rejected: %v", err)
	}

	if runtime.GOOS != "windows" {
		link := filepath.Join(dir, "link.json")
		if err := os.Symlink(rendezvous, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		options, _ = newDSHBridgeOptions(Config{DSHBridgeRendezvous: link}, "ns")
		if _, err := options.load(); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("symlink error = %v", err)
		}
	}
}

func TestDSHBridgeURLModeUsesExplicitTokenAndStaging(t *testing.T) {
	dir := t.TempDir()
	token := filepath.Join(dir, "token")
	writePrivateFile(t, token, "  mk_test_token\n", 0o600)
	staging := filepath.Join(dir, "staging")
	options, err := newDSHBridgeOptions(Config{
		DSHBridgeURL: "ws://127.0.0.1:8765", DSHBridgeTokenFile: token,
		DSHBridgeStagingDir: staging, DSHBridgeRequestTimeout: time.Second,
	}, "waystation:dev")
	if err != nil {
		t.Fatal(err)
	}
	target, err := options.load()
	if err != nil {
		t.Fatal(err)
	}
	if target.endpoint != "ws://127.0.0.1:8765" || target.token != "mk_test_token" || target.staging != staging {
		t.Fatalf("target = %+v", target)
	}
}

func TestDSHBridgeSessionIDsMatchPluginAlgorithm(t *testing.T) {
	namespace := "waystation:dev-1"
	if got := dshBridgePlatformSessionID(namespace, "session-abc"); got != "sess_dsh_bc5392c55243244130f96f60" {
		t.Fatalf("platform session id = %q", got)
	}
	prefixed := "aa_c9ac322028eef9f3_platform"
	if got := dshBridgePlatformSessionID(namespace, prefixed); got != "platform" {
		t.Fatalf("prefixed native session id = %q", got)
	}
	native := dshBridgeNativeSessionID(namespace, "11111111-1111-4111-8111-111111111111")
	if native != "aa_c9ac322028eef9f3_11111111-1111-4111-8111-111111111111" {
		t.Fatalf("native session id = %q", native)
	}
	if got := dshBridgeNamespace("dev-1"); got != "waystation:dev-1" {
		t.Fatalf("namespace = %q", got)
	}
}

func TestDSHBridgeAutoDiscoversVendorRendezvous(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	rendezvous := filepath.Join(home, ".agents-anywhere", "dsh-bridge", "connector.json")
	if err := os.MkdirAll(filepath.Dir(rendezvous), 0o700); err != nil {
		t.Fatal(err)
	}
	writePrivateFile(t, rendezvous, minimalRendezvous(map[string]string{"unixPath": "/tmp/router.sock"}), 0o600)
	options, err := newDSHBridgeOptions(Config{DSHBridgeAuto: true}, "waystation:dev")
	if err != nil {
		t.Fatal(err)
	}
	if !options.enabled || !options.optional || options.rendezvousPath != rendezvous {
		t.Fatalf("auto options = %+v", options)
	}
	target, err := options.load()
	if err != nil {
		t.Fatal(err)
	}
	if target.ownerPID != 4242 || target.instance != "inst-1" {
		t.Fatalf("auto target = %+v", target)
	}
	if filepath.Base(filepath.Dir(filepath.Dir(target.staging))) != "dsh-bridge" {
		t.Fatalf("staging = %q", target.staging)
	}
}
