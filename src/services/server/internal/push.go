package internal

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"
)

const pushDedupeTTL = 10 * time.Minute

type pushService struct {
	store      *Store
	logger     *slog.Logger
	publicKey  string
	privateKey string
	subject    string
	enabled    bool
	mu         sync.Mutex
	last       map[string]time.Time
}

func newPushService(cfg Config, store *Store, logger *slog.Logger) *pushService {
	service := &pushService{store: store, logger: logger, last: map[string]time.Time{}}
	publicKey, privateKey := strings.TrimSpace(cfg.VAPIDPublicKey), strings.TrimSpace(cfg.VAPIDPrivateKey)
	if publicKey == "" || privateKey == "" {
		// Development-friendly ephemeral keys keep the feature usable without
		// provisioning. Subscriptions do not survive a server restart; production
		// deployments must pin WAYSTATION_VAPID_PUBLIC_KEY/PRIVATE_KEY.
		generatedPrivate, generatedPublic, err := webpush.GenerateVAPIDKeys()
		if err != nil {
			if logger != nil {
				logger.Warn("push notifications disabled: could not generate VAPID keys", "error", err)
			}
			return service
		}
		publicKey, privateKey = generatedPublic, generatedPrivate
		if logger != nil {
			logger.Warn("using ephemeral VAPID keys; set WAYSTATION_VAPID_* for persistent subscriptions")
		}
	}
	service.publicKey, service.privateKey = publicKey, privateKey
	service.subject = strings.TrimSpace(cfg.VAPIDSubject)
	if service.subject == "" {
		service.subject = "mailto:admin@example.com"
	}
	service.enabled = true
	return service
}

func (p *pushService) enabledForClient() bool {
	return p != nil && p.enabled
}

func (p *pushService) publicVAPIDKey() string {
	if p == nil {
		return ""
	}
	return p.publicKey
}

func (p *pushService) shouldSend(key string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	for existing, at := range p.last {
		if now.Sub(at) > pushDedupeTTL {
			delete(p.last, existing)
		}
	}
	if at, ok := p.last[key]; ok && now.Sub(at) <= pushDedupeTTL {
		return false
	}
	p.last[key] = now
	return true
}

// notifyAsync keeps Web Push network I/O off the timeline/command hot path.
func (p *pushService) notifyAsync(userID, title, body, tag, url string) {
	if p == nil || !p.enabledForClient() {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		p.notify(ctx, userID, title, body, tag, url)
	}()
}

func (p *pushService) notify(ctx context.Context, userID, title, body, tag, url string) {
	if !p.enabledForClient() {
		return
	}
	subscriptions, err := p.store.ListPushSubscriptions(ctx, userID)
	if err != nil || len(subscriptions) == 0 {
		if err != nil && p.logger != nil {
			p.logger.Warn("list push subscriptions", "error", err)
		}
		return
	}
	payload, err := json.Marshal(map[string]string{"title": title, "body": body, "tag": tag, "url": url})
	if err != nil {
		return
	}
	for _, item := range subscriptions {
		response, err := webpush.SendNotificationWithContext(ctx, payload, &webpush.Subscription{
			Endpoint: item.Endpoint, Keys: webpush.Keys{P256dh: item.P256dh, Auth: item.Auth},
		}, &webpush.Options{
			VAPIDPublicKey: p.publicKey, VAPIDPrivateKey: p.privateKey,
			Subscriber: p.subject, TTL: 300,
		})
		if response != nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusGone || response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
				_ = p.store.DeletePushSubscription(ctx, userID, item.Endpoint)
			}
		}
		if err != nil && p.logger != nil {
			p.logger.Debug("push delivery failed", "error", err, "endpoint_host", endpointHost(item.Endpoint))
		}
	}
}

func endpointHost(endpoint string) string {
	index := strings.Index(endpoint, "://")
	if index < 0 {
		return ""
	}
	rest := endpoint[index+3:]
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		rest = rest[:slash]
	}
	return rest
}

func (s *Server) handlePushConfig(w http.ResponseWriter, _ *http.Request, _ User) {
	if s.push == nil || !s.push.enabledForClient() {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"enabled": true, "vapidPublicKey": s.push.publicVAPIDKey()})
}

func (s *Server) handlePushSubscribe(w http.ResponseWriter, r *http.Request, user User) {
	var request struct {
		Endpoint string `json:"endpoint"`
		Keys     struct {
			P256dh string `json:"p256dh"`
			Auth   string `json:"auth"`
		} `json:"keys"`
	}
	if err := decodeJSON(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error(), false, "")
		return
	}
	if strings.TrimSpace(request.Endpoint) == "" || strings.TrimSpace(request.Keys.P256dh) == "" || strings.TrimSpace(request.Keys.Auth) == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "endpoint and keys are required", false, "")
		return
	}
	if err := s.store.UpsertPushSubscription(r.Context(), user.ID, request.Endpoint, request.Keys.P256dh, request.Keys.Auth); err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "could not save push subscription", true, "")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]bool{"ok": true})
}

func (s *Server) handlePushUnsubscribe(w http.ResponseWriter, r *http.Request, user User) {
	var request struct {
		Endpoint string `json:"endpoint"`
	}
	if err := decodeJSON(r, &request); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error(), false, "")
		return
	}
	endpoint := strings.TrimSpace(request.Endpoint)
	if endpoint == "" {
		endpoint = strings.TrimSpace(r.URL.Query().Get("endpoint"))
	}
	if endpoint == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "endpoint is required", false, "")
		return
	}
	if err := s.store.DeletePushSubscription(r.Context(), user.ID, endpoint); err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "could not delete push subscription", true, "")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
