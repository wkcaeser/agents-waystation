package internal

import (
	"context"
	"time"
)

// Priming is a per-session gate: while an empty window is being materialized
// from the Host, live batches are queued by the ingest worker but not committed.
// This keeps the durable log from sequencing a live event before the older tail
// it follows. The worker waits on the gate; the materialization path ingests the
// tail, publishes the window snapshot, then opens the gate.
const primingTimeout = 10 * time.Second

type primingState struct {
	started time.Time
	timer   *time.Timer
}

// beginPriming marks a session as waiting for its tail materialization.
func (s *Server) beginPriming(sessionID string) {
	if s == nil || sessionID == "" {
		return
	}
	s.primingMu.Lock()
	if _, exists := s.priming[sessionID]; exists {
		s.primingMu.Unlock()
		return
	}
	state := &primingState{started: time.Now()}
	state.timer = time.AfterFunc(primingTimeout, func() {
		s.flushPriming(sessionID)
	})
	s.priming[sessionID] = state
	s.primingMu.Unlock()
}

// isPriming reports whether the session is waiting for materialization.
func (s *Server) isPriming(sessionID string) bool {
	s.primingMu.Lock()
	defer s.primingMu.Unlock()
	_, ok := s.priming[sessionID]
	return ok
}

// endPriming opens the gate. The caller must publish the refreshed window
// snapshot first so subscribers see the window before buffered live events.
func (s *Server) endPriming(sessionID string) {
	s.primingMu.Lock()
	state := s.priming[sessionID]
	delete(s.priming, sessionID)
	s.primingMu.Unlock()
	if state != nil && state.timer != nil {
		state.timer.Stop()
	}
}

// waitPriming blocks until the gate opens. It returns false when the server is
// shutting down.
func (s *Server) waitPriming(ctx context.Context, sessionID string) bool {
	if !s.isPriming(sessionID) {
		return true
	}
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
			if !s.isPriming(sessionID) {
				return true
			}
		}
	}
}

// flushPriming is the timeout path: open the gate and refresh the window so a
// pending client does not wait forever when the Host never answers.
func (s *Server) flushPriming(sessionID string) {
	if !s.isPriming(sessionID) {
		return
	}
	s.notifyV2BackfillWindow(context.Background(), sessionID)
	s.endPriming(sessionID)
}
