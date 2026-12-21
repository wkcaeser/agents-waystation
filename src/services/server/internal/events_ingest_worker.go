package internal

import (
	"context"
	"errors"
	"strings"
	"time"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// Per-session ingest worker.
//
// The connector's read loop used to persist each EventBatch inline, so a large
// backfill or a burst of small live batches held the socket and turned one
// round trip per event. Each session now has a bounded FIFO and one worker:
// batches are committed in arrival order, adjacent batches are coalesced into a
// single transaction, and every batch is acked after the commit. A full queue
// rejects with a retryable code; the connector keeps the batch in its outbox.

const (
	ingestQueueSize      = 32
	ingestCoalesceWindow = 50 * time.Millisecond
	ingestCoalesceEvents = 200
	ingestWorkerIdle     = 5 * time.Minute // default; tests may shorten per server
)

type ingestJob struct {
	conn  *connectorConnV2
	frame *waystationv2.ConnectorFrame
	batch *waystationv2.EventBatch
}

type ingestQueue struct {
	ch chan ingestJob
}

func (s *Server) ingestQueueLocked(sessionID string) *ingestQueue {
	if s.ingestQueues == nil {
		s.ingestQueues = map[string]*ingestQueue{}
	}
	queue := s.ingestQueues[sessionID]
	if queue == nil {
		queue = &ingestQueue{ch: make(chan ingestJob, ingestQueueSize)}
		s.ingestQueues[sessionID] = queue
		go s.ingestWorker(sessionID, queue)
	}
	return queue
}

// enqueueIngest hands one live batch to the session worker. A full queue is a
// retryable rejection: the connector's outbox replays the batch. The queue
// lookup, send and retirement decision all share ingestMu: the worker can no
// longer observe an empty queue, retire it and exit while a producer is about
// to send into the retired channel.
func (s *Server) enqueueIngest(conn *connectorConnV2, frame *waystationv2.ConnectorFrame, batch *waystationv2.EventBatch) {
	sessionID := strings.TrimSpace(batch.GetSessionId())
	s.ingestMu.Lock()
	queue := s.ingestQueueLocked(sessionID)
	select {
	case queue.ch <- ingestJob{conn: conn, frame: frame, batch: batch}:
		s.ingestMu.Unlock()
	default:
		s.ingestMu.Unlock()
		conn.ack(frame.GetBatchId(), "rejected", "server_busy", "ingest queue is full; retry", 0)
	}
}

func (s *Server) ingestWorker(sessionID string, queue *ingestQueue) {
	idleTimeout := s.ingestIdle
	if idleTimeout <= 0 {
		idleTimeout = ingestWorkerIdle
	}
	idle := time.NewTimer(idleTimeout)
	defer idle.Stop()
	for {
		select {
		case <-s.ingestCtx.Done():
			return
		case <-idle.C:
			if s.retireIngestQueue(sessionID, queue) {
				return
			}
			// Work arrived while we were retiring; keep the worker alive.
			idle.Reset(idleTimeout)
		case first := <-queue.ch:
			if !s.waitPriming(s.ingestCtx, sessionID) {
				return
			}
			jobs := []ingestJob{first}
			total := len(first.batch.GetEvents())
			// Coalesce only when work is already queued: a single live batch must
			// not pay the window as added latency.
			if len(queue.ch) > 0 {
				timer := time.NewTimer(ingestCoalesceWindow)
			collect:
				for total < ingestCoalesceEvents && len(jobs) < ingestQueueSize {
					select {
					case next := <-queue.ch:
						jobs = append(jobs, next)
						total += len(next.batch.GetEvents())
					case <-timer.C:
						break collect
					case <-s.ingestCtx.Done():
						timer.Stop()
						return
					}
				}
				timer.Stop()
			}
			s.ingestCombined(s.ingestCtx, sessionID, jobs)
			if !idle.Stop() {
				select {
				case <-idle.C:
				default:
				}
			}
			idle.Reset(idleTimeout)
		}
	}
}

// retireIngestQueue drops the worker when it has been idle long enough. It
// returns true when the worker may exit: either the queue was retired, or a
// newer queue already replaced it. If a producer appended work before the
// retirement lock, the queue stays registered and the worker keeps going.
func (s *Server) retireIngestQueue(sessionID string, queue *ingestQueue) bool {
	s.ingestMu.Lock()
	defer s.ingestMu.Unlock()
	current := s.ingestQueues[sessionID]
	if current != queue {
		return true
	}
	if len(queue.ch) > 0 {
		return false
	}
	delete(s.ingestQueues, sessionID)
	return true
}

// ingestCombined commits every coalesced batch under one session write lock and
// one transaction, then fans out the accepted events in seq order.
func (s *Server) ingestCombined(ctx context.Context, sessionID string, jobs []ingestJob) {
	if len(jobs) == 0 {
		return
	}
	conn := jobs[0].conn
	events := make([]*waystationv2.ConversationEvent, 0, ingestCoalesceEvents)
	lastOrdinal := ""
	atNativeStart := false
	for _, job := range jobs {
		events = append(events, job.batch.GetEvents()...)
		if ordinal := job.batch.GetLatestSourceOrdinal(); ordinal != "" {
			lastOrdinal = ordinal
		}
		// The native-start claim belongs to the batch's snapshot provenance,
		// not to where filtering left its first new event. Coalescing used to
		// drop this flag entirely, so every live/backfill batch routed through
		// the worker left history_known_to_start=false and the client showed a
		// bogus "Load earlier" affordance above the first message.
		if job.batch.GetAtNativeStart() {
			atNativeStart = true
		}
	}
	unlock := s.store.LockSessionWrite(sessionID)
	result, err := s.store.IngestSessionEvents(ctx, conn.hostID, sessionID, events, lastOrdinal, atNativeStart)
	if err == nil {
		if s.metrics != nil && result.HistoryFiltered > 0 {
			s.metrics.HistoryEventsFiltered.Add(float64(result.HistoryFiltered))
		}
		if len(result.Written) > 0 {
			if s.metrics != nil {
				s.metrics.ConversationEventsIngested.Add(float64(len(result.Written)))
			}
			s.hydrateConversationEvents(ctx, conn.userID, result.Written)
			s.hubV2.BroadcastSessionEvents(sessionID, result.Written)
			s.publishV2RuntimeAfterEvents(ctx, sessionID, result.Written)
		}
	}
	unlock()
	if err == nil && result.NeedsRepair {
		s.noteRepairEvent(sessionID)
		go s.repairSessionAsync(sessionID)
	}

	if err != nil {
		code, message := ingestErrorCode(err)
		s.requestLogger(ctx).Warn("ingest v2 events", "session_id", sessionID,
			"batch_id", jobs[0].frame.GetBatchId(), "batches", len(jobs), "code", code, "error", err)
		for _, job := range jobs {
			job.conn.ack(job.frame.GetBatchId(), "rejected", code, message, 0)
		}
		return
	}
	highest := result.HighestSeq
	for _, job := range jobs {
		job.conn.ack(job.frame.GetBatchId(), "accepted", "", "", highest)
	}
	if conn.takeBackfillPending(sessionID) {
		go s.notifyV2BackfillWindow(context.Background(), sessionID)
	}
}

// ingestErrorCode maps a store error onto the connector-facing ack code.
func ingestErrorCode(err error) (string, string) {
	switch {
	case errors.Is(err, ErrEventInvalid):
		return "event_invalid", err.Error()
	case errors.Is(err, ErrEventTooLarge):
		return "event_too_large", err.Error()
	case errors.Is(err, ErrNotFound):
		return "session_not_found", "session does not belong to this host"
	default:
		return "internal", "could not persist events"
	}
}
