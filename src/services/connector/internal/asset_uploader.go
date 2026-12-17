package internal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	connectorAssetUploadTimeout = 60 * time.Second
	connectorAssetMaxNameBytes  = 200
	connectorAssetResponseBytes = 1 << 20
)

var defaultConnectorImageMIME = []string{"image/png", "image/jpeg", "image/gif", "image/webp"}

// uploadedAsset mirrors the server's asset view. URL is short-lived and is
// never logged. Width/Height are filled from the local file when the standard
// library can decode its header; they are optional metadata.
type uploadedAsset struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	MIME         string  `json:"mime"`
	Size         int64   `json:"size"`
	SHA256       string  `json:"sha256"`
	URL          string  `json:"url"`
	ThumbnailURL *string `json:"thumbnailUrl"`
	Width        int     `json:"-"`
	Height       int     `json:"-"`
}

func (a uploadedAsset) descriptor() attachmentDescriptor {
	return attachmentDescriptor{ID: a.ID, Name: a.Name, MIME: a.MIME, Size: a.Size, SHA256: a.SHA256, URL: a.URL}
}

type localImageUpload struct {
	Asset       uploadedAsset
	FileSize    int64
	FileMTimeNS int64
}

// assetUploader uploads images discovered in native session files to the
// Connector-authenticated asset endpoint. It is deliberately separate from the
// viewer upload path: it can only write images, and every upload is bound to a
// session hosted by this Connector.
type assetUploader struct {
	client   *http.Client
	baseURL  string
	token    string
	maxBytes int64
	allowed  map[string]struct{}

	mu    sync.Mutex
	cache map[string]uploadedAsset
}

func newAssetUploader(cfg Config, state State) *assetUploader {
	maxBytes := cfg.AttachmentImageMaxBytes
	if maxBytes <= 0 {
		maxBytes = defaultAttachmentImageMaxBytes
	}
	allowed := make(map[string]struct{}, 8)
	for _, raw := range strings.Split(cfg.AttachmentAllowedMIME, ",") {
		mediaType := normalizeAttachmentMIME(raw)
		if strings.HasPrefix(mediaType, "image/") {
			allowed[mediaType] = struct{}{}
		}
	}
	if len(allowed) == 0 {
		for _, mediaType := range defaultConnectorImageMIME {
			allowed[mediaType] = struct{}{}
		}
	}
	// The runtime dials cfg.ServerURL; uploads must go to the same server even
	// when the persisted pairing state names an older endpoint.
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/")
	if baseURL == "" {
		baseURL = strings.TrimRight(strings.TrimSpace(state.ServerURL), "/")
	}
	token := strings.TrimSpace(state.Token)
	if token == "" {
		token = strings.TrimSpace(cfg.Token)
	}
	return &assetUploader{
		client:   &http.Client{Timeout: connectorAssetUploadTimeout},
		baseURL:  baseURL,
		token:    token,
		maxBytes: maxBytes,
		allowed:  allowed,
		cache:    map[string]uploadedAsset{},
	}
}

func (u *assetUploader) enabled() bool {
	return u != nil && u.baseURL != "" && u.token != ""
}

func (u *assetUploader) allows(mediaType string) bool {
	_, ok := u.allowed[strings.ToLower(mediaType)]
	return ok
}

func (u *assetUploader) uploadPath(ctx context.Context, sessionID, rawPath string) (localImageUpload, error) {
	if !u.enabled() {
		return localImageUpload{}, errors.New("connector asset upload is not configured")
	}
	data, mediaType, name, fileSize, mtimeNS, err := readLocalImage(rawPath, u.maxBytes, u)
	if err != nil {
		return localImageUpload{}, err
	}
	sum := sha256.Sum256(data)
	// Bind the cache to the session: attachment rows carry session_id, so the
	// same bytes referenced from two sessions must produce two assets.
	cacheKey := strings.TrimSpace(sessionID) + "\x00" + hex.EncodeToString(sum[:])
	u.mu.Lock()
	cached, ok := u.cache[cacheKey]
	u.mu.Unlock()
	if !ok {
		cached, err = u.uploadBytes(ctx, sessionID, name, mediaType, data)
		if err != nil {
			return localImageUpload{}, err
		}
		if width, height, ok := imageDimensions(data); ok {
			cached.Width, cached.Height = width, height
		}
		u.mu.Lock()
		u.cache[cacheKey] = cached
		u.mu.Unlock()
	}
	return localImageUpload{Asset: cached, FileSize: fileSize, FileMTimeNS: mtimeNS}, nil
}

func (u *assetUploader) uploadBytes(ctx context.Context, sessionID, name, mediaType string, data []byte) (uploadedAsset, error) {
	if strings.TrimSpace(sessionID) == "" {
		return uploadedAsset{}, errors.New("session id is required")
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", name)
	if err != nil {
		return uploadedAsset{}, errors.New("could not build asset upload")
	}
	if _, err := part.Write(data); err != nil {
		return uploadedAsset{}, errors.New("could not build asset upload")
	}
	if err := writer.WriteField("sessionId", sessionID); err != nil {
		return uploadedAsset{}, errors.New("could not build asset upload")
	}
	if err := writer.Close(); err != nil {
		return uploadedAsset{}, errors.New("could not build asset upload")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, u.baseURL+"/api/v1/connector/assets", &body)
	if err != nil {
		return uploadedAsset{}, errors.New("could not build asset upload request")
	}
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.Header.Set("Authorization", "Bearer "+u.token)
	response, err := u.client.Do(request)
	if err != nil {
		return uploadedAsset{}, errors.New("asset upload request failed")
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(response.Body, connectorAssetResponseBytes))
	if response.StatusCode != http.StatusCreated {
		var failure struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(raw, &failure)
		code := strings.TrimSpace(failure.Error.Code)
		if code == "" {
			code = fmt.Sprintf("http_%d", response.StatusCode)
		}
		return uploadedAsset{}, fmt.Errorf("asset upload rejected: %s", code)
	}
	var asset uploadedAsset
	if err := json.Unmarshal(raw, &asset); err != nil || strings.TrimSpace(asset.ID) == "" {
		return uploadedAsset{}, errors.New("asset upload returned an invalid response")
	}
	if asset.MIME == "" {
		asset.MIME = mediaType
	}
	if asset.Name == "" {
		asset.Name = name
	}
	if asset.Size <= 0 {
		asset.Size = int64(len(data))
	}
	if !validAssetContentURL(asset.URL) {
		// The durable payload only needs assetId; the server mints a fresh URL
		// when the timeline is read. Do not put an untrusted URL on the wire.
		asset.URL = ""
	}
	return asset, nil
}

// readLocalImage opens a regular file beneath its own directory using
// os.Root, so neither the leaf name nor a symlink can escape the directory the
// native harness pointed at. Content sniffing, not the filename, decides MIME.
func readLocalImage(rawPath string, maxBytes int64, uploader *assetUploader) ([]byte, string, string, int64, int64, error) {
	value := strings.TrimSpace(fileURLToPath(rawPath))
	if value == "" {
		return nil, "", "", 0, 0, errors.New("image path is empty")
	}
	absolute, err := filepath.Abs(value)
	if err != nil {
		return nil, "", "", 0, 0, errors.New("image path is invalid")
	}
	absolute = filepath.Clean(absolute)
	base := filepath.Base(absolute)
	dir := filepath.Dir(absolute)
	if base == "" || base == "." || base == ".." || base == string(filepath.Separator) {
		return nil, "", "", 0, 0, errors.New("image path is invalid")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, "", "", 0, 0, errors.New("image is not readable")
	}
	defer root.Close()
	file, err := root.Open(base)
	if err != nil {
		return nil, "", "", 0, 0, errors.New("image is not readable")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, "", "", 0, 0, errors.New("image is not a regular file")
	}
	if info.Size() <= 0 {
		return nil, "", "", 0, 0, errors.New("image is empty")
	}
	if maxBytes > 0 && info.Size() > maxBytes {
		return nil, "", "", 0, 0, errors.New("image exceeds the size limit")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil {
		return nil, "", "", 0, 0, errors.New("image could not be read")
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, "", "", 0, 0, errors.New("image exceeds the size limit")
	}
	mediaType := detectImageMediaType(data)
	if mediaType == "" || uploader == nil || !uploader.allows(mediaType) {
		return nil, "", "", 0, 0, errors.New("image type is not allowed")
	}
	return data, mediaType, localImageName(base, mediaType), info.Size(), info.ModTime().UnixNano(), nil
}

func detectImageMediaType(data []byte) string {
	if len(data) == 0 {
		return ""
	}
	detected := http.DetectContentType(data)
	if mediaType, _, err := mime.ParseMediaType(detected); err == nil {
		detected = mediaType
	} else {
		detected = strings.TrimSpace(strings.SplitN(detected, ";", 2)[0])
	}
	detected = strings.ToLower(detected)
	if strings.HasPrefix(detected, "image/") {
		return detected
	}
	// net/http's sniffer does not recognize WebP on every release; its RIFF
	// container is unambiguous and the client already renders image/webp.
	if len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return "image/webp"
	}
	return ""
}

func imageDimensions(data []byte) (int, int, bool) {
	config, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || config.Width <= 0 || config.Height <= 0 {
		return 0, 0, false
	}
	return config.Width, config.Height, true
}

// imageDimensionsFile probes an on-disk image header without reading the whole
// file. Materialized command attachments still exist when their provenance is
// recorded, so this is where user-uploaded images get the dimensions the stock
// chat renderer needs.
func imageDimensionsFile(path string) (int, int, bool) {
	file, err := os.Open(path)
	if err != nil {
		return 0, 0, false
	}
	defer file.Close()
	config, _, err := image.DecodeConfig(file)
	if err != nil || config.Width <= 0 || config.Height <= 0 {
		return 0, 0, false
	}
	return config.Width, config.Height, true
}

func localImageName(base, mediaType string) string {
	name := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, path.Base(strings.ReplaceAll(base, "\\", "/")))
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." {
		name = "image" + imageExtension(mediaType)
	}
	for len(name) > connectorAssetMaxNameBytes {
		name = name[:len(name)-1]
	}
	if name == "" {
		name = "image"
	}
	return name
}

func imageExtension(mediaType string) string {
	switch strings.ToLower(mediaType) {
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	default:
		return ""
	}
}

func validAssetContentURL(value string) bool {
	parsed, err := url.Parse(strings.TrimSpace(value))
	if err != nil || parsed.Host == "" || parsed.User != nil {
		return false
	}
	return parsed.Scheme == "http" || parsed.Scheme == "https"
}
