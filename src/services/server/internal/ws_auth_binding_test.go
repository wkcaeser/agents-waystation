package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func reviewAuthServer(t *testing.T, store *Store) *Server {
	t.Helper()
	server := NewServer(Config{
		Secret: strings.Repeat("s", 32), AccessTTL: time.Minute, CommandTTL: time.Minute,
		MaxFrameBytes: 256 * 1024, RateLimitDisabled: true,
	}, store, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { _ = server.Close() })
	return server
}

func v2CookieAuthRequest(token string) *http.Request {
	request := httptest.NewRequest(http.MethodGet, "/api/v1/realtime", nil)
	request.AddCookie(&http.Cookie{Name: "ws_session", Value: token})
	return request
}

// TestWebSocketAuthBindsCredentialDevice covers the revocation-bypass case:
// the AuthFrame device id must not replace the device bound to the access token
// or realtime ticket. A differing browser-local device id is ignored rather
// than rejected, and legacy credentials without a device claim retain the old
// viewer-provisioning behavior.
func TestWebSocketAuthBindsCredentialDevice(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	ctx := context.Background()
	user, err := store.CreateUser(ctx, "ws-bind-"+uuid.NewString()+"@example.com", "hash", "WS Bind")
	if err != nil {
		t.Fatal(err)
	}
	device, err := store.UpsertViewerDevice(ctx, user.ID, uuid.NewString(), "Bound Viewer", "web")
	if err != nil {
		t.Fatal(err)
	}
	server := reviewAuthServer(t, store)
	token, err := server.auth.Issue(user.ID, user.Email, device.ID)
	if err != nil {
		t.Fatal(err)
	}
	request := v2CookieAuthRequest(token)

	// A token bound to device A ignores an AuthFrame naming device B, binds the
	// socket to A, and must not create B as a side effect.
	otherDeviceID := uuid.NewString()
	_, gotDevice, _, err := server.authenticateV2Viewer(ctx, request, &waystationv2.AuthFrame{DeviceId: otherDeviceID})
	if err != nil {
		t.Fatalf("token for device A rejected a differing browser device id: %v", err)
	}
	if gotDevice.ID != device.ID {
		t.Fatalf("AuthFrame mismatch bound device = %s, want token device %s", gotDevice.ID, device.ID)
	}
	if _, err := store.GetDevice(ctx, user.ID, otherDeviceID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ignored AuthFrame device was auto-provisioned: %v", err)
	}

	// An empty AuthFrame device id resolves to the token's claimed device.
	_, gotDevice, _, err = server.authenticateV2Viewer(ctx, request, &waystationv2.AuthFrame{})
	if err != nil {
		t.Fatalf("matching token auth with empty device id failed: %v", err)
	}
	if gotDevice.ID != device.ID {
		t.Fatalf("bound device = %s, want %s", gotDevice.ID, device.ID)
	}
	if _, _, _, err := server.authenticateV2Viewer(ctx, request, &waystationv2.AuthFrame{DeviceId: device.ID}); err != nil {
		t.Fatalf("matching token auth failed: %v", err)
	}

	// Legacy access tokens without a device claim still allow the viewer device
	// named by the AuthFrame to be provisioned.
	legacyToken, err := server.auth.Issue(user.ID, user.Email, "")
	if err != nil {
		t.Fatal(err)
	}
	legacyDeviceID := uuid.NewString()
	_, legacyDevice, _, err := server.authenticateV2Viewer(ctx, v2CookieAuthRequest(legacyToken),
		&waystationv2.AuthFrame{DeviceId: legacyDeviceID})
	if err != nil {
		t.Fatalf("legacy viewer provisioning failed: %v", err)
	}
	if legacyDevice.ID != legacyDeviceID {
		t.Fatalf("legacy device = %s, want %s", legacyDevice.ID, legacyDeviceID)
	}
	if _, err := store.GetDevice(ctx, user.ID, legacyDeviceID); err != nil {
		t.Fatalf("legacy viewer device was not provisioned: %v", err)
	}

	// Revoking the credential device still cuts authentication even when the
	// browser keeps sending a different local device id.
	if _, err := pool.Exec(ctx, `UPDATE devices SET revoked_at=now() WHERE id=$1`, device.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := server.authenticateV2Viewer(ctx, request, &waystationv2.AuthFrame{DeviceId: otherDeviceID}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("revoked credential device auth error = %v, want unauthorized", err)
	}
	client := newClientConnV2(nil, user.ID, device.ID)
	client.tokenExpiresAt = time.Now().Add(time.Hour)
	if err := server.revalidateClientAuth(ctx, client, true); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("revoked credential device revalidation error = %v, want unauthorized", err)
	}
	if _, err := store.GetDevice(ctx, user.ID, otherDeviceID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked credential device provisioned the ignored AuthFrame device: %v", err)
	}
}

// TestWebSocketAuthIgnoresAuthFrameDeviceForCredentialBinding simulates a
// normal web login where the browser sends its localStorage viewer id while the
// access token carries the server-minted viewer device. The handshake must
// succeed on the credential device, never create the local id, and stop
// authenticating once the credential device is revoked.
func TestWebSocketAuthIgnoresAuthFrameDeviceForCredentialBinding(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	ctx := context.Background()
	user, err := store.CreateUser(ctx, "ws-browser-"+uuid.NewString()+"@example.com", "hash", "WS Browser")
	if err != nil {
		t.Fatal(err)
	}
	credentialDevice, err := store.UpsertViewerDevice(ctx, user.ID, "", "Browser Viewer", "web")
	if err != nil {
		t.Fatal(err)
	}
	server := reviewAuthServer(t, store)
	token, err := server.auth.Issue(user.ID, user.Email, credentialDevice.ID)
	if err != nil {
		t.Fatal(err)
	}
	browserDeviceID := uuid.NewString()
	request := v2CookieAuthRequest(token)
	_, gotDevice, _, err := server.authenticateV2Viewer(ctx, request, &waystationv2.AuthFrame{DeviceId: browserDeviceID})
	if err != nil {
		t.Fatalf("browser login with local device id failed: %v", err)
	}
	if gotDevice.ID != credentialDevice.ID {
		t.Fatalf("bound device = %s, want credential device %s", gotDevice.ID, credentialDevice.ID)
	}
	if _, err := store.GetDevice(ctx, user.ID, browserDeviceID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("browser-local device was auto-provisioned: %v", err)
	}

	if _, err := pool.Exec(ctx, `UPDATE devices SET revoked_at=now() WHERE id=$1`, credentialDevice.ID); err != nil {
		t.Fatal(err)
	}
	_, _, _, err = server.authenticateV2Viewer(ctx, request, &waystationv2.AuthFrame{DeviceId: browserDeviceID})
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("revoked credential device auth error = %v, want unauthorized", err)
	}
	if _, err := store.GetDevice(ctx, user.ID, browserDeviceID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked credential device provisioned the browser-local device: %v", err)
	}
}

// TestWebSocketTicketBindingAndExpiry covers realtime tickets: the ticket's
// device claim cannot be overridden, a ticket naming a deleted device does not
// auto-provision it, expiry is enforced at consumption, and the established
// socket is not expired by the short handoff-ticket lifetime.
func TestWebSocketTicketBindingAndExpiry(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	ctx := context.Background()
	user, err := store.CreateUser(ctx, "ws-ticket-"+uuid.NewString()+"@example.com", "hash", "WS Ticket")
	if err != nil {
		t.Fatal(err)
	}
	device, err := store.UpsertViewerDevice(ctx, user.ID, uuid.NewString(), "Ticket Viewer", "web")
	if err != nil {
		t.Fatal(err)
	}
	server := reviewAuthServer(t, store)
	request := httptest.NewRequest(http.MethodGet, "/api/v1/realtime", nil)

	mismatchDeviceID := uuid.NewString()
	ticket, _, err := server.gateway.tickets.issue(user.ID, device.ID, "host-1", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	_, mismatchedDevice, _, err := server.authenticateV2Viewer(ctx, request, &waystationv2.AuthFrame{
		Ticket: ticket, HostId: "host-1", DeviceId: mismatchDeviceID,
	})
	if err != nil {
		t.Fatalf("ticket auth rejected a differing AuthFrame device id: %v", err)
	}
	if mismatchedDevice.ID != device.ID {
		t.Fatalf("ticket mismatch bound device = %s, want ticket device %s", mismatchedDevice.ID, device.ID)
	}
	if _, err := store.GetDevice(ctx, user.ID, mismatchDeviceID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ignored ticket AuthFrame device was auto-provisioned: %v", err)
	}

	ticket, _, err = server.gateway.tickets.issue(user.ID, device.ID, "host-1", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	_, gotDevice, gotExpiry, err := server.authenticateV2Viewer(ctx, request, &waystationv2.AuthFrame{
		Ticket: ticket, HostId: "host-1",
	})
	if err != nil {
		t.Fatalf("ticket auth failed: %v", err)
	}
	if gotDevice.ID != device.ID {
		t.Fatalf("ticket device = %s, want %s", gotDevice.ID, device.ID)
	}
	if !gotExpiry.IsZero() {
		t.Fatalf("ticket-auth socket token expiry = %v, want zero (ticket expiry applies only at consumption)", gotExpiry)
	}

	// Ticket expiry itself is still enforced when the ticket is consumed.
	base := time.Now()
	server.gateway.tickets.now = func() time.Time { return base }
	expiredTicket, _, err := server.gateway.tickets.issue(user.ID, device.ID, "host-1", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	server.gateway.tickets.now = func() time.Time { return base.Add(2 * time.Second) }
	if _, _, _, err := server.authenticateV2Viewer(ctx, request, &waystationv2.AuthFrame{
		Ticket: expiredTicket, HostId: "host-1",
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expired ticket auth error = %v, want unauthorized", err)
	}
	server.gateway.tickets.now = time.Now

	// A ticket bound to a device that no longer exists must reject rather than
	// re-provision the claimed viewer device.
	missingDeviceID := uuid.NewString()
	ticket, _, err = server.gateway.tickets.issue(user.ID, missingDeviceID, "host-1", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := server.authenticateV2Viewer(ctx, request, &waystationv2.AuthFrame{
		Ticket: ticket, HostId: "host-1",
	}); err == nil {
		t.Fatal("ticket for a missing claimed device was accepted")
	}
	if _, err := store.GetDevice(ctx, user.ID, missingDeviceID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing ticket device was auto-provisioned: %v", err)
	}

	// Revoking the ticket's device still cuts auth even if the AuthFrame names
	// a different device.
	if _, err := pool.Exec(ctx, `UPDATE devices SET revoked_at=now() WHERE id=$1`, device.ID); err != nil {
		t.Fatal(err)
	}
	ticket, _, err = server.gateway.tickets.issue(user.ID, device.ID, "host-1", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := server.authenticateV2Viewer(ctx, request, &waystationv2.AuthFrame{
		Ticket: ticket, HostId: "host-1", DeviceId: mismatchDeviceID,
	}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("revoked ticket device auth error = %v, want unauthorized", err)
	}
	if _, err := store.GetDevice(ctx, user.ID, mismatchDeviceID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked ticket device provisioned the ignored AuthFrame device: %v", err)
	}
}

// TestRealtimeTicketEndpointProvisionsViewerAndDerivesCookieDevice covers the
// ticket mint path: a client-supplied viewer id is provisioned so the ticket's
// authoritative device claim resolves at WebSocket auth, an omitted device id
// derives the session's viewer device, and the established socket is not
// expired by the 60s handoff-ticket lifetime.
func TestRealtimeTicketEndpointProvisionsViewerAndDerivesCookieDevice(t *testing.T) {
	store, userID, hostID, _ := ev2TestFixture(t)
	ctx := context.Background()
	server := reviewAuthServer(t, store)
	_ = reviewConnector(server, hostID, userID, hostID)
	user, err := store.GetUserByID(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	viewer, err := store.UpsertViewerDevice(ctx, userID, "", "Web portal", "web")
	if err != nil {
		t.Fatal(err)
	}
	token, err := server.auth.Issue(user.ID, user.Email, viewer.ID)
	if err != nil {
		t.Fatal(err)
	}
	post := func(deviceID string) (int, map[string]any) {
		body := fmt.Sprintf(`{"hostId":%q,"deviceId":%q}`, hostID, deviceID)
		request := httptest.NewRequest(http.MethodPost, "/api/v1/realtime/ticket", strings.NewReader(body))
		request.AddCookie(&http.Cookie{Name: "ws_session", Value: token})
		recorder := httptest.NewRecorder()
		server.gateway.handleRealtimeTicket(recorder, request)
		var payload map[string]any
		if recorder.Code == http.StatusOK {
			if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
				t.Fatalf("decode ticket response: %v", err)
			}
		}
		return recorder.Code, payload
	}
	wsRequest := httptest.NewRequest(http.MethodGet, "/api/v1/realtime", nil)

	clientDeviceID := uuid.NewString()
	code, payload := post(clientDeviceID)
	if code != http.StatusOK {
		t.Fatalf("ticket endpoint status = %d, want 200", code)
	}
	if _, err := store.GetDevice(ctx, userID, clientDeviceID); err != nil {
		t.Fatalf("client-supplied viewer device was not provisioned at mint: %v", err)
	}
	ticket, _ := payload["ticket"].(string)
	mismatchDeviceID := uuid.NewString()
	_, boundDevice, expiry, err := server.authenticateV2Viewer(ctx, wsRequest, &waystationv2.AuthFrame{
		Ticket: ticket, HostId: hostID, DeviceId: mismatchDeviceID,
	})
	if err != nil {
		t.Fatalf("ticket minted for client viewer failed WS auth: %v", err)
	}
	if boundDevice.ID != clientDeviceID {
		t.Fatalf("ticket socket device = %s, want minted client viewer %s", boundDevice.ID, clientDeviceID)
	}
	if !expiry.IsZero() {
		t.Fatalf("ticket-auth socket expiry = %v, want zero", expiry)
	}
	if _, err := store.GetDevice(ctx, userID, mismatchDeviceID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ticket AuthFrame mismatch device was provisioned: %v", err)
	}

	code, payload = post("")
	if code != http.StatusOK {
		t.Fatalf("ticket endpoint without deviceId status = %d, want 200", code)
	}
	ticket, _ = payload["ticket"].(string)
	otherMismatchID := uuid.NewString()
	_, boundDevice, expiry, err = server.authenticateV2Viewer(ctx, wsRequest, &waystationv2.AuthFrame{
		Ticket: ticket, HostId: hostID, DeviceId: otherMismatchID,
	})
	if err != nil {
		t.Fatalf("ticket minted with derived cookie device failed WS auth: %v", err)
	}
	if boundDevice.ID != viewer.ID {
		t.Fatalf("derived ticket socket device = %s, want cookie device %s", boundDevice.ID, viewer.ID)
	}
	if !expiry.IsZero() {
		t.Fatalf("derived ticket-auth socket expiry = %v, want zero", expiry)
	}
	if _, err := store.GetDevice(ctx, userID, otherMismatchID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("derived-ticket AuthFrame mismatch device was provisioned: %v", err)
	}
}

// TestWebSocketRevalidationKeepsSocketOnTransientStoreError ensures a store
// outage is not reported as credential revocation; the socket stays open and
// retries later instead of causing a reconnect storm.
func TestWebSocketRevalidationKeepsSocketOnTransientStoreError(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	ctx := context.Background()
	user, err := store.CreateUser(ctx, "ws-transient-"+uuid.NewString()+"@example.com", "hash", "WS Transient")
	if err != nil {
		t.Fatal(err)
	}
	device, err := store.UpsertViewerDevice(ctx, user.ID, uuid.NewString(), "WS Viewer", "web")
	if err != nil {
		t.Fatal(err)
	}
	server := newV2TestServer(t, store)
	client := newClientConnV2(nil, user.ID, device.ID)
	client.tokenExpiresAt = time.Now().Add(time.Hour)

	pool.Close()
	if err := server.revalidateClientAuth(ctx, client, true); err != nil {
		t.Fatalf("transient store error closed the socket: %v", err)
	}
}

// TestWebSocketAuthWatcherClosesAtTokenExpiry verifies the idle revalidation
// timer is scheduled at the credential expiry, not only at the 30-second tick.
func TestWebSocketAuthWatcherClosesAtTokenExpiry(t *testing.T) {
	pool := testStorePool(t)
	store := NewStore(pool)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	user, err := store.CreateUser(ctx, "ws-expiry-"+uuid.NewString()+"@example.com", "hash", "WS Expiry")
	if err != nil {
		t.Fatal(err)
	}
	device, err := store.UpsertViewerDevice(ctx, user.ID, uuid.NewString(), "WS Viewer", "web")
	if err != nil {
		t.Fatal(err)
	}
	server := newV2TestServer(t, store)
	client := newClientConnV2(nil, user.ID, device.ID)
	client.tokenExpiresAt = time.Now().Add(75 * time.Millisecond)
	if delay := server.nextAuthRevalidateDelay(client); delay <= 0 || delay > wsAuthRevalidateInterval {
		t.Fatalf("nextAuthRevalidateDelay = %v, want within token expiry", delay)
	}
	client.tokenExpiresAt = time.Now().Add(-time.Second)
	if delay := server.nextAuthRevalidateDelay(client); delay != 0 {
		t.Fatalf("expired token delay = %v, want 0", delay)
	}
	client.tokenExpiresAt = time.Now().Add(75 * time.Millisecond)
	go server.watchClientAuth(ctx, client)
	select {
	case <-client.done:
	case <-time.After(2 * time.Second):
		t.Fatal("idle socket was not closed at token expiry")
	}
}
