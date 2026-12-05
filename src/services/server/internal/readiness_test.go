package internal

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// newTestServer builds a server with the isolated test configuration used by
// readiness and other DB-backed suites.
func newTestServer(t *testing.T, store *Store, cache *Cache) *Server {
	t.Helper()
	server := NewServer(Config{
		Env: "development", Secret: strings.Repeat("s", 32), PublicURL: "http://127.0.0.1",
		AccessTTL: time.Minute, RefreshTTL: time.Hour, CommandTTL: time.Minute,
		RateLimitDisabled: true, AssetDir: t.TempDir(),
	}, store, cache, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { _ = server.Close() })
	return server
}

func readyzRedis(t *testing.T, server *Server) bool {
	t.Helper()
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("readyz status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var payload struct {
		Database bool `json:"database"`
		Redis    bool `json:"redis"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if !payload.Database {
		t.Fatalf("readyz database = false, body = %s", recorder.Body.String())
	}
	return payload.Redis
}

func TestReadyzReportsRedisTruthfully(t *testing.T) {
	store := NewStore(testStorePool(t))

	t.Run("not configured", func(t *testing.T) {
		cache, err := NewCache("")
		if err != nil {
			t.Fatal(err)
		}
		server := newTestServer(t, store, cache)
		if readyzRedis(t, server) {
			t.Fatal("readyz reported redis:true when Redis was not configured")
		}
	})

	t.Run("configured but down at startup", func(t *testing.T) {
		cache, err := NewCache("redis://127.0.0.1:1")
		if err != nil {
			t.Fatal(err)
		}
		if !cache.configured || cache.rdb != nil {
			t.Fatalf("cache state = configured:%v rdb:%v, want configured:true rdb:nil", cache.configured, cache.rdb != nil)
		}
		server := newTestServer(t, store, cache)
		if readyzRedis(t, server) {
			t.Fatal("readyz reported redis:true for configured-but-down Redis")
		}
	})

	t.Run("running down", func(t *testing.T) {
		cache := &Cache{configured: true, rdb: redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})}
		server := newTestServer(t, store, cache)
		if readyzRedis(t, server) {
			t.Fatal("readyz reported redis:true for running-but-down Redis")
		}
		_ = cache.Close()
	})

	t.Run("healthy", func(t *testing.T) {
		rawURL := os.Getenv("WAYSTATION_TEST_REDIS_URL")
		if rawURL == "" {
			t.Skip("WAYSTATION_TEST_REDIS_URL is not set")
		}
		cache, err := NewCache(rawURL)
		if err != nil {
			t.Fatal(err)
		}
		if !cache.Enabled() {
			t.Skip("test Redis is not reachable")
		}
		t.Cleanup(func() { _ = cache.Close() })
		server := newTestServer(t, store, cache)
		if !readyzRedis(t, server) {
			t.Fatal("readyz reported redis:false for healthy Redis")
		}
	})
}
