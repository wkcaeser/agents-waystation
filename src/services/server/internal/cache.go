package internal

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

var errCacheUnavailable = errors.New("cache unavailable")

var rateLimitIncrScript = redis.NewScript(`
local current = redis.call('INCR', KEYS[1])
if current == 1 then
  redis.call('PEXPIRE', KEYS[1], ARGV[1])
end
local ttl = redis.call('PTTL', KEYS[1])
if ttl < 0 then
  redis.call('PEXPIRE', KEYS[1], ARGV[1])
  ttl = tonumber(ARGV[1])
end
return {current, ttl}
`)

type Cache struct {
	rdb        *redis.Client
	configured bool
}

func NewCache(url string) (*Cache, error) {
	if url == "" {
		return &Cache{}, nil
	}
	rdb := redis.NewClient(&redis.Options{Addr: redisAddr(url), Password: redisPassword(url), DB: 0})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		_ = rdb.Close()
		slog.Warn("redis unavailable; continuing without cache", "error", err)
		return &Cache{configured: true}, nil
	}
	return &Cache{rdb: rdb, configured: true}, nil
}

func (c *Cache) Close() error {
	if c == nil || c.rdb == nil {
		return nil
	}
	return c.rdb.Close()
}

// Health reports whether Redis is both configured and currently reachable.
// Redis is optional, so a failure must not make the whole Server unready; the
// readiness payload exposes it as a separate boolean instead.
func (c *Cache) Health(ctx context.Context) error {
	if c == nil || !c.configured || c.rdb == nil {
		return errCacheUnavailable
	}
	return c.rdb.Ping(ctx).Err()
}

func (c *Cache) SetPresence(ctx context.Context, deviceID string) {
	if c == nil || c.rdb == nil {
		return
	}
	_ = c.rdb.Set(ctx, "presence:"+deviceID, "online", 45*time.Second).Err()
}

func (c *Cache) ClearPresence(ctx context.Context, deviceID string) {
	if c == nil || c.rdb == nil {
		return
	}
	_ = c.rdb.Del(ctx, "presence:"+deviceID).Err()
}

func (c *Cache) CachedJSON(ctx context.Context, key string, ttl time.Duration, load func() ([]byte, error)) ([]byte, error) {
	if c == nil || c.rdb == nil {
		return load()
	}
	if value, err := c.rdb.Get(ctx, key).Bytes(); err == nil {
		return value, nil
	}
	value, err := load()
	if err != nil {
		return nil, err
	}
	_ = c.rdb.Set(ctx, key, value, ttl).Err()
	return value, nil
}

// Minimal URL parsing without pulling credentials into logs.
func redisAddr(raw string) string {
	// redis://host:port/db
	const prefix = "redis://"
	if len(raw) > len(prefix) && raw[:len(prefix)] == prefix {
		rest := raw[len(prefix):]
		for i := 0; i < len(rest); i++ {
			if rest[i] == '/' {
				rest = rest[:i]
				break
			}
		}
		for i := 0; i < len(rest); i++ {
			if rest[i] == '@' {
				rest = rest[i+1:]
				break
			}
		}
		if rest != "" {
			return rest
		}
	}
	return raw
}

func redisPassword(raw string) string {
	// The optional password is the part between ":" and "@".
	const prefix = "redis://"
	if len(raw) <= len(prefix) {
		return ""
	}
	rest := raw[len(prefix):]
	at := -1
	for i := 0; i < len(rest); i++ {
		if rest[i] == '@' {
			at = i
			break
		}
	}
	if at < 0 {
		return ""
	}
	auth := rest[:at]
	for i := 0; i < len(auth); i++ {
		if auth[i] == ':' {
			return auth[i+1:]
		}
	}
	return ""
}

func (c *Cache) Enabled() bool { return c != nil && c.rdb != nil }

// IncrWindow atomically increments a fixed-window counter and returns its
// count plus remaining TTL. The Lua script sets the expiry only on the first
// increment of a window.
func (c *Cache) IncrWindow(ctx context.Context, key string, window time.Duration) (int64, time.Duration, error) {
	if c == nil || c.rdb == nil {
		return 0, 0, errCacheUnavailable
	}
	if window <= 0 {
		window = time.Second
	}
	result, err := rateLimitIncrScript.Run(ctx, c.rdb, []string{key}, window.Milliseconds()).Result()
	if err != nil {
		return 0, 0, err
	}
	values, ok := result.([]interface{})
	if !ok || len(values) != 2 {
		return 0, 0, errors.New("unexpected redis rate limit result")
	}
	count := redisInt64(values[0])
	ttlMillis := redisInt64(values[1])
	if ttlMillis <= 0 {
		ttlMillis = window.Milliseconds()
	}
	return count, time.Duration(ttlMillis) * time.Millisecond, nil
}

func redisInt64(value interface{}) int64 {
	switch typed := value.(type) {
	case int64:
		return typed
	case int:
		return int64(typed)
	case string:
		parsed, _ := strconv.ParseInt(typed, 10, 64)
		return parsed
	case []byte:
		parsed, _ := strconv.ParseInt(string(typed), 10, 64)
		return parsed
	default:
		return 0
	}
}
