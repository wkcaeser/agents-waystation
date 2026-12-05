package internal

import (
	"bytes"
	"context"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

type connectorAssetFixture struct {
	user       User
	host       Device
	token      string
	sessionID  string
	harnessID  string
	secondHost Device
	secondTok  string
}

func newConnectorAssetFixture(t *testing.T, store *Store) connectorAssetFixture {
	t.Helper()
	ctx := context.Background()
	user, err := store.CreateUser(ctx, "asset-"+strings.ReplaceAll(uuid.NewString(), "-", "")+"@example.com", "hash", "Asset Test")
	if err != nil {
		t.Fatal(err)
	}
	token, host, harnessID, sessionID := pairConnectorForAssetTest(t, store, user.ID)
	secondToken, secondHost, _, _ := pairConnectorForAssetTest(t, store, user.ID)
	_ = harnessID
	return connectorAssetFixture{
		user: user, host: host, token: token, sessionID: sessionID, harnessID: harnessID,
		secondHost: secondHost, secondTok: secondToken,
	}
}

func pairConnectorForAssetTest(t *testing.T, store *Store, userID string) (string, Device, string, string) {
	t.Helper()
	ctx := context.Background()
	code, err := store.CreatePairingCode(ctx, userID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	host, _, token, err := store.PairConnector(ctx, code, uuid.NewString(), "Host", "host", "linux", "test", "desktop")
	if err != nil {
		t.Fatal(err)
	}
	harnessID := uuid.NewString()
	harnessByKey, err := store.UpsertHarnesses(ctx, userID, host.ID, []*waystationv2.HarnessDescriptor{{
		HarnessId: harnessID, Kind: "codex", DisplayName: "Codex", Enabled: true, SyncPolicy: "on_open",
	}})
	if err != nil {
		t.Fatal(err)
	}
	sessionID := uuid.NewString()
	if err := store.UpsertSessions(ctx, userID, host.ID, harnessByKey, []*waystationv2.SessionSummary{{
		SessionId: sessionID, HarnessId: harnessID, NativeSessionId: uuid.NewString(), Title: "Image session",
		UpdatedAtUnixMs: time.Now().UnixMilli(), SourceState: "available",
	}}); err != nil {
		t.Fatal(err)
	}
	return token, host, harnessID, sessionID
}

func postConnectorAssetUpload(t *testing.T, client *http.Client, baseURL, token, sessionID, filename string, content []byte) *http.Response {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, strings.ReplaceAll(filename, `"`, `\"`)))
	header.Set("Content-Type", "application/octet-stream")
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
	request, err := http.NewRequest(http.MethodPost, baseURL+"/api/v1/connector/assets", &body)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("connector asset upload: %v", err)
	}
	return response
}

func TestConnectorAssetUploadBindsToSessionAndHost(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	fixture := newConnectorAssetFixture(t, store)
	env := newAssetTestServer(t, store)
	ctx := context.Background()

	png := testPNG(64)
	upload := postConnectorAssetUpload(t, env.client, env.httpServer.URL, fixture.token, fixture.sessionID, `..\..\screenshot.png`, png)
	if upload.StatusCode != http.StatusCreated {
		defer upload.Body.Close()
		t.Fatalf("upload status = %d", upload.StatusCode)
	}
	asset := decodeAssetResponse(t, upload)
	if asset.ID == "" || asset.Name != "screenshot.png" || asset.Mime != "image/png" || asset.Size != int64(len(png)) {
		t.Fatalf("asset = %+v", asset)
	}
	if !strings.HasPrefix(asset.URL, env.httpServer.URL+"/api/v1/assets/"+asset.ID+"/content?") {
		t.Fatalf("asset URL = %q", asset.URL)
	}
	var userID, sessionID string
	if err := pool.QueryRow(ctx, `SELECT user_id,COALESCE(session_id,'') FROM attachments WHERE id=$1`, asset.ID).Scan(&userID, &sessionID); err != nil {
		t.Fatal(err)
	}
	if userID != fixture.user.ID || sessionID != fixture.sessionID {
		t.Fatalf("attachment binding = %q/%q", userID, sessionID)
	}

	// A viewer access token is not a Connector token.
	viewerToken, err := env.server.auth.Issue(fixture.user.ID, fixture.user.Email, "viewer-device")
	if err != nil {
		t.Fatal(err)
	}
	rejected := postConnectorAssetUpload(t, env.client, env.httpServer.URL, viewerToken, fixture.sessionID, "shot.png", png)
	if rejected.StatusCode != http.StatusUnauthorized {
		rejected.Body.Close()
		t.Fatalf("viewer token status = %d, want 401", rejected.StatusCode)
	}
	if code := decodeAPIError(t, rejected).Error.Code; code != "unauthenticated" {
		t.Fatalf("viewer token code = %q", code)
	}

	// A Connector for the same user cannot write into another host's session.
	foreignHost := postConnectorAssetUpload(t, env.client, env.httpServer.URL, fixture.secondTok, fixture.sessionID, "shot.png", png)
	if foreignHost.StatusCode != http.StatusNotFound {
		foreignHost.Body.Close()
		t.Fatalf("foreign host status = %d, want 404", foreignHost.StatusCode)
	}
	if code := decodeAPIError(t, foreignHost).Error.Code; code != "session_not_found" {
		t.Fatalf("foreign host code = %q", code)
	}

	// sessionId is mandatory for Connector uploads.
	missingSession := postConnectorAssetUpload(t, env.client, env.httpServer.URL, fixture.token, "", "shot.png", png)
	if missingSession.StatusCode != http.StatusBadRequest {
		missingSession.Body.Close()
		t.Fatalf("missing session status = %d, want 400", missingSession.StatusCode)
	}
	missingSession.Body.Close()

	// Only images are accepted, and size limits are applied before storage.
	text := postConnectorAssetUpload(t, env.client, env.httpServer.URL, fixture.token, fixture.sessionID, "notes.txt", []byte("not an image"))
	if text.StatusCode != http.StatusUnsupportedMediaType {
		text.Body.Close()
		t.Fatalf("text upload status = %d, want 415", text.StatusCode)
	}
	if code := decodeAPIError(t, text).Error.Code; code != "asset_type_not_allowed" {
		t.Fatalf("text upload code = %q", code)
	}

	tooLarge := postConnectorAssetUpload(t, env.client, env.httpServer.URL, fixture.token, fixture.sessionID, "big.png", testPNG(2048))
	if tooLarge.StatusCode != http.StatusRequestEntityTooLarge {
		tooLarge.Body.Close()
		t.Fatalf("oversize upload status = %d, want 413", tooLarge.StatusCode)
	}
	tooLarge.Body.Close()

	var foreignAssets int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM attachments WHERE user_id=$1 AND name='shot.png'`, fixture.user.ID).Scan(&foreignAssets); err != nil {
		t.Fatal(err)
	}
	if foreignAssets != 0 {
		t.Fatalf("foreign-host upload created %d attachments", foreignAssets)
	}
}

func TestConnectorAssetUploadDoesNotStoreForeignSession(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	fixture := newConnectorAssetFixture(t, store)
	env := newAssetTestServer(t, store)
	ctx := context.Background()

	otherUser, err := store.CreateUser(ctx, "other-"+uuid.NewString()+"@example.com", "hash", "Other")
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, otherSession := pairConnectorForAssetTest(t, store, otherUser.ID)
	png := testPNG(16)
	response := postConnectorAssetUpload(t, env.client, env.httpServer.URL, fixture.token, otherSession, "shot.png", png)
	if response.StatusCode != http.StatusNotFound {
		response.Body.Close()
		t.Fatalf("cross-user session status = %d, want 404", response.StatusCode)
	}
	response.Body.Close()
}
