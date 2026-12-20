package internal

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"waystation.dev/server/internal/portal"
)

// ErrHostForbidden and ErrHostNotFound are the auth-layer host ownership
// results shared by the portal and the realtime ticket endpoint. They live
// here (not in a gateway package) because the /h/ reverse proxy and its
// host-stream transport are deleted.
var (
	ErrHostForbidden = errors.New("host does not belong to this user")
	ErrHostNotFound  = errors.New("host does not exist")
)

// gatewayRuntime owns the server-rendered portal login, the single-use
// realtime ticket store and the ticket endpoint. The legacy /h/ reverse proxy
// and its host-stream transport are deleted; no gateway route exists.
type gatewayRuntime struct {
	server  *Server
	portal  *portal.Portal
	tickets *ticketStore
}

func newGatewayRuntime(s *Server) *gatewayRuntime {
	g := &gatewayRuntime{server: s, tickets: newTicketStore()}
	g.portal = portal.New(g)
	return g
}

// register mounts the browser-facing routes that survive the /h/ retirement:
// the server-rendered login/portal pages and the WTP ticket endpoint. In
// particular there is deliberately no "/h/" gateway route: Server.Handler
// answers that prefix with 404 and it must never be reverse-proxied.
func (g *gatewayRuntime) register(mux *http.ServeMux) {
	mux.HandleFunc("GET /portal", g.portal.Index)
	mux.HandleFunc("GET /portal/login", g.portal.LoginPage)
	// Portal form posts share the same per-IP scopes and counters as the JSON
	// API login/register routes so the two entry points cannot multiply the
	// credential-guessing budget.
	mux.HandleFunc("POST /portal/login", g.server.limitIP(rateLimitScopeLogin, g.server.rateLimits.Login)(g.portal.LoginSubmit))
	mux.HandleFunc("POST /portal/logout", g.server.limitIP(rateLimitScopeLogout, g.server.rateLimits.Logout)(g.portal.Logout))
	// Server-rendered login is the single login entry for navigations; the
	// fused client at "/" keeps its own login UI for API-driven flows.
	mux.HandleFunc("GET /login", g.portal.LoginPage)
	mux.HandleFunc("GET /portal/register", g.portal.RegisterPage)
	mux.HandleFunc("POST /portal/register", g.server.limitIP(rateLimitScopeRegister, g.server.rateLimits.Register)(g.portal.RegisterSubmit))
	mux.HandleFunc("GET /register", g.portal.RegisterPage)
	mux.HandleFunc("GET /auth/email/verified", g.portal.EmailVerifiedPage)
	mux.HandleFunc("GET /auth/google/link", g.portal.GoogleLinkPage)
	mux.HandleFunc("POST /portal/google/link", g.portal.GoogleLinkSubmit)
	mux.HandleFunc("POST /api/v1/realtime/ticket", g.handleRealtimeTicket)
}

// GoogleEnabled reports whether Google OIDC is configured for this server.
func (g *gatewayRuntime) GoogleEnabled() bool {
	return strings.TrimSpace(g.server.cfg.GoogleClientID) != ""
}

// GoogleLinkPending returns the Google identity waiting to be linked,
// without consuming it. It does not require a session: the shell-started flow
// confirms inside the app WebView after Google already verified the email.
func (g *gatewayRuntime) GoogleLinkPending(w http.ResponseWriter, r *http.Request) (portal.GoogleLink, error) {
	cookie, err := r.Cookie(oauthLinkCookie)
	if err != nil || strings.TrimSpace(cookie.Value) == "" {
		return portal.GoogleLink{}, portal.ErrGoogleLinkExpired
	}
	challenge, err := g.server.store.PeekOAuthLinkChallenge(r.Context(), cookie.Value)
	if errors.Is(err, ErrNotFound) {
		return portal.GoogleLink{}, portal.ErrGoogleLinkExpired
	}
	if err != nil {
		return portal.GoogleLink{}, err
	}
	user, err := g.server.store.GetUserByID(r.Context(), challenge.UserID)
	if err != nil {
		return portal.GoogleLink{}, portal.ErrGoogleLinkExpired
	}
	return portal.GoogleLink{
		AccountEmail: user.Email,
		GoogleEmail:  challenge.Email,
		AppFlow:      g.server.oauthAppPlatform(r) != "",
	}, nil
}

// ConfirmGoogleLink consumes the pending challenge. A browser login must own
// the signed-in account; a shell-started login is authorized by the verified
// Google email plus the explicit confirmation on this page.
func (g *gatewayRuntime) ConfirmGoogleLink(w http.ResponseWriter, r *http.Request) (string, error) {
	cookie, err := r.Cookie(oauthLinkCookie)
	if err != nil || strings.TrimSpace(cookie.Value) == "" {
		return "", portal.ErrGoogleLinkExpired
	}
	challenge, err := g.server.store.PeekOAuthLinkChallenge(r.Context(), cookie.Value)
	if errors.Is(err, ErrNotFound) {
		return "", portal.ErrGoogleLinkExpired
	}
	if err != nil {
		return "", err
	}
	appFlow := g.server.oauthAppPlatform(r) != ""
	userID := challenge.UserID
	if principal, sessionErr := g.Session(w, r); sessionErr == nil {
		if principal.UserID != challenge.UserID {
			return "", portal.ErrGoogleLinkMismatch
		}
		userID = principal.UserID
	} else if !appFlow {
		return "", portal.ErrGoogleLinkExpired
	}
	linked, err := g.server.store.ConfirmOAuthLink(r.Context(), cookie.Value, userID)
	g.server.clearOAuthLinkCookie(w)
	switch {
	case errors.Is(err, ErrUnauthorized):
		return "", portal.ErrGoogleLinkExpired
	case errors.Is(err, ErrForbidden):
		return "", portal.ErrGoogleLinkMismatch
	case errors.Is(err, ErrConflict):
		return "", portal.ErrGoogleLinkConflict
	case err != nil:
		return "", err
	}
	if _, err := g.server.store.MarkEmailVerified(r.Context(), linked.ID); err != nil {
		g.server.requestLogger(r.Context()).Warn("mark email verified after google link", "error", err)
	}
	g.server.audit(r.Context(), linked.ID, auditActionGoogleLink, "user", linked.ID, map[string]any{"provider": "google", "via": "portal"}, r)
	if appFlow {
		// A PKCE hand-off returns straight to the app's custom scheme; the
		// 8-character code page stays the fallback for legacy clients.
		if target, ok := g.server.appOAuthDeepLink(w, r, linked.ID); ok {
			return target, nil
		}
		if target, ok := g.server.appCompletePath(r, linked.ID); ok {
			return target, nil
		}
	}
	return "/", nil
}

// PendingGoogleLinkEmail reports the Google address waiting for confirmation in
// this browser (cookie holder only; no account data is exposed).
func (g *gatewayRuntime) PendingGoogleLinkEmail(w http.ResponseWriter, r *http.Request) (string, bool) {
	cookie, err := r.Cookie(oauthLinkCookie)
	if err != nil || strings.TrimSpace(cookie.Value) == "" {
		return "", false
	}
	challenge, err := g.server.store.PeekOAuthLinkChallenge(r.Context(), cookie.Value)
	if err != nil {
		return "", false
	}
	return challenge.Email, true
}

func (g *gatewayRuntime) Session(w http.ResponseWriter, r *http.Request) (portal.Principal, error) {
	user, err := g.server.authenticateBrowserSession(w, r)
	if err != nil {
		return portal.Principal{}, err
	}
	return portal.Principal{UserID: user.ID, Email: user.Email}, nil
}

func (g *gatewayRuntime) ListHosts(ctx context.Context, userID string) ([]portal.Host, error) {
	hosts, err := g.server.store.ListHosts(ctx, userID)
	if err != nil {
		return nil, err
	}
	agentsByHost, err := g.server.loadAgentViews(ctx, userID)
	if err != nil {
		g.server.requestLogger(ctx).Warn("load agent views", "error", err)
	}
	views := make([]portal.Host, len(hosts))
	for i := range hosts {
		host := hosts[i]
		online := g.server.hostOnline(host.ID)
		views[i] = portal.Host{
			ID: host.ID, Name: host.Name, Kind: host.HostKind, Platform: host.Platform,
			Online: online, LastSeen: humanTime(host.LastSeen),
		}
		views[i].Agents = portalAgents(agentsByHost[host.ID], online)
	}
	return views, nil
}

func (g *gatewayRuntime) Login(w http.ResponseWriter, r *http.Request, email, password, next string) (string, error) {
	user, err := g.server.store.GetUserByEmail(r.Context(), email)
	if err != nil || user.PasswordHash == "" || !g.server.hasher.Verify(user.PasswordHash, password) {
		g.server.audit(r.Context(), "", auditActionLoginFailed, "user", "", nil, r)
		return "", ErrInvalidCredentials
	}
	device, err := g.server.store.UpsertViewerDevice(r.Context(), user.ID, "", "Web portal", "web")
	if err != nil {
		return "", err
	}
	accessToken, refreshToken, err := g.server.newSessionTokens(r.Context(), user, device)
	if err != nil {
		return "", err
	}
	g.server.setAuthCookies(w, r, accessToken, refreshToken)
	g.server.triggerRefreshTokenCleanup()
	g.server.audit(r.Context(), user.ID, auditActionLogin, "user", user.ID, map[string]any{"via": "password"}, r)
	g.server.requestLogger(r.Context()).Info("portal login", "user_id", user.ID)
	return next, nil
}

// RegistrationRequiresCode exposes the server's registration policy to the
// portal so it can show the invite-code field.
func (g *gatewayRuntime) RegistrationRequiresCode() bool {
	return g.server.registrationInviteOnly()
}

func (g *gatewayRuntime) Register(w http.ResponseWriter, r *http.Request, email, password, displayName, code, next string) (string, error) {
	normalized, err := normalizeEmail(email)
	if err != nil || len(password) < 8 {
		return "", portal.ErrRegistrationInvalid
	}
	inviteCode := NormalizeRegistrationCode(code)
	if g.server.registrationInviteOnly() && inviteCode == "" {
		return "", portal.ErrRegistrationInviteRequired
	}
	if g.server.registrationClosed(r.Context()) {
		return "", portal.ErrRegistrationClosed
	}
	hash, err := g.server.hasher.Hash(password)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(displayName) == "" {
		displayName = strings.Split(normalized, "@")[0]
	}
	codeHash := ""
	if g.server.registrationInviteOnly() {
		codeHash = HashToken(inviteCode)
	}
	user, err := g.server.store.CreateUserWithCode(r.Context(), normalized, hash, displayName, codeHash, g.server.cfg.MaxUsers)
	switch {
	case errors.Is(err, ErrConflict):
		return "", portal.ErrRegistrationConflict
	case errors.Is(err, ErrRegistrationCodeInvalid):
		return "", portal.ErrRegistrationCodeInvalid
	case errors.Is(err, ErrRegistrationClosed):
		return "", portal.ErrRegistrationClosed
	case err != nil:
		return "", err
	}
	device, err := g.server.store.UpsertViewerDevice(r.Context(), user.ID, "", "Web portal", "web")
	if err != nil {
		return "", err
	}
	accessToken, refreshToken, err := g.server.newSessionTokens(r.Context(), user, device)
	if err != nil {
		return "", err
	}
	g.server.setAuthCookies(w, r, accessToken, refreshToken)
	g.server.triggerRefreshTokenCleanup()
	g.server.audit(r.Context(), user.ID, auditActionRegister, "user", user.ID, map[string]any{"via": "portal"}, r)
	g.server.requestLogger(r.Context()).Info("portal register", "user_id", user.ID)
	g.server.finishRegistration(r.Context(), user)
	return next, nil
}

func (g *gatewayRuntime) Logout(w http.ResponseWriter, r *http.Request) {
	userID := g.server.auditLogoutUserID(r.Context(), r)
	if refresh := refreshTokenFromRequest(r); refresh != "" {
		if err := g.server.store.RevokeRefreshFamily(r.Context(), refresh); err != nil {
			g.server.requestLogger(r.Context()).Warn("portal logout revoke", "error", err)
		}
	}
	if userID != "" {
		g.server.audit(r.Context(), userID, auditActionLogout, "user", userID, nil, r)
	}
	g.server.clearAuthCookies(w)
}

func portalAgents(agents []AgentView, online bool) []portal.Agent {
	out := make([]portal.Agent, 0, len(agents))
	for _, agent := range agents {
		state := agent.State
		if !online {
			state = "offline"
		}
		out = append(out, portal.Agent{
			Harness: agent.Harness, State: state, Version: agent.Version,
			Reason: agent.DisabledReason, Capabilities: agent.Capabilities,
		})
	}
	return out
}

func humanTime(value string) string {
	if value == "" {
		return ""
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return value
	}
	return parsed.Local().Format("2006-01-02 15:04")
}

// --- session + host helpers shared with the portal ---

// authenticateBrowserSession resolves the existing ws_session cookie, falling
// back to one refresh rotation so a navigation that outlives the 15 minute
// access token does not bounce the user to the login page.
func (s *Server) authenticateBrowserSession(w http.ResponseWriter, r *http.Request) (User, error) {
	user, err := s.userFromRequest(r)
	if err == nil {
		return user, nil
	}
	// Rotating the refresh family is only safe for document navigations. A
	// page load fans out many subresource requests at once; letting each of
	// them rotate the same refresh token can trip the rotation race detector
	// and log everyone out. Subresources get a plain 401 instead and the SPA /
	// plugin refresh path handles it.
	if !isDocumentNavigation(r) {
		return User{}, err
	}
	refresh := refreshTokenFromRequest(r)
	if refresh == "" {
		return User{}, err
	}
	rotation, rotateErr := s.store.RotateRefreshToken(r.Context(), refresh, s.cfg.RefreshTTL, s.cfg.RefreshGrace)
	if rotateErr != nil {
		s.clearAuthCookies(w)
		return User{}, err
	}
	user, userErr := s.store.GetUserByID(r.Context(), rotation.UserID)
	device, deviceErr := s.store.GetDevice(r.Context(), rotation.UserID, rotation.DeviceID)
	if userErr != nil || deviceErr != nil {
		_ = s.store.RevokeRefreshFamily(r.Context(), rotation.Token)
		s.clearAuthCookies(w)
		return User{}, err
	}
	accessToken, issueErr := s.auth.Issue(user.ID, user.Email, device.ID)
	if issueErr != nil {
		s.clearAuthCookies(w)
		return User{}, err
	}
	s.setAuthCookies(w, r, accessToken, rotation.Token)
	return user, nil
}

// isDocumentNavigation reports whether the browser is loading a document, as
// opposed to a subresource that must not mutate the refresh family.
func isDocumentNavigation(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if strings.EqualFold(r.Header.Get("Sec-Fetch-Mode"), "navigate") {
		return true
	}
	return strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html")
}

// resolveGatewayHost performs the auth-layer host ownership check. A missing
// host is 404, a host owned by someone else is 403, and a non-host device or
// revoked host is 404 (never reveal another account's host as existing).
// HostRef is the resolved host identity the ticket endpoint needs.
type HostRef struct {
	ID     string
	Name   string
	Online bool
}

func (s *Server) resolveGatewayHost(ctx context.Context, userID, hostID string) (HostRef, error) {
	var owner, name, role string
	var revoked *time.Time
	err := s.store.pool.QueryRow(ctx, `SELECT user_id,name,role,revoked_at FROM devices WHERE id=$1`, hostID).Scan(&owner, &name, &role, &revoked)
	if errors.Is(err, pgx.ErrNoRows) {
		return HostRef{}, ErrHostNotFound
	}
	if err != nil {
		return HostRef{}, err
	}
	if owner != userID {
		s.requestLogger(ctx).Warn("gateway cross-user host access denied", "user_id", userID, "host_id", hostID)
		return HostRef{}, ErrHostForbidden
	}
	if revoked != nil || (role != "host" && role != "both") {
		return HostRef{}, ErrHostNotFound
	}
	return HostRef{ID: hostID, Name: name, Online: s.hostOnline(hostID)}, nil
}
