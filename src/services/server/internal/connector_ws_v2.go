package internal

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// Connector WTP v2 handler. The socket is accepted on the existing
// /api/v1/connector/ws route when the connector negotiated the
// "waystation.v2" subprotocol; the v1 handler in ws.go is untouched.
//
// Inbound frames: hello, harnesses, sessions, events (EventBatch), runtime,
// command_result, ack, ping.
// Outbound frames: hello, command, backfill, ping, ack, error.

const (
	// capabilityMaterializationFinal advertises that the connector marks the
	// last materialization EventBatch with Final=true, including an empty final
	// marker for a session with no native history.
	capabilityMaterializationFinal = "events.materialization.final"
	// defaultConnectorScanReadyTimeout bounds how long commands wait for the
	// connector's first complete catalog before the server falls back to
	// redispatching anyway.
	defaultConnectorScanReadyTimeout = 10 * time.Second
)

// serveConnectorWSV2 owns one v2 connector socket after token authentication.
func (s *Server) serveConnectorWSV2(ctx context.Context, ws *websocket.Conn, connector Connector, device Device) {
	readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	data, err := readBinary(readCtx, ws)
	cancel()
	if err != nil {
		_ = ws.Close(websocket.StatusPolicyViolation, "hello frame required")
		return
	}
	var first waystationv2.ConnectorFrame
	if err := proto.Unmarshal(data, &first); err != nil || first.GetHello() == nil {
		_ = ws.Close(websocket.StatusPolicyViolation, "hello frame required")
		return
	}
	hello := first.GetHello()
	if hello.GetDeviceId() != "" && hello.GetDeviceId() != device.ID {
		_ = ws.Close(websocket.StatusPolicyViolation, "device mismatch")
		return
	}
	s.store.TouchConnector(ctx, device.ID)
	cc := newConnectorConnV2(ws, device.ID, connector.UserID, device.ID)
	cc.requestID = requestIDFromContext(ctx)
	cc.setCapabilities(hello.GetCapabilities())
	cc.hostEpoch = hello.GetHostEpoch()
	if old := s.hubV2.AddConnector(cc); old != nil && old != cc {
		old.close(websocket.StatusPolicyViolation, "superseded by a newer connector session")
	}
	if s.cache != nil {
		s.cache.SetPresence(ctx, device.ID)
	}
	if s.metrics != nil {
		s.metrics.WSConnectorConnections.Inc()
	}
	cc.enqueue(&waystationv2.ServerToConnectorFrame{Body: &waystationv2.ServerToConnectorFrame_Hello{Hello: &waystationv2.ConnectorHello{
		ConnectorId: connector.ID, DeviceId: device.ID, Hostname: device.Hostname, Platform: device.Platform,
		Version: connector.Version, HostEpoch: hello.GetHostEpoch(),
	}}})
	go cc.writer(ctx)
	// Commands that were queued while the host was offline (or held by a
	// previous connector process) are redelivered once the connector has
	// published its first complete session catalog (with a timeout fallback).
	// Redispatching immediately can race the connector's asynchronous initial
	// scan and fail session.create/interrupt lookups.
	go s.redispatchPendingV2WhenReady(ctx, cc)
	go s.repairDamagedWindows(ctx, device.ID)
	go s.resumeSubscribedSessions(ctx, device.ID)
	s.requestLogger(ctx).Info("connector websocket v2 online", "host", device.ID, "user", connector.UserID,
		"version", hello.GetVersion(), "capabilities", hello.GetCapabilities())
	defer func() {
		removed := s.hubV2.RemoveConnector(cc)
		s.releaseWatchdogOldStreamsForConnector(cc)
		if s.metrics != nil {
			s.metrics.WSConnectorConnections.Dec()
		}
		if removed {
			if s.cache != nil {
				s.cache.ClearPresence(ctx, device.ID)
			}
			// A disconnected host must not leave sessions "Deep diving" forever,
			// so persist interrupted and notify subscribers.
			go s.downgradeHostRuntime(device.ID)
		}
	}()

	for {
		data, err := readBinary(ctx, ws)
		if err != nil {
			return
		}
		var frame waystationv2.ConnectorFrame
		if err := proto.Unmarshal(data, &frame); err != nil {
			cc.enqueue(&waystationv2.ServerToConnectorFrame{Body: &waystationv2.ServerToConnectorFrame_Error{Error: &waystationv2.ErrorFrame{
				Code: "invalid_frame", Message: "could not decode connector frame",
			}}})
			continue
		}
		s.handleConnectorFrameV2(frameContext(ctx, connectorFrameV2RequestID(&frame)), cc, &frame)
	}
}

func connectorFrameV2RequestID(frame *waystationv2.ConnectorFrame) string {
	if frame == nil {
		return ""
	}
	if requestID := frame.GetRequestId(); requestID != "" {
		return requestID
	}
	return frame.GetBatchId()
}

func (s *Server) handleConnectorFrameV2(ctx context.Context, c *connectorConnV2, frame *waystationv2.ConnectorFrame) {
	switch body := frame.GetBody().(type) {
	case *waystationv2.ConnectorFrame_Hello:
		// A repeated hello only refreshes advertised capabilities; presence and
		// the host binding are already established.
		if hello := body.Hello; hello != nil && len(hello.GetCapabilities()) > 0 {
			c.setCapabilities(hello.GetCapabilities())
		}
	case *waystationv2.ConnectorFrame_Harnesses:
		s.handleConnectorHarnessesV2(ctx, c, frame, body.Harnesses)
	case *waystationv2.ConnectorFrame_Sessions:
		s.handleConnectorSessionsV2(ctx, c, frame, body.Sessions)
	case *waystationv2.ConnectorFrame_Events:
		s.handleConnectorEventsV2(ctx, c, frame, body.Events)
	case *waystationv2.ConnectorFrame_CommandResult:
		s.handleConnectorCommandResultV2(ctx, c, frame, body.CommandResult)
	case *waystationv2.ConnectorFrame_Runtime:
		s.handleConnectorRuntimeV2(ctx, c, frame, body.Runtime)
	case *waystationv2.ConnectorFrame_Ack:
		// The connector acks server->connector frames (command/backfill/uninstall).
		// A self-uninstall ack completes the waiter; other acks are informational.
		if ack := body.Ack; ack != nil {
			accepted := strings.EqualFold(ack.GetState(), "accepted")
			s.signalUninstallWaiter(ack.GetBatchId(), accepted)
			if !accepted {
				s.requestLogger(ctx).Warn("connector rejected frame", "host", c.hostID, "batch_id", ack.GetBatchId(),
					"state", ack.GetState(), "code", ack.GetErrorCode())
			}
		}
	case *waystationv2.ConnectorFrame_HostMetrics:
		s.handleConnectorHostMetrics(ctx, c, frame, body.HostMetrics)
	case *waystationv2.ConnectorFrame_HostDetails:
		s.handleConnectorHostDetails(ctx, c, frame, body.HostDetails)
	case *waystationv2.ConnectorFrame_HistoryPage:
		s.handleConnectorHistoryPage(frame, body.HistoryPage)
	case *waystationv2.ConnectorFrame_TransientDelta:
		s.handleConnectorTransientDelta(ctx, c, body.TransientDelta)
	case *waystationv2.ConnectorFrame_HostFile:
		s.handleConnectorHostFile(frame, body.HostFile)
	case *waystationv2.ConnectorFrame_HostFileStat:
		s.handleConnectorHostFileStat(frame, body.HostFileStat)
	case *waystationv2.ConnectorFrame_Ping:
		// Application liveness is one-way, mirroring v1.
	}
}

func (s *Server) handleConnectorHarnessesV2(ctx context.Context, c *connectorConnV2, frame *waystationv2.ConnectorFrame, snapshot *waystationv2.HarnessSnapshot) {
	descriptors := make([]*waystationv2.HarnessDescriptor, 0, len(snapshot.GetHarnesses()))
	for _, descriptor := range snapshot.GetHarnesses() {
		if descriptor == nil {
			continue
		}
		descriptors = append(descriptors, descriptor)
	}
	stored, err := s.store.UpsertHarnesses(ctx, c.userID, c.hostID, descriptors)
	if err != nil {
		s.requestLogger(ctx).Warn("upsert v2 harnesses", "host_id", c.hostID, "error", err)
		c.ack(frame.GetBatchId(), "rejected", "upsert_failed", err.Error(), 0)
		return
	}
	keepIDs := make([]string, 0, len(stored))
	seen := make(map[string]struct{}, len(stored))
	for _, id := range stored {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		keepIDs = append(keepIDs, id)
	}
	if err := s.store.DisableHarnessesNotIn(ctx, c.userID, c.hostID, keepIDs); err != nil {
		s.requestLogger(ctx).Warn("converge v2 harnesses", "host_id", c.hostID, "error", err)
		c.ack(frame.GetBatchId(), "rejected", "upsert_failed", err.Error(), 0)
		return
	}
	c.setHarnessIDs(stored)
	c.ack(frame.GetBatchId(), "accepted", "", "", 0)
}

func (s *Server) handleConnectorSessionsV2(ctx context.Context, c *connectorConnV2, frame *waystationv2.ConnectorFrame, snapshot *waystationv2.SessionSnapshot) {
	summaries := make([]*waystationv2.SessionSummary, 0, len(snapshot.GetSessions()))
	for _, summary := range snapshot.GetSessions() {
		if summary == nil {
			continue
		}
		summaries = append(summaries, summary)
	}
	if err := s.store.UpsertSessions(ctx, c.userID, c.hostID, c.harnessIDMap(), summaries); err != nil {
		s.requestLogger(ctx).Warn("upsert v2 sessions", "host_id", c.hostID, "error", err)
		c.ack(frame.GetBatchId(), "rejected", "upsert_failed", err.Error(), 0)
		return
	}
	if snapshot.GetDelta() && len(snapshot.GetRemovedSessionIds()) > 0 {
		if err := s.store.ArchiveRemovedSessions(ctx, c.hostID, c.userID, snapshot.GetRemovedSessionIds()); err != nil {
			s.requestLogger(ctx).Warn("archive removed sessions", "host_id", c.hostID, "error", err)
		}
	}
	// A full snapshot is the Host's complete catalog. Rows it no longer contains
	// must not keep claiming to be available native sessions (the stock UI would
	// offer them and they can never materialize).
	if !snapshot.GetDelta() && len(summaries) > 0 {
		keep := make([]string, 0, len(summaries))
		for _, summary := range summaries {
			if id := summary.GetSessionId(); id != "" {
				keep = append(keep, id)
			}
		}
		if err := s.store.MarkHostSessionsMissingNotIn(ctx, c.userID, c.hostID, keep); err != nil {
			s.requestLogger(ctx).Warn("mark missing sessions", "host_id", c.hostID, "error", err)
		}
	}
	if snapshot.GetComplete() && !snapshot.GetDelta() {
		c.markScanReady()
	}
	c.ack(frame.GetBatchId(), "accepted", "", "", 0)
}

// handleConnectorEventsV2 validates and routes one EventBatch. Tail
// materialization is committed inline (it must precede any live event); live
// batches go through the per-session worker, which coalesces and commits them
// off the connector's read loop.
func (s *Server) handleConnectorEventsV2(ctx context.Context, c *connectorConnV2, frame *waystationv2.ConnectorFrame, batch *waystationv2.EventBatch) {
	sessionID := strings.TrimSpace(batch.GetSessionId())
	if sessionID == "" {
		c.ack(frame.GetBatchId(), "rejected", "invalid_frame", "sessionId is required", 0)
		return
	}
	session, err := s.store.GetSession(ctx, c.userID, sessionID)
	if err != nil || session.HostID != c.hostID {
		c.ack(frame.GetBatchId(), "rejected", "session_not_found", "session does not belong to this host", 0)
		return
	}
	if session.ID != sessionID {
		// A late batch from the retired ACP session id was produced under the
		// old event identity. The canonical session re-materializes from the
		// native store, so acknowledge and drop the legacy batch instead of
		// mixing incompatible ids into the canonical log.
		c.ack(frame.GetBatchId(), "accepted", "", "", 0)
		return
	}
	sessionID = session.ID
	batch.SessionId = sessionID
	if batch.GetMaterialization() {
		// A chunk from the pre-watchdog stream must be drained without touching
		// any repair gate: the watchdog repair starts only after this stream is
		// explicitly finished (Final for Final-capable connectors, quiescence for
		// legacy ones) so an old Final cannot complete/clear a new repair gate.
		if oldAtStart := s.beginWatchdogOldStreamChunk(sessionID); oldAtStart {
			_, _ = s.ingestConnectorBatch(ctx, c, frame, batch, true)
			_, ended := s.finishWatchdogOldStreamChunk(sessionID, batch.GetFinal(), true, c)
			if ended {
				go s.repairSessionAsync(sessionID)
			}
			return
		}
		s.setPrimingFinalCapability(sessionID, c.supportsCapability(capabilityMaterializationFinal))
		s.beginPrimingChunk(sessionID)
		result, ok := s.ingestConnectorBatch(ctx, c, frame, batch, true)
		s.endPrimingChunk(sessionID)
		// A watchdog may have fired while this chunk was being ingested. If so,
		// account for the chunk as part of the old stream and do not let it
		// notify/clear/end any future repair gate.
		if old, ended := s.finishWatchdogOldStreamChunk(sessionID, batch.GetFinal(), false, c); old {
			if ended {
				go s.repairSessionAsync(sessionID)
			}
			return
		}
		if !ok {
			s.notifyV2BackfillWindow(ctx, sessionID)
			if repair := s.endPriming(sessionID); repair || s.hasWatchdogRepairOwed(sessionID) {
				go s.repairSessionAsync(sessionID)
			}
			return
		}
		if result.NeedsRepair {
			s.noteRepairEvent(sessionID)
			if !s.markPrimingNeedsRepair(sessionID) {
				go s.repairSessionAsync(sessionID)
			}
		}
		// A materialization can be chunked by the connector. Persist every chunk
		// inline while the priming gate keeps live ingest queued, and only publish
		// the completed window (and open the gate) once the final chunk arrived.
		// Pre-eeabe02 connectors omit Final; the idle timer in events_priming
		// completes those after the last chunk quiesces.
		if !batch.GetFinal() {
			return
		}
		// The window snapshot must reach the client before the worker resumes and
		// broadcasts the queued live events, otherwise the client sees a seq gap.
		s.notifyV2BackfillWindow(ctx, sessionID)
		repairPending := result.NeedsRepair || s.primingNeedsRepair(sessionID)
		if !repairPending && s.isPriming(sessionID) {
			// Clear while the gate still blocks live ingest so a concurrent live
			// conflict cannot have its repair flag wiped by this materialization.
			s.clearSpeculativeRepairIfOwned(ctx, sessionID)
		}
		repair := s.endPriming(sessionID)
		if repairPending || repair || s.hasWatchdogRepairOwed(sessionID) {
			go s.repairSessionAsync(sessionID)
		}
		return
	}
	s.enqueueIngest(c, frame, batch)
}

// ingestConnectorBatch persists one batch under the per-session write lock so
// seq assignment and broadcast order match. It acks the batch itself and
// reports whether it was accepted.
func (s *Server) ingestConnectorBatch(ctx context.Context, c *connectorConnV2, frame *waystationv2.ConnectorFrame, batch *waystationv2.EventBatch, materialization bool) (IngestResult, bool) {
	sessionID := strings.TrimSpace(batch.GetSessionId())
	unlock := s.store.LockSessionWrite(sessionID)
	defer unlock()
	result, err := s.store.IngestSessionEventsWithStart(ctx, c.hostID, sessionID, batch.GetEvents(), batch.GetLatestSourceOrdinal(), batch.GetAtNativeStart(), batch.GetMaterialization())
	if err != nil {
		code, message := "internal", "could not persist events"
		switch {
		case errors.Is(err, ErrEventInvalid):
			code, message = "event_invalid", err.Error()
		case errors.Is(err, ErrEventTooLarge):
			code, message = "event_too_large", err.Error()
		case errors.Is(err, ErrNotFound):
			code, message = "session_not_found", "session does not belong to this host"
		}
		s.requestLogger(ctx).Warn("ingest v2 events", "session_id", sessionID, "batch_id", frame.GetBatchId(),
			"events", len(batch.GetEvents()), "code", code, "error", err)
		c.ack(frame.GetBatchId(), "rejected", code, message, 0)
		return result, false
	}
	if s.metrics != nil && result.EvictedEvents > 0 {
		s.metrics.SessionTurnsEvicted.Add(float64(result.EvictedEvents))
	}
	if s.metrics != nil && result.HistoryFiltered > 0 {
		s.metrics.HistoryEventsFiltered.Add(float64(result.HistoryFiltered))
	}
	if len(result.Written) > 0 {
		if s.metrics != nil {
			s.metrics.ConversationEventsIngested.Add(float64(len(result.Written)))
		}
		if !materialization {
			s.hydrateConversationEvents(ctx, c.userID, result.Written)
			s.hubV2.BroadcastSessionEvents(sessionID, result.Written)
			s.publishV2RuntimeAfterEvents(ctx, sessionID, result.Written)
		}
	}
	c.ack(frame.GetBatchId(), "accepted", "", "", result.HighestSeq)
	// A backfill response must not leave subscribers on a window whose from_seq
	// predates the newly available history.
	if c.takeBackfillPending(sessionID) {
		go s.notifyV2BackfillWindow(context.Background(), sessionID)
	}
	return result, true
}

// handleConnectorTransientDelta fans live deltas out without persisting them or
// assigning a seq. The next durable checkpoint carries the same text, so a
// client that misses these frames still converges.
func (s *Server) handleConnectorTransientDelta(ctx context.Context, c *connectorConnV2, batch *waystationv2.EventBatch) {
	if batch == nil || len(batch.GetEvents()) == 0 {
		return
	}
	sessionID := strings.TrimSpace(batch.GetSessionId())
	if sessionID == "" {
		return
	}
	session, err := s.store.GetSession(ctx, c.userID, sessionID)
	if err != nil || session.HostID != c.hostID {
		return
	}
	sessionID = session.ID
	s.hydrateConversationEvents(ctx, c.userID, batch.GetEvents())
	s.hubV2.BroadcastSessionFrame(sessionID, &waystationv2.ServerFrame{Body: &waystationv2.ServerFrame_TransientDelta{
		TransientDelta: &waystationv2.TransientDeltaFrame{SessionId: sessionID, Events: batch.GetEvents()},
	}})
	if s.metrics != nil {
		s.metrics.TransientDeltasBroadcast.Add(float64(len(batch.GetEvents())))
	}
}

// publishV2RuntimeAfterEvents broadcasts the persisted runtime after a batch
// that contains turn lifecycle events, so a client observes "not running" even
// when the connector's separate runtime frame is delayed or lost.
func (s *Server) publishV2RuntimeAfterEvents(ctx context.Context, sessionID string, events []*waystationv2.ConversationEvent) {
	needsPublish := false
	for _, event := range events {
		if event.GetType() == eventTurnEnd || event.GetType() == eventRuntimeState {
			needsPublish = true
			break
		}
	}
	if !needsPublish {
		return
	}
	runtime, err := s.store.SessionRuntimeState(ctx, sessionID)
	if err != nil || runtime == nil {
		return
	}
	s.setRuntimeStatus(runtime)
	s.hubV2.BroadcastSessionFrame(sessionID, &waystationv2.ServerFrame{Body: &waystationv2.ServerFrame_Runtime{Runtime: runtime}})
	if strings.EqualFold(runtime.GetState(), stateIdle) {
		s.kickQueue(sessionID)
	}
}

func (s *Server) handleConnectorRuntimeV2(ctx context.Context, c *connectorConnV2, frame *waystationv2.ConnectorFrame, runtime *waystationv2.RuntimeStatusFrame) {
	if runtime == nil || strings.TrimSpace(runtime.GetSessionId()) == "" {
		c.enqueue(&waystationv2.ServerToConnectorFrame{Body: &waystationv2.ServerToConnectorFrame_Error{Error: &waystationv2.ErrorFrame{
			Code: "invalid_runtime_status", Message: "sessionId is required",
		}}})
		return
	}
	sessionID := runtime.GetSessionId()
	session, err := s.store.GetSession(ctx, c.userID, sessionID)
	if err != nil || session.HostID != c.hostID {
		c.enqueue(&waystationv2.ServerToConnectorFrame{Body: &waystationv2.ServerToConnectorFrame_Error{Error: &waystationv2.ErrorFrame{
			Code: "session_not_found", Message: "session does not belong to this host",
		}}})
		return
	}
	sessionID = session.ID
	normalized := &waystationv2.RuntimeStatusFrame{
		SessionId: sessionID, TurnId: runtime.GetTurnId(), State: strings.TrimSpace(runtime.GetState()),
		Reason: runtime.GetReason(), UpdatedAtUnixMs: runtime.GetUpdatedAtUnixMs(), Source: "connector",
	}
	if normalized.GetState() == "" {
		normalized.State = stateUnknown
	}
	if err := s.broadcastV2RuntimeFrame(ctx, normalized); err != nil {
		s.requestLogger(ctx).Warn("persist v2 runtime", "session_id", sessionID, "error", err)
	}
	if strings.EqualFold(normalized.GetState(), stateIdle) {
		s.kickQueue(sessionID)
	}
	// A backfill reply with no event drafts (empty native session) still reports
	// runtime; use it to refresh the subscriber window instead of leaving the
	// first open waiting forever.
	if c.takeBackfillPending(sessionID) {
		go s.notifyV2BackfillWindow(context.Background(), sessionID)
	}
}

// handleConnectorCommandResultV2 applies one command result through the shared
// command state machine and fans the result out to both protocol versions.
func (s *Server) handleConnectorCommandResultV2(ctx context.Context, c *connectorConnV2, frame *waystationv2.ConnectorFrame, result *waystationv2.CommandResultFrame) {
	if result == nil || result.GetCommandId() == "" {
		c.enqueue(&waystationv2.ServerToConnectorFrame{Body: &waystationv2.ServerToConnectorFrame_Error{Error: &waystationv2.ErrorFrame{
			Code: "invalid_command_result", Message: "commandId is required",
		}}})
		return
	}
	var resultJSON, errorJSON []byte
	if result.GetResultJson() != "" {
		resultJSON = []byte(result.GetResultJson())
	}
	if result.GetErrorCode() != "" {
		errorJSON, _ = json.Marshal(map[string]any{"code": result.GetErrorCode(), "message": result.GetErrorMessage()})
	}
	updated, err := s.store.ApplyCommandResult(ctx, c.hostID, c.userID, result.GetCommandId(), result.GetState(), resultJSON, errorJSON)
	if err != nil {
		s.requestLogger(ctx).Warn("update v2 command result", "command_id", result.GetCommandId(), "error", err)
		retryable := !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrInvalidState)
		c.ack(frame.GetBatchId(), "rejected", "command_result_failed", err.Error(), 0)
		if retryable {
			s.requestLogger(ctx).Warn("v2 command result retryable", "command_id", result.GetCommandId())
		}
		return
	}
	// Acknowledge the durable result before any follow-up work (tail reconcile,
	// broadcasts). The ack only confirms the outbox frame was persisted, and
	// sending it first keeps the connector's outbox from waiting behind server
	// side effects.
	c.ack(frame.GetBatchId(), "accepted", "", "", 0)
	s.observeCommandState(updated.Kind, updated.State)
	if updated.Kind == "selection.update" && updated.State == commandSucceeded && updated.SessionID != "" {
		var selection struct {
			Model           string `json:"model"`
			ReasoningEffort string `json:"reasoningEffort"`
			PermissionMode  string `json:"permissionMode"`
		}
		if err := json.Unmarshal(updated.ResultJSON, &selection); err == nil {
			if err := s.store.UpdateSessionSelection(ctx, c.userID, updated.SessionID, selection.Model, selection.ReasoningEffort, selection.PermissionMode); err != nil {
				s.requestLogger(ctx).Warn("persist v2 session selection", "session_id", updated.SessionID, "error", err)
			} else if event := sessionMetaEvent(updated.SessionID, updated.ID, selection.Model, selection.ReasoningEffort, selection.PermissionMode); event != nil {
				// Other devices learn the new selection from the event stream instead
				// of waiting for the next REST catalog poll.
				s.appendServerStateEvent(ctx, updated.SessionID, event)
			}
		}
	}
	if commandStateTerminal(updated.State) {
		s.triggerCommandCleanup()
		s.pushCommandResult(ctx, c.userID, updated)
		if updated.SessionID != "" && (updated.Kind == "session.send" || updated.Kind == "session.create") {
			if session, sessionErr := s.store.GetSession(ctx, c.userID, updated.SessionID); sessionErr == nil {
				s.requestV2TailReconcile(ctx, updated.SessionID, session.HostID)
			}
		}
	}
	v2result := commandResultFrame(updated)
	s.hubV2.BroadcastUser(c.userID, &waystationv2.ServerFrame{Body: &waystationv2.ServerFrame_CommandResult{CommandResult: v2result}})
	s.applyQueueCommandResult(ctx, updated, "command-result")
}

// downgradeHostRuntime marks the host's busy sessions interrupted and notifies
// subscribers. Called when a connector disconnects.
func (s *Server) downgradeHostRuntime(hostID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sessions, err := s.store.BusyHostRuntimeSessions(ctx, hostID)
	if err != nil {
		s.logger.Warn("downgrade runtime on disconnect", "host_id", hostID, "error", err)
		return
	}
	downgraded := 0
	for _, sessionID := range sessions {
		unlock := s.store.LockSessionWrite(sessionID)
		// A fast reconnect may have registered while the sweep was waiting for
		// this session lock. Never publish a stale interrupted frame over a live
		// connector's runtime.
		if s.hostOnline(hostID) {
			unlock()
			continue
		}
		// The connector's clock is not trusted for disconnect ordering. Update
		// unconditionally under the session lock; a reconnect's newer runtime
		// will serialize after this broadcast.
		updatedAt, changed, err := s.store.DowngradeSessionRuntime(ctx, hostID, sessionID, "connector_disconnected")
		if err != nil {
			unlock()
			s.logger.Warn("downgrade session runtime on disconnect", "host_id", hostID, "session_id", sessionID, "error", err)
			continue
		}
		if !changed {
			unlock()
			continue
		}
		frame := &waystationv2.RuntimeStatusFrame{
			SessionId: sessionID, State: stateInterrupted, Reason: "connector_disconnected",
			UpdatedAtUnixMs: updatedAt.UnixMilli(), Source: "server",
		}
		s.setRuntimeStatus(frame)
		s.hubV2.BroadcastSessionFrame(sessionID, &waystationv2.ServerFrame{Body: &waystationv2.ServerFrame_Runtime{Runtime: frame}})
		unlock()
		downgraded++
	}
	if downgraded > 0 {
		s.logger.Info("downgraded runtime on connector disconnect", "host_id", hostID, "sessions", downgraded)
	}
}

// hostOnline reports whether the host's v2 connector is online.
func (s *Server) hostOnline(hostID string) bool {
	return s.hubV2.ConnectorOnline(hostID)
}

// hostCapabilities returns the capabilities advertised by the host's online
// connector.
func (s *Server) hostCapabilities(hostID string) []string {
	return s.hubV2.ConnectorCapabilities(hostID)
}

// sendCommandToConnector routes one canonical command to the host's online v2
// connector. It returns false when the host is offline or when the frame could
// not be handed to the connector writer (for example a full/broken socket), so
// callers never mark a command dispatched that was not actually queued.
func (s *Server) sendCommandToConnector(ctx context.Context, hostID string, cmd *waystationv2.ConnectorCommand) bool {
	if s == nil || cmd == nil {
		return false
	}
	connector := s.hubV2.Connector(hostID)
	if connector == nil {
		return false
	}
	return connector.enqueue(&waystationv2.ServerToConnectorFrame{RequestId: cmd.GetCommandId(),
		Body: &waystationv2.ServerToConnectorFrame_Command{Command: cmd}})
}

// redispatchPendingV2 expires stale commands, reconciles queue dispatches and
// resends pending commands over a connector socket that just came online.
func (s *Server) redispatchPendingV2(ctx context.Context, c *connectorConnV2) {
	defer s.kickQueueHost(c.hostID)
	expired, err := s.store.ExpireCommandsForHost(ctx, c.hostID)
	if err != nil {
		s.requestLogger(ctx).Warn("expire v2 commands", "host_id", c.hostID, "error", err)
	}
	for _, command := range expired {
		s.observeCommandState(command.Kind, command.State)
		s.triggerCommandCleanup()
		s.broadcastCommandResult(command)
	}
	if s.queueFeatureEnabled() {
		if outcomes, reconcileErr := s.store.ReconcileQueueCommands(ctx, c.hostID, 100); reconcileErr == nil {
			for _, outcome := range outcomes {
				s.broadcastQueueSnapshot(ctx, outcome.SessionID, "reconnect")
			}
		}
	}
	commands, err := s.store.PendingCommands(ctx, c.hostID, 50)
	if err != nil {
		return
	}
	for _, command := range commands {
		connectorCommand, err := s.connectorCommandFor(ctx, c.userID, command)
		if err != nil {
			updated, failErr := s.failCommandForAttachments(ctx, command, err)
			if failErr != nil {
				s.requestLogger(ctx).Warn("persist unresolved v2 attachment failure", "command_id", command.ID, "error", failErr)
				continue
			}
			s.broadcastCommandResult(updated)
			continue
		}
		if !s.sendCommandToConnector(ctx, c.hostID, connectorCommand) {
			return
		}
		if _, err := s.store.MarkCommandDispatched(ctx, command.ID); err != nil {
			s.requestLogger(ctx).Warn("mark redispatched v2 command", "command_id", command.ID, "error", err)
		} else {
			s.observeCommandState(command.Kind, commandDispatched)
		}
	}
}

func (s *Server) connectorScanReadyWait() time.Duration {
	if s != nil && s.connectorScanReadyTimeout > 0 {
		return s.connectorScanReadyTimeout
	}
	return defaultConnectorScanReadyTimeout
}

func (s *Server) waitConnectorScanReady(ctx context.Context, c *connectorConnV2) bool {
	if c == nil {
		return true
	}
	ready := c.scanReadyChan()
	if ready == nil {
		return true
	}
	timer := time.NewTimer(s.connectorScanReadyWait())
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-c.done:
		return false
	case <-ready:
		return true
	case <-timer.C:
		s.requestLogger(ctx).Warn("connector scan readiness timeout; redispatching commands", "host", c.hostID)
		return true
	}
}

func (s *Server) redispatchPendingV2WhenReady(ctx context.Context, c *connectorConnV2) {
	if !s.waitConnectorScanReady(ctx, c) {
		return
	}
	s.redispatchPendingV2(ctx, c)
}

// broadcastCommandResult publishes one canonical command result to every v2
// browser of the account.
func (s *Server) broadcastCommandResult(command Command) {
	s.hubV2.BroadcastUser(command.UserID, &waystationv2.ServerFrame{Body: &waystationv2.ServerFrame_CommandResult{
		CommandResult: commandResultFrame(command),
	}})
}
