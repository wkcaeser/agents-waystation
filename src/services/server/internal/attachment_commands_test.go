package internal

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func newAssetCommandTestServer(t *testing.T, store *Store) *Server {
	t.Helper()
	server := NewServer(Config{
		Secret: strings.Repeat("s", 32), PublicURL: "http://127.0.0.1:8080", CommandTTL: time.Minute,
		AssetDir: t.TempDir(),
	}, store, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if server.assets == nil {
		t.Fatal("asset service did not initialise")
	}
	t.Cleanup(func() { _ = server.Close() })
	return server
}

func createFixtureAttachment(t *testing.T, ctx context.Context, store *Store, server *Server, userID string) Attachment {
	t.Helper()
	data := []byte("fixture attachment bytes")
	hash := testContentHash(data)
	key, err := AssetStorageKey(hash)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.assets.store.Put(ctx, key, bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatal(err)
	}
	attachment, err := store.CreateAttachment(ctx, Attachment{
		ID: newID(), UserID: userID, SHA256: hash, Name: "photo.png", Mime: "image/png",
		Size: int64(len(data)), StorageKey: key,
	})
	if err != nil {
		t.Fatal(err)
	}
	return attachment
}

func sendAttachmentCommand(commandID, sessionID string, attachmentIDs []string) *waystationv2.CommandFrame {
	return &waystationv2.CommandFrame{
		CommandId: commandID, SessionId: sessionID,
		Command: &waystationv2.CommandFrame_SendMessage{SendMessage: &waystationv2.SendMessage{
			Text: "look at this", AttachmentIds: attachmentIDs,
		}},
	}
}

type resolvedConnectorPayload struct {
	Text          string   `json:"text"`
	AttachmentIDs []string `json:"attachmentIds"`
	Attachments   []struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Mime   string `json:"mime"`
		Size   int64  `json:"size"`
		SHA256 string `json:"sha256"`
		URL    string `json:"url"`
	} `json:"attachments"`
}

func TestCommandDispatchEnrichesAttachmentPayload(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	fixture := setupCommandFixture(t, store)
	server := newAssetCommandTestServer(t, store)
	ctx := context.Background()
	attachment := createFixtureAttachment(t, ctx, store, server, fixture.user.ID)

	viewer := newClientConnV2(nil, fixture.user.ID, fixture.viewer.ID)
	server.hubV2.AddClient(viewer)
	host := newConnectorConnV2(nil, fixture.host.ID, fixture.user.ID, fixture.host.ID)
	server.hubV2.AddConnector(host)

	frame := sendAttachmentCommand("cmd-with-asset", fixture.session, []string{attachment.ID, attachment.ID})
	server.handleClientCommand(ctx, viewer, frame, "req-with-asset")
	result := nextServerFrame(t, viewer).GetCommandResult()
	if result.GetState() != commandDispatched {
		t.Fatalf("command result = %+v", result)
	}

	route := nextConnectorFrame(t, host).GetCommand()
	if route.GetCommandId() != "cmd-with-asset" || route.GetKind() != "session.send" {
		t.Fatalf("connector command = %+v", route)
	}
	var payload resolvedConnectorPayload
	if err := json.Unmarshal([]byte(route.GetPayloadJson()), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Text != "look at this" {
		t.Fatalf("text = %q", payload.Text)
	}
	if len(payload.AttachmentIDs) != 1 || payload.AttachmentIDs[0] != attachment.ID {
		t.Fatalf("attachmentIds = %v", payload.AttachmentIDs)
	}
	if len(payload.Attachments) != 1 {
		t.Fatalf("attachments = %+v", payload.Attachments)
	}
	resolved := payload.Attachments[0]
	if resolved.ID != attachment.ID || resolved.Name != "photo.png" || resolved.Mime != "image/png" ||
		resolved.Size != attachment.Size || resolved.SHA256 != attachment.SHA256 {
		t.Fatalf("resolved attachment = %+v", resolved)
	}
	parsed, err := url.Parse(resolved.URL)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(resolved.URL, "http://127.0.0.1:8080/api/v1/assets/"+attachment.ID+"/content?") {
		t.Fatalf("signed URL = %s", resolved.URL)
	}
	expires, err := strconv.ParseInt(parsed.Query().Get("expires"), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.assets.signer.Verify(attachment.ID, expires, parsed.Query().Get("sig"), time.Now().UTC()); err != nil {
		t.Fatalf("connector URL signature: %v", err)
	}

	stored, err := store.GetCommand(ctx, fixture.user.ID, "cmd-with-asset")
	if err != nil {
		t.Fatal(err)
	}
	var storedPayload map[string]any
	if err := json.Unmarshal(stored.PayloadJSON, &storedPayload); err != nil {
		t.Fatal(err)
	}
	if _, ok := storedPayload["attachments"]; ok {
		t.Fatalf("persisted command payload must keep only attachmentIds: %s", stored.PayloadJSON)
	}
	if ids, ok := storedPayload["attachmentIds"].([]any); !ok || len(ids) != 2 || ids[0] != attachment.ID || ids[1] != attachment.ID {
		t.Fatalf("persisted attachmentIds = %v", storedPayload["attachmentIds"])
	}
}

func TestCommandRejectsForeignMissingAndTooManyAttachments(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	fixture := setupCommandFixture(t, store)
	server := newAssetCommandTestServer(t, store)
	ctx := context.Background()
	other, err := store.CreateUser(ctx, "asset-other-"+strings.ReplaceAll(newID(), "-", "")+"@example.com", "hash", "Other")
	if err != nil {
		t.Fatal(err)
	}
	foreign := createFixtureAttachment(t, ctx, store, server, other.ID)

	viewer := newClientConnV2(nil, fixture.user.ID, fixture.viewer.ID)
	server.hubV2.AddClient(viewer)
	host := newConnectorConnV2(nil, fixture.host.ID, fixture.user.ID, fixture.host.ID)
	server.hubV2.AddConnector(host)

	tooMany := make([]string, 0, maxCommandAttachments+1)
	for i := 0; i < maxCommandAttachments+1; i++ {
		tooMany = append(tooMany, fmt.Sprintf("asset-%d", i))
	}
	cases := []struct {
		name     string
		ids      []string
		wantCode string
	}{
		{"foreign", []string{foreign.ID}, "asset_not_found"},
		{"missing", []string{"asset-does-not-exist"}, "asset_not_found"},
		{"empty id", []string{""}, "invalid_command"},
		{"too many", tooMany, "invalid_command"},
	}
	for index, tc := range cases {
		commandID := fmt.Sprintf("cmd-reject-%d", index)
		frame := sendAttachmentCommand(commandID, fixture.session, tc.ids)
		server.handleClientCommand(ctx, viewer, frame, "req-"+commandID)
		errFrame := nextServerFrame(t, viewer).GetError()
		if errFrame == nil || errFrame.GetCode() != tc.wantCode || errFrame.GetRetryable() {
			t.Fatalf("%s: error frame = %+v, want code %q", tc.name, errFrame, tc.wantCode)
		}
		assertNoConnectorFrame(t, host)
		var count int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM commands WHERE id=$1`, commandID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("%s: rejected command was persisted", tc.name)
		}
	}
}

func TestQueuedCommandFailsWhenAttachmentDisappearsBeforeDispatch(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	fixture := setupCommandFixture(t, store)
	server := newAssetCommandTestServer(t, store)
	ctx := context.Background()
	attachment := createFixtureAttachment(t, ctx, store, server, fixture.user.ID)

	viewer := newClientConnV2(nil, fixture.user.ID, fixture.viewer.ID)
	server.hubV2.AddClient(viewer)
	// No connector is connected: the command is accepted and queued.
	frame := sendAttachmentCommand("cmd-queued-asset", fixture.session, []string{attachment.ID})
	server.handleClientCommand(ctx, viewer, frame, "req-queued-asset")
	queued := nextServerFrame(t, viewer).GetCommandResult()
	if queued.GetState() != commandQueued || queued.GetErrorCode() != "host_offline" {
		t.Fatalf("queued result = %+v", queued)
	}

	if _, remaining, err := store.DeleteAttachment(ctx, fixture.user.ID, attachment.ID); err != nil || remaining != 0 {
		t.Fatalf("delete attachment remaining=%d err=%v", remaining, err)
	}
	if err := server.assets.store.Delete(ctx, attachment.StorageKey); err != nil {
		t.Fatal(err)
	}

	host := newConnectorConnV2(nil, fixture.host.ID, fixture.user.ID, fixture.host.ID)
	server.hubV2.AddConnector(host)
	server.redispatchPendingV2(ctx, host)

	failed := nextServerFrame(t, viewer).GetCommandResult()
	if failed.GetState() != commandFailed || failed.GetErrorCode() != "asset_not_found" {
		t.Fatalf("failed result = %+v", failed)
	}
	assertNoConnectorFrame(t, host)
	pending, err := store.PendingCommands(ctx, fixture.host.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("pending commands = %+v", pending)
	}
}

func TestAttachmentIDsFromPayload(t *testing.T) {
	ids, err := attachmentIDsFromPayload([]byte(`{"attachmentIds":["a","b","a"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 || ids[0] != "a" || ids[1] != "b" {
		t.Fatalf("ids = %v", ids)
	}
	ids, err = attachmentIDsFromPayload([]byte(`{"attachmentIds":null}`))
	if err != nil || len(ids) != 0 {
		t.Fatalf("null ids = %v, err = %v", ids, err)
	}
	if _, err := attachmentIDsFromPayload([]byte(`{"attachmentIds":[""]}`)); err == nil {
		t.Fatal("empty attachment id must be rejected")
	}
	if _, err := attachmentIDsFromPayload([]byte(`{"attachmentIds":"nope"}`)); err == nil {
		t.Fatal("non-array attachmentIds must be rejected")
	}
	tooMany := make([]string, maxCommandAttachments+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("asset-%d", i)
	}
	encoded, _ := json.Marshal(map[string]any{"attachmentIds": tooMany})
	if _, err := attachmentIDsFromPayload(encoded); err == nil {
		t.Fatal("more than the attachment limit must be rejected")
	}
}

func TestCompletedCommandWithDeletedAttachmentRemainsQueryable(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	fixture := setupCommandFixture(t, store)
	server := newAssetCommandTestServer(t, store)
	ctx := context.Background()
	attachment := createFixtureAttachment(t, ctx, store, server, fixture.user.ID)

	frame := sendAttachmentCommand("cmd-idempotent-asset", fixture.session, []string{attachment.ID})
	kind, payload, err := commandToConnector(frame)
	if err != nil {
		t.Fatal(err)
	}
	created, isNew, err := store.CreateCommand(ctx, fixture.user.ID, fixture.host.ID, fixture.session, kind, payload, frame.GetCommandId(), frame.GetClientMessageId(), time.Minute)
	if err != nil || !isNew {
		t.Fatalf("create command created=%v err=%v", isNew, err)
	}
	resultJSON := `{"status":"ok"}`
	if _, err := store.ApplyCommandResult(ctx, created.HostID, created.UserID, created.ID, commandSucceeded, []byte(resultJSON), nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.DeleteAttachment(ctx, fixture.user.ID, attachment.ID); err != nil {
		t.Fatal(err)
	}

	viewer := newClientConnV2(nil, fixture.user.ID, fixture.viewer.ID)
	server.hubV2.AddClient(viewer)
	server.handleClientCommand(ctx, viewer, frame, "req-idempotent-asset")
	result := nextServerFrame(t, viewer).GetCommandResult()
	if result.GetState() != commandSucceeded || canonicalJSON([]byte(result.GetResultJson())) != canonicalJSON([]byte(resultJSON)) {
		t.Fatalf("idempotent query result = %+v", result)
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM commands WHERE id=$1`, created.ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("command rows = %d, want 1", count)
	}
}
