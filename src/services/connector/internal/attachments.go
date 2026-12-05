package internal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

const (
	defaultAttachmentMaxBytes      = 100 << 20
	defaultAttachmentImageMaxBytes = 20 << 20
	defaultAttachmentAllowedMIME   = "image/png,image/jpeg,image/gif,image/webp,application/pdf,text/plain,application/zip"
	defaultAttachmentTempDir       = "waystation-assets"
	maxCommandAttachments          = 20
	attachmentDownloadTimeout      = 60 * time.Second
	attachmentMaterializeTimeout   = 5 * time.Minute
)

// attachmentDescriptor is the server-resolved attachment metadata embedded in a
// session.create/session.send command at dispatch time. The URL is a short-lived
// HMAC-signed content URL and must never be logged.
type attachmentDescriptor struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	MIME   string `json:"mime"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	URL    string `json:"url"`
	// Width/Height are optional display metadata. The server does not include
	// them in command descriptors, so they are filled locally when the
	// Connector materializes or probes the image.
	Width  int `json:"width,omitempty"`
	Height int `json:"height,omitempty"`
}

type materializedAttachment struct {
	Descriptor attachmentDescriptor
	Path       string
	Image      bool
}

type attachmentMaterializer struct {
	client        *http.Client
	maxBytes      int64
	imageMaxBytes int64
	allowed       map[string]struct{}
	tempBase      string
}

func newAttachmentMaterializer(cfg Config) *attachmentMaterializer {
	maxBytes := cfg.AttachmentMaxBytes
	if maxBytes <= 0 {
		maxBytes = defaultAttachmentMaxBytes
	}
	imageMaxBytes := cfg.AttachmentImageMaxBytes
	if imageMaxBytes <= 0 {
		imageMaxBytes = defaultAttachmentImageMaxBytes
	}
	if imageMaxBytes > maxBytes {
		imageMaxBytes = maxBytes
	}
	allowed := make(map[string]struct{}, 8)
	for _, raw := range strings.Split(cfg.AttachmentAllowedMIME, ",") {
		if normalized := normalizeAttachmentMIME(raw); normalized != "" {
			allowed[normalized] = struct{}{}
		}
	}
	if len(allowed) == 0 {
		for _, raw := range strings.Split(defaultAttachmentAllowedMIME, ",") {
			allowed[normalizeAttachmentMIME(raw)] = struct{}{}
		}
	}
	return &attachmentMaterializer{
		client: &http.Client{
			Timeout: 2 * time.Minute,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("too many attachment redirects")
				}
				if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
					return errors.New("attachment redirect must use http or https")
				}
				return nil
			},
		},
		maxBytes: maxBytes, imageMaxBytes: imageMaxBytes, allowed: allowed,
		tempBase: filepath.Join(os.TempDir(), defaultAttachmentTempDir),
	}
}

// resolveCommandAttachments validates the two wire representations the server
// can send. attachments is authoritative; attachmentIds is the backwards
// compatible field. A connector must never silently drop an attachment id it
// cannot materialize.
func resolveCommandAttachments(ids []string, descriptors []attachmentDescriptor) ([]attachmentDescriptor, error) {
	cleanIDs := make([]string, 0, len(ids))
	seenIDs := make(map[string]struct{}, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			return nil, attachmentCommandError("invalid_payload", "attachmentIds must not contain empty ids")
		}
		if _, ok := seenIDs[id]; ok {
			continue
		}
		seenIDs[id] = struct{}{}
		cleanIDs = append(cleanIDs, id)
	}
	if len(descriptors) > maxCommandAttachments {
		return nil, attachmentCommandError("invalid_payload", "too many attachments")
	}
	if len(descriptors) == 0 {
		if len(cleanIDs) > 0 {
			return nil, attachmentCommandError("asset_not_found", "attachment content descriptors were not provided")
		}
		return nil, nil
	}
	descriptorIDs := make(map[string]struct{}, len(descriptors))
	for _, descriptor := range descriptors {
		id := strings.TrimSpace(descriptor.ID)
		if id == "" {
			return nil, attachmentCommandError("invalid_payload", "attachment descriptor has no id")
		}
		if _, ok := descriptorIDs[id]; ok {
			return nil, attachmentCommandError("invalid_payload", "attachment ids must be unique")
		}
		descriptorIDs[id] = struct{}{}
	}
	if len(cleanIDs) > 0 {
		if len(cleanIDs) != len(descriptors) {
			return nil, attachmentCommandError("invalid_payload", "attachmentIds and attachments do not match")
		}
		for _, id := range cleanIDs {
			if _, ok := descriptorIDs[id]; !ok {
				return nil, attachmentCommandError("asset_not_found", "an attachment content descriptor is missing")
			}
		}
		for id := range descriptorIDs {
			if _, ok := seenIDs[id]; !ok {
				return nil, attachmentCommandError("invalid_payload", "attachments and attachmentIds do not match")
			}
		}
	}
	return descriptors, nil
}

// Materialize downloads every attachment to a per-command temporary directory,
// verifies size and SHA-256, and returns a cleanup function. The caller must
// call cleanup on every exit path (success, failure, and timeout).
func (m *attachmentMaterializer) Materialize(ctx context.Context, commandID string, descriptors []attachmentDescriptor) ([]materializedAttachment, func(), error) {
	cleanup := func() {}
	if len(descriptors) == 0 {
		return nil, cleanup, nil
	}
	for _, descriptor := range descriptors {
		if err := m.validateDescriptor(descriptor); err != nil {
			return nil, cleanup, err
		}
	}
	root, err := m.prepareRoot(commandID)
	if err != nil {
		return nil, nil, attachmentCommandError("asset_download_failed", "could not prepare the attachment temporary directory")
	}
	cleanup = func() { _ = os.RemoveAll(root) }
	success := false
	defer func() {
		if !success {
			cleanup()
		}
	}()

	materializeCtx, cancel := context.WithTimeout(ctx, attachmentMaterializeTimeout)
	defer cancel()
	result := make([]materializedAttachment, 0, len(descriptors))
	for index, descriptor := range descriptors {
		attachmentPath, err := m.download(materializeCtx, root, index, descriptor)
		if err != nil {
			return nil, nil, err
		}
		result = append(result, materializedAttachment{
			Descriptor: descriptor, Path: attachmentPath,
			Image: strings.HasPrefix(normalizeAttachmentMIME(descriptor.MIME), "image/"),
		})
	}
	success = true
	return result, cleanup, nil
}

func (m *attachmentMaterializer) validateDescriptor(descriptor attachmentDescriptor) error {
	if strings.TrimSpace(descriptor.ID) == "" || strings.TrimSpace(descriptor.Name) == "" {
		return attachmentCommandError("invalid_payload", "attachment descriptor is missing id or name")
	}
	mediaType := normalizeAttachmentMIME(descriptor.MIME)
	if mediaType == "" {
		return attachmentCommandError("invalid_payload", "attachment descriptor is missing a MIME type")
	}
	if _, ok := m.allowed[mediaType]; !ok {
		return attachmentCommandError("asset_type_not_allowed", "attachment MIME type is not allowed by this connector")
	}
	if descriptor.Size < 0 {
		return attachmentCommandError("invalid_payload", "attachment size is invalid")
	}
	limit := m.maxBytes
	if strings.HasPrefix(mediaType, "image/") {
		limit = m.imageMaxBytes
	}
	if descriptor.Size > limit {
		return attachmentCommandError("asset_too_large", fmt.Sprintf("attachment exceeds the %d byte limit", limit))
	}
	digest := strings.ToLower(strings.TrimSpace(descriptor.SHA256))
	if len(digest) != sha256.Size*2 {
		return attachmentCommandError("invalid_payload", "attachment sha256 is invalid")
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return attachmentCommandError("invalid_payload", "attachment sha256 is invalid")
	}
	parsed, err := url.Parse(strings.TrimSpace(descriptor.URL))
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return attachmentCommandError("asset_download_failed", "attachment URL must be an absolute http or https URL")
	}
	if !strings.HasPrefix(mediaType, "image/") {
		return attachmentCommandError("unsupported_capability", "this harness only accepts image attachments")
	}
	return nil
}

func (m *attachmentMaterializer) download(ctx context.Context, root string, index int, descriptor attachmentDescriptor) (string, error) {
	requestCtx, cancel := context.WithTimeout(ctx, attachmentDownloadTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, descriptor.URL, nil)
	if err != nil {
		return "", attachmentCommandError("asset_download_failed", "could not build the attachment request")
	}
	request.Header.Set("Accept-Encoding", "identity")
	response, err := m.client.Do(request)
	if err != nil {
		return "", attachmentCommandError("asset_download_failed", "attachment download failed")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", attachmentCommandError("asset_download_failed", fmt.Sprintf("attachment download returned HTTP %d", response.StatusCode))
	}

	name := sanitizeAttachmentName(index, descriptor.Name)
	target := filepath.Join(root, name)
	if err := ensureWithinRoot(root, target); err != nil {
		return "", attachmentCommandError("asset_download_failed", "attachment filename escapes the temporary directory")
	}
	rootDir, err := os.OpenRoot(root)
	if err != nil {
		return "", attachmentCommandError("asset_download_failed", "could not open the attachment temporary directory")
	}
	defer rootDir.Close()
	file, err := rootDir.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", attachmentCommandError("asset_download_failed", "could not create the attachment temporary file")
	}
	digest := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(file, digest), io.LimitReader(response.Body, descriptor.Size+1))
	closeErr := file.Close()
	if copyErr != nil || closeErr != nil {
		_ = rootDir.Remove(name)
		return "", attachmentCommandError("asset_download_failed", "attachment download was interrupted")
	}
	if written != descriptor.Size {
		_ = rootDir.Remove(name)
		return "", attachmentCommandError("asset_size_mismatch", "attachment size does not match the descriptor")
	}
	actual := hex.EncodeToString(digest.Sum(nil))
	if !strings.EqualFold(actual, strings.TrimSpace(descriptor.SHA256)) {
		_ = rootDir.Remove(name)
		return "", attachmentCommandError("asset_hash_mismatch", "attachment sha256 does not match the descriptor")
	}
	return target, nil
}

func (m *attachmentMaterializer) prepareRoot(commandID string) (string, error) {
	base := m.tempBase
	if strings.TrimSpace(base) == "" {
		base = filepath.Join(os.TempDir(), defaultAttachmentTempDir)
	}
	if absolute, err := filepath.Abs(base); err == nil {
		base = absolute
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", err
	}
	resolvedBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		return "", err
	}
	root := filepath.Join(base, sanitizeCommandID(commandID))
	if err := ensureWithinRoot(base, root); err != nil {
		return "", err
	}
	if info, err := os.Lstat(root); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			if err := os.Remove(root); err != nil {
				return "", err
			}
		} else if err := os.RemoveAll(root); err != nil {
			return "", err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := os.Mkdir(root, 0o700); err != nil {
		return "", err
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		_ = os.RemoveAll(root)
		return "", err
	}
	if err := ensureWithinRoot(resolvedBase, resolvedRoot); err != nil {
		_ = os.RemoveAll(root)
		return "", err
	}
	return root, nil
}

func ensureWithinRoot(root, target string) error {
	relative, err := filepath.Rel(filepath.Clean(root), filepath.Clean(target))
	if err != nil {
		return err
	}
	if relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
		return errors.New("path escapes the attachment root")
	}
	return nil
}

func sanitizeCommandID(commandID string) string {
	raw := strings.TrimSpace(commandID)
	if raw == "" {
		return "command"
	}
	var builder strings.Builder
	for _, runeValue := range raw {
		if (runeValue >= 'a' && runeValue <= 'z') || (runeValue >= 'A' && runeValue <= 'Z') ||
			(runeValue >= '0' && runeValue <= '9') || runeValue == '.' || runeValue == '-' || runeValue == '_' {
			builder.WriteRune(runeValue)
		} else {
			builder.WriteByte('_')
		}
	}
	name := strings.Trim(builder.String(), ".-_")
	if name == "" || name == "." || name == ".." {
		name = "command"
	}
	if name != raw || len(name) > 64 {
		if len(name) > 48 {
			name = name[:48]
		}
		name += "-" + shortHash(raw)
	}
	return name
}

func sanitizeAttachmentName(index int, raw string) string {
	normalized := strings.ReplaceAll(raw, "\\", "/")
	base := path.Base(normalized)
	var builder strings.Builder
	for _, runeValue := range base {
		if (runeValue >= 'a' && runeValue <= 'z') || (runeValue >= 'A' && runeValue <= 'Z') ||
			(runeValue >= '0' && runeValue <= '9') || runeValue == '.' || runeValue == '-' || runeValue == '_' {
			builder.WriteRune(runeValue)
		} else {
			builder.WriteByte('_')
		}
	}
	name := strings.Trim(builder.String(), ". ")
	if name == "" || name == "." || name == ".." {
		name = "attachment"
	}
	extension := path.Ext(name)
	if len(extension) > 16 {
		extension = ""
	}
	stem := strings.TrimSuffix(name, extension)
	if stem == "" {
		stem = "attachment"
	}
	if len(stem) > 80 {
		stem = stem[:80]
	}
	return fmt.Sprintf("%02d-%s%s", index+1, stem, extension)
}

func normalizeAttachmentMIME(raw string) string {
	value := strings.TrimSpace(strings.ToLower(raw))
	if value == "" {
		return ""
	}
	if mediaType, _, err := mime.ParseMediaType(value); err == nil {
		value = strings.ToLower(mediaType)
	}
	return value
}

func normalizeAttachmentMIMEList(raw string) string {
	seen := map[string]struct{}{}
	values := make([]string, 0, 8)
	for _, part := range strings.Split(raw, ",") {
		value := normalizeAttachmentMIME(part)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		values = append(values, value)
	}
	return strings.Join(values, ",")
}

func shortHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:4])
}

func attachmentCommandError(code, message string) error {
	return &commandError{Code: code, Err: errors.New(message)}
}
