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
const (
	defaultPrimingTimeout   = 10 * time.Second
	defaultPrimingChunkIdle = 2 * time.Second
)

type primingState struct {
	started    time.Time
	timer      *time.Timer
	refs       int
	generation uint64
	// materializationRequested is set once a backfill/materialization request
	// was accepted by the connector for this gate. A failed subscriber's
	// release does not open the gate while another request is in flight.
	materializationRequested bool
	// inFlight counts materialization chunks currently being persisted; the
	// timeout must not open the gate while a chunk ingest is active.
	inFlight int
	// inFlightWatchdog is set once a timeout fires while a chunk ingest is
	// active. The next watchdog expiry force-opens the gate so a stuck ingest
	// cannot wedge it forever.
	inFlightWatchdog bool
	// finalCapable is set when the connector advertised
	// events.materialization.final. Such a connector only completes on Final
	// (or the escape timeout), never on the legacy chunk-idle heuristic.
	finalCapable bool
	// needsRepair is set by materialization chunks that detected an identity
	// conflict; the gate is opened and then repaired.
	needsRepair bool
}

type primingClaim struct {
	sessionID string
	state     *primingState
	released  bool
}

func (s *Server) primingInitialTimeout() time.Duration {
	if s != nil && s.primingTimeout > 0 {
		return s.primingTimeout
	}
	return defaultPrimingTimeout
}

func (s *Server) primingChunkIdle() time.Duration {
	if s != nil && s.primingIdle > 0 {
		return s.primingIdle
	}
	return defaultPrimingChunkIdle
}

func (s *Server) primingChunkDelay(state *primingState) time.Duration {
	if state != nil && state.finalCapable {
		// Final-capable connectors complete explicitly on the final batch. Use
		// the initial/escape timeout while chunks arrive so a slow serialized
		// connector is not mistaken for the legacy no-Final protocol.
		return s.primingInitialTimeout()
	}
	return s.primingChunkIdle()
}

// schedulePrimingLocked (re)arms the timeout for state. The callback captures a
// generation token so a timer that already fired cannot act after a chunk
// reset or a replacement gate.
func (s *Server) schedulePrimingLocked(sessionID string, state *primingState, delay time.Duration) {
	if state == nil {
		return
	}
	if state.timer != nil {
		state.timer.Stop()
	}
	state.generation++
	generation := state.generation
	state.timer = time.AfterFunc(delay, func() {
		s.flushPriming(sessionID, state, generation)
	})
}

// beginPriming registers one claim on the session gate and returns the claim
// used to release it on failure. Callers may ignore the return value when the
// gate is ended by a final materialization batch or timeout.
func (s *Server) beginPriming(sessionID string) *primingClaim {
	if s == nil || sessionID == "" {
		return nil
	}
	s.primingMu.Lock()
	state := s.priming[sessionID]
	if state == nil {
		state = &primingState{started: time.Now()}
		s.priming[sessionID] = state
		s.schedulePrimingLocked(sessionID, state, s.primingInitialTimeout())
	}
	state.refs++
	s.primingMu.Unlock()
	return &primingClaim{sessionID: sessionID, state: state}
}

// releasePriming drops one caller's claim. The gate stays closed while another
// claim exists or a materialization request is in flight, so an unrelated
// subscriber failure cannot open another subscriber's gate. It returns true
// when this release removed the gate.
func (s *Server) releasePriming(claim *primingClaim) bool {
	if s == nil || claim == nil || claim.sessionID == "" {
		return false
	}
	s.primingMu.Lock()
	defer s.primingMu.Unlock()
	if claim.released {
		return false
	}
	claim.released = true
	state := s.priming[claim.sessionID]
	if state == nil || state != claim.state {
		return false
	}
	if state.refs > 0 {
		state.refs--
	}
	if state.refs == 0 && !state.materializationRequested && state.inFlight == 0 {
		delete(s.priming, claim.sessionID)
		if state.timer != nil {
			state.timer.Stop()
		}
		return true
	}
	return false
}

// primingClaimIsLast reports whether claim is the only remaining reason to keep
// the gate closed. It is used by the failed-subscribe path to publish a
// non-pending snapshot only when no other subscriber/materialization needs the
// gate.
func (s *Server) primingClaimIsLast(claim *primingClaim) bool {
	if s == nil || claim == nil {
		return false
	}
	s.primingMu.Lock()
	defer s.primingMu.Unlock()
	state := s.priming[claim.sessionID]
	return state != nil && state == claim.state && state.refs <= 1 && !state.materializationRequested && state.inFlight == 0
}

// resolveFailedPriming clears this subscriber's claim. If it was the last
// claimant with no materialization request in flight, it broadcasts a
// non-pending snapshot before opening the gate; otherwise other subscribers'
// materialization continues undisturbed.
func (s *Server) resolveFailedPriming(ctx context.Context, sessionID string, claim *primingClaim) {
	if claim == nil {
		s.notifyV2BackfillWindow(ctx, sessionID)
		s.endPriming(sessionID)
		return
	}
	if s.primingClaimIsLast(claim) {
		s.notifyV2BackfillWindow(ctx, sessionID)
	}
	s.releasePriming(claim)
}

// isPriming reports whether the session is waiting for materialization.
func (s *Server) isPriming(sessionID string) bool {
	s.primingMu.Lock()
	defer s.primingMu.Unlock()
	_, ok := s.priming[sessionID]
	return ok
}

// endPriming force-opens the gate. It returns whether a pending repair should
// be scheduled after the caller has published its snapshot.
func (s *Server) endPriming(sessionID string) bool {
	s.primingMu.Lock()
	state := s.priming[sessionID]
	if state == nil {
		s.primingMu.Unlock()
		return false
	}
	delete(s.priming, sessionID)
	if state.timer != nil {
		state.timer.Stop()
	}
	repair := state.needsRepair
	s.primingMu.Unlock()
	return repair
}

// endPrimingState ends the gate only if expected is still the current state.
func (s *Server) endPrimingState(sessionID string, expected *primingState) (removed, repair bool) {
	s.primingMu.Lock()
	state := s.priming[sessionID]
	if state == nil || state != expected {
		s.primingMu.Unlock()
		return false, false
	}
	delete(s.priming, sessionID)
	if state.timer != nil {
		state.timer.Stop()
	}
	repair = state.needsRepair
	s.primingMu.Unlock()
	return true, repair
}

// markPrimingMaterialization records that a materialization request was queued
// to the connector, so subscriber failures no longer open the gate early.
func (s *Server) markPrimingMaterialization(sessionID string) {
	s.primingMu.Lock()
	if state := s.priming[sessionID]; state != nil {
		state.materializationRequested = true
		// Each accepted materialization request is activity: invalidate the
		// current timer callback and give the request a fresh initial timeout so
		// a request queued near the deadline does not immediately expire.
		s.schedulePrimingLocked(sessionID, state, s.primingInitialTimeout())
	}
	s.primingMu.Unlock()
}

// setPrimingFinalCapability records whether the current connector will send
// EventBatch.Final on its last materialization chunk.
func (s *Server) setPrimingFinalCapability(sessionID string, finalCapable bool) {
	s.primingMu.Lock()
	if state := s.priming[sessionID]; state != nil {
		state.finalCapable = finalCapable
	}
	s.primingMu.Unlock()
}

// markPrimingNeedsRepair records a materialization chunk identity conflict. It
// returns true when a gate exists to defer the repair until the gate closes.
func (s *Server) markPrimingNeedsRepair(sessionID string) bool {
	s.primingMu.Lock()
	defer s.primingMu.Unlock()
	if state := s.priming[sessionID]; state != nil {
		state.needsRepair = true
		return true
	}
	return false
}

func (s *Server) primingNeedsRepair(sessionID string) bool {
	s.primingMu.Lock()
	defer s.primingMu.Unlock()
	state := s.priming[sessionID]
	return state != nil && state.needsRepair
}

// beginPrimingChunk marks the start of one materialization chunk ingest. Each
// chunk extends the timeout so a slow link cannot open the gate mid-stream.
func (s *Server) beginPrimingChunk(sessionID string) {
	s.primingMu.Lock()
	defer s.primingMu.Unlock()
	if state := s.priming[sessionID]; state != nil {
		state.materializationRequested = true
		if state.inFlight == 0 {
			state.inFlightWatchdog = false
		}
		state.inFlight++
		s.schedulePrimingLocked(sessionID, state, s.primingChunkDelay(state))
	}
}

// endPrimingChunk marks the end of one materialization chunk ingest and arms
// the next timer: chunk-idle for legacy connectors, or the initial/escape
// timeout for connectors that advertise EventBatch.Final.
func (s *Server) endPrimingChunk(sessionID string) {
	s.primingMu.Lock()
	defer s.primingMu.Unlock()
	if state := s.priming[sessionID]; state != nil {
		if state.inFlight > 0 {
			state.inFlight--
		}
		if state.inFlight == 0 {
			state.inFlightWatchdog = false
		}
		s.schedulePrimingLocked(sessionID, state, s.primingChunkDelay(state))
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

// flushPriming is the timeout/idle path: publish the current window and open
// the gate. Activity arriving while notify runs keeps the gate closed and arms
// a fresh initial timeout.
func (s *Server) flushPriming(sessionID string, expected *primingState, generation uint64) {
	s.primingMu.Lock()
	state := s.priming[sessionID]
	if state == nil || state != expected || state.generation != generation {
		s.primingMu.Unlock()
		return
	}
	if state.inFlight > 0 {
		if !state.inFlightWatchdog {
			// A materialization chunk is still being persisted. Do not publish a
			// partial window, but arm a bounded watchdog so a stuck ingest cannot
			// wedge the gate with no timer.
			state.inFlightWatchdog = true
			s.schedulePrimingLocked(sessionID, state, s.primingInitialTimeout())
			s.primingMu.Unlock()
			return
		}
		// The watchdog expired while the chunk is still in flight. Remove the
		// gate immediately with no DB I/O: the chunk may hold a session write
		// lock, and even the coverage UPDATE used to mark repair can block behind
		// a stuck PostgreSQL transaction. Record the repair obligation in memory
		// first (with a retryable persistence worker) so the gate cannot wedge.
		epoch := s.beginWatchdogRepair(sessionID, state.finalCapable, state.inFlight)
		delete(s.priming, sessionID)
		if state.timer != nil {
			state.timer.Stop()
		}
		s.primingMu.Unlock()
		go s.persistWatchdogRepair(sessionID, epoch)
		return
	}
	observedRefs := state.refs
	observedRequested := state.materializationRequested
	s.primingMu.Unlock()

	s.notifyV2BackfillWindow(context.Background(), sessionID)

	s.primingMu.Lock()
	state = s.priming[sessionID]
	if state == nil || state != expected {
		s.primingMu.Unlock()
		return
	}
	if state.generation != generation || state.inFlight > 0 ||
		state.refs != observedRefs || state.materializationRequested != observedRequested {
		// A chunk, new subscriber, or materialization request arrived while we
		// were notifying. Keep the gate closed (or leave it to a final chunk)
		// and arm a fresh initial timeout so it cannot get stuck open/closed.
		s.schedulePrimingLocked(sessionID, state, s.primingInitialTimeout())
		s.primingMu.Unlock()
		return
	}
	delete(s.priming, sessionID)
	if state.timer != nil {
		state.timer.Stop()
	}
	repair := state.needsRepair
	s.primingMu.Unlock()
	if repair {
		go s.repairSessionAsync(sessionID)
	}
}
