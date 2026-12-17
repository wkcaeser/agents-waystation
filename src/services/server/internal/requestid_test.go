package internal

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRequestIDMiddlewarePropagatesAndSanitizes(t *testing.T) {
	handler := requestIDMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, requestIDFromContext(r.Context()))
	}))

	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.Header.Set("X-Request-Id", "req-0190b6b7_ok")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if got := response.Header().Get("X-Request-Id"); got != "req-0190b6b7_ok" {
		t.Fatalf("response request id = %q", got)
	}
	if got := response.Body.String(); got != "req-0190b6b7_ok" {
		t.Fatalf("context request id = %q", got)
	}

	for _, invalid := range []string{"bad id", "line\nbreak", strings.Repeat("x", maxRequestIDLength+1)} {
		request = httptest.NewRequest(http.MethodGet, "/", nil)
		request.Header.Set("X-Request-Id", invalid)
		response = httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		generated := response.Header().Get("X-Request-Id")
		if generated == "" || generated == invalid || len(generated) > maxRequestIDLength {
			t.Fatalf("invalid request id %q produced %q", invalid, generated)
		}
		if body := response.Body.String(); body != generated {
			t.Fatalf("context request id = %q, response header = %q", body, generated)
		}
	}
}

func TestRequestLoggerIncludesRequestIDOnly(t *testing.T) {
	var output bytes.Buffer
	server := &Server{logger: slog.New(slog.NewTextHandler(&output, nil))}
	logger := server.requestLogger(withRequestID(context.Background(), "req-123"))
	logger.Info("command accepted", "command_id", "cmd-1", "session_id", "ses-1")
	line := output.String()
	for _, want := range []string{"request_id=req-123", "command_id=cmd-1", "session_id=ses-1"} {
		if !strings.Contains(line, want) {
			t.Fatalf("log line is missing %q: %s", want, line)
		}
	}
	if strings.Contains(line, "payload") || strings.Contains(line, "token") {
		t.Fatalf("log line unexpectedly contains sensitive fields: %s", line)
	}

	output.Reset()
	server.requestLogger(context.Background()).Warn("no request context")
	if !strings.Contains(output.String(), "no request context") || strings.Contains(output.String(), "request_id=") {
		t.Fatalf("unexpected log line: %s", output.String())
	}
}

func TestFrameContextFallsBackAndSanitizes(t *testing.T) {
	base := withRequestID(context.Background(), "connection-request")
	if got := requestIDFromContext(frameContext(base, "frame request")); got != "connection-request" {
		t.Fatalf("invalid frame id should keep connection id, got %q", got)
	}
	if got := requestIDFromContext(frameContext(base, "frame-request")); got != "frame-request" {
		t.Fatalf("frame request id = %q", got)
	}
	if got := requestIDFromContext(frameContext(base, "")); got != "connection-request" {
		t.Fatalf("empty frame id should keep connection id, got %q", got)
	}
}
