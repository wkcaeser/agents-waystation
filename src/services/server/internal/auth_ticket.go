package internal

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"
)

const realtimeTicketTTL = 60 * time.Second

// realtimeTicket is a short-lived, single-use authorization for one WTP
// WebSocket on one host. The raw ticket value is never stored or logged; only
// its SHA-256 hash is kept in memory until first use or expiry.
type realtimeTicket struct {
	UserID    string
	DeviceID  string
	HostID    string
	ExpiresAt time.Time
}

type ticketStore struct {
	mu      sync.Mutex
	entries map[string]realtimeTicket
	now     func() time.Time
}

func newTicketStore() *ticketStore {
	return &ticketStore{entries: map[string]realtimeTicket{}, now: time.Now}
}

func (t *ticketStore) issue(userID, deviceID, hostID string, ttl time.Duration) (string, time.Time, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", time.Time{}, err
	}
	token := hex.EncodeToString(buf)
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	for key, entry := range t.entries {
		if now.After(entry.ExpiresAt) {
			delete(t.entries, key)
		}
	}
	expiresAt := now.Add(ttl)
	t.entries[HashToken(token)] = realtimeTicket{UserID: userID, DeviceID: deviceID, HostID: hostID, ExpiresAt: expiresAt}
	return token, expiresAt, nil
}

// consume removes and returns a ticket exactly once. A replayed ticket fails.
func (t *ticketStore) consume(token, hostID string) (realtimeTicket, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	key := HashToken(token)
	entry, ok := t.entries[key]
	if !ok {
		return realtimeTicket{}, false
	}
	if t.now().After(entry.ExpiresAt) {
		delete(t.entries, key)
		return realtimeTicket{}, false
	}
	// A ticket is bound to exactly one host at mint time; the AuthFrame must
	// name that host. A mismatching frame must not burn the ticket: that is a
	// client bug, not a replay, and the ticket is useless to another host.
	if entry.HostID == "" || hostID != entry.HostID {
		return realtimeTicket{}, false
	}
	delete(t.entries, key)
	return entry, true
}

func (t *ticketStore) size() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.entries)
}

// handleRealtimeTicket mints a same-origin, single-use ticket for the client's
// WTP WebSocket. It only needs the session cookie, host ownership and the
// in-memory ticket store, so it keeps working now that the /h/ proxy is gone.
// The response is never cached and the ticket never appears in a URL: the
// client sends it inside the AuthFrame.
func (g *gatewayRuntime) handleRealtimeTicket(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user, err := g.server.authenticateBrowserSession(w, r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "unauthenticated", "authentication required", false, "")
		return
	}
	var req struct {
		HostID   string `json:"hostId"`
		DeviceID string `json:"deviceId"`
	}
	if err := decodeJSON(r, &req); err != nil || req.HostID == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "hostId is required", false, "")
		return
	}
	host, err := g.server.resolveGatewayHost(r.Context(), user.ID, req.HostID)
	if err != nil {
		switch {
		case errors.Is(err, ErrHostForbidden):
			writeError(w, http.StatusForbidden, "host_forbidden", "host does not belong to this user", false, "")
		case errors.Is(err, ErrHostNotFound):
			writeError(w, http.StatusNotFound, "host_not_found", "host does not exist", false, "")
		default:
			writeError(w, http.StatusServiceUnavailable, "host_lookup_failed", "could not resolve host", true, "")
		}
		return
	}
	if !host.Online {
		writeError(w, http.StatusServiceUnavailable, "host_offline", "host is offline", true, "")
		return
	}
	deviceID := strings.TrimSpace(req.DeviceID)
	if deviceID == "" {
		// A client that omits deviceId should still get a ticket bound to the
		// viewer device carried by its session access token when available.
		if claims, parseErr := g.server.auth.Parse(accessTokenFromRequest(r)); parseErr == nil {
			deviceID = strings.TrimSpace(claims.DeviceID)
		}
	}
	if deviceID != "" {
		device, deviceErr := g.server.store.GetDevice(r.Context(), user.ID, deviceID)
		if errors.Is(deviceErr, ErrNotFound) {
			// Browser clients send their localStorage viewer id, which may not
			// have a row yet (portal login minted a different server id). Create
			// the viewer row here so the ticket's authoritative device claim is
			// resolvable at WebSocket auth time.
			device, deviceErr = g.server.store.UpsertViewerDevice(r.Context(), user.ID, deviceID, "Web viewer", "web")
		}
		switch {
		case errors.Is(deviceErr, ErrNotFound):
			writeError(w, http.StatusForbidden, "device_forbidden", "device does not belong to this user", false, "")
			return
		case deviceErr != nil:
			writeError(w, http.StatusInternalServerError, "internal", "could not resolve viewer device", true, "")
			return
		case device.RevokedAt != nil:
			writeError(w, http.StatusForbidden, "device_revoked", "device is revoked", false, "")
			return
		}
	}
	ticket, expiresAt, err := g.tickets.issue(user.ID, deviceID, req.HostID, realtimeTicketTTL)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "could not issue ticket", true, "")
		return
	}
	g.server.requestLogger(r.Context()).Info("realtime ticket issued", "user_id", user.ID, "host_id", req.HostID)
	writeJSON(w, http.StatusOK, map[string]any{
		"ticket": ticket, "expiresAt": expiresAt.UTC().Format(time.RFC3339),
		"expiresIn": int(realtimeTicketTTL.Seconds()), "hostId": req.HostID,
		"url": "/api/v1/realtime", "protocol": "waystation.v2",
	})
}

// consumeRealtimeTicket validates a single-use ticket for a WebSocket auth
// frame. The frame must name the same host the ticket was minted for. Ticket
// expiry is enforced here at consumption; it does not bound the established
// WebSocket session after authentication.
func (s *Server) consumeRealtimeTicket(ctx context.Context, token, hostID string) (User, string, bool) {
	if s.gateway == nil || token == "" || hostID == "" {
		return User{}, "", false
	}
	entry, ok := s.gateway.tickets.consume(token, hostID)
	if !ok {
		return User{}, "", false
	}
	user, err := s.store.GetUserByID(ctx, entry.UserID)
	if err != nil {
		return User{}, "", false
	}
	return user, entry.DeviceID, true
}
