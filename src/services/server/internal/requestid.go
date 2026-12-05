package internal

import (
	"context"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"
)

type requestIDContextKey struct{}

const maxRequestIDLength = 64

// withRequestID attaches a validated request id to the context. Empty ids are
// ignored so callers can pass an optional frame request id.
func withRequestID(ctx context.Context, requestID string) context.Context {
	if ctx == nil || requestID == "" {
		return ctx
	}
	return context.WithValue(ctx, requestIDContextKey{}, requestID)
}

func requestIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	value, _ := ctx.Value(requestIDContextKey{}).(string)
	return value
}

func newRequestID() string {
	return uuid.Must(uuid.NewV7()).String()
}

// sanitizeRequestID accepts only a bounded, log-safe token. A client-supplied
// X-Request-Id is honored when valid; otherwise the middleware generates one.
func sanitizeRequestID(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > maxRequestIDLength {
		return ""
	}
	for _, r := range raw {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case r == '-', r == '_', r == '.', r == ':':
		default:
			return ""
		}
	}
	return raw
}

// requestIDMiddleware makes the request id available to handlers and logs and
// echoes it back. It must sit outside the metrics and CORS wrappers so every
// downstream log line can correlate.
func requestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestID := sanitizeRequestID(r.Header.Get("X-Request-Id"))
		if requestID == "" {
			requestID = newRequestID()
		}
		w.Header().Set("X-Request-Id", requestID)
		next.ServeHTTP(w, r.WithContext(withRequestID(r.Context(), requestID)))
	})
}

// requestLogger returns the server logger enriched with request_id when one is
// present. It intentionally never logs frame payloads or tokens.
func (s *Server) requestLogger(ctx context.Context) *slog.Logger {
	logger := s.logger
	if logger == nil {
		logger = slog.Default()
	}
	if requestID := requestIDFromContext(ctx); requestID != "" {
		logger = logger.With("request_id", requestID)
	}
	return logger
}

// frameContext overlays an optional frame-level request id on the connection
// context. Connector frames fall back to outbox_id so replays remain traceable.
func frameContext(ctx context.Context, requestID string) context.Context {
	if id := sanitizeRequestID(requestID); id != "" {
		return withRequestID(ctx, id)
	}
	return ctx
}
