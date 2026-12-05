package internal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testAttachmentMaterializer(t *testing.T) *attachmentMaterializer {
	t.Helper()
	materializer := newAttachmentMaterializer(Config{
		AttachmentMaxBytes: 1 << 20, AttachmentImageMaxBytes: 64 << 10,
		AttachmentAllowedMIME: "image/png,text/plain,application/pdf",
	})
	materializer.tempBase = t.TempDir()
	return materializer
}

func attachmentDescriptorFor(serverURL string, body []byte, mimeType, name string) attachmentDescriptor {
	sum := sha256.Sum256(body)
	return attachmentDescriptor{
		ID: "asset-1", Name: name, MIME: mimeType, Size: int64(len(body)),
		SHA256: hex.EncodeToString(sum[:]), URL: serverURL + "/content?expires=1&sig=test",
	}
}

func TestMaterializeAttachmentDownloadsVerifiesAndCleansUp(t *testing.T) {
	body := []byte("image-bytes")
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(body)
	}))
	defer server.Close()
	materializer := testAttachmentMaterializer(t)
	descriptor := attachmentDescriptorFor(server.URL, body, "image/png", "../../Screenshot 1.PNG")

	result, cleanup, err := materializer.Materialize(context.Background(), "cmd-1", []attachmentDescriptor{descriptor})
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	if len(result) != 1 || !result[0].Image || result[0].Path == "" {
		t.Fatalf("materialized = %+v", result)
	}
	root := filepath.Join(materializer.tempBase, "cmd-1")
	if filepath.Dir(result[0].Path) != root {
		t.Fatalf("attachment path = %q, want under %q", result[0].Path, root)
	}
	if strings.Contains(filepath.Base(result[0].Path), "..") || strings.ContainsAny(filepath.Base(result[0].Path), `/\`) {
		t.Fatalf("attachment filename was not sanitized: %q", result[0].Path)
	}
	info, err := os.Stat(result[0].Path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("attachment mode = %v, want 0600", info.Mode().Perm())
	}
	data, err := os.ReadFile(result[0].Path)
	if err != nil || !bytes.Equal(data, body) {
		t.Fatalf("downloaded bytes = %q err=%v", data, err)
	}
	if requests.Load() != 1 {
		t.Fatalf("download requests = %d, want 1", requests.Load())
	}
	cleanup()
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("attachment root still exists after cleanup: %v", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(materializer.tempBase), "Screenshot 1.PNG")); !os.IsNotExist(err) {
		t.Fatalf("traversal filename escaped the temp root: %v", err)
	}
}

func TestMaterializeAttachmentRejectsSizeAndHashMismatch(t *testing.T) {
	body := []byte("actual-content")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	defer server.Close()
	valid := attachmentDescriptorFor(server.URL, body, "image/png", "image.png")

	t.Run("size", func(t *testing.T) {
		materializer := testAttachmentMaterializer(t)
		descriptor := valid
		descriptor.Size++
		_, _, err := materializer.Materialize(context.Background(), "cmd-size", []attachmentDescriptor{descriptor})
		if commandFailureCode(err) != "asset_size_mismatch" {
			t.Fatalf("error = %v", err)
		}
		if _, statErr := os.Stat(filepath.Join(materializer.tempBase, "cmd-size")); !os.IsNotExist(statErr) {
			t.Fatalf("failed download left its temp dir: %v", statErr)
		}
	})
	t.Run("hash", func(t *testing.T) {
		materializer := testAttachmentMaterializer(t)
		descriptor := valid
		descriptor.SHA256 = strings.Repeat("0", 64)
		_, _, err := materializer.Materialize(context.Background(), "cmd-hash", []attachmentDescriptor{descriptor})
		if commandFailureCode(err) != "asset_hash_mismatch" {
			t.Fatalf("error = %v", err)
		}
		if _, statErr := os.Stat(filepath.Join(materializer.tempBase, "cmd-hash")); !os.IsNotExist(statErr) {
			t.Fatalf("failed download left its temp dir: %v", statErr)
		}
	})
}

func TestMaterializeAttachmentRejectsMIMEAndLimitsBeforeDownload(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte("body"))
	}))
	defer server.Close()
	body := []byte("body")
	valid := attachmentDescriptorFor(server.URL, body, "image/png", "file.png")

	cases := []struct {
		name       string
		descriptor attachmentDescriptor
		code       string
	}{
		{name: "mime not allowed", descriptor: func() attachmentDescriptor { d := valid; d.MIME = "text/html"; return d }(), code: "asset_type_not_allowed"},
		{name: "non-image allowed", descriptor: func() attachmentDescriptor { d := valid; d.MIME = "application/pdf"; return d }(), code: "unsupported_capability"},
		{name: "too large", descriptor: func() attachmentDescriptor { d := valid; d.Size = 1 << 20; return d }(), code: "asset_too_large"},
		{name: "bad url", descriptor: func() attachmentDescriptor { d := valid; d.URL = "file:///etc/passwd"; return d }(), code: "asset_download_failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			materializer := testAttachmentMaterializer(t)
			_, _, err := materializer.Materialize(context.Background(), "cmd-rejected", []attachmentDescriptor{tc.descriptor})
			if commandFailureCode(err) != tc.code {
				t.Fatalf("error = %v, want code %s", err, tc.code)
			}
		})
	}
	if requests.Load() != 0 {
		t.Fatalf("rejected attachments were downloaded %d times", requests.Load())
	}
}

func TestMaterializeAttachmentRedirectPolicy(t *testing.T) {
	body := []byte("redirected-image")
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	defer target.Close()
	t.Run("http redirect allowed", func(t *testing.T) {
		redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+r.URL.Path+"?"+r.URL.RawQuery, http.StatusFound)
		}))
		defer redirect.Close()
		materializer := testAttachmentMaterializer(t)
		redirectDescriptor := attachmentDescriptorFor(redirect.URL, body, "image/png", "image.png")
		result, cleanup, err := materializer.Materialize(context.Background(), "cmd-redirect", []attachmentDescriptor{redirectDescriptor})
		if err != nil {
			t.Fatalf("redirected download: %v", err)
		}
		defer cleanup()
		data, err := os.ReadFile(result[0].Path)
		if err != nil || !bytes.Equal(data, body) {
			t.Fatalf("redirected bytes = %q err=%v", data, err)
		}
	})

	t.Run("non-http redirect rejected", func(t *testing.T) {
		redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "ftp://example.invalid/file")
			w.WriteHeader(http.StatusFound)
		}))
		defer redirect.Close()
		materializer := testAttachmentMaterializer(t)
		redirectDescriptor := attachmentDescriptorFor(redirect.URL, body, "image/png", "image.png")
		_, _, err := materializer.Materialize(context.Background(), "cmd-ftp", []attachmentDescriptor{redirectDescriptor})
		if commandFailureCode(err) != "asset_download_failed" {
			t.Fatalf("error = %v", err)
		}
	})

}

func TestMaterializeAttachmentContextTimeoutCleansUp(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer server.Close()
	materializer := testAttachmentMaterializer(t)
	descriptor := attachmentDescriptorFor(server.URL, []byte("slow"), "image/png", "slow.png")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, _, err := materializer.Materialize(ctx, "cmd-timeout", []attachmentDescriptor{descriptor})
	if commandFailureCode(err) != "asset_download_failed" {
		t.Fatalf("timeout error = %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(materializer.tempBase, "cmd-timeout")); !os.IsNotExist(statErr) {
		t.Fatalf("timeout left its temp dir: %v", statErr)
	}
}

func TestMaterializeAttachmentRemovesCommandRootSymlink(t *testing.T) {
	body := []byte("image-bytes")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	defer server.Close()
	materializer := testAttachmentMaterializer(t)
	outside := t.TempDir()
	root := filepath.Join(materializer.tempBase, "cmd-link")
	if err := os.Symlink(outside, root); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	descriptor := attachmentDescriptorFor(server.URL, body, "image/png", "image.png")
	result, cleanup, err := materializer.Materialize(context.Background(), "cmd-link", []attachmentDescriptor{descriptor})
	if err != nil {
		t.Fatalf("materialize over symlink: %v", err)
	}
	defer cleanup()
	if !strings.HasPrefix(result[0].Path, root+string(filepath.Separator)) {
		t.Fatalf("attachment path = %q, want inside %q", result[0].Path, root)
	}
	entries, err := os.ReadDir(outside)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("attachment escaped through the symlink: %v", entries)
	}
}

func TestResolveCommandAttachmentsAcceptsBothWireShapes(t *testing.T) {
	descriptor := attachmentDescriptor{ID: "asset-1", Name: "image.png", MIME: "image/png", Size: 3, SHA256: strings.Repeat("a", 64), URL: "http://127.0.0.1/content"}
	resolved, err := resolveCommandAttachments([]string{"asset-1"}, []attachmentDescriptor{descriptor})
	if err != nil || len(resolved) != 1 || resolved[0].ID != "asset-1" {
		t.Fatalf("both fields = %+v err=%v", resolved, err)
	}
	resolved, err = resolveCommandAttachments(nil, []attachmentDescriptor{descriptor})
	if err != nil || len(resolved) != 1 {
		t.Fatalf("descriptors only = %+v err=%v", resolved, err)
	}
	if _, err := resolveCommandAttachments([]string{"asset-1"}, nil); commandFailureCode(err) != "asset_not_found" {
		t.Fatalf("ids only error = %v", err)
	}
	if _, err := resolveCommandAttachments([]string{"asset-1"}, []attachmentDescriptor{descriptor, {ID: "asset-2"}}); commandFailureCode(err) != "invalid_payload" {
		t.Fatalf("mismatch error = %v", err)
	}
	if _, err := resolveCommandAttachments([]string{"asset-1"}, []attachmentDescriptor{{ID: "asset-1"}, {ID: "asset-1"}}); commandFailureCode(err) != "invalid_payload" {
		t.Fatalf("duplicate descriptor error = %v", err)
	}
	if _, err := resolveCommandAttachments([]string{""}, nil); commandFailureCode(err) != "invalid_payload" {
		t.Fatalf("empty id error = %v", err)
	}
}

func TestAttachmentNameSanitizationAndContainment(t *testing.T) {
	names := map[string]string{
		"../../etc/passwd":   "passwd",
		`..\..\windows\evil`: "evil",
		"../../":             "attachment",
		"..":                 "attachment",
		"hello world.png":    "hello_world.png",
		".hidden":            "hidden",
		"screenshot.PNG":     "screenshot.PNG",
	}
	for input, wantBase := range names {
		got := sanitizeAttachmentName(0, input)
		if !strings.Contains(got, wantBase) {
			t.Fatalf("sanitizeAttachmentName(%q) = %q, want substring %q", input, got, wantBase)
		}
		if strings.ContainsAny(got, `/\\`) || strings.HasPrefix(got, ".") {
			t.Fatalf("unsafe sanitized name: %q", got)
		}
	}
	root := t.TempDir()
	inside := filepath.Join(root, "file.png")
	if err := ensureWithinRoot(root, inside); err != nil {
		t.Fatalf("inside path rejected: %v", err)
	}
	for _, outside := range []string{filepath.Join(root, "..", "file.png"), "/etc/passwd", filepath.Join(root, "sub", "..", "..", "file.png")} {
		if err := ensureWithinRoot(root, outside); err == nil {
			t.Fatalf("outside path accepted: %q", outside)
		}
	}
}

func TestLoadConfigAttachmentDefaults(t *testing.T) {
	for _, key := range []string{
		"WAYSTATION_CONNECTOR_ATTACHMENT_MAX_BYTES",
		"WAYSTATION_CONNECTOR_ATTACHMENT_IMAGE_MAX_BYTES",
		"WAYSTATION_CONNECTOR_ATTACHMENT_ALLOWED_MIME",
	} {
		t.Setenv(key, "")
	}
	cfg, err := LoadConfig([]string{"--server", "http://127.0.0.1", "--workspace-root", t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AttachmentMaxBytes != defaultAttachmentMaxBytes || cfg.AttachmentImageMaxBytes != defaultAttachmentImageMaxBytes {
		t.Fatalf("attachment defaults = max %d image %d", cfg.AttachmentMaxBytes, cfg.AttachmentImageMaxBytes)
	}
	if cfg.AttachmentAllowedMIME != defaultAttachmentAllowedMIME {
		t.Fatalf("attachment MIME default = %q", cfg.AttachmentAllowedMIME)
	}
}

func TestLoadConfigAttachmentEnvOverrides(t *testing.T) {
	t.Setenv("WAYSTATION_CONNECTOR_ATTACHMENT_MAX_BYTES", "1048576")
	t.Setenv("WAYSTATION_CONNECTOR_ATTACHMENT_IMAGE_MAX_BYTES", "65536")
	t.Setenv("WAYSTATION_CONNECTOR_ATTACHMENT_ALLOWED_MIME", "image/png, TEXT/PLAIN ,image/png")
	cfg, err := LoadConfig([]string{"--server", "http://127.0.0.1", "--workspace-root", t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AttachmentMaxBytes != 1<<20 || cfg.AttachmentImageMaxBytes != 64<<10 {
		t.Fatalf("attachment env = max %d image %d", cfg.AttachmentMaxBytes, cfg.AttachmentImageMaxBytes)
	}
	if cfg.AttachmentAllowedMIME != "image/png,text/plain" {
		t.Fatalf("attachment MIME env = %q", cfg.AttachmentAllowedMIME)
	}
}

func TestLoadConfigCapsImageLimitAtTotalLimit(t *testing.T) {
	t.Setenv("WAYSTATION_CONNECTOR_ATTACHMENT_MAX_BYTES", "1024")
	t.Setenv("WAYSTATION_CONNECTOR_ATTACHMENT_IMAGE_MAX_BYTES", "4096")
	cfg, err := LoadConfig([]string{"--server", "http://127.0.0.1", "--workspace-root", t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AttachmentImageMaxBytes != 1024 {
		t.Fatalf("image limit = %d, want 1024", cfg.AttachmentImageMaxBytes)
	}
}
