package internal

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

type crossDeviceFixture struct {
	commandFixture
	secondViewer Device
}

func setupCrossDeviceFixture(t *testing.T, store *Store) crossDeviceFixture {
	t.Helper()
	base := setupCommandFixture(t, store)
	second, err := store.UpsertViewerDevice(context.Background(), base.user.ID, "", "Second Viewer", "web")
	if err != nil {
		t.Fatal(err)
	}
	return crossDeviceFixture{commandFixture: base, secondViewer: second}
}

func newCrossDeviceServer(t *testing.T, store *Store) (*Server, *httptest.Server) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	server := NewServer(Config{
		Env: "development", Secret: strings.Repeat("s", 32), PublicURL: "http://127.0.0.1",
		AccessTTL: time.Minute, RefreshTTL: time.Hour, CommandTTL: time.Minute,
		RateLimitDisabled: true, AssetDir: t.TempDir(),
		AssetImageMaxBytes: 1 << 20, AssetMaxBytes: 2 << 20,
	}, store, nil, logger)
	if server.assets == nil {
		t.Fatal("asset service did not initialise")
	}
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(func() {
		httpServer.Close()
		_ = server.Close()
	})
	server.assets.publicURL = httpServer.URL
	server.cfg.PublicURL = httpServer.URL
	return server, httpServer
}

// subscribeCrossDeviceViewer opens a v2 browser subscription on an empty
// session. The connector is connected afterwards so the empty-window backfill
// request does not add frames to the connector outbox.
func subscribeCrossDeviceViewer(t *testing.T, server *Server, fixture crossDeviceFixture, viewer Device) *clientConnV2 {
	t.Helper()
	client := newClientConnV2(nil, fixture.user.ID, viewer.ID)
	server.hubV2.AddClient(client)
	server.handleV2Subscribe(context.Background(), client, &waystationv2.SubscribeFrame{SessionId: fixture.session})
	frame := nextV2Frame(t, client)
	if frame.GetSnapshot() == nil {
		t.Fatalf("subscribe did not return a snapshot: %+v", frame)
	}
	return client
}

func addCrossDeviceConnector(t *testing.T, server *Server, fixture crossDeviceFixture) *connectorConnV2 {
	t.Helper()
	connector := newConnectorConnV2(nil, fixture.host.ID, fixture.user.ID, fixture.host.ID)
	connector.setCapabilities([]string{"steer"})
	server.hubV2.AddConnector(connector)
	return connector
}

func crossDeviceNoticeCreated(eventID, noticeID string, revision int64, ts int64) *waystationv2.ConversationEvent {
	notice := &waystationv2.NoticeCreated{
		NoticeId: noticeID, Revision: revision, Kind: "approval",
		Title: "Run command?", Body: "echo hi",
		Options: []*waystationv2.NoticeOption{
			{OptionId: "accept", Label: "Allow"}, {OptionId: "decline", Label: "Deny"},
		},
		DetailsJson:     `{"command":["echo","hi"]}`,
		ExpiresAtUnixMs: ts + int64(5*time.Minute/time.Millisecond),
	}
	return ev2Event(eventID, eventNoticeCreated, ts, &waystationv2.EventBody{Event: &waystationv2.EventBody_NoticeCreated{NoticeCreated: notice}})
}

func crossDeviceNoticeResolved(eventID, noticeID string, revision int64, optionID string, ts int64) *waystationv2.ConversationEvent {
	notice := &waystationv2.NoticeResolved{
		NoticeId: noticeID, Revision: revision, OptionId: optionID, Resolution: "allowed_once",
	}
	return ev2Event(eventID, eventNoticeResolved, ts, &waystationv2.EventBody{Event: &waystationv2.EventBody_NoticeResolved{NoticeResolved: notice}})
}

func sendConnectorEvents(t *testing.T, server *Server, connector *connectorConnV2, sessionID, batchID string, events ...*waystationv2.ConversationEvent) {
	t.Helper()
	server.handleConnectorFrameV2(context.Background(), connector, &waystationv2.ConnectorFrame{
		BatchId: batchID,
		Body:    &waystationv2.ConnectorFrame_Events{Events: &waystationv2.EventBatch{SessionId: sessionID, Events: events}},
	})
	ack := nextConnectorFrame(t, connector).GetAck()
	if ack == nil || ack.GetBatchId() != batchID {
		t.Fatalf("event batch ack = %+v", ack)
	}
}

func nextCrossEventFrame(t *testing.T, client *clientConnV2) *waystationv2.EventsFrame {
	t.Helper()
	frame := nextV2Frame(t, client)
	events := frame.GetEvents()
	if events == nil || len(events.GetEvents()) == 0 {
		t.Fatalf("expected an events frame, got %+v", frame)
	}
	return events
}

func sendViewerAck(t *testing.T, server *Server, client *clientConnV2, sessionID string, seq int64) {
	t.Helper()
	server.handleV2ClientFrame(context.Background(), client, &waystationv2.ClientFrame{
		Body: &waystationv2.ClientFrame_Ack{Ack: &waystationv2.ClientAckFrame{SessionId: sessionID, Seq: seq}},
	})
}

func viewSyncCursor(t *testing.T, store *Store, deviceID, sessionID string) (int64, string) {
	t.Helper()
	var seq int64
	var epoch string
	if err := store.Pool().QueryRow(context.Background(), `SELECT acked_seq,cache_epoch FROM session_view_sync WHERE viewer_device_id=$1 AND session_id=$2`, deviceID, sessionID).Scan(&seq, &epoch); err != nil {
		t.Fatal(err)
	}
	return seq, epoch
}

func noticeRespondCommand(commandID, sessionID, noticeID string, revision int64, optionID string) *waystationv2.CommandFrame {
	return &waystationv2.CommandFrame{
		CommandId: commandID, SessionId: sessionID,
		Command: &waystationv2.CommandFrame_RespondNotice{RespondNotice: &waystationv2.RespondNotice{
			NoticeId: noticeID, NoticeRevision: revision, OptionId: optionID,
		}},
	}
}

func attachmentMessageCommand(commandID, sessionID, clientMessageID, text string, attachmentIDs []string) *waystationv2.CommandFrame {
	return &waystationv2.CommandFrame{
		CommandId: commandID, SessionId: sessionID, ClientMessageId: clientMessageID,
		Command: &waystationv2.CommandFrame_SendMessage{SendMessage: &waystationv2.SendMessage{Text: text, AttachmentIds: attachmentIDs}},
	}
}

// completeConnectorCommand delivers a command result over the v2 connector
// socket and waits for the matching ack. A terminal send/create result also
// nudges a tail-reconcile backfill, so non-ack frames are skipped.
func completeConnectorCommand(t *testing.T, server *Server, connector *connectorConnV2, batchID, commandID, state, resultJSON, errorCode, errorMessage string) {
	t.Helper()
	server.handleConnectorFrameV2(context.Background(), connector, &waystationv2.ConnectorFrame{
		BatchId: batchID,
		Body: &waystationv2.ConnectorFrame_CommandResult{CommandResult: &waystationv2.CommandResultFrame{
			CommandId: commandID, State: state, ResultJson: resultJSON,
			ErrorCode: errorCode, ErrorMessage: errorMessage,
		}},
	})
	deadline := time.After(2 * time.Second)
	for {
		select {
		case encoded := <-connector.send:
			var frame waystationv2.ServerToConnectorFrame
			if err := proto.Unmarshal(encoded, &frame); err != nil {
				t.Fatal(err)
			}
			if ack := frame.GetAck(); ack != nil {
				if ack.GetBatchId() != batchID {
					t.Fatalf("connector ack = %+v, want batch %q", ack, batchID)
				}
				return
			}
		case <-deadline:
			t.Fatal("connector did not receive an ack")
		}
	}
}

func TestCrossDeviceNoticeApprovalServerFlow(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	fixture := setupCrossDeviceFixture(t, store)
	server, _ := newCrossDeviceServer(t, store)
	ctx := context.Background()

	viewerA := subscribeCrossDeviceViewer(t, server, fixture, fixture.viewer)
	viewerB := subscribeCrossDeviceViewer(t, server, fixture, fixture.secondViewer)
	connector := addCrossDeviceConnector(t, server, fixture)

	noticeID := newID()
	sendConnectorEvents(t, server, connector, fixture.session, "batch-notice-1",
		crossDeviceNoticeCreated("ev-notice-created", noticeID, 1, time.Now().UnixMilli()))

	createdA := nextCrossEventFrame(t, viewerA)
	createdB := nextCrossEventFrame(t, viewerB)
	if createdA.GetSessionId() != fixture.session || len(createdA.GetEvents()) != 1 {
		t.Fatalf("created events frame = %+v", createdA)
	}
	eventA := createdA.GetEvents()[0]
	eventB := createdB.GetEvents()[0]
	if eventA.GetSeq() != 1 || eventA.GetType() != eventNoticeCreated {
		t.Fatalf("created event = %+v", eventA)
	}
	if created := eventA.GetBody().GetNoticeCreated(); created.GetNoticeId() != noticeID || created.GetRevision() != 1 {
		t.Fatalf("created notice = %+v", created)
	}
	if eventB.GetEventId() != eventA.GetEventId() || eventB.GetSeq() != eventA.GetSeq() {
		t.Fatalf("viewers saw different events: %+v / %+v", eventA, eventB)
	}
	assertNoV2Frame(t, viewerA)
	assertNoV2Frame(t, viewerB)

	// n×n cursor: ACK from A must not move B's cursor.
	sendViewerAck(t, server, viewerA, fixture.session, eventA.GetSeq())
	if seq, _ := viewSyncCursor(t, store, fixture.viewer.ID, fixture.session); seq != 1 {
		t.Fatalf("viewer A cursor = %d, want 1", seq)
	}
	if seq, _ := viewSyncCursor(t, store, fixture.secondViewer.ID, fixture.session); seq != 0 {
		t.Fatalf("viewer B cursor moved to %d after viewer A ACK", seq)
	}

	respondID := newID()
	respond := noticeRespondCommand(respondID, fixture.session, noticeID, 1, "accept")
	server.handleClientCommand(ctx, viewerA, respond, "req-"+respondID)
	if result := nextV2Frame(t, viewerA).GetCommandResult(); result.GetState() != commandDispatched {
		t.Fatalf("notice respond dispatch result = %+v", result)
	}
	assertNoV2Frame(t, viewerB)

	route := nextConnectorFrame(t, connector).GetCommand()
	if route.GetKind() != "notice.respond" {
		t.Fatalf("notice route kind = %q", route.GetKind())
	}
	var routedPayload struct {
		NoticeID       string `json:"noticeId"`
		NoticeRevision int64  `json:"noticeRevision"`
		OptionID       string `json:"optionId"`
	}
	if err := json.Unmarshal([]byte(route.GetPayloadJson()), &routedPayload); err != nil {
		t.Fatal(err)
	}
	if routedPayload.NoticeID != noticeID || routedPayload.NoticeRevision != 1 || routedPayload.OptionID != "accept" {
		t.Fatalf("notice route payload = %+v", routedPayload)
	}
	stored, err := store.GetCommand(ctx, fixture.user.ID, respondID)
	if err != nil || stored.Kind != "notice.respond" || stored.State != commandDispatched {
		t.Fatalf("stored respond command = %+v, %v", stored, err)
	}

	completeConnectorCommand(t, server, connector, "batch-respond-"+respondID, respondID, commandSucceeded, `{"status":"accepted"}`, "", "")
	for name, viewer := range map[string]*clientConnV2{"A": viewerA, "B": viewerB} {
		result := nextV2Frame(t, viewer).GetCommandResult()
		if result.GetCommandId() != respondID || result.GetState() != commandSucceeded {
			t.Fatalf("viewer %s respond result = %+v", name, result)
		}
	}

	sendConnectorEvents(t, server, connector, fixture.session, "batch-notice-2",
		crossDeviceNoticeResolved("ev-notice-resolved", noticeID, 2, "accept", time.Now().UnixMilli()+1))
	resolvedA := nextCrossEventFrame(t, viewerA)
	resolvedB := nextCrossEventFrame(t, viewerB)
	resolvedEventA := resolvedA.GetEvents()[0]
	resolvedEventB := resolvedB.GetEvents()[0]
	if resolvedEventA.GetSeq() != 2 || resolvedEventA.GetType() != eventNoticeResolved {
		t.Fatalf("resolved event = %+v", resolvedEventA)
	}
	if resolved := resolvedEventA.GetBody().GetNoticeResolved(); resolved.GetNoticeId() != noticeID || resolved.GetRevision() != 2 || resolved.GetOptionId() != "accept" {
		t.Fatalf("resolved notice = %+v", resolved)
	}
	if resolvedEventB.GetEventId() != resolvedEventA.GetEventId() {
		t.Fatalf("viewers saw different resolved events: %+v / %+v", resolvedEventA, resolvedEventB)
	}
	sendViewerAck(t, server, viewerB, fixture.session, resolvedEventB.GetSeq())
	if seq, _ := viewSyncCursor(t, store, fixture.viewer.ID, fixture.session); seq != 1 {
		t.Fatalf("viewer A cursor changed to %d after viewer B ACK", seq)
	}
	if seq, _ := viewSyncCursor(t, store, fixture.secondViewer.ID, fixture.session); seq != 2 {
		t.Fatalf("viewer B cursor = %d, want 2", seq)
	}

	// Stale revision: the connector owns validation; the server routes the
	// command and broadcasts the failed result without inventing a resolved
	// event.
	staleID := newID()
	stale := noticeRespondCommand(staleID, fixture.session, noticeID, 1, "decline")
	server.handleClientCommand(ctx, viewerB, stale, "req-"+staleID)
	if result := nextV2Frame(t, viewerB).GetCommandResult(); result.GetState() != commandDispatched {
		t.Fatalf("stale respond dispatch result = %+v", result)
	}
	if route := nextConnectorFrame(t, connector).GetCommand(); route.GetCommandId() != staleID || route.GetKind() != "notice.respond" {
		t.Fatalf("stale notice route = %+v", route)
	}
	completeConnectorCommand(t, server, connector, "batch-stale-"+staleID, staleID, commandFailed, "", "notice_not_open", "notice revision is no longer open")
	for name, viewer := range map[string]*clientConnV2{"A": viewerA, "B": viewerB} {
		result := nextV2Frame(t, viewer).GetCommandResult()
		if result.GetCommandId() != staleID || result.GetState() != commandFailed || result.GetErrorCode() != "notice_not_open" {
			t.Fatalf("viewer %s stale result = %+v", name, result)
		}
	}
	assertNoV2Frame(t, viewerA)
	assertNoV2Frame(t, viewerB)
	var eventCount int
	var latestType string
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM session_events WHERE session_id=$1`, fixture.session).Scan(&eventCount); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT type FROM session_events WHERE session_id=$1 ORDER BY seq DESC LIMIT 1`, fixture.session).Scan(&latestType); err != nil {
		t.Fatal(err)
	}
	if eventCount != 2 || latestType != eventNoticeResolved {
		t.Fatalf("event log after stale response = %d events, latest %q; want 2/%q", eventCount, latestType, eventNoticeResolved)
	}
}

func assertSignedAssetURL(t *testing.T, server *Server, rawURL, assetID string) {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	expires, err := strconv.ParseInt(parsed.Query().Get("expires"), 10, 64)
	if err != nil {
		t.Fatalf("asset URL expires: %v", err)
	}
	if err := server.assets.signer.Verify(assetID, expires, parsed.Query().Get("sig"), time.Now().UTC()); err != nil {
		t.Fatalf("asset URL signature: %v", err)
	}
}

type routedAttachmentPayload struct {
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

func TestCrossDeviceAttachmentAssetAndCommandFlow(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	fixture := setupCrossDeviceFixture(t, store)
	server, httpServer := newCrossDeviceServer(t, store)
	ctx := context.Background()
	viewerA := subscribeCrossDeviceViewer(t, server, fixture, fixture.viewer)
	viewerB := subscribeCrossDeviceViewer(t, server, fixture, fixture.secondViewer)
	connector := addCrossDeviceConnector(t, server, fixture)

	token, err := server.auth.Issue(fixture.user.ID, fixture.user.Email, fixture.secondViewer.ID)
	if err != nil {
		t.Fatal(err)
	}
	png := testPNG(32)
	upload := postAssetUpload(t, &http.Client{Timeout: 20 * time.Second}, httpServer.URL, token, "photo.png", "", fixture.session, png)
	if upload.StatusCode != http.StatusCreated {
		defer upload.Body.Close()
		body, _ := io.ReadAll(upload.Body)
		t.Fatalf("asset upload status = %d, body = %s", upload.StatusCode, body)
	}
	asset := decodeAssetResponse(t, upload)
	if asset.SHA256 != testContentHash(png) || asset.Size != int64(len(png)) || !strings.HasPrefix(asset.URL, httpServer.URL) {
		t.Fatalf("uploaded asset = %+v", asset)
	}
	assertSignedAssetURL(t, server, asset.URL, asset.ID)

	sendID := newID()
	send := attachmentMessageCommand(sendID, fixture.session, "client-msg-attach", "see image", []string{asset.ID})
	server.handleClientCommand(ctx, viewerB, send, "req-"+sendID)
	if result := nextV2Frame(t, viewerB).GetCommandResult(); result.GetState() != commandDispatched {
		t.Fatalf("attachment send dispatch result = %+v", result)
	}
	assertNoV2Frame(t, viewerA)
	route := nextConnectorFrame(t, connector).GetCommand()
	if route.GetKind() != "session.send" || strings.Contains(route.GetPayloadJson(), string(png)) {
		t.Fatalf("attachment route kind/payload leaked binary: %+v", route)
	}
	var routed routedAttachmentPayload
	if err := json.Unmarshal([]byte(route.GetPayloadJson()), &routed); err != nil {
		t.Fatal(err)
	}
	if routed.Text != "see image" || len(routed.AttachmentIDs) != 1 || routed.AttachmentIDs[0] != asset.ID {
		t.Fatalf("attachment route payload = %+v", routed)
	}
	if len(routed.Attachments) != 1 {
		t.Fatalf("resolved attachments = %+v", routed.Attachments)
	}
	descriptor := routed.Attachments[0]
	if descriptor.ID != asset.ID || descriptor.Name != "photo.png" || descriptor.Mime != asset.Mime ||
		descriptor.Size != asset.Size || descriptor.SHA256 != asset.SHA256 {
		t.Fatalf("attachment descriptor = %+v", descriptor)
	}
	assertSignedAssetURL(t, server, descriptor.URL, asset.ID)

	stored, err := store.GetCommand(ctx, fixture.user.ID, sendID)
	if err != nil {
		t.Fatal(err)
	}
	var storedPayload map[string]any
	if err := json.Unmarshal(stored.PayloadJSON, &storedPayload); err != nil {
		t.Fatal(err)
	}
	if _, ok := storedPayload["attachments"]; ok {
		t.Fatalf("persisted command contains signed attachments: %s", stored.PayloadJSON)
	}
	if ids, ok := storedPayload["attachmentIds"].([]any); !ok || len(ids) != 1 || ids[0] != asset.ID {
		t.Fatalf("persisted attachmentIds = %v", storedPayload["attachmentIds"])
	}
	completeConnectorCommand(t, server, connector, "batch-attach-"+sendID, sendID, commandSucceeded, `{"status":"sent"}`, "", "")
	for name, viewer := range map[string]*clientConnV2{"A": viewerA, "B": viewerB} {
		result := nextV2Frame(t, viewer).GetCommandResult()
		if result.GetCommandId() != sendID || result.GetState() != commandSucceeded {
			t.Fatalf("viewer %s attachment result = %+v", name, result)
		}
	}

	// Queued/redispatch path: with the connector offline, the same asset command
	// is persisted with IDs only; reconnecting enriches it with freshly signed
	// descriptors at dispatch time.
	server.hubV2.RemoveConnector(connector)
	queuedID := newID()
	queued := attachmentMessageCommand(queuedID, fixture.session, "client-msg-queued-attach", "queued image", []string{asset.ID})
	server.handleClientCommand(ctx, viewerA, queued, "req-"+queuedID)
	if result := nextV2Frame(t, viewerA).GetCommandResult(); result.GetState() != commandQueued || result.GetErrorCode() != "host_offline" {
		t.Fatalf("queued attachment result = %+v", result)
	}
	queuedStored, err := store.GetCommand(ctx, fixture.user.ID, queuedID)
	if err != nil {
		t.Fatal(err)
	}
	var queuedPayload map[string]any
	if err := json.Unmarshal(queuedStored.PayloadJSON, &queuedPayload); err != nil {
		t.Fatal(err)
	}
	if _, ok := queuedPayload["attachments"]; ok {
		t.Fatalf("queued persisted payload contains attachments: %s", queuedStored.PayloadJSON)
	}

	reconnected := newConnectorConnV2(nil, fixture.host.ID, fixture.user.ID, fixture.host.ID)
	server.hubV2.AddConnector(reconnected)
	server.redispatchPendingV2(ctx, reconnected)
	requeuedRoute := nextConnectorFrame(t, reconnected).GetCommand()
	if requeuedRoute.GetCommandId() != queuedID {
		t.Fatalf("redispatch command = %+v", requeuedRoute)
	}
	var requeued routedAttachmentPayload
	if err := json.Unmarshal([]byte(requeuedRoute.GetPayloadJson()), &requeued); err != nil {
		t.Fatal(err)
	}
	if len(requeued.AttachmentIDs) != 1 || requeued.AttachmentIDs[0] != asset.ID || len(requeued.Attachments) != 1 {
		t.Fatalf("redispatch attachment payload = %+v", requeued)
	}
	assertSignedAssetURL(t, server, requeued.Attachments[0].URL, asset.ID)
}
