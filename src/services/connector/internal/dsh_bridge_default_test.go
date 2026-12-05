package internal

import "testing"

// DSH Bridge ownership is retired as a product default:
// the Connector must not replace another product's rendezvous, must not look
// for meshcall-router and must not spawn one unless the operator explicitly
// opts in. The explicit flags remain available for compatibility.
func TestDSHBridgeTakeoverIsNotTheDefault(t *testing.T) {
	fs, values := newConfigFlagSet("test", nil)
	if err := fs.Parse([]string{"--server", "http://127.0.0.1:9", "--state-dir", t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	cfg, err := values.finalize()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DSHBridgeOwnRouter {
		t.Fatal("--dsh-bridge-own-router must default to false")
	}
	if cfg.DSHBridgeAuto {
		t.Fatal("--dsh-bridge-auto must default to false")
	}
	if cfg.DSHBridgeRouterBinary != "" {
		t.Fatal("a default run must not select a meshcall-router binary")
	}
}

// An explicit endpoint means "I already have a Router"; it has to win over the
// opt-in ownership flag, otherwise --dsh-bridge-url would be unusable.
func TestDSHBridgeExplicitURLDisablesOwnedRouter(t *testing.T) {
	cfg, err := validateDSHBridgeOptions(Config{DSHBridgeURL: "ws://127.0.0.1:1", DSHBridgeOwnRouter: true})
	if err != nil {
		t.Fatalf("an explicit URL must not conflict with the opt-in flag: %v", err)
	}
	if cfg.DSHBridgeOwnRouter {
		t.Fatal("--dsh-bridge-url must turn the owned Router off")
	}
}

// With the retired defaults, a zero-value Config must stay completely off:
// no rendezvous, no endpoint, no Router subprocess.
func TestDSHBridgeDefaultsStayOff(t *testing.T) {
	options, err := newDSHBridgeOptions(Config{}, "waystation:dev")
	if err != nil {
		t.Fatal(err)
	}
	if options.enabled || options.ownRouter || options.endpoint != "" || options.rendezvousPath != "" {
		t.Fatalf("zero config must not enable the bridge: %+v", options)
	}
}
