package internal

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newStaticFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"index.html":        "<html><body>client-index</body></html>",
		"sw.js":             "self.addEventListener('push',()=>{})",
		"assets/app-abc.js": "console.log('asset-bytes')",
	} {
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(name)), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestStaticCachePolicy(t *testing.T) {
	server := &Server{cfg: Config{WebDir: newStaticFixture(t)}}
	for path, wantNoCache := range map[string]bool{
		"/": true, "/index.html": true, "/sw.js": true, "/assets/app-abc.js": false, "/some/spa/route": true,
	} {
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, path, nil)
		server.handleStatic(recorder, request)
		got := recorder.Header().Get("Cache-Control")
		if wantNoCache && !strings.Contains(got, "no-cache") {
			t.Errorf("%s Cache-Control = %q, want no-cache", path, got)
		}
		if !wantNoCache && !strings.Contains(got, "immutable") {
			t.Errorf("%s Cache-Control = %q, want immutable", path, got)
		}
	}
}

// TestStaticServesHashedAssetBytes guards the Windows path bug: URL paths must
// be cleaned with forward-slash semantics so "/assets/<hash>.js" reaches the
// on-disk assets directory instead of silently falling back to index.html.
func TestStaticServesHashedAssetBytes(t *testing.T) {
	server := &Server{cfg: Config{WebDir: newStaticFixture(t)}}
	recorder := httptest.NewRecorder()
	server.handleStatic(recorder, httptest.NewRequest(http.MethodGet, "/assets/app-abc.js", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status %d", recorder.Code)
	}
	if body := recorder.Body.String(); !strings.Contains(body, "asset-bytes") {
		t.Fatalf("served wrong file for /assets/app-abc.js: %q", body)
	}
	if got := recorder.Header().Get("Cache-Control"); !strings.Contains(got, "immutable") {
		t.Fatalf("Cache-Control = %q, want immutable", got)
	}
}

// TestStaticUnknownGETFallsBackToIndex makes the history-route contract
// explicit. The retired /h/ prefix is intercepted by the mux before this
// handler (see retired_gateway_test.go).
func TestStaticUnknownGETFallsBackToIndex(t *testing.T) {
	server := &Server{cfg: Config{WebDir: newStaticFixture(t)}}
	for _, target := range []string{"/s/abc", "/workspace/1"} {
		recorder := httptest.NewRecorder()
		server.handleStatic(recorder, httptest.NewRequest(http.MethodGet, target, nil))
		if recorder.Code != http.StatusOK {
			t.Errorf("%s: status %d, want 200", target, recorder.Code)
		}
		if body := recorder.Body.String(); !strings.Contains(body, "client-index") {
			t.Errorf("%s: body = %q, want index fallback", target, body)
		}
		if got := recorder.Header().Get("Cache-Control"); !strings.Contains(got, "no-cache") {
			t.Errorf("%s: Cache-Control = %q, want no-cache", target, got)
		}
	}
}

func TestStaticDoesNotSwallowAPI(t *testing.T) {
	server := &Server{cfg: Config{WebDir: newStaticFixture(t)}}
	recorder := httptest.NewRecorder()
	server.handleStatic(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/unknown", nil))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404 for unknown API path", recorder.Code)
	}
	if strings.Contains(recorder.Body.String(), "client-index") {
		t.Fatal("static handler served index.html for an /api/ path")
	}
}
