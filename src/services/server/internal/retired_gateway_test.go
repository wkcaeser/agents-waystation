package internal

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newTestHandler builds the real Server.Handler with a static client fixture.
// Handlers that need the database are never reached by these requests, so the
// store/cache can stay nil.
func newTestHandler(t *testing.T, webDir string) http.Handler {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	server := NewServer(Config{WebDir: webDir}, nil, nil, logger)
	t.Cleanup(func() { _ = server.Close() })
	return server.Handler()
}

func writeTestClient(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"index.html":        `<!doctype html><html><head><title>fused-client</title><script src="/assets/app-abc.js"></script></head><body>client</body></html>`,
		"sw.js":             "self.addEventListener('push',()=>{})",
		"assets/app-abc.js": "console.log('fused')",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(name)), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// TestRetiredGatewayPrefixReturnsNotFound locks the retired-gateway contract: the old /h/
// reverse proxy is gone, and the prefix is an explicit 404 rather than a
// static-hosted client route. No Location redirect and no gateway response.
func TestRetiredGatewayPrefixReturnsNotFound(t *testing.T) {
	handler := newTestHandler(t, writeTestClient(t))
	for _, target := range []string{"/h", "/h/", "/h/abc", "/h/abc/", "/h/abc/api/status", "/h/host-1/assets/index.js"} {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, target, nil))
		if recorder.Code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", target, recorder.Code)
		}
		if location := recorder.Header().Get("Location"); location != "" {
			t.Errorf("%s: unexpected redirect to %q; /h/ must not be a gateway route", target, location)
		}
		if body := recorder.Body.String(); strings.Contains(body, "<title>fused-client</title>") {
			t.Errorf("%s: /h/ must not fall back to the client index", target)
		}
	}
}

// TestClientShellAndDeepLinksLoadWithoutServerRedirects covers the client shell and deep-link contract:
// "/" and the client history routes are public documents, so the client itself
// decides when to show the login screen. No server 302 loop is involved.
func TestClientShellAndDeepLinksLoadWithoutServerRedirects(t *testing.T) {
	handler := newTestHandler(t, writeTestClient(t))
	for _, target := range []string{"/", "/s/abc", "/some/client/route"} {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, target, nil))
		if recorder.Code != http.StatusOK {
			t.Errorf("%s: status %d, want 200", target, recorder.Code)
		}
		if location := recorder.Header().Get("Location"); location != "" {
			t.Errorf("%s: client document must not be server-redirected, got %q", target, location)
		}
		if !strings.Contains(recorder.Body.String(), "<title>fused-client</title>") {
			t.Errorf("%s: did not serve index.html", target)
		}
	}
}

// TestLoginPortalAndTicketSurviveGatewayRetirement keeps the two required
// server endpoints mounted without restoring /h/.
func TestLoginPortalAndTicketSurviveGatewayRetirement(t *testing.T) {
	handler := newTestHandler(t, writeTestClient(t))

	login := httptest.NewRecorder()
	handler.ServeHTTP(login, httptest.NewRequest(http.MethodGet, "/login?next=%2Fs%2Fabc", nil))
	if login.Code != http.StatusOK {
		t.Fatalf("GET /login: status %d, want 200", login.Code)
	}
	if !strings.Contains(login.Body.String(), `value="/s/abc"`) {
		t.Fatalf("GET /login did not preserve next=/s/abc: %s", login.Body.String())
	}

	portal := httptest.NewRecorder()
	handler.ServeHTTP(portal, httptest.NewRequest(http.MethodGet, "/portal", nil))
	if portal.Code != http.StatusFound || portal.Header().Get("Location") != "/login?next=%2Fportal" {
		t.Fatalf("GET /portal: got %d %q, want redirect to portal login", portal.Code, portal.Header().Get("Location"))
	}

	ticket := httptest.NewRecorder()
	handler.ServeHTTP(ticket, httptest.NewRequest(http.MethodPost, "/api/v1/realtime/ticket", strings.NewReader(`{"hostId":"h1"}`)))
	if ticket.Code != http.StatusUnauthorized {
		t.Fatalf("POST /api/v1/realtime/ticket without auth: status %d, want 401 (mounted, not static fallback)", ticket.Code)
	}
}

func TestAPIRequestsAreNotSwallowedByStatic(t *testing.T) {
	handler := newTestHandler(t, writeTestClient(t))

	hosts := httptest.NewRecorder()
	handler.ServeHTTP(hosts, httptest.NewRequest(http.MethodGet, "/api/v1/hosts", nil))
	if hosts.Code != http.StatusUnauthorized {
		t.Fatalf("GET /api/v1/hosts without auth: status %d, want 401", hosts.Code)
	}

	unknown := httptest.NewRecorder()
	handler.ServeHTTP(unknown, httptest.NewRequest(http.MethodGet, "/api/v1/does-not-exist", nil))
	if unknown.Code != http.StatusNotFound {
		t.Fatalf("unknown /api/ path: status %d, want 404", unknown.Code)
	}
}
