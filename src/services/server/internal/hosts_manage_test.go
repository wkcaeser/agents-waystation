package internal

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func TestRenameHostUpdatesOnlyTheOwner(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	fixture := setupCommandFixture(t, store)
	server := newCommandTestServer(t, store)
	ctx := context.Background()

	body := strings.NewReader(`{"name":"renamed-host"}`)
	request := httptest.NewRequest(http.MethodPatch, "/api/v1/hosts/"+fixture.host.ID, body)
	request.SetPathValue("id", fixture.host.ID)
	recorder := httptest.NewRecorder()
	server.handleRenameHost(recorder, request, fixture.user)
	if recorder.Code != http.StatusOK {
		t.Fatalf("rename status = %d: %s", recorder.Code, recorder.Body.String())
	}
	var name string
	if err := pool.QueryRow(ctx, `SELECT name FROM devices WHERE id=$1`, fixture.host.ID).Scan(&name); err != nil {
		t.Fatal(err)
	}
	if name != "renamed-host" {
		t.Fatalf("host name = %q, want renamed-host", name)
	}

	// Another account cannot rename the host.
	other, err := store.CreateUser(ctx, "other-"+fixture.host.ID+"@example.com", "hash", "Other")
	if err != nil {
		t.Fatal(err)
	}
	request = httptest.NewRequest(http.MethodPatch, "/api/v1/hosts/"+fixture.host.ID, strings.NewReader(`{"name":"stolen"}`))
	request.SetPathValue("id", fixture.host.ID)
	recorder = httptest.NewRecorder()
	server.handleRenameHost(recorder, request, other)
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("foreign rename status = %d, want 404", recorder.Code)
	}

	// Blank names are rejected.
	request = httptest.NewRequest(http.MethodPatch, "/api/v1/hosts/"+fixture.host.ID, strings.NewReader(`{"name":"  "}`))
	request.SetPathValue("id", fixture.host.ID)
	recorder = httptest.NewRecorder()
	server.handleRenameHost(recorder, request, fixture.user)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("blank rename status = %d, want 400", recorder.Code)
	}
}

// TestDeleteHostRejectsForeignOwnerWithoutUninstall is the security boundary:
// guessing another account's host id must not be able to uninstall its
// Connector.
func TestDeleteHostRejectsForeignOwnerWithoutUninstall(t *testing.T) {
	store := NewStore(testStorePool(t))
	fixture := setupCommandFixture(t, store)
	server := newCommandTestServer(t, store)
	other, err := store.CreateUser(context.Background(), "other-"+fixture.host.ID+"@example.com", "hash", "Other")
	if err != nil {
		t.Fatal(err)
	}
	connector := newConnectorConnV2(nil, fixture.host.ID, fixture.user.ID, fixture.host.ID)
	connector.setCapabilities([]string{"uninstall.v1"})
	server.hubV2.AddConnector(connector)

	request := httptest.NewRequest(http.MethodDelete, "/api/v1/hosts/"+fixture.host.ID, nil)
	request.SetPathValue("id", fixture.host.ID)
	recorder := httptest.NewRecorder()
	server.handleDeleteHost(recorder, request, other)
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("foreign delete status = %d, want 404", recorder.Code)
	}
	select {
	case raw := <-connector.send:
		t.Fatalf("foreign delete sent a frame: %T", historyTestFrame(t, raw).GetBody())
	case <-time.After(200 * time.Millisecond):
	}
	var count int
	if err := store.pool.QueryRow(context.Background(), `SELECT count(*) FROM devices WHERE id=$1`, fixture.host.ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("foreign delete removed the host")
	}
}

func TestDeleteHostRemovesHostAndDerivedRows(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	fixture := setupCommandFixture(t, store)
	server := newCommandTestServer(t, store)
	ctx := context.Background()
	ev2Ingest(t, store, fixture.host.ID, fixture.session, ev2TurnEvents(1, 1_700_000_000_000, true), true)

	// An online Connector accepts the self-uninstall request before the host is
	// deleted; the response reports whether the machine was asked to clean up.
	connector := newConnectorConnV2(nil, fixture.host.ID, fixture.user.ID, fixture.host.ID)
	connector.setCapabilities([]string{"uninstall.v1"})
	server.hubV2.AddConnector(connector)

	request := httptest.NewRequest(http.MethodDelete, "/api/v1/hosts/"+fixture.host.ID, nil)
	request.SetPathValue("id", fixture.host.ID)
	recorder := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		server.handleDeleteHost(recorder, request, fixture.user)
		close(done)
	}()
	uninstallFrame := historyTestFrame(t, <-connector.send)
	if uninstallFrame.GetUninstall() == nil {
		t.Fatalf("expected uninstall request, got %T", uninstallFrame.GetBody())
	}
	requestID := uninstallFrame.GetRequestId()
	server.handleConnectorFrameV2(ctx, connector, &waystationv2.ConnectorFrame{BatchId: requestID,
		Body: &waystationv2.ConnectorFrame_Ack{Ack: &waystationv2.ConnectorAckFrame{BatchId: requestID, State: "accepted"}}})
	<-done
	if recorder.Code != http.StatusOK {
		t.Fatalf("delete status = %d: %s", recorder.Code, recorder.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil || body["ok"] != true {
		t.Fatalf("delete body = %s", recorder.Body.String())
	}
	if body["uninstalled"] != true {
		t.Fatalf("delete body = %s, want uninstalled=true", recorder.Body.String())
	}
	checks := []struct {
		query string
		args  []any
	}{
		{`SELECT count(*) FROM devices WHERE id=$1`, []any{fixture.host.ID}},
		{`SELECT count(*) FROM agent_sessions WHERE host_id=$1`, []any{fixture.host.ID}},
		{`SELECT count(*) FROM session_events WHERE session_id=$1`, []any{fixture.session}},
	}
	for _, check := range checks {
		var count int
		if err := pool.QueryRow(ctx, check.query, check.args...).Scan(&count); err != nil {
			t.Fatalf("%s: %v", check.query, err)
		}
		if count != 0 {
			t.Fatalf("%s = %d, want 0", check.query, count)
		}
	}

	// Deleting twice is a 404, not a 500.
	request = httptest.NewRequest(http.MethodDelete, "/api/v1/hosts/"+fixture.host.ID, nil)
	request.SetPathValue("id", fixture.host.ID)
	recorder = httptest.NewRecorder()
	server.handleDeleteHost(recorder, request, fixture.user)
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("second delete status = %d, want 404", recorder.Code)
	}
}
