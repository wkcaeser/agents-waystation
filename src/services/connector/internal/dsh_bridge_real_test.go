package internal

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestDSHBridgeRealDesktop is the opt-in end-to-end check used on a Windows
// or macOS host with DSH Desktop + the bridge plugin running. It never runs in
// normal CI: a real plugin is required and the test creates one real DSH
// session.
//
// Two modes:
//   - WAYSTATION_DSH_BRIDGE_E2E_RENDEZVOUS points at a rendezvous another
//     Connector published (this only ever yields permission_denied: that key
//     may call Sync, not Bridge).
//   - WAYSTATION_DSH_BRIDGE_E2E_OWN_ROUTER=1 makes Waystation host the Router,
//     publish the plugin role key and call the Bridge with its own key. The
//     plugin follows the rendezvous file we overwrite and the previous file is
//     restored when the test ends.
func TestDSHBridgeRealDesktop(t *testing.T) {
	ownRouter := strings.TrimSpace(os.Getenv("WAYSTATION_DSH_BRIDGE_E2E_OWN_ROUTER")) == "1"
	rendezvous := strings.TrimSpace(os.Getenv("WAYSTATION_DSH_BRIDGE_E2E_RENDEZVOUS"))
	if ownRouter && rendezvous == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatalf("home directory: %v", err)
		}
		// The plugin hard-codes this path; it is the whole point of owning it.
		rendezvous = dshBridgeDefaultRendezvousPath(home)
	}
	if rendezvous == "" {
		t.Skip("set WAYSTATION_DSH_BRIDGE_E2E_RENDEZVOUS or WAYSTATION_DSH_BRIDGE_E2E_OWN_ROUTER=1 to run against a real DSH Desktop Bridge")
	}
	cfg := Config{
		DSHBridgeAuto: false, DSHBridgeRequestTimeout: 20 * time.Second,
	}
	if ownRouter {
		cfg.DSHBridgeOwnRouter = true
		cfg.DSHBridgeRendezvous = rendezvous
		cfg.StateDir = filepath.Join(os.TempDir(), "waystation-e2e-bridge")
		cfg.DSHBridgeRouterBinary = strings.TrimSpace(os.Getenv(dshBridgeRouterBinaryEnv))
	} else {
		cfg.DSHBridgeRendezvous = rendezvous
	}
	transport, err := newDSHBridgeTransport(cfg, "waystation:e2e", newBridgeTestMaterializer(t), nil)
	if err != nil || transport == nil {
		t.Fatalf("bridge transport: %v", err)
	}
	if closer, ok := transport.(interface{ Close() }); ok {
		defer closer.Close()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	caps := waitForRealBridge(t, transport, ctx)
	t.Logf("bridge capabilities: attachments=%t mimes=%v", caps.Attachments, caps.AllowedMIMEs)

	// A message ID is idempotency state inside DSH, so each real run needs its
	// own: reusing one with different bytes is a legitimate rejection.
	runID := time.Now().UTC().Format("20060102-150405")

	// The image goes in the creating turn: that is how Waystation sends a new
	// session with an attachment, and it proves the whole staging path (asset
	// download, sha256/size/MIME checks, plugin-side native attachment) with one
	// real DSH session.
	var staged []dshBridgeAttachment
	var cleanup func()
	if caps.Attachments {
		// DSH decodes what it is given, so the E2E uses a decodable PNG; a red
		// 8x8 square is also easy to recognise in DSH Desktop.
		image := encodeE2EPNG(t)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(image)
		}))
		defer server.Close()
		descriptor := bridgeImageDescriptor(server, image, "image/png")
		var stageErr error
		staged, cleanup, stageErr = transport.StageAttachments(ctx, "waystation-e2e-image-"+runID, []attachmentDescriptor{descriptor})
		if stageErr != nil {
			t.Fatalf("stage attachment: %v", stageErr)
		}
		if cleanup != nil {
			defer cleanup()
		}
	} else {
		t.Log("plugin does not advertise image attachments; running the text E2E only")
	}

	created, err := transport.CreateAndStart(ctx, dshBridgeCreateRequest{
		PlatformSessionID: "sess_waystation_e2e_" + runID,
		Content:           "Waystation DSH Bridge E2E. Reply with exactly: BRIDGE-OK",
		ClientMessageID:   "waystation-e2e-create-" + runID,
		Cwd:               os.TempDir(),
		Attachments:       staged,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !created.Accepted {
		t.Fatalf("create result = %+v", created)
	}
	// The plugin derives the native id from the caller namespace and the
	// platform id, so the contract is the mapping, not a DSH-shaped prefix.
	if expected := dshBridgeNativeSessionID("waystation:e2e", created.PlatformSessionID); created.NativeSessionID != expected {
		t.Fatalf("native session id = %q, want %q", created.NativeSessionID, expected)
	}
	t.Logf("created native session %s (attachments=%t)", created.NativeSessionID, len(staged) > 0)

	// A follow-up turn proves startTurn on an existing session. DSH may have to
	// index a brand-new session first, and the plugin reports that as
	// SESSION_NOT_FOUND, so retry briefly instead of pretending it is a defect.
	var turn dshBridgeTurnResult
	deadline := time.Now().Add(20 * time.Second)
	for {
		turn, err = transport.StartTurn(ctx, dshBridgeTurnRequest{
			PlatformSessionID: created.PlatformSessionID, NativeSessionID: created.NativeSessionID,
			Content:         "Waystation DSH Bridge follow-up E2E. Reply with exactly: BRIDGE-TURN-OK",
			ClientMessageID: "waystation-e2e-turn-" + runID, Cwd: os.TempDir(),
		})
		if err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Second)
	}
	if err != nil {
		t.Fatal(err)
	}
	if !turn.Accepted {
		t.Fatalf("follow-up turn = %+v", turn)
	}
}

// encodeE2EPNG returns a small, decodable PNG. DSH validates attachments, so a
// hand-built header is not enough for a real end-to-end image turn.
func encodeE2EPNG(t *testing.T) []byte {
	t.Helper()
	canvas := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for x := 0; x < 8; x++ {
		for y := 0; y < 8; y++ {
			canvas.Set(x, y, color.RGBA{R: 220, G: 32, B: 32, A: 255})
		}
	}
	var buffer bytes.Buffer
	if err := png.Encode(&buffer, canvas); err != nil {
		t.Fatalf("encode PNG: %v", err)
	}
	return buffer.Bytes()
}

// waitForRealBridge retries while an owned Router waits for the plugin to
// notice the rendezvous and reconnect. A published rendezvous is not the same
// as a connected plugin; the plugin polls the file, so a fixed sleep would be
// both slow and flaky.
func waitForRealBridge(t *testing.T, transport dshBridge, ctx context.Context) dshBridgeCapabilities {
	t.Helper()
	deadline := time.Now().Add(25 * time.Second)
	var caps dshBridgeCapabilities
	for {
		caps = transport.Probe(ctx, true)
		if caps.Available && caps.Send {
			return caps
		}
		if time.Now().After(deadline) {
			t.Fatalf("desktop bridge unavailable after 25s: %+v", caps)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("desktop bridge probe cancelled: %+v", caps)
		case <-time.After(time.Second):
		}
	}
}
