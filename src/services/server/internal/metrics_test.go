package internal

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestMetricsExpositionFormat(t *testing.T) {
	metrics := NewMetrics()
	metrics.HTTPRequestsTotal.WithLabelValues("GET", "/api/v1/hosts", "200").Inc()
	metrics.HTTPRequestDuration.WithLabelValues("GET", "/api/v1/hosts").Observe(0.008)
	metrics.WSClientConnections.Set(2)
	metrics.WSConnectorConnections.Set(1)
	metrics.CommandsCreated.WithLabelValues("session.send").Add(3)
	metrics.CommandTransitions.WithLabelValues("session.send", commandSucceeded).Inc()
	metrics.ConversationEventsIngested.Add(5)
	metrics.CommandsCleaned.Add(4)
	metrics.RateLimited.WithLabelValues(rateLimitScopeLogin).Inc()
	metrics.RedisUp.Set(1)
	metrics.PGPoolAcquiredConns.Set(1)
	metrics.PGPoolIdleConns.Set(2)
	metrics.PGPoolTotalConns.Set(3)
	metrics.PGPoolMaxConns.Set(10)

	var output bytes.Buffer
	metrics.Write(&output)
	body := output.String()

	required := []string{
		"# HELP waystation_http_requests_total Total HTTP requests processed.",
		"# TYPE waystation_http_requests_total counter",
		`waystation_http_requests_total{method="GET",route="/api/v1/hosts",status="200"} 1`,
		"# TYPE waystation_http_request_duration_seconds histogram",
		`waystation_http_request_duration_seconds_bucket{method="GET",route="/api/v1/hosts",le="0.005"} 0`,
		`waystation_http_request_duration_seconds_bucket{method="GET",route="/api/v1/hosts",le="0.01"} 1`,
		`waystation_http_request_duration_seconds_bucket{method="GET",route="/api/v1/hosts",le="+Inf"} 1`,
		`waystation_http_request_duration_seconds_sum{method="GET",route="/api/v1/hosts"} 0.008`,
		`waystation_http_request_duration_seconds_count{method="GET",route="/api/v1/hosts"} 1`,
		"waystation_ws_client_connections 2",
		"waystation_ws_connector_connections 1",
		`waystation_commands_created_total{kind="session.send"} 3`,
		`waystation_command_transitions_total{kind="session.send",state="succeeded"} 1`,
		"waystation_conversation_events_ingested_total 5",
		"waystation_commands_cleaned_total 4",
		`waystation_rate_limited_total{scope="auth.login"} 1`,
		"waystation_redis_up 1",
		"waystation_pgxpool_acquired_conns 1",
		"waystation_pgxpool_idle_conns 2",
		"waystation_pgxpool_total_conns 3",
		"waystation_pgxpool_max_conns 10",
	}
	for _, want := range required {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics output is missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "\r") {
		t.Fatal("metrics output must use LF line endings")
	}
	sampleLine := regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*(\{[^}]*\})? -?[0-9.eE+]+$`)
	for _, line := range strings.Split(body, "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !sampleLine.MatchString(line) {
			t.Fatalf("invalid exposition line %q", line)
		}
	}
}

func TestMetricsMiddlewareUsesBoundedRoutePatterns(t *testing.T) {
	metrics := NewMetrics()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/assets/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	server := httptest.NewServer(metrics.Middleware(mux))
	t.Cleanup(server.Close)

	response, err := http.Get(server.URL + "/api/v1/assets/0190b6b7-dynamic-id")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d", response.StatusCode)
	}

	var output bytes.Buffer
	metrics.Write(&output)
	body := output.String()
	if !strings.Contains(body, `route="/api/v1/assets/{id}"`) {
		t.Fatalf("route label was not normalized:\n%s", body)
	}
	if strings.Contains(body, "0190b6b7-dynamic-id") {
		t.Fatalf("dynamic path leaked into metric labels:\n%s", body)
	}
	if !strings.Contains(body, `method="GET"`) || !strings.Contains(body, `status="204"`) {
		t.Fatalf("method/status labels missing:\n%s", body)
	}
}

func TestMetricsMethodNormalization(t *testing.T) {
	cases := map[string]string{
		http.MethodGet: "GET", http.MethodPost: "POST", http.MethodDelete: "DELETE",
		"BREW": "OTHER", "": "OTHER",
	}
	for input, want := range cases {
		if got := normalizeHTTPMethod(input); got != want {
			t.Fatalf("normalizeHTTPMethod(%q) = %q, want %q", input, got, want)
		}
	}
	request := &http.Request{Method: http.MethodGet, Pattern: "GET /api/v1/hosts"}
	if got := routeLabel(request); got != "/api/v1/hosts" {
		t.Fatalf("routeLabel = %q", got)
	}
	request = &http.Request{Method: http.MethodOptions}
	if got := routeLabel(request); got != "preflight" {
		t.Fatalf("preflight routeLabel = %q", got)
	}
	request = &http.Request{Method: "BREW"}
	if got := routeLabel(request); got != "unmatched" {
		t.Fatalf("unmatched routeLabel = %q", got)
	}
	request = &http.Request{Method: http.MethodGet, Pattern: "GET /", URL: &url.URL{Path: "/api/v1/does-not-exist"}}
	if got := routeLabel(request); got != "unmatched" {
		t.Fatalf("unmatched API routeLabel = %q", got)
	}
}

type metricsAuthCase struct {
	name       string
	env        string
	token      string
	authorize  string
	wantStatus int
}

func TestMetricsAuthBehavior(t *testing.T) {
	cases := []metricsAuthCase{
		{"development without token", "development", "", "", http.StatusOK},
		{"development token missing", "development", "secret-metrics", "", http.StatusNotFound},
		{"development token wrong", "development", "secret-metrics", "wrong", http.StatusNotFound},
		{"development token correct", "development", "secret-metrics", "secret-metrics", http.StatusOK},
		{"production without token", "production", "", "", http.StatusNotFound},
		{"production token missing", "production", "secret-metrics", "", http.StatusNotFound},
		{"production token correct", "production", "secret-metrics", "secret-metrics", http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			server := NewServer(Config{
				Env: tc.env, MetricsToken: tc.token, Secret: strings.Repeat("s", 32),
				PublicURL: "http://127.0.0.1",
			}, nil, nil, logger)
			t.Cleanup(func() { _ = server.Close() })
			httpServer := httptest.NewServer(server.Handler())
			t.Cleanup(httpServer.Close)

			request, err := http.NewRequest(http.MethodGet, httpServer.URL+"/metrics", nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.authorize != "" {
				request.Header.Set("Authorization", "Bearer "+tc.authorize)
			}
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			if response.StatusCode != tc.wantStatus {
				body, _ := io.ReadAll(response.Body)
				t.Fatalf("status = %d, want %d, body = %s", response.StatusCode, tc.wantStatus, body)
			}
			if tc.wantStatus == http.StatusOK {
				if got := response.Header.Get("Content-Type"); got != metricsContentType {
					t.Fatalf("Content-Type = %q", got)
				}
				body, _ := io.ReadAll(response.Body)
				for _, want := range []string{"waystation_http_requests_total", "waystation_redis_up", "waystation_pgxpool_max_conns"} {
					if !strings.Contains(string(body), want) {
						t.Fatalf("response is missing %q:\n%s", want, body)
					}
				}
			}
		})
	}
}

func TestMetricsMiddlewarePreservesWebSocketUpgrade(t *testing.T) {
	server := NewServer(Config{
		Env: "development", Secret: strings.Repeat("s", 32), PublicURL: "http://127.0.0.1",
		AssetDir: t.TempDir(),
	}, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { _ = server.Close() })
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	target := "ws://" + strings.TrimPrefix(httpServer.URL, "http://") + "/api/v1/realtime"
	conn, _, err := websocket.Dial(ctx, target, nil)
	if err != nil {
		t.Fatalf("websocket upgrade through metrics middleware failed: %v", err)
	}
	_ = conn.Close(websocket.StatusNormalClosure, "test")
}

func TestQueueDepthMetricUsesBoundedLabels(t *testing.T) {
	metrics := NewMetrics()
	server := &Server{metrics: metrics}
	server.recordQueueDepth("session-a", 2)
	server.recordQueueDepth("session-b", 3)
	var output bytes.Buffer
	metrics.Write(&output)
	body := output.String()
	if !strings.Contains(body, "waystation_queue_depth 5") {
		t.Fatalf("queue depth metric missing global total:\n%s", body)
	}
	if strings.Contains(body, "session_id") || strings.Contains(body, "session-a") || strings.Contains(body, "session-b") {
		t.Fatalf("queue depth metric leaked session identifiers into labels:\n%s", body)
	}
	server.recordQueueDepth("session-a", 0)
	output.Reset()
	metrics.Write(&output)
	if !strings.Contains(output.String(), "waystation_queue_depth 3") {
		t.Fatalf("queue depth did not drop cleared session:\n%s", output.String())
	}
	if len(server.queueDepth) != 1 {
		t.Fatalf("internal queue depth tracking = %v, want only session-b", server.queueDepth)
	}
}
