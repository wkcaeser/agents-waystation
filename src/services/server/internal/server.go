package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

type Server struct {
	cfg                   Config
	store                 *Store
	cache                 *Cache
	hubV2                 *v2Hub
	hostMetrics           *hostMetricsService
	hostFile              *hostFileService
	auth                  *TokenIssuer
	hasher                PasswordHasher
	oauth                 *oauth2.Config
	emailDelivery         EmailDelivery
	googleVerifierFactory func(context.Context, string, string) (googleTokenVerifier, error)
	googleVerifier        googleTokenVerifier
	googleVerifierMu      sync.Mutex
	nativeVerifierMu      sync.Mutex
	nativeVerifiers       map[string]googleTokenVerifier
	appCodes              *appCodeStore
	appOAuthCodes         *appOAuthCodeStore
	refreshCleanupMu      sync.Mutex
	lastRefreshCleanup    time.Time
	commandCleanupMu      sync.Mutex
	lastCommandCleanup    time.Time
	assets                *assetService
	metrics               *Metrics
	rateLimiter           *rateLimiter
	rateLimits            rateLimitRules
	logger                *slog.Logger
	// auditSink overrides the audit store writer in tests; nil means write
	// through the Store. Audit failures are always logged and swallowed.
	auditSink                    func(context.Context, AuditEvent) error
	started                      time.Time
	runtimeMu                    sync.RWMutex
	runtime                      map[string]*waystationv2.RuntimeStatusFrame
	push                         *pushService
	gateway                      *gatewayRuntime
	queueCancel                  context.CancelFunc
	queueWaitersMu               sync.Mutex
	queueWaiters                 map[string]chan Command
	queueDepthMu                 sync.Mutex
	queueDepth                   map[string]int
	queueCleanupMu               sync.Mutex
	lastQueueCleanup             time.Time
	eventGCCancel                context.CancelFunc
	eventGCMu                    sync.Mutex
	lastEventGC                  time.Time
	lastAttachmentGC             time.Time
	lastAuditGC                  time.Time
	primingMu                    sync.Mutex
	priming                      map[string]*primingState
	primingTimeout               time.Duration
	primingIdle                  time.Duration
	connectorScanReadyTimeout    time.Duration
	historyMu                    sync.Mutex
	historyRequests              map[string]chan *waystationv2.HistoryPageFrame
	readMu                       sync.Mutex
	readCache                    map[string]readMark
	ingestMu                     sync.Mutex
	ingestQueues                 map[string]*ingestQueue
	ingestIdle                   time.Duration
	ingestCtx                    context.Context
	ingestCancel                 context.CancelFunc
	repairMu                     sync.Mutex
	repairing                    map[string]struct{}
	repairStateMu                sync.Mutex
	repairEpoch                  map[string]uint64
	materializationRepairEpoch   map[string]uint64
	watchdogRepairOwed           map[string]uint64
	watchdogRepairDirty          map[string]uint64
	watchdogOldStreams           map[string]*watchdogOldStream
	watchdogRepairAttemptTimeout time.Duration
	watchdogRepairRetryDelays    []time.Duration
	uninstallMu                  sync.Mutex
	uninstallWaiters             map[string]chan bool
}

// readMark coalesces read-cursor writes: a client that is reading sends one
// markRead roughly every second, and writing a row for each of them is pure
// churn on a session row that ingest already updates.
type readMark struct {
	at       time.Time
	latest   int64
	lastRead int64
}

const readMarkDebounce = 2 * time.Second

func NewServer(cfg Config, store *Store, cache *Cache, logger *slog.Logger) *Server {
	if strings.TrimSpace(cfg.GoogleIssuer) == "" {
		cfg.GoogleIssuer = "https://accounts.google.com"
	}
	s := &Server{
		cfg: cfg, store: store, cache: cache, hubV2: newV2Hub(),
		auth: NewTokenIssuer(cfg.Secret, cfg.AccessTTL), hasher: DefaultPasswordHasher(),
		emailDelivery:         newEmailDelivery(cfg, logger),
		googleVerifierFactory: newGoogleOIDCTokenVerifier,
		nativeVerifiers:       map[string]googleTokenVerifier{},
		appCodes:              newAppCodeStore(),
		appOAuthCodes:         newAppOAuthCodeStore(),
		metrics:               NewMetrics(),
		rateLimiter:           newRateLimiter(cache, !cfg.RateLimitDisabled),
		rateLimits:            defaultRateLimitRules(),
		logger:                logger, started: time.Now().UTC(),
		runtime:                    map[string]*waystationv2.RuntimeStatusFrame{},
		queueWaiters:               map[string]chan Command{},
		queueDepth:                 map[string]int{},
		priming:                    map[string]*primingState{},
		historyRequests:            map[string]chan *waystationv2.HistoryPageFrame{},
		readCache:                  map[string]readMark{},
		ingestQueues:               map[string]*ingestQueue{},
		repairing:                  map[string]struct{}{},
		repairEpoch:                map[string]uint64{},
		materializationRepairEpoch: map[string]uint64{},
		watchdogRepairOwed:         map[string]uint64{},
		watchdogRepairDirty:        map[string]uint64{},
		watchdogOldStreams:         map[string]*watchdogOldStream{},
		uninstallWaiters:           map[string]chan bool{},
	}
	s.ingestCtx, s.ingestCancel = context.WithCancel(context.Background())
	assets, err := newAssetService(cfg, logger)
	if err != nil {
		// Local storage may legitimately be absent in tests or read-only
		// deployments. Asset routes return an explicit 503 rather than
		// silently writing somewhere unexpected.
		if logger != nil {
			logger.Error("asset storage unavailable; asset endpoints will return 503", "error", err)
		}
	} else {
		s.assets = assets
	}
	s.hostMetrics = newHostMetricsService(s)
	s.hostFile = newHostFileService()
	s.push = newPushService(cfg, store, logger)
	s.gateway = newGatewayRuntime(s)
	s.hubV2.frameByteBudget = s.v2FrameByteBudget()
	// The windowed log keeps only the newest complete turns; the store needs the
	// configured window size before the first ingest. Some auth/metrics tests
	// construct a Server without a store.
	if store != nil {
		store.SetEventRetainTurns(cfg.EventRetainTurns)
		store.SetSeqBase(sessionSeqBase)
	}
	s.startEventGCLoop()
	// The v2 connector socket downgrades its host's runtime directly in its own
	// close path; there is no second protocol to watch.
	s.startQueueLoop()
	if cfg.GoogleClientID != "" {
		s.oauth = &oauth2.Config{
			ClientID: cfg.GoogleClientID, ClientSecret: cfg.GoogleClientSecret,
			RedirectURL: cfg.GoogleRedirectURL,
			Scopes:      []string{"openid", "email", "profile"},
			Endpoint:    google.Endpoint,
		}
	}
	return s
}

// Close releases the asset store's directory handle. It is safe to call on a
// server whose asset storage failed to initialise.
func (s *Server) Close() error {
	if s.queueCancel != nil {
		s.queueCancel()
	}
	if s.eventGCCancel != nil {
		s.eventGCCancel()
	}
	if s.ingestCancel != nil {
		s.ingestCancel()
	}
	return s.assets.close()
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /readyz", s.handleReady)
	mux.HandleFunc("GET /metrics", s.handleMetrics)
	mux.HandleFunc("GET /api/v1/meta", s.handleMeta)
	mux.HandleFunc("POST /api/v1/auth/register", s.limitIP(rateLimitScopeRegister, s.rateLimits.Register)(s.handleRegister))
	mux.HandleFunc("POST /api/v1/auth/login", s.limitIP(rateLimitScopeLogin, s.rateLimits.Login)(s.handleLogin))
	mux.HandleFunc("POST /api/v1/auth/refresh", s.limitIP(rateLimitScopeRefresh, s.rateLimits.Refresh)(s.handleRefresh))
	mux.HandleFunc("POST /api/v1/auth/logout", s.limitIP(rateLimitScopeLogout, s.rateLimits.Logout)(s.handleLogout))
	mux.HandleFunc("GET /api/v1/auth/me", s.requireUser(s.handleMe))
	mux.HandleFunc("GET /api/present.host", s.requireUser(s.handlePresentHost))
	mux.HandleFunc("PATCH /api/v1/auth/me", s.requireUser(s.handleUpdateMe))
	mux.HandleFunc("GET /api/v1/auth/email/verify", s.limitIP(rateLimitScopeEmailVerify, s.rateLimits.EmailVerify)(s.handleVerifyEmail))
	mux.HandleFunc("POST /api/v1/auth/email/resend", s.requireUser(s.limitUser(rateLimitScopeEmailResend, s.rateLimits.EmailResend)(s.handleResendEmailVerification)))
	mux.HandleFunc("GET /api/v1/auth/google/start", s.handleGoogleStart)
	mux.HandleFunc("GET /api/v1/auth/google/callback", s.handleGoogleCallback)
	mux.HandleFunc("POST /api/v1/auth/app/token", s.limitIP(rateLimitScopeAppOAuthToken, s.rateLimits.AppOAuthToken)(s.handleAppOAuthToken))
	mux.HandleFunc("POST /api/v1/auth/google/link", s.requireUser(s.handleGoogleLink))
	mux.HandleFunc("POST /api/v1/auth/google/native", s.limitIP(rateLimitScopeLogin, s.rateLimits.Login)(s.handleGoogleNative))
	mux.HandleFunc("GET /auth/google/native-link", s.handleNativeLinkPage)
	mux.HandleFunc("POST /auth/google/native-link", s.handleNativeLinkConfirm)
	mux.HandleFunc("GET /auth/app/complete", s.handleAppComplete)
	mux.HandleFunc("GET /auth/app/boot", s.limitIP(rateLimitScopeLogin, s.rateLimits.Login)(s.handleAppBoot))
	mux.HandleFunc("POST /api/v1/devices/pairing-code", s.requireUser(s.limitUser(rateLimitScopePairingCode, s.rateLimits.PairingCode)(s.handlePairingCode)))
	mux.HandleFunc("POST /api/v1/connectors/pair", s.limitIP(rateLimitScopeConnectorPair, s.rateLimits.ConnectorPair)(s.handleConnectorPair))
	mux.HandleFunc("GET /api/v1/hosts", s.requireUser(s.handleHostsV1))
	mux.HandleFunc("GET /api/v1/hosts/metrics", s.requireUser(s.handleHostMetricsAll))
	mux.HandleFunc("GET /api/v1/hosts/{id}/details", s.requireUser(s.handleHostDetails))
	mux.HandleFunc("PATCH /api/v1/hosts/{id}", s.requireUser(s.handleRenameHost))
	mux.HandleFunc("DELETE /api/v1/hosts/{id}", s.requireUser(s.handleDeleteHost))
	mux.HandleFunc("GET /api/file", s.requireUser(s.handleHostFileDownload))
	mux.HandleFunc("GET /api/v1/files", s.requireUser(s.handleHostFileDownload))
	mux.HandleFunc("GET /api/v1/sessions", s.requireUser(s.handleSessions))
	mux.HandleFunc("GET /api/v1/sessions/{id}", s.requireUser(s.handleSessionDetail))
	mux.HandleFunc("GET /api/v1/sessions/{id}/files", s.requireUser(s.handleSessionFiles))
	mux.HandleFunc("GET /api/v1/sessions/{id}/queue", s.requireUser(s.handleQueueList))
	mux.HandleFunc("POST /api/v1/sessions/{id}/queue", s.requireUser(s.handleQueueAdd))
	mux.HandleFunc("DELETE /api/v1/sessions/{id}/queue", s.requireUser(s.handleQueueRemoveAll))
	mux.HandleFunc("PATCH /api/v1/sessions/{id}/queue/{itemId}", s.requireUser(s.handleQueueUpdate))
	mux.HandleFunc("DELETE /api/v1/sessions/{id}/queue/{itemId}", s.requireUser(s.handleQueueRemove))
	mux.HandleFunc("POST /api/v1/sessions/{id}/queue/{itemId}/retry", s.requireUser(s.handleQueueRetry))
	mux.HandleFunc("POST /api/v1/sessions/{id}/queue/{itemId}/steer", s.requireUser(s.handleQueueSteer))
	mux.HandleFunc("POST /api/v1/sessions/{id}/read", s.requireUser(s.handleSessionRead))
	mux.HandleFunc("GET /api/v1/push/config", s.requireUser(s.handlePushConfig))
	mux.HandleFunc("POST /api/v1/push/subscriptions", s.requireUser(s.handlePushSubscribe))
	mux.HandleFunc("DELETE /api/v1/push/subscriptions", s.requireUser(s.handlePushUnsubscribe))
	mux.HandleFunc("POST /api/v1/sessions/{id}/archive", s.requireUser(s.handleArchive))
	mux.HandleFunc("POST /api/v1/sessions/{id}/unarchive", s.requireUser(s.handleUnarchive))
	mux.HandleFunc("GET /api/v1/audit", s.requireUser(s.handleAuditList))
	mux.HandleFunc("POST /api/v1/assets", s.requireUser(s.limitUser(rateLimitScopeAssetUpload, s.rateLimits.AssetUpload)(s.handleAssetUpload)))
	mux.HandleFunc("POST /api/v1/connector/assets", s.requireConnector(s.limitConnector(rateLimitScopeAssetUpload, s.rateLimits.AssetUpload)(s.handleConnectorAssetUpload)))
	mux.HandleFunc("GET /api/v1/assets/{id}", s.requireUser(s.handleAssetMetadata))
	mux.HandleFunc("GET /api/v1/assets/{id}/content", s.handleAssetContent)
	mux.HandleFunc("DELETE /api/v1/assets/{id}", s.requireUser(s.handleAssetDelete))
	mux.HandleFunc("GET /api/v1/realtime", s.handleRealtime)
	mux.HandleFunc("GET /api/v1/connector/ws", s.handleConnectorWS)
	s.gateway.register(mux)
	// The legacy gateway prefix stays explicit instead of falling through to the
	// SPA fallback: /h and /h/* are 404, never proxied. Old bookmarks therefore
	// fail loudly instead of silently rendering the client.
	mux.HandleFunc("/h", http.NotFound)
	mux.HandleFunc("/h/", http.NotFound)
	mux.HandleFunc("/", s.handleStatic)
	return requestIDMiddleware(s.metrics.Middleware(corsMiddleware(mux, s.cfg.AllowedOrigins)))
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "service": "waystation", "time": time.Now().UTC()})
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.store.Pool().Ping(ctx); err != nil {
		writeError(w, http.StatusServiceUnavailable, "db_unavailable", "database is not ready", true, err.Error())
		return
	}
	redisErr := s.cache.Health(ctx)
	status := http.StatusOK
	if redisErr != nil {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{"ok": true, "database": true, "redis": redisErr == nil})
}

func (s *Server) handleMeta(w http.ResponseWriter, r *http.Request) {
	// WTP v2 is the only realtime protocol. The extra marks are transport/host
	// features that are not versioned with the conversation wire format.
	capabilities := append([]string{"host.desktop", "connector.wss"}, s.v2ServerCapabilities()...)
	writeJSON(w, http.StatusOK, map[string]any{
		"apiVersion": "v1", "protocolVersion": "v2",
		"capabilities": capabilities,
		"serverTime":   time.Now().UTC().Format(time.RFC3339),
		"google": map[string]any{
			"web":             strings.TrimSpace(s.cfg.GoogleClientID) != "",
			"desktopClientId": s.cfg.GoogleDesktopClientID,
		},
	})
}

type authRequest struct {
	Email       string `json:"email"`
	Password    string `json:"password"`
	DisplayName string `json:"displayName"`
	// InviteCode is required when WAYSTATION_REGISTRATION_MODE=invite.
	InviteCode string `json:"inviteCode"`
	DeviceID   string `json:"deviceId"`
	DeviceName string `json:"deviceName"`
	Platform   string `json:"platform"`
}

// registrationInviteOnly reports whether sign-ups need a server-issued code.
func (s *Server) registrationInviteOnly() bool {
	return s.cfg.RegistrationMode == "invite"
}

// registrationClosed reports whether the configured account cap is reached.
func (s *Server) registrationClosed(ctx context.Context) bool {
	if s.cfg.MaxUsers <= 0 {
		return false
	}
	count, err := s.store.CountUsers(ctx)
	if err != nil {
		s.requestLogger(ctx).Warn("count users", "error", err)
		return false
	}
	return count >= s.cfg.MaxUsers
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	var req authRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error(), false, "")
		return
	}
	email, err := normalizeEmail(req.Email)
	if err != nil || len(req.Password) < 8 {
		writeError(w, http.StatusBadRequest, "invalid_credentials", "email is invalid or password is shorter than 8 characters", false, "")
		return
	}
	inviteCode := NormalizeRegistrationCode(req.InviteCode)
	if s.registrationInviteOnly() && inviteCode == "" {
		writeError(w, http.StatusForbidden, "registration_invite_required", "registration requires an invite code", false, "")
		return
	}
	if s.registrationClosed(r.Context()) {
		writeError(w, http.StatusForbidden, "registration_closed", "registration is closed", false, "")
		return
	}
	hash, err := s.hasher.Hash(req.Password)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "could not hash password", false, "")
		return
	}
	displayName := strings.TrimSpace(req.DisplayName)
	if displayName == "" {
		displayName = strings.Split(email, "@")[0]
	}
	codeHash := ""
	if s.registrationInviteOnly() {
		codeHash = HashToken(inviteCode)
	}
	user, err := s.store.CreateUserWithCode(r.Context(), email, hash, displayName, codeHash, s.cfg.MaxUsers)
	switch {
	case errors.Is(err, ErrRegistrationCodeInvalid):
		writeError(w, http.StatusForbidden, "registration_code_invalid", "invite code is invalid, expired or already used", false, "")
		return
	case errors.Is(err, ErrRegistrationClosed):
		writeError(w, http.StatusForbidden, "registration_closed", "registration is closed", false, "")
		return
	case errors.Is(err, ErrConflict):
		writeError(w, http.StatusConflict, "email_exists", "an account with this email already exists", false, "")
		return
	case err != nil:
		s.requestLogger(r.Context()).Error("register user", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not create account", false, "")
		return
	}
	device, err := s.store.UpsertViewerDevice(r.Context(), user.ID, req.DeviceID, req.DeviceName, req.Platform)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "could not register viewer device", false, "")
		return
	}
	user = s.finishRegistration(r.Context(), user)
	s.audit(r.Context(), user.ID, auditActionRegister, "user", user.ID, map[string]any{"via": "api"}, r)
	s.issueAuth(w, r, user, device, http.StatusCreated)
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req authRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error(), false, "")
		return
	}
	user, err := s.store.GetUserByEmail(r.Context(), req.Email)
	if err != nil || user.PasswordHash == "" || !s.hasher.Verify(user.PasswordHash, req.Password) {
		s.audit(r.Context(), "", auditActionLoginFailed, "user", "", nil, r)
		writeError(w, http.StatusUnauthorized, "invalid_credentials", "email or password is incorrect", false, "")
		return
	}
	device, err := s.store.UpsertViewerDevice(r.Context(), user.ID, req.DeviceID, req.DeviceName, req.Platform)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "could not register viewer device", false, "")
		return
	}
	s.audit(r.Context(), user.ID, auditActionLogin, "user", user.ID, map[string]any{"via": "password"}, r)
	s.issueAuth(w, r, user, device, http.StatusOK)
}

func (s *Server) issueAuth(w http.ResponseWriter, r *http.Request, user User, device Device, status int) {
	accessToken, refreshToken, err := s.newSessionTokens(r.Context(), user, device)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "could not issue token", false, "")
		return
	}
	s.setAuthCookies(w, r, accessToken, refreshToken)
	writeJSON(w, status, map[string]any{
		"accessToken": accessToken,
		"expiresIn":   int(s.cfg.AccessTTL.Seconds()),
		"user":        publicUser(user),
		"device":      publicDevice(device),
	})
	s.triggerRefreshTokenCleanup()
}

func (s *Server) newSessionTokens(ctx context.Context, user User, device Device) (string, string, error) {
	accessToken, err := s.auth.Issue(user.ID, user.Email, device.ID)
	if err != nil {
		return "", "", err
	}
	refreshToken, err := s.store.CreateRefreshToken(ctx, user.ID, device.ID, s.cfg.RefreshTTL)
	if err != nil {
		return "", "", err
	}
	return accessToken, refreshToken, nil
}

func (s *Server) handleRefresh(w http.ResponseWriter, r *http.Request) {
	refreshToken := refreshTokenFromRequest(r)
	if refreshToken == "" {
		s.clearAuthCookies(w)
		writeError(w, http.StatusUnauthorized, "invalid_refresh_token", "refresh token is invalid or expired", false, "")
		return
	}
	rotation, err := s.store.RotateRefreshToken(r.Context(), refreshToken, s.cfg.RefreshTTL, s.cfg.RefreshGrace)
	if errors.Is(err, ErrUnauthorized) {
		s.clearAuthCookies(w)
		writeError(w, http.StatusUnauthorized, "invalid_refresh_token", "refresh token is invalid or expired", false, "")
		return
	}
	if err != nil {
		s.requestLogger(r.Context()).Error("rotate refresh token", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not refresh session", true, "")
		return
	}
	revokeOrphan := func() {
		if err := s.store.RevokeRefreshFamily(r.Context(), rotation.Token); err != nil {
			s.requestLogger(r.Context()).Error("revoke orphaned refresh family", "error", err)
		}
	}
	user, err := s.store.GetUserByID(r.Context(), rotation.UserID)
	if err != nil {
		revokeOrphan()
		s.clearAuthCookies(w)
		writeError(w, http.StatusUnauthorized, "invalid_refresh_token", "refresh token is invalid or expired", false, "")
		return
	}
	device, err := s.store.GetDevice(r.Context(), rotation.UserID, rotation.DeviceID)
	if err != nil {
		revokeOrphan()
		s.clearAuthCookies(w)
		writeError(w, http.StatusUnauthorized, "invalid_refresh_token", "refresh token is invalid or expired", false, "")
		return
	}
	accessToken, err := s.auth.Issue(user.ID, user.Email, device.ID)
	if err != nil {
		revokeOrphan()
		s.clearAuthCookies(w)
		writeError(w, http.StatusInternalServerError, "internal", "could not issue token", false, "")
		return
	}
	s.setAuthCookies(w, r, accessToken, rotation.Token)
	writeJSON(w, http.StatusOK, map[string]any{
		"accessToken": accessToken,
		"expiresIn":   int(s.cfg.AccessTTL.Seconds()),
		"user":        publicUser(user),
		"device":      publicDevice(device),
	})
	s.triggerRefreshTokenCleanup()
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	userID := s.auditLogoutUserID(r.Context(), r)
	if refreshToken := refreshTokenFromRequest(r); refreshToken != "" {
		if err := s.store.RevokeRefreshFamily(r.Context(), refreshToken); err != nil {
			s.requestLogger(r.Context()).Error("revoke refresh family", "error", err)
			s.clearAuthCookies(w)
			writeError(w, http.StatusInternalServerError, "logout_failed", "could not revoke session", true, "")
			return
		}
	}
	if userID != "" {
		s.audit(r.Context(), userID, auditActionLogout, "user", userID, nil, r)
	}
	s.clearAuthCookies(w)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func refreshTokenFromRequest(r *http.Request) string {
	cookie, err := r.Cookie("ws_refresh")
	if err != nil {
		return ""
	}
	return cookie.Value
}

func (s *Server) setRuntimeStatus(status *waystationv2.RuntimeStatusFrame) {
	if status == nil || strings.TrimSpace(status.GetSessionId()) == "" {
		return
	}
	copy := &waystationv2.RuntimeStatusFrame{
		SessionId: status.GetSessionId(), TurnId: status.GetTurnId(),
		State: strings.TrimSpace(status.GetState()), Reason: status.GetReason(),
		UpdatedAtUnixMs: status.GetUpdatedAtUnixMs(), Source: status.GetSource(),
	}
	if copy.UpdatedAtUnixMs == 0 {
		copy.UpdatedAtUnixMs = time.Now().UnixMilli()
	}
	if copy.Source == "" {
		copy.Source = "connector"
	}
	s.runtimeMu.Lock()
	s.runtime[copy.SessionId] = copy
	s.runtimeMu.Unlock()
}

func (s *Server) runtimeStatus(sessionID string) *waystationv2.RuntimeStatusFrame {
	s.runtimeMu.RLock()
	status := s.runtime[sessionID]
	s.runtimeMu.RUnlock()
	if status == nil {
		return nil
	}
	return &waystationv2.RuntimeStatusFrame{
		SessionId: status.SessionId, TurnId: status.TurnId, State: status.State,
		Reason: status.Reason, UpdatedAtUnixMs: status.UpdatedAtUnixMs, Source: status.Source,
	}
}

func (s *Server) runtimeStatusView(sessionID string) *RuntimeStatusView {
	status := s.runtimeStatus(sessionID)
	if status == nil {
		return nil
	}
	updated := ""
	if status.GetUpdatedAtUnixMs() > 0 {
		updated = time.UnixMilli(status.GetUpdatedAtUnixMs()).UTC().Format(time.RFC3339Nano)
	}
	return &RuntimeStatusView{State: status.GetState(), Reason: status.GetReason(), UpdatedAt: updated, Source: status.GetSource()}
}

// isTauriOrigin identifies the desktop/mobile WebView. Tauri serves the app
// from http(s)://tauri.localhost, which is cross-site to the API origin, so a
// SameSite=Lax refresh cookie is never sent by the WebView. Desktop sessions
// need a SameSite=None cross-site cookie policy.
func isTauriOrigin(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return false
	}
	switch {
	case strings.EqualFold(parsed.Scheme, "tauri") && strings.EqualFold(parsed.Host, "localhost"):
		return true
	case strings.EqualFold(parsed.Scheme, "http") && strings.EqualFold(parsed.Host, "tauri.localhost"):
		return true
	case strings.EqualFold(parsed.Scheme, "https") && strings.EqualFold(parsed.Host, "tauri.localhost"):
		return true
	default:
		return false
	}
}

func (s *Server) authCookiePolicy(r *http.Request) (secure bool, sameSite http.SameSite) {
	if isTauriOrigin(r) {
		return true, http.SameSiteNoneMode
	}
	return s.secureCookie(), http.SameSiteLaxMode
}

func (s *Server) setAuthCookies(w http.ResponseWriter, r *http.Request, accessToken, refreshToken string) {
	secure, sameSite := s.authCookiePolicy(r)
	http.SetCookie(w, &http.Cookie{
		Name: "ws_session", Value: accessToken, Path: "/", MaxAge: int(s.cfg.AccessTTL.Seconds()),
		HttpOnly: true, Secure: secure, SameSite: sameSite,
	})
	http.SetCookie(w, &http.Cookie{
		Name: "ws_refresh", Value: refreshToken, Path: "/", MaxAge: int(s.cfg.RefreshTTL.Seconds()),
		HttpOnly: true, Secure: secure, SameSite: sameSite,
	})
}

func (s *Server) clearAuthCookies(w http.ResponseWriter) {
	for _, name := range []string{"ws_session", "ws_refresh"} {
		http.SetCookie(w, &http.Cookie{
			Name: name, Value: "", Path: "/", MaxAge: -1,
			HttpOnly: true, Secure: s.secureCookie(), SameSite: http.SameSiteLaxMode,
		})
	}
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request, user User) {
	locale, err := s.store.UserLocale(r.Context(), user.ID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		s.requestLogger(r.Context()).Warn("read user locale", "user_id", user.ID, "error", err)
	}
	if locale == "" {
		locale = defaultLocaleFromRequest(r)
		if err := s.store.SetUserLocale(r.Context(), user.ID, locale); err != nil {
			s.requestLogger(r.Context()).Warn("persist default user locale", "user_id", user.ID, "error", err)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": publicUserWithLocale(user, locale)})
}

// handleUpdateMe persists the account-level language choice. Only the two
// shipped UI locales are accepted; the value is shared by every client.
func (s *Server) handleUpdateMe(w http.ResponseWriter, r *http.Request, user User) {
	var req struct {
		Locale string `json:"locale"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error(), false, "")
		return
	}
	locale := strings.ToLower(strings.TrimSpace(req.Locale))
	if locale != "zh" && locale != "en" {
		writeError(w, http.StatusBadRequest, "invalid_locale", "locale must be zh or en", false, "")
		return
	}
	if err := s.store.SetUserLocale(r.Context(), user.ID, locale); err != nil {
		writeError(w, http.StatusInternalServerError, "locale_update_failed", "could not update locale", true, "")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": publicUserWithLocale(user, locale)})
}

// defaultLocaleFromRequest prefers an edge-provided country code, then the
// browser language. Mainland China defaults to Simplified Chinese; every
// other region defaults to English.
func defaultLocaleFromRequest(r *http.Request) string {
	country := strings.ToUpper(strings.TrimSpace(r.Header.Get("X-Geo-Country")))
	if country == "" {
		country = strings.ToUpper(strings.TrimSpace(r.Header.Get("CF-IPCountry")))
	}
	if country != "" {
		if country == "CN" {
			return "zh"
		}
		return "en"
	}
	for _, part := range strings.Split(r.Header.Get("Accept-Language"), ",") {
		tag := strings.ToLower(strings.TrimSpace(strings.SplitN(part, ";", 2)[0]))
		if strings.HasPrefix(tag, "zh") {
			return "zh"
		}
		if tag != "" {
			return "en"
		}
	}
	return "en"
}

// finishRegistration applies the instance's verification policy to a newly
// created account. Without SMTP, self-hosted deployments auto-verify so the
// first user can create a Host/Connector immediately; with SMTP the normal
// one-time email link flow is kept.
func (s *Server) finishRegistration(ctx context.Context, user User) User {
	if s.cfg.RequireEmailVerification {
		if err := s.sendEmailVerification(ctx, user); err != nil {
			// Account creation and login still succeed. The user can resend after
			// fixing delivery; failed one-time tokens are discarded by the helper.
			logEmailVerificationFailure(s.requestLogger(ctx), "register", user.ID, err)
		}
		return user
	}
	verifiedAt, err := s.store.MarkEmailVerified(ctx, user.ID)
	if err != nil {
		s.requestLogger(ctx).Warn("auto-verify registration failed", "user", user.ID, "error", err)
		return user
	}
	user.EmailVerifiedAt = &verifiedAt
	return user
}

func (s *Server) sendEmailVerification(ctx context.Context, user User) error {
	token, err := s.store.CreateEmailVerification(ctx, user.ID, emailVerificationTTL, emailVerificationCooldown)
	if err != nil {
		return err
	}
	link, err := verificationLink(s.cfg.PublicURL, token)
	if err != nil {
		_ = s.store.DiscardEmailVerification(ctx, token)
		return err
	}
	if err := s.emailDelivery.SendVerification(ctx, user.Email, link); err != nil {
		_ = s.store.DiscardEmailVerification(ctx, token)
		return fmt.Errorf("%w: %v", errEmailDelivery, err)
	}
	return nil
}

func (s *Server) handleResendEmailVerification(w http.ResponseWriter, r *http.Request, user User) {
	err := s.sendEmailVerification(r.Context(), user)
	switch {
	case errors.Is(err, ErrAlreadyVerified):
		writeError(w, http.StatusConflict, "email_already_verified", "email is already verified", false, "")
	case errors.Is(err, ErrRateLimited):
		w.Header().Set("Retry-After", fmt.Sprintf("%d", int(emailVerificationCooldown.Seconds())))
		writeError(w, http.StatusTooManyRequests, "verification_rate_limited", "email verification was requested recently", true, "")
	case errors.Is(err, errEmailDelivery):
		logEmailVerificationFailure(s.requestLogger(r.Context()), "resend", user.ID, err)
		writeError(w, http.StatusBadGateway, "email_delivery_failed", "could not deliver verification email", true, "")
	case err != nil:
		s.requestLogger(r.Context()).Error("create email verification", "user_id", user.ID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not send verification email", true, "")
	default:
		writeJSON(w, http.StatusAccepted, map[string]any{
			"ok": true, "expiresIn": int(emailVerificationTTL.Seconds()),
			"resendAfterSeconds": int(emailVerificationCooldown.Seconds()),
		})
	}
}

func logEmailVerificationFailure(logger *slog.Logger, stage, userID string, err error) {
	// SMTP errors can echo the recipient address in server responses. Keep
	// delivery logs free of both the address and the one-time link.
	if errors.Is(err, errEmailDelivery) {
		logger.Error("email verification delivery failed", "stage", stage, "user_id", userID, "category", "delivery")
		return
	}
	logger.Error("email verification failed", "stage", stage, "user_id", userID, "error", err)
}

func (s *Server) handleVerifyEmail(w http.ResponseWriter, r *http.Request) {
	status := "success"
	userID, err := s.store.VerifyEmailUser(r.Context(), r.URL.Query().Get("token"))
	if err != nil {
		if !errors.Is(err, ErrUnauthorized) {
			s.requestLogger(r.Context()).Error("verify email", "error", err)
			status = "error"
		} else {
			status = "invalid"
		}
	} else if userID != "" {
		s.audit(r.Context(), userID, auditActionEmailVerified, "user", userID, nil, r)
	}
	target, err := verificationResultURL(s.cfg.PublicURL, status)
	if err != nil {
		s.requestLogger(r.Context()).Error("build email verification redirect", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not complete email verification", true, "")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, target, http.StatusFound)
}

func (s *Server) secureCookie() bool { return strings.HasPrefix(s.cfg.PublicURL, "https://") }

func publicUser(u User) map[string]any {
	return publicUserWithLocale(u, "")
}

func publicUserWithLocale(u User, locale string) map[string]any {
	out := map[string]any{
		"id": u.ID, "email": u.Email, "displayName": u.DisplayName,
		"emailVerified": u.EmailVerifiedAt != nil,
	}
	if locale != "" {
		out["locale"] = locale
	}
	return out
}

func publicDevice(d Device) map[string]any {
	return map[string]any{"id": d.ID, "name": d.Name, "platform": d.Platform, "role": d.Role}
}

type userHandler func(http.ResponseWriter, *http.Request, User)

// connectorHandler is an HTTP handler authenticated by a Connector token. It
// deliberately receives the paired Connector and Device so handlers can bind
// writes to both the owning user and the host that produced them.
type connectorHandler func(http.ResponseWriter, *http.Request, Connector, Device)

func (s *Server) requireUser(next userHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, err := s.userFromRequest(r)
		if err != nil {
			writeError(w, http.StatusUnauthorized, "unauthenticated", "authentication required", false, "")
			return
		}
		next(w, r, user)
	}
}

// requireConnector authenticates only Connector tokens, never viewer access
// tokens or cookies. The token is accepted from the Authorization header
// alone so asset uploads cannot leak credentials through URLs or logs.
func (s *Server) requireConnector(next connectorHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := connectorTokenFromRequest(r)
		if token == "" {
			writeError(w, http.StatusUnauthorized, "unauthenticated", "connector token required", false, "")
			return
		}
		connector, device, err := s.store.ConnectorByToken(r.Context(), token)
		if err != nil {
			writeError(w, http.StatusUnauthorized, "unauthenticated", "connector token is invalid", false, "")
			return
		}
		next(w, r, connector, device)
	}
}

func connectorTokenFromRequest(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
}

func (s *Server) userFromRequest(r *http.Request) (User, error) {
	token := ""
	if cookie, err := r.Cookie("ws_session"); err == nil {
		token = cookie.Value
	}
	if token == "" {
		auth := r.Header.Get("Authorization")
		if strings.HasPrefix(auth, "Bearer ") {
			token = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		}
	}
	if token == "" {
		return User{}, ErrUnauthorized
	}
	claims, err := s.auth.Parse(token)
	if err != nil {
		return User{}, err
	}
	if err := s.verifyAccessDevice(r.Context(), claims); err != nil {
		return User{}, err
	}
	return s.store.GetUserByID(r.Context(), claims.UserID)
}

// verifyAccessDevice binds an access token to its claimed device and rejects
// tokens whose device row has been revoked. Tokens without a device claim
// (pre-device legacy tokens) remain accepted; every token issued by login or
// refresh carries the device id.
func (s *Server) verifyAccessDevice(ctx context.Context, claims Claims) error {
	if strings.TrimSpace(claims.DeviceID) == "" {
		return nil
	}
	device, err := s.store.GetDevice(ctx, claims.UserID, claims.DeviceID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return ErrUnauthorized
		}
		return err
	}
	if device.RevokedAt != nil {
		return ErrUnauthorized
	}
	return nil
}

func (s *Server) deviceFromRequest(r *http.Request, userID string) (Device, error) {
	id := r.Header.Get("X-Waystation-Device")
	if id == "" {
		return Device{}, ErrNotFound
	}
	return s.store.GetDevice(r.Context(), userID, id)
}

func (s *Server) handlePairingCode(w http.ResponseWriter, r *http.Request, user User) {
	if user.EmailVerifiedAt == nil {
		writeError(w, http.StatusForbidden, "email_verification_required", "verify your email before creating a Host", false, "")
		return
	}
	code, err := s.store.CreatePairingCode(r.Context(), user.ID, s.cfg.PairingTTL)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "could not create pairing code", false, "")
		return
	}
	s.audit(r.Context(), user.ID, auditActionPairingCodeCreate, "pairing_code", "", map[string]any{
		"expiresInSeconds": int(s.cfg.PairingTTL.Seconds()),
	}, r)
	writeJSON(w, http.StatusCreated, map[string]any{"code": code, "expiresIn": int(s.cfg.PairingTTL.Seconds())})
}

type pairRequest struct {
	Code       string `json:"code"`
	DeviceID   string `json:"deviceId"`
	DeviceName string `json:"deviceName"`
	Hostname   string `json:"hostname"`
	Platform   string `json:"platform"`
	Version    string `json:"version"`
	HostKind   string `json:"hostKind"`
}

func (s *Server) handleConnectorPair(w http.ResponseWriter, r *http.Request) {
	var req pairRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error(), false, "")
		return
	}
	if req.DeviceID == "" {
		req.DeviceID = newID()
	}
	device, connector, token, err := s.store.PairConnector(r.Context(), req.Code, req.DeviceID, req.DeviceName, req.Hostname, req.Platform, req.Version, req.HostKind)
	if errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrConflict) {
		writeError(w, http.StatusUnauthorized, "invalid_pairing_code", "pairing code is invalid, expired, or already used", false, "")
		return
	}
	if err != nil {
		s.requestLogger(r.Context()).Error("pair connector", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not pair connector", false, "")
		return
	}
	s.audit(r.Context(), device.UserID, auditActionConnectorPair, "host", device.ID, map[string]any{
		"connectorId": connector.ID, "hostKind": device.HostKind,
	}, r)
	writeJSON(w, http.StatusOK, map[string]any{
		"connectorId": connector.ID, "deviceId": device.ID, "userId": device.UserID,
		"token": token, "hostKind": device.HostKind,
	})
}

func (s *Server) handleHosts(w http.ResponseWriter, r *http.Request, user User) {
	hosts, err := s.store.ListHosts(r.Context(), user.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "could not load hosts", false, "")
		return
	}
	for i := range hosts {
		hosts[i].Online = s.hostOnline(hosts[i].ID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"hosts": hosts})
}

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request, user User) {
	query := r.URL.Query()
	hostID := query.Get("hostId")
	search := strings.TrimSpace(query.Get("query"))
	if search == "" {
		search = strings.TrimSpace(query.Get("q"))
	}
	limit := parseListLimit(query.Get("limit"), defaultSessionListLimit, maxSessionListLimit)
	sessions, nextCursor, err := s.store.ListSessions(r.Context(), user.ID, hostID, search, limit, query.Get("cursor"))
	if errors.Is(err, ErrInvalidCursor) {
		writeError(w, http.StatusBadRequest, "invalid_request", "cursor is invalid", false, "")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "could not load sessions", false, "")
		return
	}
	for index := range sessions {
		sessions[index].Runtime = s.runtimeStatusView(sessions[index].ID)
	}
	body := map[string]any{"sessions": sessions}
	if nextCursor != "" {
		body["nextCursor"] = nextCursor
	}
	writeJSON(w, http.StatusOK, body)
}

// handleSessionRead advances the shared read cursor for one session. The body
// carries the highest timeline seq the client has applied; omitted/negative
// values are rejected instead of guessing so a bug cannot mark future content
// read by accident.
func (s *Server) handleSessionRead(w http.ResponseWriter, r *http.Request, user User) {
	sessionID := r.PathValue("id")
	if sessionID == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "session id is required", false, "")
		return
	}
	var req struct {
		Seq *int64 `json:"seq"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error(), false, "")
		return
	}
	if req.Seq == nil || *req.Seq < 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "seq must be a non-negative integer", false, "")
		return
	}
	if resolved, err := s.store.ResolveSessionID(r.Context(), user.ID, sessionID); err == nil {
		sessionID = resolved
	}
	latestSeq, lastReadSeq, err := s.markSessionRead(r.Context(), user.ID, sessionID, *req.Seq)
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, "session_not_found", "session does not exist", false, "")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "could not update read cursor", false, "")
		return
	}
	unread := latestSeq > lastReadSeq
	if meaningful, unreadErr := s.store.SessionHasUnread(r.Context(), sessionID, lastReadSeq); unreadErr == nil {
		unread = meaningful
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "sessionId": sessionID, "lastReadSeq": lastReadSeq,
		"latestSeq": latestSeq, "unread": unread,
	})
}

// markSessionRead coalesces read-cursor writes to at most one per session per
// readMarkDebounce window. Cached values are clamped exactly like the SQL does,
// so a skipped write still answers with a monotonic cursor.
func (s *Server) markSessionRead(ctx context.Context, userID, sessionID string, seq int64) (int64, int64, error) {
	if resolved, err := s.store.ResolveSessionID(ctx, userID, sessionID); err == nil {
		sessionID = resolved
	}
	key := userID + "\x00" + sessionID
	now := time.Now()
	s.readMu.Lock()
	mark, cached := s.readCache[key]
	if cached && now.Sub(mark.at) < readMarkDebounce && seq <= mark.lastRead {
		// A duplicate or regressive ack (two tabs, a retry) cannot move the
		// cursor; answer from the cache without touching the row.
		s.readMu.Unlock()
		return mark.latest, mark.lastRead, nil
	}
	s.readMu.Unlock()
	latest, lastRead, err := s.store.MarkSessionRead(ctx, userID, sessionID, seq)
	if err != nil {
		return latest, lastRead, err
	}
	s.readMu.Lock()
	if len(s.readCache) > 4096 {
		s.readCache = map[string]readMark{}
	}
	s.readCache[key] = readMark{at: now, latest: latest, lastRead: lastRead}
	s.readMu.Unlock()
	return latest, lastRead, nil
}

// canonicalSessionID follows a legacy session alias. It is used at API entry
// points so bookmarks/open tabs from before the Harness migration keep
// addressing the canonical session row.
func (s *Server) canonicalSessionID(ctx context.Context, userID, sessionID string) string {
	if resolved, err := s.store.ResolveSessionID(ctx, userID, sessionID); err == nil {
		return resolved
	}
	return sessionID
}

func (s *Server) handleArchive(w http.ResponseWriter, r *http.Request, user User) {
	s.setArchived(w, r, user, true)
}

func (s *Server) handleUnarchive(w http.ResponseWriter, r *http.Request, user User) {
	s.setArchived(w, r, user, false)
}

func (s *Server) setArchived(w http.ResponseWriter, r *http.Request, user User, archived bool) {
	id := r.PathValue("id")
	if err := s.store.SetArchived(r.Context(), user.ID, id, archived); err != nil {
		writeError(w, http.StatusNotFound, "session_not_found", "session does not exist", false, "")
		return
	}
	action := auditActionSessionUnarchive
	if archived {
		action = auditActionSessionArchive
	}
	s.audit(r.Context(), user.ID, action, "session", id, nil, r)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "archived": archived})
}

func (s *Server) handleGoogleStart(w http.ResponseWriter, r *http.Request) {
	if s.oauth == nil {
		writeError(w, http.StatusNotImplemented, "google_not_configured", "Google OAuth is not configured", false, "")
		return
	}
	// The PKCE parameters are optional: without them this is the original
	// browser flow that ends on the 8-character code page.
	mobileRequest, mobile, err := appOAuthStartRequest(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_app_oauth_request", err.Error(), false, "")
		return
	}
	state, err := RandomToken(24)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "could not start OAuth", false, "")
		return
	}
	verifier := oauth2.GenerateVerifier()
	nonce, err := RandomToken(32)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "could not start OAuth", false, "")
		return
	}
	s.clearOAuthStateCookies(w)
	s.clearOAuthLinkCookie(w)
	for _, cookie := range []struct {
		name  string
		value string
	}{
		{oauthStateCookie, state},
		{oauthVerifierCookie, verifier},
		{oauthNonceCookie, nonce},
	} {
		http.SetCookie(w, &http.Cookie{
			Name: cookie.name, Value: cookie.value, Path: "/api/v1/auth/google", MaxAge: int(oauthFlowTTL.Seconds()),
			HttpOnly: true, Secure: s.secureCookie(), SameSite: http.SameSiteLaxMode,
		})
	}
	if platform := requestedAppPlatform(r); platform != "" {
		s.setOAuthAppCookie(w, platform)
	} else {
		s.clearOAuthAppCookie(w)
	}
	if mobile {
		s.setAppOAuthRequestCookie(w, mobileRequest)
	} else {
		s.clearAppOAuthRequestCookie(w)
	}
	authURL := s.oauth.AuthCodeURL(state, oauth2.AccessTypeOnline, oauth2.S256ChallengeOption(verifier), oauth2.SetAuthURLParam("nonce", nonce))
	http.Redirect(w, r, authURL, http.StatusFound)
}

func (s *Server) handleGoogleCallback(w http.ResponseWriter, r *http.Request) {
	appPlatform := s.oauthAppPlatform(r)
	if s.oauth == nil {
		writeError(w, http.StatusNotImplemented, "google_not_configured", "Google OAuth is not configured", false, "")
		return
	}
	stateCookie, stateErr := r.Cookie(oauthStateCookie)
	verifierCookie, verifierErr := r.Cookie(oauthVerifierCookie)
	nonceCookie, nonceErr := r.Cookie(oauthNonceCookie)
	// Queue deletion before any response is written so every callback path,
	// including failures, clears the one-time flow cookies.
	s.clearOAuthStateCookies(w)

	if stateErr != nil || stateCookie.Value == "" || stateCookie.Value != r.URL.Query().Get("state") {
		writeError(w, http.StatusBadRequest, "invalid_oauth_state", "OAuth state is invalid", false, "")
		return
	}
	if verifierErr != nil || verifierCookie.Value == "" {
		writeError(w, http.StatusBadRequest, "invalid_oauth_verifier", "OAuth PKCE verifier is missing", false, "")
		return
	}
	if nonceErr != nil || nonceCookie.Value == "" {
		writeError(w, http.StatusBadRequest, "invalid_oauth_nonce", "OAuth nonce is missing", false, "")
		return
	}
	token, err := s.oauth.Exchange(r.Context(), r.URL.Query().Get("code"), oauth2.VerifierOption(verifierCookie.Value))
	if err != nil {
		writeError(w, http.StatusUnauthorized, "oauth_exchange_failed", "Google OAuth exchange failed", false, "")
		return
	}
	rawIDToken, _ := token.Extra("id_token").(string)
	if strings.TrimSpace(rawIDToken) == "" {
		writeError(w, http.StatusUnauthorized, "oauth_id_token_missing", "Google ID token is missing", false, "")
		return
	}

	verifyCtx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	verifier, err := s.googleTokenVerifier(verifyCtx)
	if err != nil {
		cancel()
		s.requestLogger(r.Context()).Warn("google id token verifier unavailable", "error", err)
		writeError(w, http.StatusServiceUnavailable, "oauth_provider_unavailable", "Google OIDC provider is unavailable", true, "")
		return
	}
	identity, err := verifier.Verify(verifyCtx, rawIDToken)
	cancel()
	if err != nil {
		// Never log the raw id_token, nonce, or email here.
		s.requestLogger(r.Context()).Warn("google id token verification failed")
		writeError(w, http.StatusUnauthorized, "oauth_id_token_invalid", "Google ID token is invalid", false, "")
		return
	}
	if !validGoogleNonce(nonceCookie.Value, identity.Nonce) {
		writeError(w, http.StatusUnauthorized, "invalid_oauth_nonce", "OAuth nonce is invalid", false, "")
		return
	}
	if !identity.EmailVerified {
		writeError(w, http.StatusUnauthorized, "google_email_unverified", "Google account email must be verified", false, "")
		return
	}
	if identity.Sub == "" || identity.Email == "" {
		writeError(w, http.StatusUnauthorized, "oauth_id_token_invalid", "Google ID token is missing required claims", false, "")
		return
	}
	newAccount := false
	if _, err := s.store.GetOAuthUser(r.Context(), "google", identity.Sub); errors.Is(err, ErrNotFound) {
		if _, err := s.store.GetUserByEmail(r.Context(), identity.Email); errors.Is(err, ErrNotFound) {
			newAccount = true
		}
	}
	if newAccount {
		publicURL := strings.TrimRight(s.cfg.PublicURL, "/")
		if s.registrationInviteOnly() {
			http.Redirect(w, r, publicURL+"/register?error=invite_only", http.StatusFound)
			return
		}
		if s.registrationClosed(r.Context()) {
			http.Redirect(w, r, publicURL+"/register?error=registration_closed", http.StatusFound)
			return
		}
	}
	login, err := s.resolveGoogleLogin(r.Context(), identity)
	if err != nil {
		s.requestLogger(r.Context()).Error("google account", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not create account", false, "")
		return
	}
	if login.LinkRequired {
		challenge, err := s.store.CreateOAuthLinkChallenge(r.Context(), login.User.ID, "google", identity.Sub, identity.Email, oauthLinkTTL)
		if err != nil {
			s.requestLogger(r.Context()).Error("create google link challenge", "error", err)
			writeError(w, http.StatusInternalServerError, "internal", "could not start account link", false, "")
			return
		}
		s.setOAuthLinkCookie(w, challenge)
		http.Redirect(w, r, strings.TrimRight(s.cfg.PublicURL, "/")+"/auth/google/link", http.StatusFound)
		return
	}
	user := login.User
	if appPlatform != "" {
		// A PKCE hand-off takes precedence: the browser is redirected straight
		// back to the app instead of showing the 8-character code page.
		if target, ok := s.appOAuthDeepLink(w, r, user.ID); ok {
			s.requestLogger(r.Context()).Info("google mobile hand-off", "user_id", user.ID)
			// The target carries a one-time code; keep it out of caches and the
			// referrer header of whatever page the browser loads next.
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Referrer-Policy", "no-referrer")
			http.Redirect(w, r, target, http.StatusFound)
			return
		}
		code, err := s.appCodes.issueCode(user.ID, appPlatform, appHandoffCodeTTL)
		if err != nil {
			s.requestLogger(r.Context()).Error("google app handoff", "error", err)
			writeError(w, http.StatusInternalServerError, "internal", "could not complete sign in", true, "")
			return
		}
		s.clearAppOAuthRequestCookie(w)
		s.clearOAuthAppCookie(w)
		s.clearOAuthLinkCookie(w)
		http.Redirect(w, r, strings.TrimRight(s.cfg.PublicURL, "/")+appCompletePath+"?code="+url.QueryEscape(code), http.StatusFound)
		return
	}
	device, err := s.store.UpsertViewerDevice(r.Context(), user.ID, "", "Web", "web")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "could not register viewer device", false, "")
		return
	}
	accessToken, refreshToken, err := s.newSessionTokens(r.Context(), user, device)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "could not issue token", false, "")
		return
	}
	s.clearOAuthLinkCookie(w)
	s.setAuthCookies(w, r, accessToken, refreshToken)
	s.triggerRefreshTokenCleanup()
	s.audit(r.Context(), user.ID, auditActionLogin, "user", user.ID, map[string]any{"provider": "google", "via": "web"}, r)
	http.Redirect(w, r, strings.TrimRight(s.cfg.PublicURL, "/")+"/", http.StatusFound)
}

func (s *Server) resolveGoogleLogin(ctx context.Context, info googleIdentity) (OAuthLogin, error) {
	login, err := s.store.ResolveOAuthLogin(ctx, "google", info.Sub, info.Email, info.Name)
	if err == nil || !errors.Is(err, ErrConflict) {
		return login, err
	}
	// A concurrent callback may have created the identity or account first.
	if user, lookupErr := s.store.GetOAuthUser(ctx, "google", info.Sub); lookupErr == nil {
		return OAuthLogin{User: user}, nil
	}
	if user, lookupErr := s.store.GetUserByEmail(ctx, info.Email); lookupErr == nil {
		return OAuthLogin{User: user, LinkRequired: true}, nil
	}
	return OAuthLogin{}, err
}

func (s *Server) handleGoogleLink(w http.ResponseWriter, r *http.Request, user User) {
	challenge := ""
	if cookie, err := r.Cookie(oauthLinkCookie); err == nil {
		challenge = cookie.Value
	}
	if challenge == "" {
		s.clearOAuthCookies(w)
		writeError(w, http.StatusBadRequest, "invalid_oauth_link", "Google account link is invalid or expired", false, "")
		return
	}
	linked, err := s.store.ConfirmOAuthLink(r.Context(), challenge, user.ID)
	switch {
	case errors.Is(err, ErrUnauthorized):
		s.clearOAuthCookies(w)
		writeError(w, http.StatusBadRequest, "invalid_oauth_link", "Google account link is invalid or expired", false, "")
	case errors.Is(err, ErrForbidden):
		writeError(w, http.StatusForbidden, "oauth_link_mismatch", "this Google account link belongs to a different account", false, "")
	case errors.Is(err, ErrConflict):
		s.clearOAuthCookies(w)
		writeError(w, http.StatusConflict, "oauth_identity_conflict", "this Google identity is already linked to another account", false, "")
	case err != nil:
		s.requestLogger(r.Context()).Error("confirm google link", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not link Google account", true, "")
	default:
		s.clearOAuthCookies(w)
		s.audit(r.Context(), user.ID, auditActionGoogleLink, "user", user.ID, map[string]any{"provider": "google", "via": "api"}, r)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "user": publicUser(linked)})
	}
}

const (
	oauthStateCookie    = "ws_oauth_state"
	oauthVerifierCookie = "ws_oauth_verifier"
	oauthNonceCookie    = "ws_oauth_nonce"
	oauthLinkCookie     = "ws_oauth_link"
	oauthFlowTTL        = 10 * time.Minute
	oauthLinkTTL        = 10 * time.Minute
)

func (s *Server) setOAuthLinkCookie(w http.ResponseWriter, token string) {
	// Path "/" so the server-rendered /auth/google/link confirmation page and
	// its form post can read the challenge (the API route alone is too narrow).
	http.SetCookie(w, &http.Cookie{
		Name: oauthLinkCookie, Value: token, Path: "/", MaxAge: int(oauthLinkTTL.Seconds()),
		HttpOnly: true, Secure: s.secureCookie(), SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) clearOAuthLinkCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name: oauthLinkCookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: s.secureCookie(), SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) clearOAuthStateCookies(w http.ResponseWriter) {
	for _, name := range []string{oauthStateCookie, oauthVerifierCookie, oauthNonceCookie} {
		http.SetCookie(w, &http.Cookie{
			Name: name, Value: "", Path: "/api/v1/auth/google", MaxAge: -1,
			HttpOnly: true, Secure: s.secureCookie(), SameSite: http.SameSiteLaxMode,
		})
	}
}

func (s *Server) clearOAuthCookies(w http.ResponseWriter) {
	s.clearOAuthStateCookies(w)
	s.clearOAuthLinkCookie(w)
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		http.NotFound(w, r)
		return
	}
	// Non-breaking browser hardening for the static client. The CSP only pins
	// framing/base/object sources and deliberately omits script-src so the
	// bootstrapping inline script and bundled assets keep working. base-uri is
	// 'self' rather than 'none': index.html carries a parser-visible
	// <base href="/"> so deep links like /s/<id> resolve plugins/ and shell/
	// from the origin root; 'none' makes Chromium ignore that base tag and
	// turns those document-relative bundle URLs into /s/plugins/... requests.
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'; base-uri 'self'; object-src 'none'")
	dir := s.cfg.WebDir
	if _, err := os.Stat(filepath.Join(dir, "index.html")); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"service": "agents-waystation", "api": "/api/v1/meta", "web": "not built", "startedAt": s.started})
		return
	}
	// URL paths are always slash-separated. Clean them with path.Clean (never
	// filepath.Clean, which rewrites separators on Windows) and only convert to
	// an OS path when joining the on-disk web root. The previous filepath.Clean
	// made "/assets/app.js" become "\assets\app.js" on Windows, which broke the
	// immutable cache branch and could point the join outside the web root.
	rel := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
	if rel == "" || rel == "." {
		rel = "index.html"
	}
	if rel == ".." || strings.HasPrefix(rel, "../") || strings.Contains(rel, "\\") {
		http.NotFound(w, r)
		return
	}
	full := filepath.Join(dir, filepath.FromSlash(rel))
	servedPath := rel
	info, statErr := os.Stat(full)
	if statErr != nil {
		// Missing hashed/bundled static namespaces must be a real 404. Falling
		// back to index.html here turns a missing bundle into an HTML 200 that
		// browsers execute as a script or service worker.
		if isStaticAssetNamespace(rel) {
			http.NotFound(w, r)
			return
		}
		full = filepath.Join(dir, "index.html")
		servedPath = "index.html"
	} else if info.IsDir() && isStaticAssetNamespace(rel) {
		// Do not expose directory listings (or a redirect into one) for the
		// bundled asset namespaces.
		http.NotFound(w, r)
		return
	}
	// Vite hashes asset filenames, so immutable caching is safe there. The
	// entry document and service worker must revalidate on every navigation;
	// otherwise a normal refresh can keep an old JS bundle after deployment.
	switch {
	case servedPath == "index.html" || servedPath == "sw.js":
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Expires", "0")
	case strings.HasPrefix(servedPath, "assets/"):
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	default:
		w.Header().Set("Cache-Control", "no-cache")
	}
	http.ServeFile(w, r, full)
}

func isStaticAssetNamespace(rel string) bool {
	for _, prefix := range []string{"assets", "plugins", "shell"} {
		if rel == prefix || strings.HasPrefix(rel, prefix+"/") {
			return true
		}
	}
	return false
}

func (s *Server) handleRealtime(w http.ResponseWriter, r *http.Request)    { s.serveClientWS(w, r) }
func (s *Server) handleConnectorWS(w http.ResponseWriter, r *http.Request) { s.serveConnectorWS(w, r) }

func decodeJSON(r *http.Request, dst any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, code, message string, retryable bool, detail string) {
	payload := map[string]any{"code": code, "message": message, "retryable": retryable}
	if detail != "" {
		payload["detail"] = detail
	}
	writeJSON(w, status, map[string]any{"error": payload})
}

func corsMiddleware(next http.Handler, allowedOrigins []string) http.Handler {
	allowed := map[string]struct{}{}
	for _, origin := range allowedOrigins {
		allowed[origin] = struct{}{}
	}
	// The packaged shells (tauri://localhost / http(s)://tauri.localhost) call
	// the native sign-in endpoint directly from the local connect page. Only a
	// native app can present these origins, and no cookie is involved.
	for _, origin := range []string{"tauri://localhost", "http://tauri.localhost", "https://tauri.localhost"} {
		allowed[origin] = struct{}{}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if _, ok := allowed[origin]; ok {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Credentials", "true")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Waystation-Device, X-Request-Id")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}
