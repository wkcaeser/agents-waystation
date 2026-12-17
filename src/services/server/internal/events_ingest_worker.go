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
	ingestWorkerIdle     = 5 * time.Minute
)

type ingestJob struct {
	conn  *connectorConnV2
	frame *waystationv2.ConnectorFrame
	batch *waystationv2.EventBatch
}

type ingestQueue struct {
	ch chan ingestJob
}

func (s *Server) ingestQueueFor(sessionID string) *ingestQueue {
	s.ingestMu.Lock()
	defer s.ingestMu.Unlock()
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
// retryable rejection: the connector's outbox replays the batch.
func (s *Server) enqueueIngest(conn *connectorConnV2, frame *waystationv2.ConnectorFrame, batch *waystationv2.EventBatch) {
	sessionID := strings.TrimSpace(batch.GetSessionId())
	queue := s.ingestQueueFor(sessionID)
	select {
	case queue.ch <- ingestJob{conn: conn, frame: frame, batch: batch}:
	default:
		conn.ack(frame.GetBatchId(), "rejected", "server_busy", "ingest queue is full; retry", 0)
	}
}

func (s *Server) ingestWorker(sessionID string, queue *ingestQueue) {
	idle := time.NewTimer(ingestWorkerIdle)
	defer idle.Stop()
	for {
		select {
		case <-s.ingestCtx.Done():
			return
		case <-idle.C:
			s.retireIngestQueue(sessionID, queue)
			return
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
			idle.Reset(ingestWorkerIdle)
		}
	}
}

// retireIngestQueue drops the worker when it has been idle long enough. A
// concurrent enqueue either finds the old queue (still in the map) or recreates
// one after deletion; both are safe.
func (s *Server) retireIngestQueue(sessionID string, queue *ingestQueue) {
	s.ingestMu.Lock()
	defer s.ingestMu.Unlock()
	if current := s.ingestQueues[sessionID]; current == queue && len(queue.ch) == 0 {
		delete(s.ingestQueues, sessionID)
	}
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
	lock := s.store.SessionWriteMu(sessionID)
	lock.Lock()
	result, err := s.store.IngestSessionEvents(ctx, conn.hostID, sessionID, events, lastOrdinal, atNativeStart)
	if err == nil {
		if len(result.Written) > 0 {
			if s.metrics != nil {
				s.metrics.ConversationEventsIngested.Add(float64(len(result.Written)))
			}
			s.hydrateConversationEvents(ctx, conn.userID, result.Written)
			s.hubV2.BroadcastSessionEvents(sessionID, result.Written)
			s.publishV2RuntimeAfterEvents(ctx, sessionID, result.Written)
		}
	}
	lock.Unlock()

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
