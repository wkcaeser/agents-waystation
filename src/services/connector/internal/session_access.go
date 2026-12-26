package internal

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
)

const (
	sessionAccessCommand   = "session.access"
	sessionTakeoverCommand = "session.takeover"
	sessionAccessTTL       = 90 * time.Second
	sessionAccessWait      = 8 * time.Second
)

type sessionAccessResult struct {
	Status        string `json:"status"`
	Owner         string `json:"owner,omitempty"`
	TakeoverToken string `json:"takeoverToken,omitempty"`
	Released      bool   `json:"released,omitempty"`
}

// An adapter can offer external release only if it can re-identify the exact
// owner and release that owner independently of a mutable session snapshot.
type externalSessionOwner interface {
	same(externalSessionOwner) bool
	release() error
}

type sessionTakeoverOffer struct {
	sessionID, nativeID, kind, dialect string
	expiresAt                          time.Time
	run                                *activeRun
	external                           externalSessionOwner
}

func (r *Runtime) sessionAccess(ctx context.Context, cmd *Command) (string, []byte, error) {
	var payload struct {
		Token string `json:"takeoverToken"`
	}
	if err := json.Unmarshal([]byte(cmd.GetPayloadJson()), &payload); err != nil ||
		(cmd.GetKind() == sessionTakeoverCommand) != (payload.Token != "") {
		return "failed", nil, &commandError{Code: "invalid_payload", Err: errors.New("invalid session access request")}
	}
	r.mu.Lock()
	session := r.scan.ByID[cmd.GetSessionId()]
	r.mu.Unlock()
	if session == nil {
		if scan, err := r.scanAll(ctx); err == nil {
			session = scan.ByID[cmd.GetSessionId()]
		}
	}
	if session == nil {
		return "failed", nil, &commandError{Code: "session_not_found", Err: errors.New("session not found")}
	}
	result, err := r.checkSessionAccess(ctx, session, payload.Token)
	if err != nil {
		return "failed", nil, err
	}
	raw, err := json.Marshal(result)
	return "succeeded", raw, err
}

func (r *Runtime) checkSessionAccess(ctx context.Context, session *ParsedSession, token string) (sessionAccessResult, error) {
	if session.Cwd != "" {
		if err := r.validateWorkspacePath(session.Cwd); err != nil {
			return sessionAccessResult{}, &commandError{Code: "invalid_workspace", Err: err}
		}
	} else if token != "" {
		return sessionAccessResult{}, &commandError{Code: "invalid_workspace", Err: errors.New("the session has no verified workspace")}
	}
	if err := ctx.Err(); err != nil {
		return sessionAccessResult{}, err
	}
	if token != "" {
		return r.takeOverSession(ctx, session, token)
	}
	result, run, external := r.currentSessionAccess(ctx, session)
	if session.Cwd != "" && result.Status == "occupied" && (run != nil || external != nil) {
		result.TakeoverToken = r.offerSessionTakeover(session, run, external)
	}
	return result, nil
}

func (r *Runtime) currentSessionAccess(ctx context.Context, session *ParsedSession) (sessionAccessResult, *activeRun, externalSessionOwner) {
	if result, run, busy := r.localSessionAccess(session.SessionID); busy {
		return result, run, nil
	}
	result, external := r.probeSessionAccess(ctx, session)
	// The probe may cross a network or inspect a process. Prefer a Connector
	// turn registered while it was running over its now-stale answer.
	if result, run, busy := r.localSessionAccess(session.SessionID); busy {
		return result, run, nil
	}
	return result, nil, external
}

func (r *Runtime) localSessionAccess(id string) (sessionAccessResult, *activeRun, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	run := r.running[id]
	if run == nil && r.pendingCommandCancel[id] == nil && !r.sessionReleasing[id] {
		return sessionAccessResult{}, nil, false
	}
	result := sessionAccessResult{Status: "occupied", Owner: "local"}
	if run != nil && !r.sessionReleasing[id] && !run.interrupted &&
		(run.accessInterrupt != nil || (!run.interruptFailClosed && !run.accessNeedsInterrupt && run.cancel != nil) || (run.interruptFailClosed && run.interrupt != nil)) {
		return result, run, true
	}
	return result, nil, true
}

func (r *Runtime) probeSessionAccess(ctx context.Context, session *ParsedSession) (sessionAccessResult, externalSessionOwner) {
	adapter := adapterForKind(session.HarnessKind)
	result := sessionAccessResult{Status: "unknown"}
	if adapter == nil {
		return sessionAccessResult{Status: "unsupported"}, nil
	}
	if session.EventDialect != "acp" && adapter.ProbeAccess != nil {
		result, owner := adapter.ProbeAccess(ctx, r, session)
		if result.Status != "unknown" {
			return result, owner
		}
	}
	// An open native turn indicates activity, but does not identify who owns it.
	// A closed transcript never proves there is no active writer.
	if codexNativeTurnActive(session) || r.claudeNativeTurnActive(session) || dshNativeTurnActive(session) {
		result.Status = "occupied"
	}
	return result, nil
}

func sameExternalSessionOwner(a, b externalSessionOwner) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && a.same(b))
}

func (r *Runtime) offerSessionTakeover(session *ParsedSession, run *activeRun, external externalSessionOwner) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	if r.sessionTakeovers == nil {
		r.sessionTakeovers = make(map[string]sessionTakeoverOffer)
	}
	for key, offer := range r.sessionTakeovers {
		if !now.Before(offer.expiresAt) {
			delete(r.sessionTakeovers, key)
		} else if offer.matches(session) && offer.run == run && sameExternalSessionOwner(offer.external, external) {
			offer.expiresAt = now.Add(sessionAccessTTL)
			r.sessionTakeovers[key] = offer
			return key
		}
	}
	if len(r.sessionTakeovers) >= 128 {
		return ""
	}
	token := uuid.NewString()
	r.sessionTakeovers[token] = sessionTakeoverOffer{
		sessionID: session.SessionID, nativeID: session.NativeSessionID, kind: session.HarnessKind,
		dialect: session.EventDialect, expiresAt: now.Add(sessionAccessTTL), run: run, external: external,
	}
	return token
}

func (offer sessionTakeoverOffer) matches(session *ParsedSession) bool {
	return offer.sessionID == session.SessionID && offer.nativeID == session.NativeSessionID &&
		offer.kind == session.HarnessKind && offer.dialect == session.EventDialect
}

func (r *Runtime) takeOverSession(ctx context.Context, session *ParsedSession, token string) (sessionAccessResult, error) {
	stale := &commandError{Code: "session_access_stale", Err: errors.New("the session owner changed or the confirmation expired; check again")}
	id := session.SessionID
	r.mu.Lock()
	offer, ok := r.sessionTakeovers[token]
	current := r.running[id]
	if !ok || !offer.matches(session) || !time.Now().Before(offer.expiresAt) || r.sessionReleasing[id] ||
		current != offer.run || (current == nil && r.pendingCommandCancel[id] != nil) ||
		(current != nil && current.interrupted) {
		r.mu.Unlock()
		return sessionAccessResult{}, stale
	}
	delete(r.sessionTakeovers, token)
	if r.sessionReleasing == nil {
		r.sessionReleasing = make(map[string]bool)
	}
	r.sessionReleasing[id] = true
	var interrupt, nativeInterrupt func(context.Context) error
	var failClosed bool
	if current != nil {
		interrupt, nativeInterrupt, failClosed = current.interrupt, current.accessInterrupt, current.interruptFailClosed
		if !failClosed {
			current.interrupted = true
		}
	}
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.sessionReleasing, id)
		r.mu.Unlock()
	}()

	if current != nil {
		if failClosed {
			// DSH Bridge cancellation is a native RPC, not a local process
			// cancel. Preserve its failure semantics and stop bookkeeping.
			if _, _, err := r.interruptBridgeRun(id, current, interrupt, commandSequenceFromContext(ctx)); err != nil {
				return sessionAccessResult{}, err
			}
		} else if nativeInterrupt != nil {
			stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := nativeInterrupt(stopCtx)
			cancel()
			if err != nil {
				r.mu.Lock()
				if r.running[id] == current {
					current.interrupted = false
				}
				r.mu.Unlock()
				return sessionAccessResult{}, err
			}
		} else {
			if interrupt != nil {
				stopCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
				_ = interrupt(stopCtx)
				cancel()
			}
			current.cancel() // Captured context; cannot cancel a replacement.
		}
	} else {
		result, external := r.probeSessionAccess(ctx, session)
		if result.Status == "available" {
			return result, nil
		}
		if offer.external == nil || !sameExternalSessionOwner(offer.external, external) {
			return sessionAccessResult{}, stale
		}
		if err := ctx.Err(); err != nil {
			return sessionAccessResult{}, err
		}
		if err := external.release(); err != nil {
			r.logger.Warn("verified session owner could not be released", "session", id, "error", err)
			return sessionAccessResult{}, &commandError{Code: "session_access_failed", Err: errors.New("could not stop the verified owner; check again")}
		}
	}
	return r.waitForSessionRelease(ctx, session, current != nil)
}

func (r *Runtime) waitForSessionRelease(ctx context.Context, session *ParsedSession, local bool) (sessionAccessResult, error) {
	waitCtx, cancel := context.WithTimeout(ctx, sessionAccessWait)
	defer cancel()
	interval := time.NewTicker(100 * time.Millisecond)
	defer interval.Stop()
	for waitCtx.Err() == nil {
		r.mu.Lock()
		active := r.running[session.SessionID] != nil || r.pendingCommandCancel[session.SessionID] != nil
		r.mu.Unlock()
		if !active {
			result, _ := r.probeSessionAccess(waitCtx, session)
			if result.Status == "available" {
				result.Released = true
				return result, nil
			}
			// A local process/prompt stopped. For drivers without an independent
			// status source, report that fact without asserting global access.
			if local && !r.dshWebOwns(session.SessionID) && (result.Status != "occupied" || result.Owner == "") {
				return sessionAccessResult{Status: "unknown", Released: true}, nil
			}
		}
		select {
		case <-waitCtx.Done():
		case <-interval.C:
		}
	}
	if err := ctx.Err(); err != nil {
		return sessionAccessResult{}, err
	}
	return sessionAccessResult{}, &commandError{Code: "session_access_pending", Err: errors.New("session release was not confirmed; check again")}
}
