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
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
)

var pngHeader = []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 0x0d, 'I', 'H', 'D', 'R'}

func bridgeImageServer(t *testing.T, content []byte, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(content)
	}))
	t.Cleanup(server.Close)
	return server
}

func bridgeImageDescriptor(server *httptest.Server, content []byte, mediaType string) attachmentDescriptor {
	sum := sha256.Sum256(content)
	return attachmentDescriptor{
		ID: "9f8a6a2e-1111-4222-8333-444455556666", Name: "photo.png", MIME: mediaType,
		Size: int64(len(content)), SHA256: hex.EncodeToString(sum[:]), URL: server.URL + "/content",
	}
}

func newBridgeTestMaterializer(t *testing.T) *attachmentMaterializer {
	t.Helper()
	mat := newAttachmentMaterializer(Config{})
	mat.tempBase = t.TempDir()
	return mat
}

func TestStageDSHBridgeAttachmentsWritesPrivateOpaqueFileAndCleansUp(t *testing.T) {
	content := append([]byte{}, pngHeader...)
	content = append(content, bytes.Repeat([]byte{0x42}, 1024)...)
	server := bridgeImageServer(t, content, nil)
	descriptor := bridgeImageDescriptor(server, content, "image/png")
	staging := filepath.Join(t.TempDir(), "attachments", "staging")

	staged, cleanup, err := stageDSHBridgeAttachments(context.Background(), newBridgeTestMaterializer(t), staging, "cmd-1",
		[]attachmentDescriptor{descriptor}, []string{"image/png"})
	if err != nil {
		t.Fatal(err)
	}
	if len(staged) != 1 {
		t.Fatalf("staged = %d, want 1", len(staged))
	}
	attachment := staged[0]
	if !regexp.MustCompile(`^[a-f0-9]{32}$`).MatchString(attachment.UploadID) {
		t.Fatalf("uploadId = %q, want 32 lowercase hex", attachment.UploadID)
	}
	if attachment.FileID != "file_"+descriptor.ID {
		t.Fatalf("fileId = %q", attachment.FileID)
	}
	if attachment.MediaType != "image/png" || attachment.Size != int64(len(content)) || attachment.SHA256 != descriptor.SHA256 {
		t.Fatalf("attachment metadata = %+v", attachment)
	}
	path := filepath.Join(staging, attachment.UploadID)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("staged mode = %o, want 600", info.Mode().Perm())
	}
	stored, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stored, content) {
		t.Fatal("staged bytes differ from the downloaded attachment")
	}
	stagingInfo, err := os.Stat(staging)
	if err != nil {
		t.Fatal(err)
	}
	if stagingInfo.Mode().Perm() != 0o700 {
		t.Fatalf("staging mode = %o, want 700", stagingInfo.Mode().Perm())
	}

	cleanup()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("staged file still present after cleanup: %v", err)
	}
}

func TestStageDSHBridgeAttachmentsRejectsContentThatDoesNotMatchMIME(t *testing.T) {
	gif := []byte("GIF89a-data-that-is-not-png")
	server := bridgeImageServer(t, gif, nil)
	descriptor := bridgeImageDescriptor(server, gif, "image/png")
	staging := filepath.Join(t.TempDir(), "staging")

	_, cleanup, err := stageDSHBridgeAttachments(context.Background(), newBridgeTestMaterializer(t), staging, "cmd-mismatch",
		[]attachmentDescriptor{descriptor}, []string{"image/png"})
	cleanup()
	if err == nil || commandFailureCode(err) != "asset_type_mismatch" {
		t.Fatalf("error = %v, want asset_type_mismatch", err)
	}
	entries, readErr := os.ReadDir(staging)
	if readErr == nil && len(entries) != 0 {
		t.Fatalf("staging leaves files on rejected content: %v", entries)
	}
}

func TestStageDSHBridgeAttachmentsChecksCapabilityMIMEBeforeDownload(t *testing.T) {
	var hits atomic.Int32
	server := bridgeImageServer(t, pngHeader, &hits)
	descriptor := bridgeImageDescriptor(server, pngHeader, "image/png")
	staging := filepath.Join(t.TempDir(), "staging")

	_, cleanup, err := stageDSHBridgeAttachments(context.Background(), newBridgeTestMaterializer(t), staging, "cmd-mime",
		[]attachmentDescriptor{descriptor}, []string{"image/jpeg"})
	cleanup()
	if err == nil || commandFailureCode(err) != "asset_type_not_allowed" {
		t.Fatalf("error = %v, want asset_type_not_allowed", err)
	}
	if hits.Load() != 0 {
		t.Fatal("attachment was downloaded before the MIME capability check")
	}
}

func TestStageDSHBridgeAttachmentsRejectsSymlinkStagingDirectory(t *testing.T) {
	content := append([]byte{}, pngHeader...)
	server := bridgeImageServer(t, content, nil)
	descriptor := bridgeImageDescriptor(server, content, "image/png")
	target := t.TempDir()
	staging := filepath.Join(t.TempDir(), "staging")
	if err := os.Symlink(target, staging); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	_, cleanup, err := stageDSHBridgeAttachments(context.Background(), newBridgeTestMaterializer(t), staging, "cmd-link",
		[]attachmentDescriptor{descriptor}, []string{"image/png"})
	cleanup()
	if err == nil {
		t.Fatal("symlink staging directory was accepted")
	}
	entries, _ := os.ReadDir(target)
	if len(entries) != 0 {
		t.Fatalf("symlink target received staged files: %v", entries)
	}
}

func TestDSHBridgeFileIDIsPluginSafe(t *testing.T) {
	cases := map[string]string{
		"9f8a6a2e-1111-4222-8333-444455556666": "file_9f8a6a2e-1111-4222-8333-444455556666",
		"file_already":                         "file_already",
		"id with spaces/..":                    "file_" + hex.EncodeToString(func() []byte { sum := sha256.Sum256([]byte("id with spaces/..")); return sum[:16] }()),
	}
	for input, want := range cases {
		got := dshBridgeFileID(input)
		if got != want {
			t.Fatalf("dshBridgeFileID(%q) = %q, want %q", input, got, want)
		}
		if !regexp.MustCompile(`^file_[\w-]{1,128}$`).MatchString(got) {
			t.Fatalf("file id %q violates the plugin schema", got)
		}
	}
}

func TestDSHBridgeAttachmentNameStripsPathsAndControls(t *testing.T) {
	cases := map[string]string{
		"../photo.png":           "photo.png",
		`C:\Users\me\a.webp`:     "a.webp",
		"a\x00b\nc.png":          "a_b_c.png",
		"":                       "",
		strings.Repeat("x", 300): strings.Repeat("x", 255),
	}
	for input, want := range cases {
		if got := dshBridgeAttachmentName(input); got != want {
			t.Fatalf("dshBridgeAttachmentName(%q) = %q, want %q", input, got, want)
		}
	}
}
