package internal

import (
	"context"
	"fmt"
	"math"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	rateLimitScopeLogin         = "auth.login"
	rateLimitScopeRegister      = "auth.register"
	rateLimitScopeRefresh       = "auth.refresh"
	rateLimitScopeLogout        = "auth.logout"
	rateLimitScopeAppOAuthToken = "auth.app_oauth_token"
	rateLimitScopeEmailVerify   = "auth.email_verify"
	rateLimitScopeEmailResend   = "auth.email_resend"
	rateLimitScopeConnectorPair = "auth.connector_pair"
	rateLimitScopePairingCode   = "device.pairing_code"
	rateLimitScopeAssetUpload   = "asset.upload"
	rateLimitScopeWSConnect     = "ws.connect"
	rateLimitScopeWSCommand     = "ws.command"
	rateLimitScopeQueueSession  = "queue.session"
	rateLimitScopeQueueUser     = "queue.user"

	defaultRateLimitMemoryEntries = 4096
	wsCommandRateLimitCloseAfter  = 20
)

// rateLimitRule is a fixed-window limit. A zero or negative limit disables the
// rule, which is useful for tests and emergency configuration.
type rateLimitRule struct {
	Limit  int
	Window time.Duration
}

type rateLimitRules struct {
	Login         rateLimitRule
	Register      rateLimitRule
	Refresh       rateLimitRule
	Logout        rateLimitRule
	AppOAuthToken rateLimitRule
	EmailVerify   rateLimitRule
	EmailResend   rateLimitRule
	ConnectorPair rateLimitRule
	PairingCode   rateLimitRule
	AssetUpload   rateLimitRule
	WSConnect     rateLimitRule
	WSCommand     rateLimitRule
	QueueSession  rateLimitRule
	QueueUser     rateLimitRule
}

func defaultRateLimitRules() rateLimitRules {
	return rateLimitRules{
		Login:         rateLimitRule{Limit: 10, Window: time.Minute},
		Register:      rateLimitRule{Limit: 5, Window: 10 * time.Minute},
		Refresh:       rateLimitRule{Limit: 60, Window: time.Minute},
		Logout:        rateLimitRule{Limit: 30, Window: time.Minute},
		AppOAuthToken: rateLimitRule{Limit: 30, Window: time.Minute},
		EmailVerify:   rateLimitRule{Limit: 20, Window: time.Minute},
		EmailResend:   rateLimitRule{Limit: 3, Window: 10 * time.Minute},
		ConnectorPair: rateLimitRule{Limit: 10, Window: time.Minute},
		PairingCode:   rateLimitRule{Limit: 5, Window: time.Minute},
		AssetUpload:   rateLimitRule{Limit: 30, Window: time.Minute},
		WSConnect:     rateLimitRule{Limit: 30, Window: time.Minute},
		WSCommand:     rateLimitRule{Limit: 120, Window: time.Minute},
		QueueSession:  rateLimitRule{Limit: 30, Window: time.Minute},
		QueueUser:     rateLimitRule{Limit: 60, Window: time.Minute},
	}
}

type rateLimitDecision struct {
	Allowed    bool
	Count      int64
	Limit      int
	RetryAfter time.Duration
}

const (
	defaultRateLimitRedisTimeout    = 200 * time.Millisecond
	defaultRateLimitBreakerCooldown = 5 * time.Second
)

// rateLimitRemoteStore is the Redis-backed fixed-window counter used by the
// rate limiter. It is an interface so tests can inject slow/failing stores.
type rateLimitRemoteStore interface {
	Enabled() bool
	IncrWindow(ctx context.Context, key string, window time.Duration) (int64, time.Duration, error)
}

type rateLimiter struct {
	cache   rateLimitRemoteStore
	enabled bool
	memory  *memoryRateLimiter
	now     func() time.Time
	// redisTimeout bounds one Redis round trip; breakerCooldown is how long the
	// in-memory fallback is used after a Redis failure before probing again.
	redisTimeout    time.Duration
	breakerCooldown time.Duration
	breakerMu       sync.Mutex
	breakerOpenTill time.Time
}

func newRateLimiter(cache *Cache, enabled bool) *rateLimiter {
	limiter := &rateLimiter{
		enabled: enabled, memory: newMemoryRateLimiter(defaultRateLimitMemoryEntries),
		now: time.Now, redisTimeout: defaultRateLimitRedisTimeout,
		breakerCooldown: defaultRateLimitBreakerCooldown,
	}
	if cache != nil {
		limiter.cache = cache
	}
	return limiter
}

func (l *rateLimiter) currentTime() time.Time {
	if l != nil && l.now != nil {
		return l.now()
	}
	return time.Now()
}

// redisCircuitClosed reports whether a Redis attempt is allowed right now. Once
// a call fails the breaker stays open for breakerCooldown, then permits a probe
// so a recovered Redis is used again.
func (l *rateLimiter) redisCircuitClosed() bool {
	l.breakerMu.Lock()
	defer l.breakerMu.Unlock()
	return l.breakerOpenTill.IsZero() || !l.currentTime().Before(l.breakerOpenTill)
}

func (l *rateLimiter) markRedisFailure() {
	cooldown := l.breakerCooldown
	if cooldown <= 0 {
		cooldown = defaultRateLimitBreakerCooldown
	}
	l.breakerMu.Lock()
	l.breakerOpenTill = l.currentTime().Add(cooldown)
	l.breakerMu.Unlock()
}

func (l *rateLimiter) markRedisSuccess() {
	l.breakerMu.Lock()
	l.breakerOpenTill = time.Time{}
	l.breakerMu.Unlock()
}

// allow uses Redis when available and a bounded in-memory fallback otherwise.
// The Redis key is rl:{scope}:{key} with a fixed window set on the first
// increment.
func (l *rateLimiter) allow(ctx context.Context, scope, key string, rule rateLimitRule) rateLimitDecision {
	if l == nil || !l.enabled || rule.Limit <= 0 || rule.Window <= 0 {
		return rateLimitDecision{Allowed: true, Limit: rule.Limit}
	}
	redisKey := "rl:" + scope + ":" + key
	if l.cache != nil && l.cache.Enabled() && l.redisCircuitClosed() {
		timeout := l.redisTimeout
		if timeout <= 0 {
			timeout = defaultRateLimitRedisTimeout
		}
		callCtx, cancel := context.WithTimeout(ctx, timeout)
		count, retryAfter, err := l.cache.IncrWindow(callCtx, redisKey, rule.Window)
		cancel()
		if err == nil {
			l.markRedisSuccess()
			return rateLimitDecisionFor(count, retryAfter, rule)
		}
		// A caller-cancelled request is not evidence that Redis is down; only
		// trip the breaker when the parent context is still alive.
		if ctx.Err() == nil {
			l.markRedisFailure()
		}
	}
	retryAfter := rule.Window
	count := int64(0)
	if l.memory != nil {
		count, retryAfter = l.memory.incr(redisKey, rule.Window, l.currentTime())
	}
	return rateLimitDecisionFor(count, retryAfter, rule)
}

func rateLimitDecisionFor(count int64, retryAfter time.Duration, rule rateLimitRule) rateLimitDecision {
	if count > int64(rule.Limit) {
		if retryAfter <= 0 {
			retryAfter = rule.Window
		}
		return rateLimitDecision{Allowed: false, Count: count, Limit: rule.Limit, RetryAfter: retryAfter}
	}
	return rateLimitDecision{Allowed: true, Count: count, Limit: rule.Limit}
}

type memoryRateLimiter struct {
	mu         sync.Mutex
	windows    map[string]memoryRateWindow
	maxEntries int
}

type memoryRateWindow struct {
	resetAt time.Time
	count   int64
}

func newMemoryRateLimiter(maxEntries int) *memoryRateLimiter {
	if maxEntries <= 0 {
		maxEntries = defaultRateLimitMemoryEntries
	}
	return &memoryRateLimiter{windows: map[string]memoryRateWindow{}, maxEntries: maxEntries}
}

func (m *memoryRateLimiter) incr(key string, window time.Duration, now time.Time) (int64, time.Duration) {
	if m == nil {
		return 0, window
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, ok := m.windows[key]; ok && now.Before(existing.resetAt) {
		existing.count++
		m.windows[key] = existing
		return existing.count, existing.resetAt.Sub(now)
	}
	delete(m.windows, key)
	m.pruneLocked(now)
	if len(m.windows) >= m.maxEntries {
		m.evictOldestLocked()
	}
	m.windows[key] = memoryRateWindow{resetAt: now.Add(window), count: 1}
	return 1, window
}

func (m *memoryRateLimiter) pruneLocked(now time.Time) {
	for key, window := range m.windows {
		if !now.Before(window.resetAt) {
			delete(m.windows, key)
		}
	}
}

func (m *memoryRateLimiter) evictOldestLocked() {
	var oldestKey string
	var oldest time.Time
	for key, window := range m.windows {
		if oldestKey == "" || window.resetAt.Before(oldest) {
			oldestKey, oldest = key, window.resetAt
		}
	}
	if oldestKey != "" {
		delete(m.windows, oldestKey)
	}
}

// limitIP wraps a plain HTTP handler with a per-client-IP rate limit.
func (s *Server) limitIP(scope string, rule rateLimitRule) func(http.HandlerFunc) http.HandlerFunc {
	return func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !s.allowHTTPRateLimit(w, r, scope, "ip:"+s.clientIP(r), rule) {
				return
			}
			next(w, r)
		}
	}
}

// limitUser wraps an authenticated handler with a per-user rate limit.
func (s *Server) limitUser(scope string, rule rateLimitRule) func(userHandler) userHandler {
	return func(next userHandler) userHandler {
		return func(w http.ResponseWriter, r *http.Request, user User) {
			if !s.allowHTTPRateLimit(w, r, scope, "user:"+user.ID, rule) {
				return
			}
			next(w, r, user)
		}
	}
}

// limitConnector wraps a Connector-authenticated handler with a rate limit
// keyed by the owning user and host. A user with several Connectors cannot
// multiply their upload budget by pairing more devices.
func (s *Server) limitConnector(scope string, rule rateLimitRule) func(connectorHandler) connectorHandler {
	return func(next connectorHandler) connectorHandler {
		return func(w http.ResponseWriter, r *http.Request, connector Connector, device Device) {
			if !s.allowHTTPRateLimit(w, r, scope, "connector:"+connector.UserID+":"+device.ID, rule) {
				return
			}
			next(w, r, connector, device)
		}
	}
}

func (s *Server) allowHTTPRateLimit(w http.ResponseWriter, r *http.Request, scope, key string, rule rateLimitRule) bool {
	if s.rateLimiter == nil {
		return true
	}
	decision := s.rateLimiter.allow(r.Context(), scope, key, rule)
	if decision.Allowed {
		return true
	}
	if s.metrics != nil {
		s.metrics.RateLimited.WithLabelValues(scope).Inc()
	}
	w.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfterSeconds(decision.RetryAfter)))
	w.Header().Set("Cache-Control", "no-store")
	writeError(w, http.StatusTooManyRequests, "rate_limited", "too many requests; retry later", true, "")
	return false
}

func retryAfterSeconds(retryAfter time.Duration) int {
	seconds := int(math.Ceil(retryAfter.Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	return seconds
}

// allowCommandRateLimit is used for client command frames. Repeated denials on
// the same connection eventually close it, so a client cannot flood the
// command path while the connection stays alive.
func (s *Server) allowCommandRateLimit(ctx context.Context, c *clientConnV2, requestID string) bool {
	if s.rateLimiter == nil {
		return true
	}
	decision := s.rateLimiter.allow(ctx, rateLimitScopeWSCommand, "user:"+c.userID, s.rateLimits.WSCommand)
	if decision.Allowed {
		c.resetCommandRateLimitStrikes()
		return true
	}
	if s.metrics != nil {
		s.metrics.RateLimited.WithLabelValues(rateLimitScopeWSCommand).Inc()
	}
	if c.commandRateLimitStrike() {
		return false
	}
	message := fmt.Sprintf("too many commands; retry after %ds", retryAfterSeconds(decision.RetryAfter))
	c.enqueueError(requestID, "rate_limited", message, true)
	return false
}

// clientIP returns the peer address by default. X-Forwarded-For is honored
// only when WAYSTATION_TRUST_PROXY is explicitly enabled, and only for valid
// IP literals; otherwise an attacker could rotate the rate-limit key at will.
// The deployment contract is one trusted reverse proxy that appends the real
// peer address to any client-supplied X-Forwarded-For value. Only the rightmost
// hop is therefore trusted: a spoofed leftmost value can never select the
// rate-limit key or audit IP.
func (s *Server) clientIP(r *http.Request) string {
	if r == nil {
		return "unknown"
	}
	if s.cfg.TrustProxy {
		if forwarded := r.Header.Get("X-Forwarded-For"); forwarded != "" {
			parts := strings.Split(forwarded, ",")
			rightmost := strings.TrimSpace(parts[len(parts)-1])
			if ip := net.ParseIP(rightmost); ip != nil {
				return ip.String()
			}
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && host != "" {
		return host
	}
	if r.RemoteAddr != "" {
		return r.RemoteAddr
	}
	return "unknown"
}
