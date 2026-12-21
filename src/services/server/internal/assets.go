package internal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// maxAssetNameBytes bounds the display name stored in PostgreSQL and in
	// Content-Disposition. It is display metadata only, never a path.
	maxAssetNameBytes = 200
	// maxAssetMultipartOverhead allows multipart boundaries and the small
	// sessionId field on top of the selected file-size limit.
	maxAssetMultipartOverhead = 2 << 20
	// assetContentCacheSeconds caps browser caching well below the signed URL
	// lifetime so a deleted asset is not retained indefinitely.
	assetContentCacheSeconds = 300
)

// assetService bundles storage, URL signing, and upload policy. It is created
// once by NewServer; a creation failure explicitly degrades the asset routes
// to 503 instead of falling back to another directory.
type assetService struct {
	store         AssetStore
	signer        *AssetSigner
	publicURL     string
	imageMaxBytes int64
	maxBytes      int64
	urlTTL        time.Duration
	allowedMIME   map[string]struct{}
}

func newAssetService(cfg Config, logger *slog.Logger) (*assetService, error) {
	if strings.TrimSpace(cfg.S3Endpoint) != "" || strings.TrimSpace(cfg.S3Bucket) != "" ||
		strings.TrimSpace(cfg.S3AccessKey) != "" || strings.TrimSpace(cfg.S3SecretKey) != "" {
		return nil, errors.New("S3 asset storage is not implemented; unset WAYSTATION_S3_* and use WAYSTATION_ASSET_DIR")
	}
	if strings.TrimSpace(cfg.Secret) == "" {
		return nil, errors.New("WAYSTATION_SECRET is required to sign asset URLs")
	}
	if strings.TrimSpace(cfg.PublicURL) == "" {
		return nil, errors.New("WAYSTATION_PUBLIC_URL is required to build asset URLs")
	}
	imageMax := cfg.AssetImageMaxBytes
	if imageMax <= 0 {
		imageMax = defaultAssetImageMaxBytes
	}
	maxBytes := cfg.AssetMaxBytes
	if maxBytes <= 0 {
		maxBytes = defaultAssetMaxBytes
	}
	if imageMax > maxBytes {
		return nil, errors.New("image asset limit must not exceed the general asset limit")
	}
	ttl := cfg.AssetURLTTL
	if ttl <= 0 {
		ttl = defaultAssetURLTTL
	}
	allowed := cfg.AssetAllowedMIME
	if len(allowed) == 0 {
		allowed = splitList(defaultAssetAllowedMIME)
	}
	allowedSet := make(map[string]struct{}, len(allowed))
	for _, raw := range allowed {
		mediaType, _, err := mime.ParseMediaType(strings.TrimSpace(raw))
		if err != nil || !strings.Contains(mediaType, "/") {
			return nil, fmt.Errorf("invalid allowed asset MIME type %q", raw)
		}
		allowedSet[strings.ToLower(mediaType)] = struct{}{}
	}
	store, err := NewLocalAssetStore(cfg.AssetDir)
	if err != nil {
		return nil, err
	}
	if logger != nil {
		logger.Info("asset storage ready", "driver", "local", "dir", store.Root())
	}
	return &assetService{
		store: store, signer: NewAssetSigner(cfg.Secret), publicURL: strings.TrimRight(cfg.PublicURL, "/"),
		imageMaxBytes: imageMax, maxBytes: maxBytes, urlTTL: ttl, allowedMIME: allowedSet,
	}, nil
}

func (a *assetService) close() error {
	if a == nil {
		return nil
	}
	if closer, ok := a.store.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

func (a *assetService) allows(mediaType string) bool {
	_, ok := a.allowedMIME[strings.ToLower(mediaType)]
	return ok
}

func (a *assetService) limitFor(mediaType string) int64 {
	if strings.HasPrefix(strings.ToLower(mediaType), "image/") {
		return a.imageMaxBytes
	}
	return a.maxBytes
}

func (a *assetService) url(assetID string) string {
	return a.signer.URL(a.publicURL, assetID, a.urlTTL, time.Now().UTC())
}

type assetView struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	Mime         string  `json:"mime"`
	Size         int64   `json:"size"`
	SHA256       string  `json:"sha256"`
	URL          string  `json:"url"`
	ThumbnailURL *string `json:"thumbnailUrl"`
}

func (s *Server) assetView(attachment Attachment) assetView {
	return assetView{
		ID: attachment.ID, Name: attachment.Name, Mime: attachment.Mime, Size: attachment.Size,
		SHA256: attachment.SHA256, URL: s.assets.url(attachment.ID), ThumbnailURL: nil,
	}
}

func (s *Server) assetsUnavailable(w http.ResponseWriter) {
	writeError(w, http.StatusServiceUnavailable, "asset_storage_unavailable", "asset storage is unavailable", true, "")
}

var errAssetUploadSessionNotFound = errors.New("asset upload session does not belong to the uploader")

// assetUploadPolicy describes who is uploading and which additional checks
// apply. Viewer uploads are bound to the authenticated user; Connector uploads
// are additionally bound to the paired host and restricted to images.
type assetUploadPolicy struct {
	userID          string
	requireSession  bool
	imagesOnly      bool
	bodyLimit       int64
	validateSession func(context.Context, string) error
}

func (s *Server) handleAssetUpload(w http.ResponseWriter, r *http.Request, user User) {
	s.serveAssetUpload(w, r, assetUploadPolicy{
		userID: user.ID,
		validateSession: func(ctx context.Context, sessionID string) error {
			owner, _, err := s.store.SessionOwner(ctx, sessionID)
			if err != nil || owner != user.ID {
				return errAssetUploadSessionNotFound
			}
			return nil
		},
	})
}

// handleConnectorAssetUpload is the only write path a Connector token may use
// for assets. requireConnector has already proven the token; this handler
// additionally requires a session owned by the same user and hosted by the
// same Connector, so a token cannot attach bytes to another host's timeline.
func (s *Server) handleConnectorAssetUpload(w http.ResponseWriter, r *http.Request, connector Connector, device Device) {
	var bodyLimit int64
	if s.assets != nil {
		bodyLimit = s.assets.imageMaxBytes
	}
	s.serveAssetUpload(w, r, assetUploadPolicy{
		userID: connector.UserID, requireSession: true, imagesOnly: true,
		bodyLimit: bodyLimit,
		validateSession: func(ctx context.Context, sessionID string) error {
			owner, hostID, err := s.store.SessionOwner(ctx, sessionID)
			if err != nil || owner != connector.UserID || hostID != device.ID {
				return errAssetUploadSessionNotFound
			}
			return nil
		},
	})
}

func (s *Server) serveAssetUpload(w http.ResponseWriter, r *http.Request, policy assetUploadPolicy) {
	if s.assets == nil {
		s.assetsUnavailable(w)
		return
	}
	bodyLimit := s.assets.maxBytes
	if policy.bodyLimit > 0 && policy.bodyLimit < bodyLimit {
		bodyLimit = policy.bodyLimit
	}
	r.Body = http.MaxBytesReader(w, r.Body, bodyLimit+maxAssetMultipartOverhead)
	upload, aerr := s.readAssetUpload(r)
	if aerr != nil {
		writeError(w, aerr.status, aerr.code, aerr.message, aerr.retryable, "")
		return
	}
	defer upload.cleanup()
	if upload.sessionID != "" {
		upload.sessionID = s.canonicalSessionID(r.Context(), policy.userID, upload.sessionID)
	}
	if policy.requireSession && upload.sessionID == "" {
		writeError(w, http.StatusBadRequest, "invalid_upload", "sessionId is required", false, "")
		return
	}
	if policy.imagesOnly && !strings.HasPrefix(strings.ToLower(upload.mediaType), "image/") {
		aerr := typeNotAllowedUpload()
		writeError(w, aerr.status, aerr.code, aerr.message, aerr.retryable, "")
		return
	}
	if upload.sessionID != "" && policy.validateSession != nil {
		if err := policy.validateSession(r.Context(), upload.sessionID); err != nil {
			if policy.requireSession && errors.Is(err, errAssetUploadSessionNotFound) {
				writeError(w, http.StatusNotFound, "session_not_found", "session does not belong to this connector", false, "")
				return
			}
			writeError(w, http.StatusBadRequest, "invalid_upload", "sessionId does not belong to this account", false, "")
			return
		}
	}
	storageKey, err := AssetStorageKey(upload.sha256)
	if err != nil {
		s.requestLogger(r.Context()).Error("build asset storage key", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not store asset", false, "")
		return
	}
	if _, err := upload.file.Seek(0, io.SeekStart); err != nil {
		s.requestLogger(r.Context()).Error("rewind asset upload", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not store asset", false, "")
		return
	}
	if err := s.assets.store.Put(r.Context(), storageKey, upload.file, upload.size); err != nil {
		s.requestLogger(r.Context()).Error("store asset object", "storage_key", storageKey, "error", err)
		writeError(w, http.StatusServiceUnavailable, "asset_storage_unavailable", "asset storage is unavailable", true, "")
		return
	}
	attachment, err := s.store.CreateAttachment(r.Context(), Attachment{
		ID: newID(), UserID: policy.userID, SessionID: upload.sessionID, SHA256: upload.sha256,
		Name: upload.name, Mime: upload.mediaType, Size: upload.size, StorageKey: storageKey,
	})
	if err != nil {
		s.requestLogger(r.Context()).Error("create asset metadata", "storage_key", storageKey, "error", err)
		// Only remove the object if no other metadata row references it. The
		// write was content-addressed and may have deduplicated an existing
		// attachment.
		if refs, refErr := s.store.CountAttachmentsByStorageKey(r.Context(), storageKey); refErr == nil && refs == 0 {
			if deleteErr := s.assets.store.Delete(r.Context(), storageKey); deleteErr != nil {
				s.requestLogger(r.Context()).Warn("delete unreferenced asset object", "storage_key", storageKey, "error", deleteErr)
			}
		}
		writeError(w, http.StatusInternalServerError, "internal", "could not store asset", false, "")
		return
	}
	s.audit(r.Context(), policy.userID, auditActionAssetUpload, "asset", attachment.ID, map[string]any{
		"mime": attachment.Mime, "size": attachment.Size, "sessionId": upload.sessionID,
	}, r)
	s.requestLogger(r.Context()).Debug("asset uploaded", "asset_id", attachment.ID, "mime", attachment.Mime, "size", attachment.Size)
	writeJSON(w, http.StatusCreated, s.assetView(attachment))
}

func (s *Server) handleAssetMetadata(w http.ResponseWriter, r *http.Request, user User) {
	if s.assets == nil {
		s.assetsUnavailable(w)
		return
	}
	attachment, err := s.store.GetAttachment(r.Context(), user.ID, r.PathValue("id"))
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, "asset_not_found", "asset does not exist", false, "")
		return
	}
	if err != nil {
		s.requestLogger(r.Context()).Error("load asset metadata", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not load asset", true, "")
		return
	}
	writeJSON(w, http.StatusOK, s.assetView(attachment))
}

func (s *Server) handleAssetDelete(w http.ResponseWriter, r *http.Request, user User) {
	if s.assets == nil {
		s.assetsUnavailable(w)
		return
	}
	if inUse, err := s.store.QueueAssetInUse(r.Context(), r.PathValue("id")); err == nil && inUse {
		writeError(w, http.StatusConflict, "asset_in_use", "asset is still referenced by a queued prompt", false, "")
		return
	}
	attachment, remaining, err := s.store.DeleteAttachment(r.Context(), user.ID, r.PathValue("id"))
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, "asset_not_found", "asset does not exist", false, "")
		return
	}
	if err != nil {
		s.requestLogger(r.Context()).Error("delete asset metadata", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not delete asset", true, "")
		return
	}
	if remaining == 0 {
		if err := s.assets.store.Delete(r.Context(), attachment.StorageKey); err != nil {
			// Metadata is already gone. An orphaned object is safer than
			// resurrecting the row; operators can clean it with a lifecycle job.
			s.requestLogger(r.Context()).Warn("delete asset object", "storage_key", attachment.StorageKey, "error", err)
		}
	}
	s.audit(r.Context(), user.ID, auditActionAssetDelete, "asset", attachment.ID, map[string]any{
		"remainingRefs": remaining,
	}, r)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAssetContent(w http.ResponseWriter, r *http.Request) {
	if s.assets == nil {
		s.assetsUnavailable(w)
		return
	}
	assetID := r.PathValue("id")
	expires, err := strconv.ParseInt(r.URL.Query().Get("expires"), 10, 64)
	if err != nil || s.assets.signer.Verify(assetID, expires, r.URL.Query().Get("sig"), time.Now().UTC()) != nil {
		writeError(w, http.StatusForbidden, "asset_signature_invalid", "asset URL signature is invalid or expired", false, "")
		return
	}
	attachment, err := s.store.GetAttachmentByID(r.Context(), assetID)
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, "asset_not_found", "asset does not exist", false, "")
		return
	}
	if err != nil {
		s.requestLogger(r.Context()).Error("load asset for content", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not load asset", true, "")
		return
	}
	file, err := s.assets.store.Open(r.Context(), attachment.StorageKey)
	if err != nil {
		s.requestLogger(r.Context()).Error("open asset object", "storage_key", attachment.StorageKey, "error", err)
		writeError(w, http.StatusServiceUnavailable, "asset_storage_unavailable", "asset storage is unavailable", true, "")
		return
	}
	defer file.Close()
	if statter, ok := file.(interface{ Stat() (os.FileInfo, error) }); ok {
		info, err := statter.Stat()
		if err != nil || info.Size() != attachment.Size {
			s.requestLogger(r.Context()).Error("asset object size mismatch", "storage_key", attachment.StorageKey, "error", err)
			writeError(w, http.StatusServiceUnavailable, "asset_storage_unavailable", "asset storage is unavailable", true, "")
			return
		}
	}
	cacheSeconds := expires - time.Now().Unix()
	if cacheSeconds > assetContentCacheSeconds {
		cacheSeconds = assetContentCacheSeconds
	}
	if cacheSeconds < 1 {
		cacheSeconds = 1
	}
	w.Header().Set("Content-Type", attachment.Mime)
	w.Header().Set("Content-Disposition", assetContentDisposition(attachment))
	w.Header().Set("Cache-Control", fmt.Sprintf("private, max-age=%d", cacheSeconds))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.ServeContent(w, r, attachment.Name, attachment.CreatedAt, file)
}

func assetContentDisposition(attachment Attachment) string {
	disposition := "attachment"
	if strings.HasPrefix(strings.ToLower(attachment.Mime), "image/") {
		disposition = "inline"
	}
	if value := mime.FormatMediaType(disposition, map[string]string{"filename": assetDisplayName(attachment.Name)}); value != "" {
		return value
	}
	return disposition
}

type assetHTTPError struct {
	status    int
	code      string
	message   string
	retryable bool
}

func (e *assetHTTPError) Error() string { return e.message }

func badUpload(message string) *assetHTTPError {
	return &assetHTTPError{status: http.StatusBadRequest, code: "invalid_upload", message: message}
}

func tooLargeUpload() *assetHTTPError {
	return &assetHTTPError{status: http.StatusRequestEntityTooLarge, code: "asset_too_large", message: "asset exceeds the configured size limit"}
}

func typeNotAllowedUpload() *assetHTTPError {
	return &assetHTTPError{status: http.StatusUnsupportedMediaType, code: "asset_type_not_allowed", message: "asset type is not allowed"}
}

type parsedAssetUpload struct {
	name      string
	mediaType string
	size      int64
	sha256    string
	sessionID string
	file      *os.File
}

func (u *parsedAssetUpload) cleanup() {
	if u == nil || u.file == nil {
		return
	}
	name := u.file.Name()
	_ = u.file.Close()
	_ = os.Remove(name)
}

// readAssetUpload streams the multipart body once. The file part is buffered
// in a 0600 temporary file while SHA-256 is computed; nothing is written to
// the asset store until ownership of sessionId has been checked.
func (s *Server) readAssetUpload(r *http.Request) (*parsedAssetUpload, *assetHTTPError) {
	reader, err := r.MultipartReader()
	if err != nil {
		return nil, badUpload("multipart/form-data body is required")
	}
	upload := &parsedAssetUpload{}
	success := false
	defer func() {
		if !success {
			upload.cleanup()
		}
	}()
	gotFile := false
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if isMaxBytesError(err) {
				return nil, tooLargeUpload()
			}
			return nil, badUpload("could not read multipart body")
		}
		switch part.FormName() {
		case "file":
			if gotFile {
				return nil, badUpload("only one file field is allowed")
			}
			gotFile = true
			upload.name = assetDisplayName(part.FileName())
			if aerr := upload.readFilePart(part, s.assets); aerr != nil {
				return nil, aerr
			}
		case "sessionId":
			value, aerr := readSmallFormValue(part, 256)
			if aerr != nil {
				return nil, aerr
			}
			upload.sessionID = value
		default:
			// Unknown fields are ignored; NextPart discards any unread bytes.
		}
	}
	if !gotFile {
		return nil, badUpload("file field is required")
	}
	success = true
	return upload, nil
}

func (u *parsedAssetUpload) readFilePart(part *multipart.Part, assets *assetService) *assetHTTPError {
	head := make([]byte, 512)
	n, err := io.ReadFull(part, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		if isMaxBytesError(err) {
			return tooLargeUpload()
		}
		return badUpload("could not read uploaded file")
	}
	if n == 0 {
		return badUpload("uploaded file is empty")
	}
	detected := http.DetectContentType(head[:n])
	mediaType, _, parseErr := mime.ParseMediaType(detected)
	if parseErr != nil {
		mediaType = strings.TrimSpace(strings.SplitN(detected, ";", 2)[0])
	}
	mediaType = strings.ToLower(mediaType)
	if !assets.allows(mediaType) {
		return typeNotAllowedUpload()
	}
	limit := assets.limitFor(mediaType)
	file, err := os.CreateTemp("", "waystation-upload-*")
	if err != nil {
		return &assetHTTPError{status: http.StatusServiceUnavailable, code: "asset_storage_unavailable", message: "asset storage is unavailable", retryable: true}
	}
	// Remove immediately on failure paths; the caller owns cleanup on success.
	success := false
	defer func() {
		if !success {
			_ = file.Close()
			_ = os.Remove(file.Name())
		}
	}()
	hasher := sha256.New()
	if _, err := file.Write(head[:n]); err != nil {
		return &assetHTTPError{status: http.StatusInternalServerError, code: "internal", message: "could not store asset", retryable: true}
	}
	if _, err := hasher.Write(head[:n]); err != nil {
		return &assetHTTPError{status: http.StatusInternalServerError, code: "internal", message: "could not store asset", retryable: true}
	}
	copied, err := io.Copy(io.MultiWriter(file, hasher), io.LimitReader(part, limit-int64(n)+1))
	if err != nil {
		if isMaxBytesError(err) {
			return tooLargeUpload()
		}
		return badUpload("could not read uploaded file")
	}
	total := int64(n) + copied
	if total > limit {
		return tooLargeUpload()
	}
	sum := hasher.Sum(nil)
	u.mediaType = mediaType
	u.size = total
	u.sha256 = hex.EncodeToString(sum)
	u.file = file
	success = true
	return nil
}

func readSmallFormValue(part *multipart.Part, max int) (string, *assetHTTPError) {
	raw, err := io.ReadAll(io.LimitReader(part, int64(max)+1))
	if err != nil {
		if isMaxBytesError(err) {
			return "", tooLargeUpload()
		}
		return "", badUpload("could not read multipart field")
	}
	if len(raw) > max {
		return "", badUpload("multipart field is too long")
	}
	return strings.TrimSpace(string(raw)), nil
}

func isMaxBytesError(err error) bool {
	var maxBytesErr *http.MaxBytesError
	return errors.As(err, &maxBytesErr)
}

func assetDisplayName(raw string) string {
	name := strings.TrimSpace(raw)
	name = strings.ReplaceAll(name, "\\", "/")
	if idx := strings.LastIndex(name, "/"); idx >= 0 {
		name = name[idx+1:]
	}
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, name)
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." || !utf8.ValidString(name) {
		return "file"
	}
	for len(name) > maxAssetNameBytes {
		_, size := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-size]
	}
	if name == "" {
		return "file"
	}
	return name
}
