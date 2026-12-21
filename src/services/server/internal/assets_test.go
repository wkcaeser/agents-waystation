package internal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

type assetTestEnv struct {
	server     *Server
	httpServer *httptest.Server
	client     *http.Client
}

func newAssetTestServer(t *testing.T, store *Store) *assetTestEnv {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := Config{
		Env: "development", Secret: strings.Repeat("s", 32), PublicURL: "http://127.0.0.1",
		AccessTTL: time.Minute, RefreshTTL: time.Hour, CommandTTL: time.Minute,
		AssetDir: t.TempDir(), AssetImageMaxBytes: 1024, AssetMaxBytes: 2048,
		AssetURLTTL: time.Minute,
	}
	server := NewServer(cfg, store, nil, logger)
	if server.assets == nil {
		t.Fatal("asset service did not initialise")
	}
	t.Cleanup(func() { _ = server.Close() })
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)
	server.assets.publicURL = httpServer.URL
	server.cfg.PublicURL = httpServer.URL
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &assetTestEnv{
		server: server, httpServer: httpServer,
		client: &http.Client{Jar: jar, Timeout: 20 * time.Second},
	}
}

func newAssetTestClient(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Jar: jar, Timeout: 20 * time.Second}
}

type assetResponse struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	Mime         string  `json:"mime"`
	Size         int64   `json:"size"`
	SHA256       string  `json:"sha256"`
	URL          string  `json:"url"`
	ThumbnailURL *string `json:"thumbnailUrl"`
}

type apiErrorResponse struct {
	Error struct {
		Code      string `json:"code"`
		Message   string `json:"message"`
		Retryable bool   `json:"retryable"`
	} `json:"error"`
}

func decodeAssetResponse(t *testing.T, response *http.Response) assetResponse {
	t.Helper()
	defer response.Body.Close()
	var value assetResponse
	if err := json.NewDecoder(response.Body).Decode(&value); err != nil {
		t.Fatal(err)
	}
	return value
}

func decodeAPIError(t *testing.T, response *http.Response) apiErrorResponse {
	t.Helper()
	defer response.Body.Close()
	var value apiErrorResponse
	if err := json.NewDecoder(response.Body).Decode(&value); err != nil {
		t.Fatal(err)
	}
	return value
}

func postAssetUpload(t *testing.T, client *http.Client, baseURL, accessToken, filename, partContentType, sessionID string, content []byte) *http.Response {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, strings.ReplaceAll(filename, `"`, `\"`)))
	if partContentType != "" {
		header.Set("Content-Type", partContentType)
	}
	part, err := writer.CreatePart(header)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(content); err != nil {
		t.Fatal(err)
	}
	if sessionID != "" {
		if err := writer.WriteField("sessionId", sessionID); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest(http.MethodPost, baseURL+"/api/v1/assets", &body)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", writer.FormDataContentType())
	if accessToken != "" {
		request.Header.Set("Authorization", "Bearer "+accessToken)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("upload asset: %v", err)
	}
	return response
}

func postAssetUploadFieldOnly(t *testing.T, client *http.Client, baseURL, sessionID string) *http.Response {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("sessionId", sessionID); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest(http.MethodPost, baseURL+"/api/v1/assets", &body)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func doAssetRequest(t *testing.T, client *http.Client, method, target, accessToken string) *http.Response {
	t.Helper()
	request, err := http.NewRequest(method, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	if accessToken != "" {
		request.Header.Set("Authorization", "Bearer "+accessToken)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	return response
}

func testPNG(extra int) []byte {
	header := []byte("\x89PNG\r\n\x1a\n")
	return append(header, bytes.Repeat([]byte("p"), extra)...)
}

func TestAssetHTTPLifecycleOwnershipAndSignedContent(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	env := newAssetTestServer(t, store)
	ctx := context.Background()

	firstEmail := registerTestUser(t, env.client, env.httpServer.URL)
	var firstUserID string
	if err := pool.QueryRow(ctx, `SELECT id FROM users WHERE email=$1`, firstEmail).Scan(&firstUserID); err != nil {
		t.Fatal(err)
	}
	secondClient := newAssetTestClient(t)
	registerTestUser(t, secondClient, env.httpServer.URL)

	png := testPNG(64)
	upload := postAssetUpload(t, env.client, env.httpServer.URL, "", `..\..\screenshot.png`, "text/plain", "", png)
	if upload.StatusCode != http.StatusCreated {
		defer upload.Body.Close()
		body, _ := io.ReadAll(upload.Body)
		t.Fatalf("upload status = %d, body = %s", upload.StatusCode, body)
	}
	asset := decodeAssetResponse(t, upload)
	if asset.ID == "" || asset.Name != "screenshot.png" || asset.Mime != "image/png" {
		t.Fatalf("asset = %+v", asset)
	}
	if asset.Size != int64(len(png)) || asset.SHA256 != testContentHash(png) {
		t.Fatalf("asset size/hash = %d/%s", asset.Size, asset.SHA256)
	}
	if asset.ThumbnailURL != nil {
		t.Fatalf("thumbnailUrl = %v, want null", *asset.ThumbnailURL)
	}
	if !strings.HasPrefix(asset.URL, env.httpServer.URL+"/api/v1/assets/"+asset.ID+"/content?") {
		t.Fatalf("asset URL = %s", asset.URL)
	}
	var storedSession *string
	if err := pool.QueryRow(ctx, `SELECT session_id FROM attachments WHERE id=$1 AND user_id=$2`, asset.ID, firstUserID).Scan(&storedSession); err != nil {
		t.Fatal(err)
	}
	if storedSession != nil {
		t.Fatalf("session_id = %q, want null", *storedSession)
	}

	metadata := doAssetRequest(t, env.client, http.MethodGet, env.httpServer.URL+"/api/v1/assets/"+asset.ID, "")
	if metadata.StatusCode != http.StatusOK {
		metadata.Body.Close()
		t.Fatalf("owner metadata status = %d", metadata.StatusCode)
	}
	metadata.Body.Close()

	foreign := doAssetRequest(t, secondClient, http.MethodGet, env.httpServer.URL+"/api/v1/assets/"+asset.ID, "")
	if foreign.StatusCode != http.StatusNotFound {
		foreign.Body.Close()
		t.Fatalf("foreign metadata status = %d, want 404", foreign.StatusCode)
	}
	if code := decodeAPIError(t, foreign).Error.Code; code != "asset_not_found" {
		t.Fatalf("foreign metadata code = %q", code)
	}

	// Signed content must work without any bearer token or cookie.
	anonymous := &http.Client{Timeout: 20 * time.Second}
	content := doAssetRequest(t, anonymous, http.MethodGet, asset.URL, "")
	if content.StatusCode != http.StatusOK {
		defer content.Body.Close()
		body, _ := io.ReadAll(content.Body)
		t.Fatalf("content status = %d, body = %s", content.StatusCode, body)
	}
	contentBody, err := io.ReadAll(content.Body)
	content.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(contentBody, png) {
		t.Fatalf("content bytes differ (%d vs %d)", len(contentBody), len(png))
	}
	if got := content.Header.Get("Content-Type"); got != "image/png" {
		t.Fatalf("Content-Type = %q", got)
	}
	if got := content.Header.Get("Content-Length"); got != strconv.Itoa(len(png)) {
		t.Fatalf("Content-Length = %q", got)
	}
	if got := content.Header.Get("Content-Disposition"); !strings.HasPrefix(got, "inline") || !strings.Contains(got, "screenshot.png") {
		t.Fatalf("Content-Disposition = %q", got)
	}
	if got := content.Header.Get("Cache-Control"); !strings.HasPrefix(got, "private") {
		t.Fatalf("Cache-Control = %q", got)
	}
	if got := content.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q", got)
	}

	parsed, err := url.Parse(asset.URL)
	if err != nil {
		t.Fatal(err)
	}
	tampered := *parsed
	query := tampered.Query()
	query.Set("sig", strings.Repeat("0", 64))
	tampered.RawQuery = query.Encode()
	tamperedResponse := doAssetRequest(t, anonymous, http.MethodGet, tampered.String(), "")
	if tamperedResponse.StatusCode != http.StatusForbidden {
		tamperedResponse.Body.Close()
		t.Fatalf("tampered signature status = %d, want 403", tamperedResponse.StatusCode)
	}
	if code := decodeAPIError(t, tamperedResponse).Error.Code; code != "asset_signature_invalid" {
		t.Fatalf("tampered signature code = %q", code)
	}

	expiredAt := time.Now().Add(-time.Minute).Unix()
	expiredURL := fmt.Sprintf("%s/api/v1/assets/%s/content?expires=%d&sig=%s",
		env.httpServer.URL, asset.ID, expiredAt, env.server.assets.signer.Sign(asset.ID, expiredAt))
	expired := doAssetRequest(t, anonymous, http.MethodGet, expiredURL, "")
	if expired.StatusCode != http.StatusForbidden {
		expired.Body.Close()
		t.Fatalf("expired signature status = %d, want 403", expired.StatusCode)
	}
	if code := decodeAPIError(t, expired).Error.Code; code != "asset_signature_invalid" {
		t.Fatalf("expired signature code = %q", code)
	}

	foreignDelete := doAssetRequest(t, secondClient, http.MethodDelete, env.httpServer.URL+"/api/v1/assets/"+asset.ID, "")
	if foreignDelete.StatusCode != http.StatusNotFound {
		foreignDelete.Body.Close()
		t.Fatalf("foreign delete status = %d, want 404", foreignDelete.StatusCode)
	}
	foreignDelete.Body.Close()

	deleted := doAssetRequest(t, env.client, http.MethodDelete, env.httpServer.URL+"/api/v1/assets/"+asset.ID, "")
	if deleted.StatusCode != http.StatusOK {
		deleted.Body.Close()
		t.Fatalf("owner delete status = %d", deleted.StatusCode)
	}
	deleted.Body.Close()
	secondDelete := doAssetRequest(t, env.client, http.MethodDelete, env.httpServer.URL+"/api/v1/assets/"+asset.ID, "")
	if secondDelete.StatusCode != http.StatusNotFound {
		secondDelete.Body.Close()
		t.Fatalf("repeat delete status = %d, want 404", secondDelete.StatusCode)
	}
	secondDelete.Body.Close()

	afterDelete := doAssetRequest(t, env.client, http.MethodGet, env.httpServer.URL+"/api/v1/assets/"+asset.ID, "")
	if afterDelete.StatusCode != http.StatusNotFound {
		afterDelete.Body.Close()
		t.Fatalf("metadata after delete status = %d", afterDelete.StatusCode)
	}
	afterDelete.Body.Close()

	contentAfterDelete := doAssetRequest(t, anonymous, http.MethodGet, asset.URL, "")
	if contentAfterDelete.StatusCode != http.StatusNotFound {
		contentAfterDelete.Body.Close()
		t.Fatalf("content after delete status = %d, want 404", contentAfterDelete.StatusCode)
	}
	contentAfterDelete.Body.Close()

	key, err := AssetStorageKey(asset.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.server.assets.store.Open(ctx, key); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("object after delete error = %v, want not exist", err)
	}
}

func TestAssetUploadDeduplicatesStorageAndDeleteRefcounts(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	env := newAssetTestServer(t, store)
	ctx := context.Background()
	registerTestUser(t, env.client, env.httpServer.URL)
	secondClient := newAssetTestClient(t)
	registerTestUser(t, secondClient, env.httpServer.URL)

	png := testPNG(32)
	first := postAssetUpload(t, env.client, env.httpServer.URL, "", "one.png", "", "", png)
	if first.StatusCode != http.StatusCreated {
		first.Body.Close()
		t.Fatalf("first upload status = %d", first.StatusCode)
	}
	firstAsset := decodeAssetResponse(t, first)
	second := postAssetUpload(t, secondClient, env.httpServer.URL, "", "two.png", "", "", png)
	if second.StatusCode != http.StatusCreated {
		second.Body.Close()
		t.Fatalf("second upload status = %d", second.StatusCode)
	}
	secondAsset := decodeAssetResponse(t, second)
	if firstAsset.ID == secondAsset.ID {
		t.Fatal("deduplicated upload reused an asset id; ownership/delete semantics require distinct rows")
	}
	if firstAsset.SHA256 != secondAsset.SHA256 {
		t.Fatalf("hash mismatch: %s vs %s", firstAsset.SHA256, secondAsset.SHA256)
	}
	key, err := AssetStorageKey(firstAsset.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM attachments WHERE storage_key=$1`, key).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 2 {
		t.Fatalf("metadata rows = %d, want 2", rows)
	}

	firstDelete := doAssetRequest(t, env.client, http.MethodDelete, env.httpServer.URL+"/api/v1/assets/"+firstAsset.ID, "")
	firstDelete.Body.Close()
	if firstDelete.StatusCode != http.StatusOK {
		t.Fatalf("first delete status = %d", firstDelete.StatusCode)
	}
	if _, err := env.server.assets.store.Open(ctx, key); err != nil {
		t.Fatalf("object removed while another asset still references it: %v", err)
	}
	anonymous := &http.Client{Timeout: 20 * time.Second}
	stillThere := doAssetRequest(t, anonymous, http.MethodGet, secondAsset.URL, "")
	if stillThere.StatusCode != http.StatusOK {
		stillThere.Body.Close()
		t.Fatalf("other user's asset content status after shared-object delete = %d", stillThere.StatusCode)
	}
	stillThere.Body.Close()

	secondDelete := doAssetRequest(t, secondClient, http.MethodDelete, env.httpServer.URL+"/api/v1/assets/"+secondAsset.ID, "")
	secondDelete.Body.Close()
	if secondDelete.StatusCode != http.StatusOK {
		t.Fatalf("second delete status = %d", secondDelete.StatusCode)
	}
	if _, err := env.server.assets.store.Open(ctx, key); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("object after last delete error = %v, want not exist", err)
	}
}

func TestAssetUploadRejectsOversizeDisallowedAndMalformed(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	env := newAssetTestServer(t, store)
	registerTestUser(t, env.client, env.httpServer.URL)

	oversize := postAssetUpload(t, env.client, env.httpServer.URL, "", "big.png", "", "", testPNG(2048))
	if oversize.StatusCode != http.StatusRequestEntityTooLarge {
		oversize.Body.Close()
		t.Fatalf("oversize status = %d, want 413", oversize.StatusCode)
	}
	if code := decodeAPIError(t, oversize).Error.Code; code != "asset_too_large" {
		t.Fatalf("oversize code = %q", code)
	}

	disallowed := postAssetUpload(t, env.client, env.httpServer.URL, "", "page.html", "text/plain", "", []byte("<!DOCTYPE html><html><body>hi</body></html>"))
	if disallowed.StatusCode != http.StatusUnsupportedMediaType {
		disallowed.Body.Close()
		t.Fatalf("disallowed status = %d, want 415", disallowed.StatusCode)
	}
	if code := decodeAPIError(t, disallowed).Error.Code; code != "asset_type_not_allowed" {
		t.Fatalf("disallowed code = %q", code)
	}

	missingFile := postAssetUploadFieldOnly(t, env.client, env.httpServer.URL, "")
	if missingFile.StatusCode != http.StatusBadRequest {
		missingFile.Body.Close()
		t.Fatalf("missing file status = %d, want 400", missingFile.StatusCode)
	}
	if code := decodeAPIError(t, missingFile).Error.Code; code != "invalid_upload" {
		t.Fatalf("missing file code = %q", code)
	}

	empty := postAssetUpload(t, env.client, env.httpServer.URL, "", "empty.png", "", "", nil)
	if empty.StatusCode != http.StatusBadRequest {
		empty.Body.Close()
		t.Fatalf("empty file status = %d, want 400", empty.StatusCode)
	}
	if code := decodeAPIError(t, empty).Error.Code; code != "invalid_upload" {
		t.Fatalf("empty file code = %q", code)
	}

	anonymous := &http.Client{Timeout: 20 * time.Second}
	unauthenticated := postAssetUpload(t, anonymous, env.httpServer.URL, "", "file.png", "", "", testPNG(8))
	if unauthenticated.StatusCode != http.StatusUnauthorized {
		unauthenticated.Body.Close()
		t.Fatalf("unauthenticated status = %d, want 401", unauthenticated.StatusCode)
	}
	unauthenticated.Body.Close()

	invalidSession := postAssetUpload(t, env.client, env.httpServer.URL, "", "file.png", "", newID(), testPNG(8))
	if invalidSession.StatusCode != http.StatusBadRequest {
		invalidSession.Body.Close()
		t.Fatalf("invalid session status = %d, want 400", invalidSession.StatusCode)
	}
	if code := decodeAPIError(t, invalidSession).Error.Code; code != "invalid_upload" {
		t.Fatalf("invalid session code = %q", code)
	}
}

func TestAssetUploadBindsOwnedSessionAndUsesBearerAuth(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	env := newAssetTestServer(t, store)
	ctx := context.Background()
	fixture := setupCommandFixture(t, store)
	token, err := env.server.auth.Issue(fixture.user.ID, fixture.user.Email, fixture.viewer.ID)
	if err != nil {
		t.Fatal(err)
	}
	bearerClient := &http.Client{Timeout: 20 * time.Second}
	response := postAssetUpload(t, bearerClient, env.httpServer.URL, token, "session.png", "", fixture.session, testPNG(16))
	if response.StatusCode != http.StatusCreated {
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("session upload status = %d, body = %s", response.StatusCode, body)
	}
	asset := decodeAssetResponse(t, response)
	var sessionID *string
	if err := pool.QueryRow(ctx, `SELECT session_id FROM attachments WHERE id=$1`, asset.ID).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	if sessionID == nil || *sessionID != fixture.session {
		t.Fatalf("session_id = %v, want %q", sessionID, fixture.session)
	}

	other := setupCommandFixture(t, store)
	foreignSession := postAssetUpload(t, bearerClient, env.httpServer.URL, token, "foreign.png", "", other.session, testPNG(16))
	if foreignSession.StatusCode != http.StatusBadRequest {
		foreignSession.Body.Close()
		t.Fatalf("foreign session status = %d, want 400", foreignSession.StatusCode)
	}
	if code := decodeAPIError(t, foreignSession).Error.Code; code != "invalid_upload" {
		t.Fatalf("foreign session code = %q", code)
	}
}
