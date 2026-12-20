package internal

import (
	"context"
	"errors"
	"strings"
	"time"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// queueFeatureEnabled is the single feature-flag gate for the durable host
// queue. Off means the queue is disabled: no capability, no queue HTTP
// routes, no dispatcher.
func (s *Server) queueFeatureEnabled() bool { return s != nil && s.cfg.HostQueue }

func queueRuntimeBusyState(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "running", "working", "active", "busy", "streaming", "in_progress", "pending", "waiting_approval", "waiting_input":
		return true
	default:
		return false
	}
}

func (s *Server) queueRuntimeActive(ctx context.Context, sessionID string) bool {
	status := s.v2RuntimeStatusFrame(ctx, sessionID)
	if status != nil && queueRuntimeBusyState(status.GetState()) {
		return true
	}
	// The runtime frame can lag (or be marked error/unknown because a command
	// result was interrupted) while the durable event log still has an open
	// turn. Treat that as active so steering stays available and the queue does
	// not dispatch another prompt into a busy Host.
	open, err := s.store.SessionHasOpenTurn(ctx, sessionID)
	return err == nil && open
}

// queueRuntimeDispatchable reports whether a new turn may start. `error` means
// the previous turn ended abnormally; there is no active run, so the queued
// head must still be allowed to dispatch (otherwise one failed turn would
// stall the queue forever). `interrupted` is likewise a terminal state once
// the durable log has no open turn; a connector disconnect downgrade must not
// leave the queue permanently blocked. `unknown` never dispatches.
func (s *Server) queueRuntimeDispatchable(ctx context.Context, sessionID string) bool {
	status := s.v2RuntimeStatusFrame(ctx, sessionID)
	if status == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(status.GetState())) {
	case "idle", "error", "interrupted":
	default:
		return false
	}
	open, err := s.store.SessionHasOpenTurn(ctx, sessionID)
	return err == nil && !open
}

func (s *Server) startQueueLoop() {
	if !s.queueFeatureEnabled() {
		return
	}
	s.requestLogger(context.Background()).Info("durable host queue enabled",
		"retention", s.cfg.QueueRetention.String())
	ctx, cancel := context.WithCancel(context.Background())
	s.queueCancel = cancel
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.queueSweep(ctx)
			}
		}
	}()
}

func (s *Server) queueSweep(ctx context.Context) {
	if !s.queueFeatureEnabled() {
		return
	}
	sweepCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	outcomes, err := s.store.RecoverQueueLeases(sweepCtx, 100)
	if err != nil {
		s.requestLogger(sweepCtx).Warn("recover queue leases", "error", err)
	}
	for _, outcome := range outcomes {
		if outcome.Changed {
			s.broadcastQueueSnapshot(sweepCtx, outcome.SessionID, "lease-expired")
		}
	}
	reconciled, err := s.store.ReconcileQueueCommands(sweepCtx, "", 100)
	if err != nil {
		s.requestLogger(sweepCtx).Warn("reconcile queue commands", "error", err)
	}
	for _, outcome := range reconciled {
		s.broadcastQueueSnapshot(sweepCtx, outcome.SessionID, "reconcile")
	}
	// Self-heal rows left in failed/needs_attention by an earlier unknown
	// dispatch outcome (Connector restart mid-dispatch, or a row created before
	// this compensation existed): delivered -> done, otherwise re-dispatch while
	// attempts remain, then abandon explicitly. This clears the permanent
	// "sending failed" strip without user action.
	resolved, err := s.store.ResolveStuckQueueItems(sweepCtx, 100)
	if err != nil {
		s.requestLogger(sweepCtx).Warn("resolve stuck queue items", "error", err)
	}
	for _, outcome := range resolved {
		s.requestLogger(sweepCtx).Info("resolved stuck queue item", "session_id", outcome.SessionID, "retry", outcome.Retry)
		s.broadcastQueueSnapshot(sweepCtx, outcome.SessionID, "compensate")
	}
	sessions, err := s.store.QueueCandidates(sweepCtx, 100)
	if err != nil {
		s.requestLogger(sweepCtx).Warn("list queue candidates", "error", err)
		return
	}
	for _, sessionID := range sessions {
		s.dispatchQueueSession(sweepCtx, sessionID)
	}
	s.cleanupQueue(sweepCtx)
}

func (s *Server) cleanupQueue(ctx context.Context) {
	if s.cfg.QueueRetention <= 0 {
		return
	}
	s.queueCleanupMu.Lock()
	due := time.Since(s.lastQueueCleanup) >= time.Hour
	if due {
		s.lastQueueCleanup = time.Now()
	}
	s.queueCleanupMu.Unlock()
	if !due {
		return
	}
	deleted, err := s.store.CleanupQueue(ctx, s.cfg.QueueRetention)
	if err != nil {
		s.requestLogger(ctx).Warn("cleanup queue", "error", err)
		return
	}
	if deleted > 0 {
		s.requestLogger(ctx).Info("queue retention cleanup", "deleted", deleted)
	}
}

// kickQueue runs one dispatch attempt asynchronously. All callers that change
// the queue, runtime state, or host presence use it; the periodic sweep is the
// backstop.
func (s *Server) kickQueue(sessionID string) {
	if !s.queueFeatureEnabled() || sessionID == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		s.dispatchQueueSession(ctx, sessionID)
	}()
}

func (s *Server) kickQueueHost(hostID string) {
	if !s.queueFeatureEnabled() || hostID == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		sessions, err := s.store.QueueCandidatesForHost(ctx, hostID, 100)
		if err != nil {
			return
		}
		for _, sessionID := range sessions {
			s.dispatchQueueSession(ctx, sessionID)
		}
	}()
}

// dispatchQueueSession claims and sends at most one item. The session row lock
// plus the partial unique index serialize concurrent triggers.
func (s *Server) dispatchQueueSession(ctx context.Context, sessionID string) {
	if !s.queueFeatureEnabled() || sessionID == "" {
		return
	}
	if !s.queueRuntimeDispatchable(ctx, sessionID) {
		return
	}
	owner, hostID, err := s.store.SessionOwner(ctx, sessionID)
	if err != nil || owner == "" {
		return
	}
	if !s.hostOnline(hostID) {
		return
	}
	started := time.Now()
	item, command, revision, err := s.store.ClaimQueueItem(ctx, sessionID, 0, func(item QueueItem) ([]byte, error) {
		return queueDispatchPayload(item.Content)
	})
	if err != nil {
		if errors.Is(err, ErrNotFound) || errors.Is(err, errQueueItemNotFound) {
			return
		}
		s.requestLogger(ctx).Warn("claim queue item", "session_id", sessionID, "error", err)
		if s.metrics != nil {
			s.metrics.QueueDispatchTotal.WithLabelValues("error").Inc()
		}
		return
	}
	if s.metrics != nil {
		s.metrics.QueueWaitSeconds.WithLabelValues().Observe(started.Sub(item.CreatedAt).Seconds())
	}
	s.broadcastQueueSnapshot(ctx, sessionID, "dispatch")

	connectorCommand, err := s.connectorCommandFor(ctx, owner, command)
	if err != nil {
		updated, failErr := s.failCommandForAttachments(ctx, command, err)
		if failErr == nil {
			s.applyQueueCommandResult(ctx, updated, "dispatch")
		}
		return
	}
	if !s.sendCommandToConnector(ctx, hostID, connectorCommand) {
		if _, revertErr := s.store.RevertQueueDispatch(ctx, sessionID, item.ID, command.ID, "host_offline", "the host went offline before the prompt was delivered"); revertErr != nil {
			s.requestLogger(ctx).Warn("revert queue dispatch", "session_id", sessionID, "error", revertErr)
		}
		s.broadcastQueueSnapshot(ctx, sessionID, "host-offline")
		if s.metrics != nil {
			s.metrics.QueueDispatchTotal.WithLabelValues("host_offline").Inc()
		}
		return
	}
	updated, err := s.store.MarkCommandDispatched(ctx, command.ID)
	if err == nil {
		s.observeCommandState(updated.Kind, updated.State)
	}
	if s.metrics != nil {
		s.metrics.QueueDispatchTotal.WithLabelValues("sent").Inc()
	}
	s.requestLogger(ctx).Info("queue dispatched", "session_id", sessionID, "queue_item_id", item.ID,
		"command_id", command.ID, "revision", revision)
}

// applyQueueCommandResult maps a command result onto the queue and broadcasts.
func (s *Server) applyQueueCommandResult(ctx context.Context, command Command, cause string) {
	outcome, err := s.store.UpdateQueueFromCommandResult(ctx, command)
	if err != nil {
		s.requestLogger(ctx).Warn("update queue from command result", "command_id", command.ID, "error", err)
		return
	}
	s.notifyQueueWaiter(command)
	if !outcome.Changed {
		return
	}
	if s.metrics != nil {
		s.metrics.QueueDispatchTotal.WithLabelValues(command.State).Inc()
	}
	s.broadcastQueueSnapshot(ctx, outcome.SessionID, cause)
	if outcome.Retry {
		time.AfterFunc(time.Second, func() {
			retryCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			s.dispatchQueueSession(retryCtx, outcome.SessionID)
		})
		return
	}
	if command.State == commandSucceeded {
		s.dispatchQueueSession(ctx, outcome.SessionID)
	}
}

func (s *Server) broadcastQueueSnapshot(ctx context.Context, sessionID, cause string) {
	if !s.queueFeatureEnabled() || sessionID == "" {
		return
	}
	owner, _, err := s.store.SessionOwner(ctx, sessionID)
	if err != nil {
		return
	}
	snapshot, err := s.store.QueueSnapshot(ctx, owner, sessionID)
	if err != nil {
		return
	}
	s.recordQueueDepth(sessionID, len(snapshot.Items))
	queuePB := queueSnapshotToPB(snapshot)
	// Eventize the queue mutation into the session log so it survives reconnects
	// and replays like any other state; the frame below stays as a compatibility
	// fallback for readers that do not fold queue_state yet.
	if event := queueStateEvent(sessionID, queuePB, cause); event != nil {
		s.appendServerStateEvent(ctx, sessionID, event)
	}
	s.hubV2.BroadcastSessionFrame(sessionID, &waystationv2.ServerFrame{Body: &waystationv2.ServerFrame_Queue{Queue: &waystationv2.QueueSnapshotFrame{
		Queue: queuePB, Cause: cause,
	}}})
}

func (s *Server) queueSnapshotFor(ctx context.Context, userID, sessionID string) *waystationv2.QueueSnapshot {
	if !s.queueFeatureEnabled() {
		return nil
	}
	snapshot, err := s.store.QueueSnapshot(ctx, userID, sessionID)
	if err != nil {
		return nil
	}
	s.recordQueueDepth(sessionID, len(snapshot.Items))
	return queueSnapshotToPB(snapshot)
}

// recordQueueDepth updates the unlabeled queue-depth gauge from one session's
// visible queue snapshot. Per-session counts are aggregated internally and
// zero entries are removed, so the exported series has bounded cardinality
// (no session_id label).
func (s *Server) recordQueueDepth(sessionID string, depth int) {
	if s == nil || s.metrics == nil || sessionID == "" {
		return
	}
	s.queueDepthMu.Lock()
	if s.queueDepth == nil {
		s.queueDepth = map[string]int{}
	}
	if depth > 0 {
		s.queueDepth[sessionID] = depth
	} else {
		delete(s.queueDepth, sessionID)
	}
	total := 0
	for _, value := range s.queueDepth {
		total += value
	}
	s.metrics.QueueDepth.Set(float64(total))
	s.queueDepthMu.Unlock()
}

/* ---- steer waiters ---- */

func (s *Server) registerQueueWaiter(commandID string) chan Command {
	ch := make(chan Command, 1)
	s.queueWaitersMu.Lock()
	s.queueWaiters[commandID] = ch
	s.queueWaitersMu.Unlock()
	return ch
}

func (s *Server) dropQueueWaiter(commandID string) {
	s.queueWaitersMu.Lock()
	delete(s.queueWaiters, commandID)
	s.queueWaitersMu.Unlock()
}

func (s *Server) notifyQueueWaiter(command Command) {
	s.queueWaitersMu.Lock()
	ch := s.queueWaiters[command.ID]
	s.queueWaitersMu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- command:
	default:
	}
}

// queueWaitersReady is only used by tests to assert no waiter leaks.
func (s *Server) queueWaiterCount() int {
	s.queueWaitersMu.Lock()
	defer s.queueWaitersMu.Unlock()
	return len(s.queueWaiters)
}
