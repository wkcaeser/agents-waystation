package internal

import (
	"net/http/httptest"
	"testing"
)

func TestDefaultLocaleFromRequest(t *testing.T) {
	cases := []struct {
		name   string
		geo    string
		cf     string
		accept string
		want   string
	}{
		{name: "china-geo", geo: "CN", want: "zh"},
		{name: "us-geo", geo: "US", want: "en"},
		{name: "cloudflare-china", cf: "CN", want: "zh"},
		{name: "browser-zh", accept: "zh-CN,zh;q=0.9,en;q=0.8", want: "zh"},
		{name: "browser-en", accept: "en-US,en;q=0.9", want: "en"},
		{name: "unknown", want: "en"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest("GET", "/api/v1/auth/me", nil)
			if tc.geo != "" {
				request.Header.Set("X-Geo-Country", tc.geo)
			}
			if tc.cf != "" {
				request.Header.Set("CF-IPCountry", tc.cf)
			}
			if tc.accept != "" {
				request.Header.Set("Accept-Language", tc.accept)
			}
			if got := defaultLocaleFromRequest(request); got != tc.want {
				t.Fatalf("locale = %q, want %q", got, tc.want)
			}
		})
	}
}
