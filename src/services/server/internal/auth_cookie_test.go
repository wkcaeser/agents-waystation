package internal

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestAuthCookiePolicyForTauri(t *testing.T) {
	server := &Server{cfg: Config{AccessTTL: time.Minute, RefreshTTL: time.Hour}}
	request := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
	request.Header.Set("Origin", "http://tauri.localhost")
	recorder := httptest.NewRecorder()
	server.setAuthCookies(recorder, request, "access", "refresh")

	cookies := recorder.Result().Cookies()
	if len(cookies) != 2 {
		t.Fatalf("cookies = %d, want 2", len(cookies))
	}
	for _, cookie := range cookies {
		if !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteNoneMode {
			t.Fatalf("tauri cookie attributes = %+v, want HttpOnly Secure SameSite=None", cookie)
		}
	}
}

func TestAuthCookiePolicyForWeb(t *testing.T) {
	server := &Server{cfg: Config{AccessTTL: time.Minute, RefreshTTL: time.Hour}}
	request := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
	request.Header.Set("Origin", "https://waystation.example.com")
	recorder := httptest.NewRecorder()
	server.setAuthCookies(recorder, request, "access", "refresh")

	cookies := recorder.Result().Cookies()
	if len(cookies) != 2 {
		t.Fatalf("cookies = %d, want 2", len(cookies))
	}
	for _, cookie := range cookies {
		if !cookie.HttpOnly || cookie.Secure || cookie.SameSite != http.SameSiteLaxMode {
			t.Fatalf("web cookie attributes = %+v, want HttpOnly SameSite=Lax without Secure on HTTP", cookie)
		}
	}
}

func TestTauriOriginMatchesStrictPortalSet(t *testing.T) {
	cases := []struct {
		origin string
		want   bool
	}{
		{"tauri://localhost", true},
		{"http://tauri.localhost", true},
		{"https://tauri.localhost", true},
		{"HTTPS://TAURI.LOCALHOST", true},
		{"tauri://evil", false},
		{"tauri://localhost.evil", false},
		{"http://tauri.localhost.evil", false},
		{"http://tauri.localhost:1234", false},
		{"https://user@tauri.localhost", false},
		{"tauri://localhost?x=1", false},
	}
	for _, tc := range cases {
		request := httptest.NewRequest(http.MethodGet, "/", nil)
		request.Header.Set("Origin", tc.origin)
		if got := isTauriOrigin(request); got != tc.want {
			t.Errorf("isTauriOrigin(%q) = %v, want %v", tc.origin, got, tc.want)
		}
	}
}
