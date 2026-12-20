package internal

import (
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	defaultAssetDir           = "./.local-dev/assets"
	defaultAssetImageMaxBytes = int64(20 << 20)
	defaultAssetMaxBytes      = int64(100 << 20)
	defaultAssetURLTTL        = 10 * time.Minute
	defaultAssetAllowedMIME   = "image/png,image/jpeg,image/gif,image/webp,application/pdf,text/plain,application/zip"
)

type Config struct {
	Env                string
	PublicURL          string
	Host               string
	Port               string
	DBURL              string
	RedisURL           string
	Secret             string
	GoogleClientID     string
	GoogleClientSecret string
	GoogleRedirectURL  string
	GoogleIssuer       string
	// Native desktop sign-in audience (loopback client). Android native
	// sign-in reuses the Web client ID as Credential Manager's serverClientId;
	// its Android OAuth client only proves the app identity in Google Cloud.
	GoogleDesktopClientID    string
	SMTPURL                  string
	EmailFrom                string
	RequireEmailVerification bool
	S3Endpoint               string
	S3Bucket                 string
	S3AccessKey              string
	S3SecretKey              string
	AssetDir                 string
	AssetImageMaxBytes       int64
	AssetMaxBytes            int64
	AssetURLTTL              time.Duration
	AssetAllowedMIME         []string
	MetricsToken             string
	TrustProxy               bool
	RateLimitDisabled        bool
	LogLevel                 string
	WebDir                   string
	// Registration policy: "open" lets anyone sign up with email or Google,
	// "invite" requires a server-issued registration code.
	RegistrationMode string
	// MaxUsers caps active accounts; 0 means unlimited.
	MaxUsers                int
	AccessTTL               time.Duration
	RefreshTTL              time.Duration
	RefreshGrace            time.Duration
	RefreshCleanupRetention time.Duration
	PairingTTL              time.Duration
	// CommandTTL is how long a queued/dispatched command waits before the
	// Server expires it. Zero means no expiry, so long-running agent turns are
	// never cut off by the command record timing out.
	CommandTTL       time.Duration
	CommandRetention time.Duration
	HostQueue        bool
	QueueRetention   time.Duration
	MaxFrameBytes    int
	// Windowed session log policy.
	EventRetainTurns   int
	EventIdleRetention time.Duration
	EventGlobalBytes   int64
	EventGCTick        time.Duration
	// AttachmentRetention deletes unreferenced attachments older than this.
	AttachmentRetention time.Duration
	// AuditRetention deletes audit rows older than this. Zero disables cleanup.
	AuditRetention  time.Duration
	AllowedOrigins  []string
	VAPIDPublicKey  string
	VAPIDPrivateKey string
	VAPIDSubject    string
}

// SlogLevel maps WAYSTATION_LOG_LEVEL to a stdlib slog level. Unknown values
// fall back to INFO rather than preventing startup.
func (c Config) SlogLevel() slog.Level {
	switch strings.ToLower(strings.TrimSpace(c.LogLevel)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func LoadConfig() (Config, error) {
	c := Config{
		Env:                     envOr("WAYSTATION_ENV", "development"),
		PublicURL:               envOr("WAYSTATION_PUBLIC_URL", "http://127.0.0.1:8080"),
		Host:                    envOr("WAYSTATION_HOST", "127.0.0.1"),
		Port:                    envOr("WAYSTATION_PORT", "8080"),
		DBURL:                   os.Getenv("WAYSTATION_DB_URL"),
		RedisURL:                os.Getenv("WAYSTATION_REDIS_URL"),
		Secret:                  os.Getenv("WAYSTATION_SECRET"),
		GoogleClientID:          os.Getenv("WAYSTATION_GOOGLE_CLIENT_ID"),
		GoogleClientSecret:      os.Getenv("WAYSTATION_GOOGLE_CLIENT_SECRET"),
		GoogleRedirectURL:       os.Getenv("WAYSTATION_GOOGLE_REDIRECT_URL"),
		GoogleIssuer:            envOr("WAYSTATION_GOOGLE_ISSUER", "https://accounts.google.com"),
		GoogleDesktopClientID:   strings.TrimSpace(os.Getenv("WAYSTATION_GOOGLE_DESKTOP_CLIENT_ID")),
		SMTPURL:                 os.Getenv("WAYSTATION_SMTP_URL"),
		EmailFrom:               envOr("WAYSTATION_EMAIL_FROM", "waystation@example.com"),
		S3Endpoint:              os.Getenv("WAYSTATION_S3_ENDPOINT"),
		S3Bucket:                os.Getenv("WAYSTATION_S3_BUCKET"),
		S3AccessKey:             os.Getenv("WAYSTATION_S3_ACCESS_KEY"),
		S3SecretKey:             os.Getenv("WAYSTATION_S3_SECRET_KEY"),
		AssetDir:                envOr("WAYSTATION_ASSET_DIR", defaultAssetDir),
		AssetImageMaxBytes:      defaultAssetImageMaxBytes,
		AssetMaxBytes:           defaultAssetMaxBytes,
		AssetURLTTL:             defaultAssetURLTTL,
		MetricsToken:            strings.TrimSpace(os.Getenv("WAYSTATION_METRICS_TOKEN")),
		LogLevel:                envOr("WAYSTATION_LOG_LEVEL", "info"),
		WebDir:                  envOr("WAYSTATION_WEB_DIR", "src/apps/client/dist"),
		RegistrationMode:        strings.ToLower(strings.TrimSpace(envOr("WAYSTATION_REGISTRATION_MODE", "open"))),
		AccessTTL:               15 * time.Minute,
		RefreshTTL:              30 * 24 * time.Hour,
		RefreshGrace:            30 * time.Second,
		RefreshCleanupRetention: 30 * 24 * time.Hour,
		PairingTTL:              10 * time.Minute,
		CommandTTL:              0,
		CommandRetention:        30 * 24 * time.Hour,
		// The durable host queue is the harness-agnostic send queue: one Server
		// mailbox per session, dispatched to whichever adapter owns the session.
		// It is on by default; WAYSTATION_HOST_QUEUE=0 restores the legacy
		// "second session.send" behaviour for older deployments.
		HostQueue:      true,
		QueueRetention: 7 * 24 * time.Hour,
		MaxFrameBytes:  256 * 1024,
		// Keep the newest two complete turns plus the open turn per session;
		// sessions idle for three days drop their log entirely and are
		// re-materialized from the Host on the next open.
		EventRetainTurns:    2,
		EventIdleRetention:  72 * time.Hour,
		EventGlobalBytes:    512 << 20,
		EventGCTick:         10 * time.Minute,
		AttachmentRetention: 30 * 24 * time.Hour,
		AuditRetention:      30 * 24 * time.Hour,
	}
	c.RequireEmailVerification = strings.TrimSpace(c.SMTPURL) != ""
	if raw := strings.TrimSpace(os.Getenv("WAYSTATION_REQUIRE_EMAIL_VERIFICATION")); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			return c, fmt.Errorf("WAYSTATION_REQUIRE_EMAIL_VERIFICATION must be true or false")
		}
		c.RequireEmailVerification = parsed
	}
	if c.RegistrationMode != "open" && c.RegistrationMode != "invite" {
		return c, fmt.Errorf("WAYSTATION_REGISTRATION_MODE must be open or invite")
	}
	if value := strings.TrimSpace(os.Getenv("WAYSTATION_MAX_USERS")); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 0 {
			return c, fmt.Errorf("WAYSTATION_MAX_USERS must be a non-negative integer")
		}
		c.MaxUsers = parsed
	}
	if value := strings.TrimSpace(os.Getenv("WAYSTATION_EVENT_RETAIN_TURNS")); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 0 {
			return c, fmt.Errorf("WAYSTATION_EVENT_RETAIN_TURNS must be a non-negative integer")
		}
		c.EventRetainTurns = parsed
	}
	if value := strings.TrimSpace(os.Getenv("WAYSTATION_EVENT_IDLE_RETENTION")); value != "" {
		parsed, err := time.ParseDuration(value)
		if err != nil || parsed < 0 {
			return c, fmt.Errorf("WAYSTATION_EVENT_IDLE_RETENTION must be a non-negative duration")
		}
		c.EventIdleRetention = parsed
	}
	if value := strings.TrimSpace(os.Getenv("WAYSTATION_EVENT_GLOBAL_BYTES")); value != "" {
		parsed, err := strconv.ParseInt(value, 10, 64)
		if err != nil || parsed < 0 {
			return c, fmt.Errorf("WAYSTATION_EVENT_GLOBAL_BYTES must be a non-negative byte count")
		}
		c.EventGlobalBytes = parsed
	}
	if value := strings.TrimSpace(os.Getenv("WAYSTATION_ATTACHMENT_RETENTION")); value != "" {
		parsed, err := time.ParseDuration(value)
		if err != nil || parsed < 0 {
			return c, fmt.Errorf("WAYSTATION_ATTACHMENT_RETENTION must be a non-negative duration")
		}
		c.AttachmentRetention = parsed
	}
	if value := strings.TrimSpace(os.Getenv("WAYSTATION_AUDIT_RETENTION")); value != "" {
		parsed, err := time.ParseDuration(value)
		if err != nil || parsed < 0 {
			return c, fmt.Errorf("WAYSTATION_AUDIT_RETENTION must be a non-negative duration")
		}
		c.AuditRetention = parsed
	}
	if value := strings.TrimSpace(os.Getenv("WAYSTATION_EVENT_GC_TICK")); value != "" {
		parsed, err := time.ParseDuration(value)
		if err != nil || parsed < 0 {
			return c, fmt.Errorf("WAYSTATION_EVENT_GC_TICK must be a non-negative duration")
		}
		c.EventGCTick = parsed
	}
	if value := strings.TrimSpace(os.Getenv("WAYSTATION_MAX_FRAME_BYTES")); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed <= 0 {
			return c, fmt.Errorf("WAYSTATION_MAX_FRAME_BYTES must be a positive integer byte count")
		}
		c.MaxFrameBytes = parsed
	}
	if value := strings.TrimSpace(os.Getenv("WAYSTATION_ACCESS_TTL")); value != "" {
		parsed, err := time.ParseDuration(value)
		if err != nil {
			return c, fmt.Errorf("WAYSTATION_ACCESS_TTL: %w", err)
		}
		c.AccessTTL = parsed
	}
	if value := strings.TrimSpace(os.Getenv("WAYSTATION_REFRESH_TTL")); value != "" {
		parsed, err := time.ParseDuration(value)
		if err != nil {
			return c, fmt.Errorf("WAYSTATION_REFRESH_TTL: %w", err)
		}
		c.RefreshTTL = parsed
	}
	if value := strings.TrimSpace(os.Getenv("WAYSTATION_REFRESH_GRACE")); value != "" {
		parsed, err := time.ParseDuration(value)
		if err != nil {
			return c, fmt.Errorf("WAYSTATION_REFRESH_GRACE: %w", err)
		}
		c.RefreshGrace = parsed
	}
	if value := strings.TrimSpace(os.Getenv("WAYSTATION_REFRESH_RETENTION")); value != "" {
		parsed, err := time.ParseDuration(value)
		if err != nil {
			return c, fmt.Errorf("WAYSTATION_REFRESH_RETENTION: %w", err)
		}
		c.RefreshCleanupRetention = parsed
	}
	if value := strings.TrimSpace(os.Getenv("WAYSTATION_HOST_QUEUE")); value != "" {
		parsed, err := strconv.ParseBool(value)
		if err != nil {
			return c, fmt.Errorf("WAYSTATION_HOST_QUEUE: %w", err)
		}
		c.HostQueue = parsed
	}
	if value := strings.TrimSpace(os.Getenv("WAYSTATION_QUEUE_RETENTION")); value != "" {
		parsed, err := time.ParseDuration(value)
		if err != nil {
			return c, fmt.Errorf("WAYSTATION_QUEUE_RETENTION: %w", err)
		}
		c.QueueRetention = parsed
	}
	if value := strings.TrimSpace(os.Getenv("WAYSTATION_COMMAND_RETENTION")); value != "" {
		parsed, err := time.ParseDuration(value)
		if err != nil {
			return c, fmt.Errorf("WAYSTATION_COMMAND_RETENTION: %w", err)
		}
		c.CommandRetention = parsed
	}
	if value := strings.TrimSpace(os.Getenv("WAYSTATION_ASSET_IMAGE_MAX_BYTES")); value != "" {
		parsed, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return c, fmt.Errorf("WAYSTATION_ASSET_IMAGE_MAX_BYTES: %w", err)
		}
		c.AssetImageMaxBytes = parsed
	}
	if value := strings.TrimSpace(os.Getenv("WAYSTATION_ASSET_MAX_BYTES")); value != "" {
		parsed, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return c, fmt.Errorf("WAYSTATION_ASSET_MAX_BYTES: %w", err)
		}
		c.AssetMaxBytes = parsed
	}
	if value := strings.TrimSpace(os.Getenv("WAYSTATION_ASSET_URL_TTL")); value != "" {
		parsed, err := time.ParseDuration(value)
		if err != nil {
			return c, fmt.Errorf("WAYSTATION_ASSET_URL_TTL: %w", err)
		}
		c.AssetURLTTL = parsed
	}
	allowedMIME := defaultAssetAllowedMIME
	if value := strings.TrimSpace(os.Getenv("WAYSTATION_ASSET_ALLOWED_MIME")); value != "" {
		allowedMIME = value
	}
	c.AssetAllowedMIME = splitList(allowedMIME)
	if value := strings.TrimSpace(os.Getenv("WAYSTATION_RATE_LIMIT_ENABLED")); value != "" {
		parsed, err := strconv.ParseBool(value)
		if err != nil {
			return c, fmt.Errorf("WAYSTATION_RATE_LIMIT_ENABLED: %w", err)
		}
		c.RateLimitDisabled = !parsed
	}
	if value := strings.TrimSpace(os.Getenv("WAYSTATION_TRUST_PROXY")); value != "" {
		parsed, err := strconv.ParseBool(value)
		if err != nil {
			return c, fmt.Errorf("WAYSTATION_TRUST_PROXY: %w", err)
		}
		c.TrustProxy = parsed
	}
	c.VAPIDPublicKey = strings.TrimSpace(os.Getenv("WAYSTATION_VAPID_PUBLIC_KEY"))
	c.VAPIDPrivateKey = strings.TrimSpace(os.Getenv("WAYSTATION_VAPID_PRIVATE_KEY"))
	c.VAPIDSubject = strings.TrimSpace(os.Getenv("WAYSTATION_VAPID_SUBJECT"))
	if c.VAPIDSubject == "" {
		c.VAPIDSubject = "mailto:admin@example.com"
	}
	origins := strings.TrimSpace(os.Getenv("WAYSTATION_ALLOWED_ORIGINS"))
	if origins != "" {
		for _, origin := range strings.Split(origins, ",") {
			if value := strings.TrimSpace(origin); value != "" {
				c.AllowedOrigins = append(c.AllowedOrigins, value)
			}
		}
	} else if c.Env == "development" {
		c.AllowedOrigins = []string{"http://localhost:5173", "http://127.0.0.1:5173", "tauri://localhost", "http://tauri.localhost", "https://tauri.localhost"}
	}
	if strings.TrimSpace(c.DBURL) == "" {
		return c, errors.New("WAYSTATION_DB_URL is required")
	}
	if len(c.Secret) < 32 {
		return c, errors.New("WAYSTATION_SECRET must be at least 32 characters")
	}
	if c.Secret == "change-me-to-a-random-32-char-secret" {
		return c, errors.New("WAYSTATION_SECRET is the example value; set a random secret (e.g. openssl rand -hex 32)")
	}
	if c.GoogleClientID != "" && (c.GoogleClientSecret == "" || c.GoogleRedirectURL == "") {
		return c, errors.New("Google OAuth requires WAYSTATION_GOOGLE_CLIENT_SECRET and WAYSTATION_GOOGLE_REDIRECT_URL")
	}
	issuerURL, err := url.Parse(c.GoogleIssuer)
	if err != nil || (issuerURL.Scheme != "http" && issuerURL.Scheme != "https") || issuerURL.Host == "" {
		return c, errors.New("WAYSTATION_GOOGLE_ISSUER must be an absolute http(s) URL")
	}
	publicURL, err := url.Parse(c.PublicURL)
	if err != nil || publicURL.Scheme == "" || publicURL.Host == "" {
		return c, errors.New("WAYSTATION_PUBLIC_URL must include a scheme and host")
	}
	if strings.TrimSpace(c.SMTPURL) != "" {
		if _, err := parseSMTPEndpoint(c.SMTPURL, c.EmailFrom); err != nil {
			return c, fmt.Errorf("email configuration: %w", err)
		}
	}
	if c.AccessTTL <= 0 {
		return c, errors.New("access token TTL must be positive")
	}
	if c.RefreshTTL <= 0 {
		return c, errors.New("refresh token TTL must be positive")
	}
	if c.RefreshGrace < 0 {
		return c, errors.New("WAYSTATION_REFRESH_GRACE must not be negative")
	}
	if c.RefreshCleanupRetention < 0 {
		return c, errors.New("WAYSTATION_REFRESH_RETENTION must not be negative")
	}
	if c.CommandRetention < 0 {
		return c, errors.New("WAYSTATION_COMMAND_RETENTION must not be negative")
	}
	if c.EventRetainTurns < 0 {
		return c, errors.New("WAYSTATION_EVENT_RETAIN_TURNS must not be negative")
	}
	if c.EventIdleRetention < 0 {
		return c, errors.New("WAYSTATION_EVENT_IDLE_RETENTION must not be negative")
	}
	if c.EventGlobalBytes < 0 {
		return c, errors.New("WAYSTATION_EVENT_GLOBAL_BYTES must not be negative")
	}
	if c.EventGCTick <= 0 {
		return c, errors.New("WAYSTATION_EVENT_GC_TICK must be positive")
	}
	if c.AttachmentRetention < 0 {
		return c, errors.New("WAYSTATION_ATTACHMENT_RETENTION must not be negative")
	}
	if c.AuditRetention < 0 {
		return c, errors.New("WAYSTATION_AUDIT_RETENTION must not be negative")
	}
	if err := c.validateAssetConfig(); err != nil {
		return c, err
	}
	return c, nil
}

func (c Config) validateAssetConfig() error {
	if strings.TrimSpace(c.S3Endpoint) != "" || strings.TrimSpace(c.S3Bucket) != "" ||
		strings.TrimSpace(c.S3AccessKey) != "" || strings.TrimSpace(c.S3SecretKey) != "" {
		// Local volume storage is the only v1 driver. Failing loudly here is
		// intentional: silently falling back to local disk would lose files
		// for deployments that believe they configured object storage.
		return errors.New("S3 asset storage is not implemented; unset WAYSTATION_S3_* and use WAYSTATION_ASSET_DIR")
	}
	if strings.TrimSpace(c.AssetDir) == "" {
		return errors.New("WAYSTATION_ASSET_DIR must not be empty")
	}
	if c.AssetImageMaxBytes <= 0 || c.AssetMaxBytes <= 0 {
		return errors.New("asset size limits must be positive")
	}
	if c.AssetImageMaxBytes > c.AssetMaxBytes {
		return errors.New("WAYSTATION_ASSET_IMAGE_MAX_BYTES must not exceed WAYSTATION_ASSET_MAX_BYTES")
	}
	if c.AssetURLTTL <= 0 {
		return errors.New("WAYSTATION_ASSET_URL_TTL must be positive")
	}
	if len(c.AssetAllowedMIME) == 0 {
		return errors.New("WAYSTATION_ASSET_ALLOWED_MIME must not be empty")
	}
	for _, entry := range c.AssetAllowedMIME {
		mediaType, params, err := mime.ParseMediaType(entry)
		if err != nil || len(params) != 0 || mediaType != strings.ToLower(entry) || !strings.Contains(mediaType, "/") {
			return fmt.Errorf("WAYSTATION_ASSET_ALLOWED_MIME contains invalid media type %q", entry)
		}
	}
	return nil
}

func splitList(value string) []string {
	var out []string
	for _, part := range strings.Split(value, ",") {
		if item := strings.TrimSpace(part); item != "" {
			out = append(out, item)
		}
	}
	return out
}

func envOr(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

func (c Config) Addr() string {
	return fmt.Sprintf("%s:%s", c.Host, c.Port)
}
