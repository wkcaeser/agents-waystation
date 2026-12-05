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
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

const testPNGBase64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAusB9Y9Zl9sAAAAASUVORK5CYII="

func testPNGBytes(t *testing.T) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(testPNGBase64)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestAssetUploaderUploadsLocalImageToConnectorEndpoint(t *testing.T) {
	png := testPNGBytes(t)
	var requests atomic.Int32
	var uploaded []byte
	var gotSessionID, gotFilename, gotAuthorization string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/api/v1/connector/assets" {
			t.Errorf("path = %q", r.URL.Path)
		}
		gotAuthorization = r.Header.Get("Authorization")
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("parse multipart: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		gotSessionID = r.FormValue("sessionId")
		file, header, err := r.FormFile("file")
		if err != nil {
			t.Errorf("form file: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		defer file.Close()
		gotFilename = header.Filename
		uploaded, _ = io.ReadAll(file)
		sum := sha256.Sum256(png)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "asset-1", "name": "shot.png", "mime": "image/png", "size": len(png),
			"sha256": hex.EncodeToString(sum[:]), "url": serverURL(r) + "/api/v1/assets/asset-1/content?expires=1&sig=s",
			"thumbnailUrl": nil,
		})
	}))
	defer server.Close()

	uploader := newAssetUploader(Config{
		ServerURL: server.URL, AttachmentImageMaxBytes: 1 << 20,
		AttachmentAllowedMIME: "image/png",
	}, State{Token: "connector-secret"})
	dir := t.TempDir()
	imagePath := filepath.Join(dir, "shot.png")
	if err := os.WriteFile(imagePath, png, 0o600); err != nil {
		t.Fatal(err)
	}
	first, err := uploader.uploadPath(context.Background(), "session-1", imagePath)
	if err != nil {
		t.Fatal(err)
	}
	if first.Asset.ID != "asset-1" || first.Asset.MIME != "image/png" || first.Asset.Size != int64(len(png)) {
		t.Fatalf("asset = %+v", first.Asset)
	}
	if first.Asset.Width != 1 || first.Asset.Height != 1 {
		t.Fatalf("dimensions = %dx%d", first.Asset.Width, first.Asset.Height)
	}
	if gotAuthorization != "Bearer connector-secret" || gotSessionID != "session-1" || gotFilename != "shot.png" {
		t.Fatalf("authorization/session/filename = %q/%q/%q", gotAuthorization, gotSessionID, gotFilename)
	}
	if string(uploaded) != string(png) {
		t.Fatal("uploaded bytes differ")
	}
	second, err := uploader.uploadPath(context.Background(), "session-1", imagePath)
	if err != nil {
		t.Fatal(err)
	}
	if second.Asset.ID != "asset-1" || requests.Load() != 1 {
		t.Fatalf("cache miss: id=%q requests=%d", second.Asset.ID, requests.Load())
	}
}

func serverURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func TestAssetUploaderRejectsUnsafeOrNonImageFilesWithoutUploading(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()
	png := testPNGBytes(t)
	dir := t.TempDir()
	imagePath := filepath.Join(dir, "shot.png")
	if err := os.WriteFile(imagePath, png, 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.png")
	if err := os.WriteFile(outside, png, 0o600); err != nil {
		t.Fatal(err)
	}
	symlink := filepath.Join(dir, "link.png")
	if err := os.Symlink(outside, symlink); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	textPath := filepath.Join(dir, "notes.png")
	if err := os.WriteFile(textPath, []byte("not an image"), 0o600); err != nil {
		t.Fatal(err)
	}
	bigPath := filepath.Join(dir, "big.png")
	big := append(append([]byte{}, png...), make([]byte, 64)...)
	if err := os.WriteFile(bigPath, big, 0o600); err != nil {
		t.Fatal(err)
	}
	uploader := newAssetUploader(Config{
		ServerURL: server.URL, AttachmentImageMaxBytes: int64(len(png)),
		AttachmentAllowedMIME: "image/png",
	}, State{Token: "token"})
	for name, path := range map[string]string{
		"symlink": symlink,
		"text":    textPath,
		"too big": bigPath,
	} {
		if _, err := uploader.uploadPath(context.Background(), "session-1", path); err == nil {
			t.Fatalf("%s: upload unexpectedly succeeded", name)
		}
	}
	if requests.Load() != 0 {
		t.Fatalf("unsafe files reached the server: %d requests", requests.Load())
	}
}

// imageDraftWithLocalPath builds one assistant message draft whose image block
// still points at a native local path.
func imageDraftWithLocalPath(path, name string) *EventDraft {
	event := newEvent("evt_local_image", EventAssistantMessage, 1000, &waystationv2.EventBody{
		Event: &waystationv2.EventBody_AssistantMessage{AssistantMessage: &waystationv2.AssistantMessage{
			Content: []*waystationv2.ContentBlock{imageBlock(&waystationv2.AssetRef{Name: name}, "image")},
		}},
	})
	return &EventDraft{Event: event, LocalAssets: map[int]string{0: path}}
}

func TestApplyLocalAssetsUsesProvenanceForCleanedUpload(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	cleanedPath := filepath.Join(t.TempDir(), "waystation-assets", "cmd", "01-pixel.png")
	descriptor := attachmentDescriptor{
		ID: "asset-waystation", Name: "pixel.png", MIME: "image/png", Size: 68,
		SHA256: strings.Repeat("a", 64),
	}
	if err := index.SaveAttachmentProvenance(cleanedPath, descriptor, 68, 123); err != nil {
		t.Fatal(err)
	}
	runtime := NewRuntime(Config{}, State{DeviceID: "dev"}, index, discardLogger())
	draft := imageDraftWithLocalPath(cleanedPath, "01-pixel.png")
	if err := runtime.applyLocalAssets(context.Background(), "ses-image", draft); err != nil {
		t.Fatal(err)
	}
	asset := draft.Event.GetBody().GetAssistantMessage().GetContent()[0].GetImage().GetAsset()
	if asset.GetAssetId() != "asset-waystation" || asset.GetMime() != "image/png" || asset.GetSize() != 68 || asset.GetSha256() != strings.Repeat("a", 64) {
		t.Fatalf("resolved asset = %+v", asset)
	}
	// A second resolve must not replace the restored asset.
	if err := runtime.applyLocalAssets(context.Background(), "ses-image", draft); err != nil {
		t.Fatal(err)
	}
	if again := draft.Event.GetBody().GetAssistantMessage().GetContent()[0].GetImage().GetAsset().GetAssetId(); again != "asset-waystation" {
		t.Fatalf("asset id after second resolve = %q", again)
	}
}

func TestApplyLocalAssetsUploadsAndPersistsProvenance(t *testing.T) {
	var gotSessionID string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/connector/assets" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer token" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("parse multipart: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		gotSessionID = r.FormValue("sessionId")
		png := testPNGBytes(t)
		sum := sha256.Sum256(png)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "asset-uploaded", "name": "shot.png", "mime": "image/png", "size": len(png),
			"sha256": hex.EncodeToString(sum[:]), "url": serverURL(r) + "/api/v1/assets/asset-uploaded/content?expires=1&sig=s",
			"thumbnailUrl": nil,
		})
	}))
	defer server.Close()

	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := NewRuntime(Config{}, State{DeviceID: "dev"}, index, discardLogger())
	runtime.assetUploader = newAssetUploader(Config{
		ServerURL: server.URL, AttachmentImageMaxBytes: 1 << 20,
		AttachmentAllowedMIME: "image/png",
	}, State{Token: "token"})

	imagePath := filepath.Join(t.TempDir(), "shot.png")
	png := testPNGBytes(t)
	if err := os.WriteFile(imagePath, png, 0o600); err != nil {
		t.Fatal(err)
	}
	draft := imageDraftWithLocalPath(imagePath, "shot.png")
	if err := runtime.applyLocalAssets(context.Background(), "ses-upload", draft); err != nil {
		t.Fatal(err)
	}
	if gotSessionID != "ses-upload" {
		t.Fatalf("upload session = %q", gotSessionID)
	}
	asset := draft.Event.GetBody().GetAssistantMessage().GetContent()[0].GetImage().GetAsset()
	if asset.GetAssetId() != "asset-uploaded" || asset.GetMime() != "image/png" {
		t.Fatalf("resolved asset = %+v", asset)
	}
	if _, ok := index.AttachmentProvenance(imagePath); !ok {
		t.Fatal("uploaded image provenance was not persisted")
	}
}

func TestCodexUserMessageKeepsLocalImageBlocks(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "sessions", "2026", "11", "09", "rollout-image.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`{"timestamp":"2026-11-09T00:00:00.000Z","ordinal":0,"type":"session_meta","payload":{"session_id":"image-session","id":"image-session","cwd":"/tmp/project"}}`,
		`{"timestamp":"2026-11-09T00:00:01.000Z","ordinal":1,"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","id":"u1","content":[{"type":"text","text":"看看这张图"},{"type":"local_image","path":"/tmp/waystation-assets/cmd/01-pixel.png"}]}}}`,
		`{"timestamp":"2026-11-09T00:00:02.000Z","ordinal":2,"type":"event_msg","payload":{"type":"item_completed","item":{"type":"ImageView","id":"v1","path":"file:///tmp/generated.png"}}}`,
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	session, err := ParseCodexSession("device-1", root, path)
	if err != nil {
		t.Fatal(err)
	}
	if len(session.Items) != 2 {
		t.Fatalf("items = %d", len(session.Items))
	}
	var message struct {
		Role   string `json:"role"`
		Blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
			Name string `json:"name"`
			Path string `json:"path"`
		} `json:"blocks"`
	}
	if err := json.Unmarshal(session.Items[0].PayloadJSON, &message); err != nil {
		t.Fatal(err)
	}
	if len(message.Blocks) != 2 || message.Blocks[0].Text != "看看这张图" ||
		message.Blocks[1].Type != "image" || message.Blocks[1].Path != "/tmp/waystation-assets/cmd/01-pixel.png" ||
		message.Blocks[1].Name != "01-pixel.png" {
		t.Fatalf("message blocks = %+v", message.Blocks)
	}
	if session.Items[1].Kind != "image" || !strings.Contains(string(session.Items[1].PayloadJSON), `"path":"/tmp/generated.png"`) {
		t.Fatalf("image item = %+v %s", session.Items[1], session.Items[1].PayloadJSON)
	}
}

func TestDSHAttachmentObjectPathMustStayContentAddressed(t *testing.T) {
	digest := strings.Repeat("ab", 32)
	got, ok := dshAttachmentObjectPath("/home/user/.dsh", "sha256:"+digest)
	if !ok {
		t.Fatal("valid attachment id was rejected")
	}
	want := filepath.Join("/home/user/.dsh", "attachments", "v1", "objects", digest[:2], digest)
	if got != want {
		t.Fatalf("path = %q, want %q", got, want)
	}
	for _, invalid := range []string{"", "sha256:", "sha256:../escape", "sha256:" + strings.Repeat("A", 64), "sha512:" + digest} {
		if _, ok := dshAttachmentObjectPath("/home/user/.dsh", invalid); ok {
			t.Fatalf("invalid attachment id accepted: %q", invalid)
		}
	}
}

func TestApplyLocalAssetsLeavesMissingFilesAsPlaceholders(t *testing.T) {
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	runtime := NewRuntime(Config{}, State{DeviceID: "dev"}, index, discardLogger())
	draft := imageDraftWithLocalPath("/tmp/does-not-exist-waystation.png", "missing.png")
	if err := runtime.applyLocalAssets(context.Background(), "ses-missing", draft); err != nil {
		t.Fatal(err)
	}
	asset := draft.Event.GetBody().GetAssistantMessage().GetContent()[0].GetImage().GetAsset()
	if asset.GetAssetId() != "" || asset.GetName() != "missing.png" {
		t.Fatalf("missing asset payload changed: %+v", asset)
	}
}
