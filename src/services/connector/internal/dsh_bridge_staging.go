package internal

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

const (
	// One Bridge turn is admitted with a small, fixed attachment batch. DSH
	// itself enforces per-message image limits; these bounds keep a bad
	// descriptor from turning into unbounded local work before the plugin can
	// reject it.
	maxDSHBridgeAttachments    = 8
	maxDSHBridgeAttachmentByte = 32 << 20
	dshBridgeAttachmentTimeout = 2 * time.Minute
)

var defaultDSHBridgeImageMIMEs = []string{"image/png", "image/jpeg", "image/gif", "image/webp"}

// dshBridgeAttachment is the only attachment shape ever put on the Bridge
// wire. It contains an opaque upload id and metadata, never a local path.
type dshBridgeAttachment struct {
	UploadID  string `json:"uploadId"`
	FileID    string `json:"fileId"`
	Name      string `json:"name"`
	MediaType string `json:"mediaType"`
	Size      int64  `json:"size"`
	SHA256    string `json:"sha256"`
}

// stageDSHBridgeAttachments downloads Waystation descriptors into the DSH
// plugin's private staging directory. The plugin re-validates the bytes with
// O_NOFOLLOW and own size/hash checks; the connector never sends file paths.
//
// The directory is shared with Agents Anywhere's plugin, which uses the same
// random upload-id layout. Cleanup therefore removes only the files this call
// created; it must never sweep the directory or delete an older id.
func stageDSHBridgeAttachments(
	ctx context.Context,
	materializer *attachmentMaterializer,
	stagingDir, commandID string,
	descriptors []attachmentDescriptor,
	allowedMIMEs []string,
) ([]dshBridgeAttachment, func(), error) {
	noop := func() {}
	if len(descriptors) == 0 {
		return nil, noop, nil
	}
	if materializer == nil {
		return nil, noop, attachmentCommandError("unsupported_capability", "attachment downloads are unavailable on this host")
	}
	if len(descriptors) > maxDSHBridgeAttachments {
		return nil, noop, attachmentCommandError("invalid_payload", "too many attachments for one DSH Bridge turn")
	}
	stagingDir = strings.TrimSpace(stagingDir)
	if stagingDir == "" || !filepath.IsAbs(stagingDir) {
		return nil, noop, attachmentCommandError("unsupported_capability", "the DSH Bridge attachment staging directory is not configured")
	}
	allowed := normalizeDSHBridgeMIMEList(allowedMIMEs)
	if len(allowed) == 0 {
		allowed = normalizeDSHBridgeMIMEList(defaultDSHBridgeImageMIMEs)
	}
	var total int64
	for _, descriptor := range descriptors {
		if err := materializer.validateDescriptor(descriptor); err != nil {
			return nil, noop, err
		}
		mediaType := normalizeAttachmentMIME(descriptor.MIME)
		if !strings.HasPrefix(mediaType, "image/") || !containsString(allowed, mediaType) {
			return nil, noop, attachmentCommandError("asset_type_not_allowed", "the DSH Bridge does not accept this attachment type")
		}
		if strings.TrimSpace(descriptor.ID) == "" || len(descriptor.ID) > 128 || hasControlByte(descriptor.ID) {
			return nil, noop, attachmentCommandError("invalid_payload", "attachment id is invalid")
		}
		name := dshBridgeAttachmentName(descriptor.Name)
		if name == "" {
			return nil, noop, attachmentCommandError("invalid_payload", "attachment name is invalid")
		}
		if descriptor.Size > materializer.imageMaxBytes {
			return nil, noop, attachmentCommandError("asset_too_large", "attachment exceeds the DSH image size limit")
		}
		total += descriptor.Size
		if total > maxDSHBridgeAttachmentByte {
			return nil, noop, attachmentCommandError("asset_too_large", "attachments exceed the per-turn DSH Bridge byte limit")
		}
	}

	materializeCtx, cancel := context.WithTimeout(ctx, dshBridgeAttachmentTimeout)
	defer cancel()
	materialized, tempCleanup, err := materializer.Materialize(materializeCtx, commandID+"-dsh-bridge", descriptors)
	if err != nil {
		return nil, noop, err
	}
	if len(materialized) != len(descriptors) {
		tempCleanup()
		return nil, noop, attachmentCommandError("asset_download_failed", "not every DSH attachment was materialized")
	}

	rootPath, root, err := openDSHBridgeStagingDir(stagingDir)
	if err != nil {
		tempCleanup()
		return nil, noop, err
	}
	staged := make([]dshBridgeAttachment, 0, len(materialized))
	paths := make([]string, 0, len(materialized))
	cleanup := func() {
		for _, name := range paths {
			_ = os.Remove(filepath.Join(rootPath, name))
		}
		_ = root.Close()
		tempCleanup()
	}
	fail := func(cause error) ([]dshBridgeAttachment, func(), error) {
		cleanup()
		return nil, noop, cause
	}

	for index, file := range materialized {
		descriptor := descriptors[index]
		mediaType := normalizeAttachmentMIME(descriptor.MIME)
		uploadID, err := newDSHBridgeUploadID()
		if err != nil {
			return fail(attachmentCommandError("asset_staging_failed", "could not allocate an attachment id"))
		}
		if err := stageDSHBridgeAttachmentFile(root, uploadID, file.Path, descriptor, mediaType); err != nil {
			return fail(err)
		}
		paths = append(paths, uploadID)
		staged = append(staged, dshBridgeAttachment{
			UploadID: uploadID, FileID: dshBridgeFileID(descriptor.ID),
			Name: dshBridgeAttachmentName(descriptor.Name), MediaType: mediaType,
			Size: descriptor.Size, SHA256: strings.ToLower(strings.TrimSpace(descriptor.SHA256)),
		})
	}
	return staged, cleanup, nil
}

func openDSHBridgeStagingDir(stagingDir string) (string, *os.Root, error) {
	if err := os.MkdirAll(stagingDir, 0o700); err != nil {
		return "", nil, attachmentCommandError("asset_staging_failed", "could not create the DSH Bridge attachment staging directory")
	}
	info, err := os.Lstat(stagingDir)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", nil, attachmentCommandError("asset_staging_failed", "the DSH Bridge attachment staging path is not a directory")
	}
	if info.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(stagingDir, 0o700); err != nil {
			return "", nil, attachmentCommandError("asset_staging_failed", "the DSH Bridge attachment staging directory is not private")
		}
	}
	resolved, err := filepath.EvalSymlinks(stagingDir)
	if err != nil {
		return "", nil, attachmentCommandError("asset_staging_failed", "the DSH Bridge attachment staging directory could not be resolved")
	}
	root, err := os.OpenRoot(resolved)
	if err != nil {
		return "", nil, attachmentCommandError("asset_staging_failed", "the DSH Bridge attachment staging directory could not be opened")
	}
	return resolved, root, nil
}

func stageDSHBridgeAttachmentFile(root *os.Root, uploadID, source string, descriptor attachmentDescriptor, mediaType string) error {
	input, err := os.Open(source)
	if err != nil {
		return attachmentCommandError("asset_staging_failed", "could not read the materialized attachment")
	}
	defer input.Close()
	header := make([]byte, 512)
	read, readErr := io.ReadFull(input, header)
	if readErr != nil && !errors.Is(readErr, io.ErrUnexpectedEOF) && !errors.Is(readErr, io.EOF) {
		return attachmentCommandError("asset_staging_failed", "could not inspect the materialized attachment")
	}
	header = header[:read]
	if detected := sniffDSHBridgeImageMIME(header); detected == "" || detected != mediaType {
		return attachmentCommandError("asset_type_mismatch", "attachment bytes do not match the declared image type")
	}
	if _, err := input.Seek(0, io.SeekStart); err != nil {
		return attachmentCommandError("asset_staging_failed", "could not rewind the materialized attachment")
	}

	output, err := root.OpenFile(uploadID, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return attachmentCommandError("asset_staging_failed", "could not create a staged attachment")
	}
	digest := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(output, digest), io.LimitReader(input, descriptor.Size+1))
	syncErr := output.Sync()
	closeErr := output.Close()
	if copyErr != nil || syncErr != nil || closeErr != nil {
		_ = root.Remove(uploadID)
		return attachmentCommandError("asset_staging_failed", "could not write the staged attachment")
	}
	if written != descriptor.Size {
		_ = root.Remove(uploadID)
		return attachmentCommandError("asset_size_mismatch", "attachment size does not match the descriptor")
	}
	if !strings.EqualFold(hex.EncodeToString(digest.Sum(nil)), strings.TrimSpace(descriptor.SHA256)) {
		_ = root.Remove(uploadID)
		return attachmentCommandError("asset_hash_mismatch", "attachment sha256 does not match the descriptor")
	}
	return nil
}

func newDSHBridgeUploadID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

// dshBridgeFileID gives the plugin a stable opaque id. The plugin's schema
// requires the file_ prefix; Waystation asset ids are UUIDs, so the mapping is
// deterministic and retains traceability without leaking asset URLs.
func dshBridgeFileID(assetID string) string {
	id := strings.TrimSpace(assetID)
	if len(id) >= 5 && strings.HasPrefix(id, "file_") && isDSHBridgeFileIDChars(id) {
		return id
	}
	if id != "" && len(id) <= 120 && isDSHBridgeFileIDChars(id) {
		return "file_" + id
	}
	sum := sha256.Sum256([]byte(id))
	return "file_" + hex.EncodeToString(sum[:16])
}

func isDSHBridgeFileIDChars(value string) bool {
	for index := 0; index < len(value); index++ {
		character := value[index]
		if (character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') || character == '_' || character == '-' {
			continue
		}
		return false
	}
	return true
}

func dshBridgeAttachmentName(raw string) string {
	name := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	name = path.Base(name)
	var builder strings.Builder
	for _, character := range name {
		if character == 0 || character < 0x20 || character == 0x7f || character == '/' {
			builder.WriteByte('_')
			continue
		}
		builder.WriteRune(character)
	}
	name = strings.TrimSpace(builder.String())
	if name == "" || name == "." || name == ".." {
		return ""
	}
	if len(name) > 255 {
		name = name[:255]
	}
	return name
}

func normalizeDSHBridgeMIMEList(values []string) []string {
	seen := map[string]struct{}{}
	result := make([]string, 0, len(values))
	for _, value := range values {
		normalized := normalizeAttachmentMIME(value)
		if normalized == "" || !strings.HasPrefix(normalized, "image/") {
			continue
		}
		if _, ok := seen[normalized]; ok {
			continue
		}
		seen[normalized] = struct{}{}
		result = append(result, normalized)
	}
	return result
}

func sniffDSHBridgeImageMIME(header []byte) string {
	switch {
	case len(header) >= 8 && header[0] == 0x89 && header[1] == 'P' && header[2] == 'N' && header[3] == 'G' &&
		header[4] == 0x0d && header[5] == 0x0a && header[6] == 0x1a && header[7] == 0x0a:
		return "image/png"
	case len(header) >= 3 && header[0] == 0xff && header[1] == 0xd8 && header[2] == 0xff:
		return "image/jpeg"
	case len(header) >= 6 && (string(header[:6]) == "GIF87a" || string(header[:6]) == "GIF89a"):
		return "image/gif"
	case len(header) >= 12 && string(header[:4]) == "RIFF" && string(header[8:12]) == "WEBP":
		return "image/webp"
	default:
		return ""
	}
}

// commandErrorFromBridge converts a staging/transport error into the command
// result shape without reflecting secrets or local paths back to the client.
func commandErrorFromBridge(err error) error {
	if err == nil {
		return nil
	}
	var commandErr *commandError
	if errors.As(err, &commandErr) {
		return err
	}
	return &commandError{Code: "dsh_bridge_failed", Err: errors.New("the DSH Bridge request failed")}
}
