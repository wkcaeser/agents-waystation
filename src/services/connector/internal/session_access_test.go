package internal

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestSessionAccessStopsOnlyTheConfirmedRun(t *testing.T) {
	for _, kind := range []string{"codex", "claude", "dsh", "acp", "mock"} {
		t.Run(kind, func(t *testing.T) {
			r, s := setupCodexAccessTest(t)
			s.HarnessKind = kind
			ctx := context.Background()
			r.running[s.SessionID] = &activeRun{cancel: func() { t.Fatal("stopped replaced run") }}
			offer, err := r.checkSessionAccess(ctx, s, "")
			if err != nil || offer.Status != "occupied" || offer.Owner != "local" || offer.TakeoverToken == "" {
				t.Fatalf("offer = %+v, %v", offer, err)
			}
			stopped := false
			replacement := &activeRun{cancel: func() {
				stopped = true
				r.mu.Lock()
				delete(r.running, s.SessionID)
				r.mu.Unlock()
			}}
			r.running[s.SessionID] = replacement
			if _, err := r.checkSessionAccess(ctx, s, offer.TakeoverToken); commandFailureCode(err) != "session_access_stale" || stopped {
				t.Fatalf("stale token stopped replacement=%v, err=%v", stopped, err)
			}
			offer, err = r.checkSessionAccess(ctx, s, "")
			if err != nil || offer.TakeoverToken == "" {
				t.Fatalf("replacement offer = %+v, %v", offer, err)
			}
			result, err := r.checkSessionAccess(ctx, s, offer.TakeoverToken)
			if err != nil || !result.Released || !replacement.interrupted || !stopped || (kind != "codex" && result.Status != "unknown") {
				t.Fatalf("release = %+v, %v, stopped=%v", result, err, stopped)
			}
			if _, err := r.checkSessionAccess(ctx, s, offer.TakeoverToken); commandFailureCode(err) != "session_access_stale" {
				t.Fatalf("replayed confirmation gave %v", err)
			}
		})
	}
}

func TestSessionAccessRejectsExpiredAndCrossSessionOffers(t *testing.T) {
	r, s := setupCodexAccessTest(t)
	ctx := context.Background()
	run := &activeRun{cancel: func() { t.Fatal("invalid token reached the run") }}
	r.running[s.SessionID] = run
	token := r.offerSessionTakeover(s, run, nil)
	other := *s
	other.SessionID = "other"
	if _, err := r.checkSessionAccess(ctx, &other, token); commandFailureCode(err) != "session_access_stale" {
		t.Fatalf("cross-session token returned %v", err)
	}
	offer := r.sessionTakeovers[token]
	offer.expiresAt = time.Now().Add(-time.Second)
	r.sessionTakeovers[token] = offer
	if _, err := r.checkSessionAccess(ctx, s, token); commandFailureCode(err) != "session_access_stale" {
		t.Fatalf("expired token returned %v", err)
	}
}

func TestSessionAccessDoesNotTreatNativeHistoryAsAnOwnershipProof(t *testing.T) {
	r, s := setupCodexAccessTest(t)
	s.HarnessKind = "dsh"
	ctx := context.Background()
	result, err := r.checkSessionAccess(ctx, s, "")
	if err != nil || result.Status != "unknown" || result.TakeoverToken != "" {
		t.Fatalf("no native evidence = %+v, %v", result, err)
	}
	s.NativeTurnOpen, s.UpdatedAtMS = true, nowMS()
	result, err = r.checkSessionAccess(ctx, s, "")
	if err != nil || result.Status != "occupied" || result.TakeoverToken != "" || result.Owner != "" {
		t.Fatalf("open native turn = %+v, %v", result, err)
	}
}

func TestSessionAccessRemoteStopFailureKeepsRunAttached(t *testing.T) {
	r, s := setupCodexAccessTest(t)
	s.HarnessKind = "acp"
	remoteErr := errors.New("native agent rejected stop")
	run := &activeRun{
		accessInterrupt: func(context.Context) error { return remoteErr },
		cancel:          func() { t.Fatal("canceling the local waiter would lose the active remote turn") },
	}
	r.running[s.SessionID] = run
	ctx := context.Background()
	offer, _ := r.checkSessionAccess(ctx, s, "")
	if _, err := r.checkSessionAccess(ctx, s, offer.TakeoverToken); !errors.Is(err, remoteErr) {
		t.Fatalf("remote stop returned %v", err)
	}
	if r.running[s.SessionID] != run || run.interrupted || r.sessionReleasing[s.SessionID] {
		t.Fatal("rejected stop modified active run")
	}
}

func TestSessionAccessDSHWebProbeDistinguishesLoadedFromRunning(t *testing.T) {
	fake, _, cfg := newDSHWebFake(t)
	r, _ := newCommandTestRuntime(t)
	r.cfg = cfg
	r.dshWeb = newDSHWebClient(cfg)
	s := &ParsedSession{SessionID: "dsh-access", NativeSessionID: "session-dsh", HarnessKind: "dsh", Cwd: cfg.DSHHome}
	r.persistDSHWebOwnership(s.SessionID)
	ctx := context.Background()
	result, err := r.checkSessionAccess(ctx, s, "")
	if err != nil || result.Status != "available" || result.TakeoverToken != "" || !fake.hasCall("session/wait") {
		t.Fatalf("loaded but idle DSH session = %+v, %v", result, err)
	}
	fake.mu.Lock()
	fake.waitReasons = []string{"input-required"}
	fake.mu.Unlock()
	result, err = r.checkSessionAccess(ctx, s, "")
	if err != nil || result.Status != "occupied" || result.TakeoverToken != "" {
		t.Fatalf("remote untracked DSH activity = %+v, %v", result, err)
	}
}
