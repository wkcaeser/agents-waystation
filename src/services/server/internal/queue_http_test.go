package internal

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

type queueHTTPFixture struct {
	store   *Store
	server  *Server
	http    *httptest.Server
	client  *http.Client
	token   string
	user    User
	host    Device
	harness string
	session string
}

func setupQueueHTTPFixture(t *testing.T, enabled bool) queueHTTPFixture {
	t.Helper()
	store := NewStore(testStorePool(t))
	fx := setupCommandFixture(t, store)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := Config{
		Secret: strings.Repeat("s", 32), PublicURL: "http://127.0.0.1",
		AccessTTL: time.Minute, RefreshTTL: time.Hour, CommandTTL: time.Minute,
		AssetDir: t.TempDir(), RateLimitDisabled: true, HostQueue: enabled,
	}
	server := NewServer(cfg, store, nil, logger)
	t.Cleanup(func() { _ = server.Close() })
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)
	access, _, err := server.newSessionTokens(context.Background(), fx.user, fx.viewer)
	if err != nil {
		t.Fatal(err)
	}
	return queueHTTPFixture{
		store: store, server: server, http: httpServer, client: httpServer.Client(),
		token: access, user: fx.user, host: fx.host, harness: fx.harness, session: fx.session,
	}
}

func (f queueHTTPFixture) do(t *testing.T, method, path string, body any) (*http.Response, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequest(method, f.http.URL+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+f.token)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := f.client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := io.ReadAll(response.Body)
	response.Body.Close()
	return response, payload
}

func queueHTTPContent(t *testing.T, text string) []map[string]any {
	t.Helper()
	return []map[string]any{{"type": "text", "text": text}}
}

func TestQueueHTTPCRUDAndConflicts(t *testing.T) {
	f := setupQueueHTTPFixture(t, true)
	base := "/api/v1/sessions/" + f.session + "/queue"

	response, body := f.do(t, http.MethodPost, base, map[string]any{"clientItemId": "client-1", "content": queueHTTPContent(t, "first")})
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("create status = %d body=%s", response.StatusCode, body)
	}
	var created struct {
		Item struct {
			ID       string `json:"id"`
			Revision int64  `json:"revision"`
			State    string `json:"state"`
		} `json:"item"`
		Revision int64 `json:"revision"`
	}
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatal(err)
	}
	if created.Item.ID == "" || created.Item.State != "queued" {
		t.Fatalf("created = %+v", created)
	}
	response, body = f.do(t, http.MethodPost, base, map[string]any{"clientItemId": "client-1", "content": queueHTTPContent(t, "first")})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("duplicate status = %d body=%s", response.StatusCode, body)
	}
	response, body = f.do(t, http.MethodGet, base, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("list status = %d body=%s", response.StatusCode, body)
	}
	var list struct {
		Revision int64            `json:"revision"`
		Items    []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 || list.Revision != created.Revision {
		t.Fatalf("list = %+v", list)
	}
	itemPath := base + "/" + created.Item.ID
	response, body = f.do(t, http.MethodPatch, itemPath, map[string]any{"revision": created.Item.Revision + 5, "content": queueHTTPContent(t, "stale")})
	if response.StatusCode != http.StatusConflict || !strings.Contains(string(body), "queue_revision_conflict") {
		t.Fatalf("stale patch = %d %s", response.StatusCode, body)
	}
	response, body = f.do(t, http.MethodPatch, itemPath, map[string]any{"revision": created.Item.Revision, "content": queueHTTPContent(t, "edited")})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("patch = %d %s", response.StatusCode, body)
	}
	var edited struct {
		Item struct {
			Revision int64 `json:"revision"`
		} `json:"item"`
	}
	if err := json.Unmarshal(body, &edited); err != nil {
		t.Fatal(err)
	}
	response, body = f.do(t, http.MethodDelete, itemPath+"?revision="+strconv.FormatInt(created.Item.Revision, 10), nil)
	if response.StatusCode != http.StatusConflict {
		t.Fatalf("stale delete = %d %s", response.StatusCode, body)
	}
	response, body = f.do(t, http.MethodDelete, itemPath+"?revision="+strconv.FormatInt(edited.Item.Revision, 10), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("delete = %d %s", response.StatusCode, body)
	}
	response, _ = f.do(t, http.MethodDelete, itemPath+"?revision="+strconv.FormatInt(edited.Item.Revision, 10), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("idempotent delete = %d", response.StatusCode)
	}
	response, body = f.do(t, http.MethodGet, base, nil)
	if response.StatusCode != http.StatusOK || !strings.Contains(string(body), `"items":[]`) {
		t.Fatalf("empty list = %d %s", response.StatusCode, body)
	}
}

func TestQueueHTTPValidationAndOwnership(t *testing.T) {
	f := setupQueueHTTPFixture(t, true)
	base := "/api/v1/sessions/" + f.session + "/queue"
	response, body := f.do(t, http.MethodPost, base, map[string]any{"clientItemId": "bad", "content": []map[string]any{{"type": "video"}}})
	if response.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(body), "queue_payload_invalid") {
		t.Fatalf("invalid content = %d %s", response.StatusCode, body)
	}
	response, body = f.do(t, http.MethodPost, base, map[string]any{"clientItemId": "asset", "content": []map[string]any{{"type": "image", "assetId": "missing"}}})
	if response.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(body), "queue_asset_invalid") {
		t.Fatalf("invalid asset = %d %s", response.StatusCode, body)
	}
	response, body = f.do(t, http.MethodPost, base, map[string]any{"content": queueHTTPContent(t, "no id")})
	if response.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("missing clientItemId = %d %s", response.StatusCode, body)
	}

	// Foreign user must see session_not_found.
	other := setupCommandFixture(t, f.store)
	access, _, err := f.server.newSessionTokens(context.Background(), other.user, other.viewer)
	if err != nil {
		t.Fatal(err)
	}
	saved := f.token
	f.token = access
	response, body = f.do(t, http.MethodGet, base, nil)
	if response.StatusCode != http.StatusNotFound || !strings.Contains(string(body), "session_not_found") {
		t.Fatalf("foreign get = %d %s", response.StatusCode, body)
	}
	f.token = saved

	// Unauthenticated requests are rejected before touching the queue.
	request, _ := http.NewRequest(http.MethodGet, f.http.URL+base, nil)
	response2, err := f.client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response2.Body.Close()
	if response2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous get = %d", response2.StatusCode)
	}
}

func TestQueueHTTPFeatureFlagOff(t *testing.T) {
	f := setupQueueHTTPFixture(t, false)
	base := "/api/v1/sessions/" + f.session + "/queue"
	response, body := f.do(t, http.MethodGet, base, nil)
	if response.StatusCode != http.StatusNotFound || !strings.Contains(string(body), "host_queue_disabled") {
		t.Fatalf("disabled get = %d %s", response.StatusCode, body)
	}
}

func TestQueueHTTPFullLimit(t *testing.T) {
	f := setupQueueHTTPFixture(t, true)
	base := "/api/v1/sessions/" + f.session + "/queue"
	for index := 0; index < queueMaxItems; index++ {
		response, body := f.do(t, http.MethodPost, base, map[string]any{"clientItemId": "client-" + strconv.Itoa(index), "content": queueHTTPContent(t, "x")})
		if response.StatusCode != http.StatusCreated {
			t.Fatalf("add %d = %d %s", index, response.StatusCode, body)
		}
	}
	response, body := f.do(t, http.MethodPost, base, map[string]any{"clientItemId": "overflow", "content": queueHTTPContent(t, "x")})
	if response.StatusCode != http.StatusConflict || !strings.Contains(string(body), "queue_full") {
		t.Fatalf("overflow = %d %s", response.StatusCode, body)
	}
}

func TestQueueHTTPSteerFlow(t *testing.T) {
	f := setupQueueHTTPFixture(t, true)
	ctx := context.Background()
	// The session must advertise steer through its Harness descriptor.
	if _, err := f.store.UpsertHarnesses(ctx, f.user.ID, f.host.ID, []*waystationv2.HarnessDescriptor{{
		HarnessId: f.harness, Kind: "codex", DisplayName: "Codex", Enabled: true, SyncPolicy: "on_open",
		Capabilities: []string{"send", "steer"},
	}}); err != nil {
		t.Fatal(err)
	}
	connector := newConnectorConnV2(nil, f.host.ID, f.user.ID, f.host.ID)
	connector.capabilities = []string{"steer"}
	f.server.hubV2.AddConnector(connector)
	f.server.setRuntimeStatus(&waystationv2.RuntimeStatusFrame{SessionId: f.session, State: "running", Source: "connector"})

	base := "/api/v1/sessions/" + f.session + "/queue"
	response, body := f.do(t, http.MethodPost, base, map[string]any{"clientItemId": "steer-1", "content": queueHTTPContent(t, "steer me")})
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("add = %d %s", response.StatusCode, body)
	}
	var created struct {
		Item struct {
			ID       string `json:"id"`
			Revision int64  `json:"revision"`
		} `json:"item"`
	}
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatal(err)
	}
	steerPath := base + "/" + created.Item.ID + "/steer"
	done := make(chan struct {
		status int
		body   []byte
	}, 1)
	go func() {
		encoded, _ := json.Marshal(map[string]any{"revision": created.Item.Revision})
		request, err := http.NewRequest(http.MethodPost, f.http.URL+steerPath, bytes.NewReader(encoded))
		if err != nil {
			done <- struct {
				status int
				body   []byte
			}{0, []byte(err.Error())}
			return
		}
		request.Header.Set("Authorization", "Bearer "+f.token)
		request.Header.Set("Content-Type", "application/json")
		response, err := f.client.Do(request)
		if err != nil {
			done <- struct {
				status int
				body   []byte
			}{0, []byte(err.Error())}
			return
		}
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		done <- struct {
			status int
			body   []byte
		}{response.StatusCode, body}
	}()
	// The steer command reaches the connector; answer it as running.
	select {
	case encoded := <-connector.send:
		var frame waystationv2.ServerToConnectorFrame
		if err := proto.Unmarshal(encoded, &frame); err != nil {
			t.Fatal(err)
		}
		command := frame.GetCommand()
		if command == nil {
			t.Fatalf("connector frame = %+v", &frame)
		}
		var payload struct {
			Mode string `json:"mode"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal([]byte(command.GetPayloadJson()), &payload); err != nil || payload.Mode != "steer" {
			t.Fatalf("steer payload = %s err=%v", command.GetPayloadJson(), err)
		}
		result := &waystationv2.CommandResultFrame{CommandId: command.GetCommandId(), State: commandRunning, ResultJson: `{"status":"steered"}`}
		f.server.handleConnectorFrameV2(ctx, connector, &waystationv2.ConnectorFrame{
			BatchId: "batch-" + command.GetCommandId(),
			Body:    &waystationv2.ConnectorFrame_CommandResult{CommandResult: result},
		})
	case <-time.After(3 * time.Second):
		t.Fatal("steer command was not sent to the connector")
	}
	select {
	case outcome := <-done:
		if outcome.status != http.StatusAccepted {
			t.Fatalf("steer status = %d body=%s", outcome.status, outcome.body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("steer handler did not return")
	}
}

func TestQueueHTTPSteerRequiresConnectorCapability(t *testing.T) {
	f := setupQueueHTTPFixture(t, true)
	ctx := context.Background()
	if _, err := f.store.UpsertHarnesses(ctx, f.user.ID, f.host.ID, []*waystationv2.HarnessDescriptor{{
		HarnessId: f.harness, Kind: "codex", DisplayName: "Codex", Enabled: true, SyncPolicy: "on_open",
		Capabilities: []string{"send", "steer"},
	}}); err != nil {
		t.Fatal(err)
	}
	// A Connector without durable-queue support advertises no "steer" in its
	// hello even if the last scan (by a newer Connector) stored a steer-capable
	// descriptor.
	connector := newConnectorConnV2(nil, f.host.ID, f.user.ID, f.host.ID)
	f.server.hubV2.AddConnector(connector)
	f.server.setRuntimeStatus(&waystationv2.RuntimeStatusFrame{SessionId: f.session, State: "running", Source: "connector"})
	base := "/api/v1/sessions/" + f.session + "/queue"
	response, body := f.do(t, http.MethodPost, base, map[string]any{"clientItemId": "steer-old", "content": queueHTTPContent(t, "steer me")})
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("add = %d %s", response.StatusCode, body)
	}
	var created struct {
		Item struct {
			ID       string `json:"id"`
			Revision int64  `json:"revision"`
		} `json:"item"`
	}
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatal(err)
	}
	response, body = f.do(t, http.MethodPost, base+"/"+created.Item.ID+"/steer", map[string]any{"revision": created.Item.Revision})
	if response.StatusCode != http.StatusConflict || !strings.Contains(string(body), "session/steer-unavailable") {
		t.Fatalf("old connector steer = %d %s", response.StatusCode, body)
	}
}
