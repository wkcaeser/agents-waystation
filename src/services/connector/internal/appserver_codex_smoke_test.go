package internal

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// TestRealCodexApprovalSmoke is an opt-in real Codex check. It starts the local
// Codex app-server, creates an ephemeral test session, asks the model to run a
// shell command, and answers the resulting approval notice through the same
// NoticeManager used by the Connector. It is skipped unless explicitly enabled:
//
//	WAYSTATION_CODEX_APPROVAL_SMOKE=1 go test ./src/services/connector/internal -run TestRealCodexApprovalSmoke -v -timeout 5m
//
// This is intentionally not part of `make check`: it consumes model tokens and
// requires a logged-in Codex CLI.
func TestRealCodexApprovalSmoke(t *testing.T) {
	if os.Getenv("WAYSTATION_CODEX_APPROVAL_SMOKE") != "1" {
		t.Skip("set WAYSTATION_CODEX_APPROVAL_SMOKE=1 to run the real Codex approval smoke")
	}
	if _, err := exec.LookPath("codex"); err != nil {
		t.Skip("codex CLI is not installed")
	}
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		home = filepath.Join(userHome, ".codex")
	}
	cwd := t.TempDir()
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := NewRuntime(Config{CodexHome: home, WorkspaceRoots: []string{cwd}}, State{DeviceID: "codex-smoke"}, index,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	runtime.approvalAvailable = true

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	opened := make(chan NoticeSnapshot, 4)
	resolved := make(chan NoticeSnapshot, 4)
	var autoRespondMu sync.Mutex
	var autoRespondErr error
	setAutoRespondErr := func(err error) {
		autoRespondMu.Lock()
		defer autoRespondMu.Unlock()
		if autoRespondErr == nil {
			autoRespondErr = err
		}
	}
	runtime.notices.SetEmitter(func(snapshot NoticeSnapshot) {
		switch snapshot.Status {
		case NoticeStatusOpen:
			select {
			case opened <- snapshot:
			default:
			}
			go func() {
				option := "accept"
				found := false
				for _, candidate := range snapshot.Options {
					if candidate.ID == "accept" {
						found = true
						break
					}
				}
				if !found && len(snapshot.Options) > 0 {
					option = snapshot.Options[0].ID
				}
				if _, _, err := runtime.notices.Respond(ctx, snapshot.SessionID, snapshot.NoticeID, snapshot.Revision, option, ""); err != nil {
					setAutoRespondErr(err)
				}
			}()
		case NoticeStatusResolved:
			select {
			case resolved <- snapshot:
			default:
			}
		}
	})

	type outcome struct {
		result codexRunResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, _, err := runtime.runCodexAppServerTurn(ctx, appServerTurnOptions{
			Cwd: cwd, PermissionMode: permissionReadOnly,
			Prompt:     "Use the shell to run exactly: ls -la . Then reply with DONE.",
			NewSession: true,
		})
		done <- outcome{result: result, err: err}
	}()

	var first NoticeSnapshot
	select {
	case first = <-opened:
	case <-ctx.Done():
		t.Fatal("real Codex turn did not request an approval notice")
	}
	if first.Kind != NoticeKindCommandApproval {
		t.Fatalf("first notice kind = %q, want command_approval (%+v)", first.Kind, first)
	}
	if first.SessionID == "" || first.Revision != 1 {
		t.Fatalf("first notice = %+v", first)
	}
	select {
	case notice := <-resolved:
		if notice.Revision != 2 || notice.ResolvedOptionID == "" {
			t.Fatalf("resolved notice = %+v", notice)
		}
	case <-ctx.Done():
		t.Fatal("real Codex notice was not resolved")
	}

	select {
	case outcome := <-done:
		autoRespondMu.Lock()
		respondErr := autoRespondErr
		autoRespondMu.Unlock()
		if respondErr != nil {
			t.Fatalf("auto respond error: %v", respondErr)
		}
		if outcome.err != nil {
			t.Fatalf("real Codex turn failed: %v", outcome.err)
		}
		if outcome.result.LastMessage == "" {
			t.Fatalf("real Codex turn returned no last message: %+v", outcome.result)
		}
		t.Logf("real Codex approval smoke passed: notice=%s kind=%s option=%s result=%+v",
			first.NoticeID, first.Kind, first.Options[0].ID, outcome.result)
	case <-ctx.Done():
		t.Fatal("real Codex turn did not complete")
	}
}

// TestRealCodexCatalogAdvertisesApprove verifies that a reachable app-server
// flips the advertised capability to true in the same catalog the Connector
// reports to the server.
func TestRealCodexCatalogAdvertisesApprove(t *testing.T) {
	if os.Getenv("WAYSTATION_CODEX_APPROVAL_SMOKE") != "1" {
		t.Skip("set WAYSTATION_CODEX_APPROVAL_SMOKE=1 to run the real Codex catalog smoke")
	}
	if _, err := exec.LookPath("codex"); err != nil {
		t.Skip("codex CLI is not installed")
	}
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		home = filepath.Join(userHome, ".codex")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	catalogJSON, revision, approve, err := buildCodexCatalog(ctx, Config{CodexHome: home, WorkspaceRoots: []string{t.TempDir()}}, "codex-cli 0.167.0")
	if err != nil {
		t.Fatalf("catalog: %v", err)
	}
	if !approve {
		t.Fatal("app-server probe succeeded but approve capability is false")
	}
	var catalog harnessCatalog
	if err := json.Unmarshal([]byte(catalogJSON), &catalog); err != nil {
		t.Fatal(err)
	}
	if !catalog.Capabilities["approve"] || revision != catalog.Revision {
		t.Fatalf("catalog approve=%v revision=%q catalog.revision=%q", catalog.Capabilities["approve"], revision, catalog.Revision)
	}
	t.Logf("real Codex catalog advertises approve=true revision=%s", revision)
}

// TestRealCodexImageSmoke exercises the full connector attachment path with a
// real Codex app-server: httptest content URL -> SHA-256/size verified temp file
// -> localImage input -> real model response. It is opt-in for the same reasons
// as the approval smoke (tokens, logged-in Codex).
func TestRealCodexImageSmoke(t *testing.T) {
	if os.Getenv("WAYSTATION_CODEX_APPROVAL_SMOKE") != "1" {
		t.Skip("set WAYSTATION_CODEX_APPROVAL_SMOKE=1 to run the real Codex image smoke")
	}
	if _, err := exec.LookPath("codex"); err != nil {
		t.Skip("codex CLI is not installed")
	}
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		home = filepath.Join(userHome, ".codex")
	}
	png, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAusB9Y9Zl9sAAAAASUVORK5CYII=")
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(png)
	assetServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer assetServer.Close()
	cwd := t.TempDir()
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := NewRuntime(Config{CodexHome: home, WorkspaceRoots: []string{cwd}}, State{DeviceID: "codex-image-smoke"}, index,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	runtime.approvalAvailable = true
	// Multi-Harness command routing resolves session.create by harnessId or a
	// single scanned Harness. This smoke drives the Codex adapter directly, so
	// seed the Codex descriptor instead of scanning the host.
	runtime.scan = ScanResult{Harnesses: []*HarnessDescriptor{{
		HarnessId: "codex-image-smoke", Kind: "codex", DisplayName: "Codex CLI", Enabled: true,
	}}}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	runtime.notices.SetEmitter(func(snapshot NoticeSnapshot) {
		t.Logf("notice kind=%s status=%s revision=%d title=%q", snapshot.Kind, snapshot.Status, snapshot.Revision, snapshot.Title)
		if snapshot.Status == NoticeStatusOpen && len(snapshot.Options) > 0 {
			option := snapshot.Options[0].ID
			go func() {
				_, _, _ = runtime.notices.Respond(ctx, snapshot.SessionID, snapshot.NoticeID, snapshot.Revision, option, "")
			}()
		}
	})

	descriptor := attachmentDescriptor{
		ID: "asset-image-smoke", Name: "pixel.png", MIME: "image/png", Size: int64(len(png)),
		SHA256: hex.EncodeToString(digest[:]), URL: assetServer.URL + "/content?sig=smoke",
	}
	payload, _ := json.Marshal(map[string]any{
		"cwd": cwd, "initialText": "What is in this image? Reply with one short phrase.",
		"reasoningEffort": "low", "permissionMode": permissionReadOnly,
		"attachmentIds": []string{descriptor.ID}, "attachments": []attachmentDescriptor{descriptor},
	})
	state, raw, err := runtime.executeCommand(ctx, &Command{
		CommandId: "ws028-image-smoke", Kind: "session.create", PayloadJson: string(payload),
	})
	if err != nil || state != "succeeded" {
		t.Fatalf("image turn = state %q result %s err=%v", state, raw, err)
	}
	var result codexRunResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	if result.LastMessage == "" {
		t.Fatalf("real Codex image turn returned no message: %s", raw)
	}
	if _, statErr := os.Stat(filepath.Join(os.TempDir(), "waystation-assets", "ws028-image-smoke")); !os.IsNotExist(statErr) {
		t.Fatalf("attachment temp root survived the real image turn: %v", statErr)
	}
	t.Logf("real Codex image smoke passed: runtime=%s message=%q", result.Runtime, result.LastMessage)
}
