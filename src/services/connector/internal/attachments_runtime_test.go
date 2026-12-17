package internal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestExecuteSessionSendMaterializesImageForAppServerAndCleansUp(t *testing.T) {
	// CI has no codex binary. The injected app-server must be used without a
	// codex preflight, so an empty PATH proves the app-server path is isolated
	// from the exec fallback.
	t.Setenv("PATH", t.TempDir())
	body := []byte("real-image-bytes")
	var assetRequests atomic.Int32
	assetServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assetRequests.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(body)
	}))
	defer assetServer.Close()
	sum := sha256.Sum256(body)
	descriptor := attachmentDescriptor{
		ID: "asset-1", Name: "../../photo.png", MIME: "image/png", Size: int64(len(body)),
		SHA256: hex.EncodeToString(sum[:]), URL: assetServer.URL + "/content?sig=test",
	}

	runtime, index, session := newNoticeTestRuntime(t, true)
	session.Cwd = ""
	materializer := testAttachmentMaterializer(t)
	runtime.attachments = materializer

	client, fake := pipeAppServer(t)
	runtime.startAppServer = func(context.Context) (*appServerClient, error) { return client, nil }
	imagePath := make(chan string, 1)
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		initMessage := fake.read()
		fake.respond(initMessage["id"], map[string]any{})
		_ = fake.read() // initialized
		resume := fake.read()
		fake.expectMethod(resume, "thread/resume")
		fake.respond(resume["id"], map[string]any{"thread": map[string]any{"id": "thread-1"}})
		turnStart := fake.read()
		fake.expectMethod(turnStart, "turn/start")
		var params struct {
			Input []struct {
				Type string `json:"type"`
				Path string `json:"path"`
			} `json:"input"`
		}
		if err := json.Unmarshal(turnStart["params"], &params); err != nil {
			fake.t.Errorf("turn/start params: %v", err)
		} else {
			if len(params.Input) != 2 || params.Input[0].Type != "text" || params.Input[1].Type != "localImage" {
				fake.t.Errorf("turn/start input = %+v", params.Input)
			} else {
				path := params.Input[1].Path
				info, statErr := os.Stat(path)
				if statErr != nil {
					fake.t.Errorf("materialized image missing: %v", statErr)
				} else if info.Mode().Perm() != 0o600 {
					fake.t.Errorf("materialized image mode = %v", info.Mode().Perm())
				}
				imagePath <- path
			}
		}
		fake.respond(turnStart["id"], map[string]any{"turn": map[string]any{"id": "turn-1"}})
		fake.write(map[string]any{
			"method": "turn/completed",
			"params": map[string]any{"threadId": "thread-1", "turn": map[string]any{"id": "turn-1", "status": "completed", "items": []any{map[string]any{"type": "agentMessage", "text": "done"}}}},
		})
	}()

	payload, _ := json.Marshal(map[string]any{
		"text":          "describe the image",
		"attachmentIds": []string{"asset-1"},
		"attachments":   []attachmentDescriptor{descriptor},
	})
	command := &Command{
		CommandId: "cmd-attach-1", SessionId: "ses-1", Kind: "session.send", PayloadJson: string(payload),
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.handleCommand(context.Background(), nil, command)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("session.send with attachment did not complete")
	}
	select {
	case <-serverDone:
	case <-time.After(5 * time.Second):
		t.Fatal("fake app-server did not finish")
	}
	result := lastCommandResult(outboxCommandResults(t, index), "cmd-attach-1")
	if result == nil || result.GetState() != "succeeded" {
		t.Fatalf("command result = %+v", result)
	}
	if !strings.Contains(result.GetResultJson(), `"runtime":"codex_app_server"`) {
		t.Fatalf("command result did not use app-server: %s", result.GetResultJson())
	}
	var path string
	select {
	case path = <-imagePath:
	default:
		t.Fatal("app-server did not receive a materialized image")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("materialized image survived command cleanup: %v", err)
	}
	if _, err := os.Stat(filepath.Join(materializer.tempBase, "cmd-attach-1")); !os.IsNotExist(err) {
		t.Fatalf("attachment temp root survived command cleanup: %v", err)
	}

	// The same commandId is a terminal result replay: it must not download the
	// attachment or invoke the harness again.
	runtime.handleCommand(context.Background(), nil, command)
	if assetRequests.Load() != 1 {
		t.Fatalf("terminal command replay downloaded the attachment again: %d requests", assetRequests.Load())
	}
	replay := lastCommandResult(outboxCommandResults(t, index), "cmd-attach-1")
	if replay == nil || replay.GetState() != "succeeded" {
		t.Fatalf("replayed command result = %+v", replay)
	}
}
