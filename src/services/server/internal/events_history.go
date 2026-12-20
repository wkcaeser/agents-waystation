package internal

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// Windowed session log: history relay.
//
// PostgreSQL only holds the newest complete turns plus the open turn. When a
// client asks for something older, the server relays one turn-aligned page from
// the Connector's native session and numbers it backwards from the client's
// cursor. Relayed events never touch the database.

const historyCursorPrefix = "v1:"

var (
	errHostOffline        = errors.New("host_offline")
	errHostTimeout        = errors.New("host_timeout")
	errHistoryBusy        = errors.New("history_busy")
	errHistoryUnavailable = errors.New("history_unavailable")
	errHistoryNoAnchor    = errors.New("history_unavailable")
)

// historyPage is one assembled turn-aligned page from the Connector.
type historyPage struct {
	events        []*waystationv2.ConversationEvent
	hasMore       bool
	atNativeStart bool
}

// historyCursorFor builds the opaque cursor of an oldest-turn boundary. The
// client echoes it and never parses it.
func historyCursorFor(events []*waystationv2.ConversationEvent) string {
	for _, event := range events {
		if event == nil {
			continue
		}
		if turnID := strings.TrimSpace(event.GetTurnId()); turnID != "" {
			return historyCursorPrefix + turnID
		}
	}
	return ""
}

// parseHistoryCursor unwraps a cursor and validates its shape. Cursors are
// turn ids (`turn_<hex>`), so only URL-safe characters are accepted.
func parseHistoryCursor(cursor string) string {
	cursor = strings.TrimSpace(cursor)
	if !strings.HasPrefix(cursor, historyCursorPrefix) {
		return ""
	}
	raw := strings.TrimPrefix(cursor, historyCursorPrefix)
	if raw == "" || len(raw) > 80 {
		return ""
	}
	for _, r := range raw {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
		default:
			return ""
		}
	}
	return raw
}

// requestHistoryPage asks the host's Connector for one page and waits for every
// part. It returns errHostOffline immediately when the host has no socket so a
// click never hangs on a dead host.
func (s *Server) requestHistoryPage(ctx context.Context, session Session, beforeTurnID string, turns, maxBytes int) (historyPage, error) {
	connector := s.hubV2.Connector(session.HostID)
	if connector == nil {
		return historyPage{}, errHostOffline
	}
	if turns <= 0 {
		turns = 2
	}
	if maxBytes <= 0 {
		maxBytes = 1 << 20
	}
	requestID := uuid.Must(uuid.NewV7()).String()
	ch := make(chan *waystationv2.HistoryPageFrame, 16)
	s.historyMu.Lock()
	s.historyRequests[requestID] = ch
	s.historyMu.Unlock()
	defer func() {
		s.historyMu.Lock()
		delete(s.historyRequests, requestID)
		s.historyMu.Unlock()
	}()
	connector.enqueue(&waystationv2.ServerToConnectorFrame{RequestId: requestID,
		Body: &waystationv2.ServerToConnectorFrame_HistoryPageRequest{HistoryPageRequest: &waystationv2.HistoryPageRequest{
			SessionId:    session.ID,
			BeforeTurnId: beforeTurnID,
			Turns:        uint32(turns),
			MaxBytes:     uint32(maxBytes),
		}}})
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	page := historyPage{}
	for {
		select {
		case <-waitCtx.Done():
			return historyPage{}, errHostTimeout
		case part := <-ch:
			if part == nil {
				continue
			}
			if code := part.GetErrorCode(); code != "" {
				switch code {
				case "busy":
					return historyPage{}, errHistoryBusy
				case "history_unavailable":
					return historyPage{}, errHistoryUnavailable
				default:
					return historyPage{}, errors.New(code)
				}
			}
			page.events = append(page.events, part.GetEvents()...)
			page.hasMore = part.GetHasMore()
			page.atNativeStart = part.GetAtNativeStart()
			if part.GetDone() {
				return page, nil
			}
		}
	}
}

// handleConnectorHistoryPage routes one relayed part to its waiting request.
// historyAnchorSeq is the seq whose turn bounds the relayed page. When the
// retained window already contributes events to the same response, the relay
// must end before the oldest of them: anchoring at the requested seq instead
// re-sends a turn the page also serves from PostgreSQL, so the same event ids
// arrive twice under two seq ranges and the client's fold — which drops a
// repeated id — mixes the copies.
func historyAnchorSeq(beforeSeq int64, hot []*waystationv2.ConversationEvent) int64 {
	for _, event := range hot {
		if event == nil {
			continue
		}
		if seq := event.GetSeq(); seq > 0 {
			return seq
		}
	}
	return beforeSeq
}

func (s *Server) handleConnectorHistoryPage(frame *waystationv2.ConnectorFrame, page *waystationv2.HistoryPageFrame) {
	if page == nil {
		return
	}
	requestID := strings.TrimSpace(frame.GetRequestId())
	s.historyMu.Lock()
	ch := s.historyRequests[requestID]
	s.historyMu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- page:
	default:
	}
}

// splitFetchParts chunks a page into frames under the wire budget. A single
// oversized event is still delivered alone; the transport trims further.
func splitFetchParts(events []*waystationv2.ConversationEvent, budget int) [][]*waystationv2.ConversationEvent {
	if len(events) == 0 {
		return nil
	}
	if budget <= 0 {
		return [][]*waystationv2.ConversationEvent{events}
	}
	parts := make([][]*waystationv2.ConversationEvent, 0, 2)
	current := make([]*waystationv2.ConversationEvent, 0, len(events))
	size := 0
	for _, event := range events {
		eventSize := proto.Size(event) + 64
		if len(current) > 0 && size+eventSize > budget {
			parts = append(parts, current)
			current = make([]*waystationv2.ConversationEvent, 0, len(events))
			size = 0
		}
		current = append(current, event)
		size += eventSize
	}
	if len(current) > 0 {
		parts = append(parts, current)
	}
	return parts
}

// sendFetchParts streams one fetch page as one or more fetch_result frames.
func (s *Server) sendFetchParts(ctx context.Context, c *clientConnV2, sessionID string, events []*waystationv2.ConversationEvent, hasMore bool, nextCursor string) bool {
	pageID := uuid.Must(uuid.NewV7()).String()
	parts := splitFetchParts(events, s.v2FrameByteBudget())
	if len(parts) == 0 {
		c.enqueue(&waystationv2.ServerFrame{Body: &waystationv2.ServerFrame_FetchResult{FetchResult: &waystationv2.FetchResultFrame{
			SessionId: sessionID, HasMore: hasMore, NextCursor: nextCursor, PageId: pageID, Done: true,
		}}})
		return true
	}
	for index, part := range parts {
		done := index == len(parts)-1
		frame := &waystationv2.ServerFrame{Body: &waystationv2.ServerFrame_FetchResult{FetchResult: &waystationv2.FetchResultFrame{
			SessionId: sessionID, Events: part, HasMore: hasMore && done, NextCursor: nextCursor, PageId: pageID, Done: done,
		}}}
		if !c.enqueueWait(ctx, frame) {
			return false
		}
	}
	return true
}

// recordHistoryPage updates the relay metrics.
func (s *Server) recordHistoryPage(result string, events int) {
	if s == nil || s.metrics == nil {
		return
	}
	s.metrics.HistoryPageRequests.WithLabelValues(result).Inc()
	s.metrics.HistoryPageBytes.Add(float64(events))
}

// requestTailMaterialization asks the host for the newest complete turns plus
// the open turn. It replaces the old full backfill so a cold open never ingests
// the whole native history.
func (s *Server) requestTailMaterialization(ctx context.Context, session Session, turns int) bool {
	connector := s.hubV2.Connector(session.HostID)
	if connector == nil {
		return false
	}
	if s.watchdogOldStreamActive(session.ID) {
		return false
	}
	if turns <= 0 {
		turns = sessionWindowDefaultTurns
	}
	// Older Connectors do not know the materialization marker or the relay
	// frame. Fall back to a full backfill (turn retention trims it immediately),
	// publish a non-pending snapshot so the client does not stay in its pending
	// loader, then open the priming gate so queued live batches can flow.
	if !containsString(s.hostCapabilities(session.HostID), "history.relay.v1") {
		ok := connector.enqueue(&waystationv2.ServerToConnectorFrame{RequestId: uuid.Must(uuid.NewV7()).String(),
			Body: &waystationv2.ServerToConnectorFrame_Backfill{Backfill: &waystationv2.BackfillRequest{
				SessionId: session.ID, Full: true,
			}}})
		if !ok {
			return false
		}
		s.notifyV2BackfillWindow(ctx, session.ID)
		s.endPriming(session.ID)
		return true
	}
	s.setPrimingFinalCapability(session.ID, connector.supportsCapability(capabilityMaterializationFinal))
	s.captureMaterializationRepairEpoch(session.ID)
	ok := connector.enqueue(&waystationv2.ServerToConnectorFrame{RequestId: uuid.Must(uuid.NewV7()).String(),
		Body: &waystationv2.ServerToConnectorFrame_Backfill{Backfill: &waystationv2.BackfillRequest{
			SessionId: session.ID, TargetTurns: uint32(turns), Materialization: true,
		}}})
	if ok {
		s.markPrimingMaterialization(session.ID)
	}
	return ok
}

func (s *Server) tryBeginSessionRepair(sessionID string) bool {
	s.repairMu.Lock()
	defer s.repairMu.Unlock()
	if s.repairing == nil {
		s.repairing = map[string]struct{}{}
	}
	if _, busy := s.repairing[sessionID]; busy {
		return false
	}
	s.repairing[sessionID] = struct{}{}
	return true
}

func (s *Server) endSessionRepair(sessionID string) {
	s.repairMu.Lock()
	delete(s.repairing, sessionID)
	s.repairMu.Unlock()
}

// repairSession resets one damaged window and requests tail materialization.
// The repair guard keeps the connector-connect sweep and ingest-triggered
// recovery from duplicating the same reset.
func (s *Server) repairSession(ctx context.Context, userID, hostID, sessionID string) bool {
	if s == nil || s.store == nil || strings.TrimSpace(sessionID) == "" {
		return false
	}
	if !s.tryBeginSessionRepair(sessionID) {
		return false
	}
	defer s.endSessionRepair(sessionID)
	if !s.hostOnline(hostID) {
		// Keep the damage flag for the connector-connect sweep / next subscribe.
		return false
	}
	session, err := s.store.GetSession(ctx, userID, sessionID)
	if err != nil {
		s.requestLogger(ctx).Warn("load damaged session", "session_id", sessionID, "error", err)
		return false
	}
	if s.watchdogOldStreamActive(session.ID) {
		// The pre-watchdog materialization stream is still being drained; a new
		// reset/gate here would let the old chunks/Final close it.
		return false
	}
	claim := s.beginPriming(session.ID)
	needsRepair, err := s.store.SessionWindowNeedsRepair(ctx, session.ID)
	if err != nil || (!needsRepair && !s.hasWatchdogRepairOwed(session.ID)) {
		s.releasePriming(claim)
		return false
	}
	if err := s.store.ResetSessionWindow(ctx, session.ID); err != nil {
		s.releasePriming(claim)
		s.requestLogger(ctx).Warn("reset damaged session window", "session_id", session.ID, "error", err)
		return false
	}
	s.consumeWatchdogRepair(session.ID)
	if !s.requestTailMaterialization(ctx, session, s.cfg.EventRetainTurns) {
		s.markSessionWindowNeedsRepair(ctx, session.ID)
		s.releasePriming(claim)
		s.requestLogger(ctx).Warn("request materialization for damaged session", "session_id", session.ID, "host", hostID)
		return false
	}
	s.requestLogger(ctx).Info("re-materializing damaged session window", "session_id", session.ID, "host", hostID)
	return true
}

func (s *Server) repairSessionByID(ctx context.Context, sessionID string) bool {
	if s == nil || s.store == nil {
		return false
	}
	userID, hostID, err := s.store.SessionOwner(ctx, sessionID)
	if err != nil {
		return false
	}
	return s.repairSession(ctx, userID, hostID, sessionID)
}

func (s *Server) repairSessionAsync(sessionID string) {
	if s == nil || s.store == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s.repairSessionByID(ctx, sessionID)
}

const defaultWatchdogRepairAttemptTimeout = 2 * time.Second

func (s *Server) watchdogRepairAttemptTimeoutValue() time.Duration {
	if s != nil && s.watchdogRepairAttemptTimeout > 0 {
		return s.watchdogRepairAttemptTimeout
	}
	return defaultWatchdogRepairAttemptTimeout
}

func (s *Server) watchdogRepairRetryDelaysValue() []time.Duration {
	if s != nil && len(s.watchdogRepairRetryDelays) > 0 {
		return append([]time.Duration(nil), s.watchdogRepairRetryDelays...)
	}
	return []time.Duration{
		100 * time.Millisecond,
		250 * time.Millisecond,
		500 * time.Millisecond,
		time.Second,
		2 * time.Second,
		3 * time.Second,
		5 * time.Second,
	}
}

// noteRepairEvent advances the session's repair epoch. A subsequent Final
// materialization may clear a repair flag only when no repair event happened
// after its materialization request was accepted.
func (s *Server) noteRepairEvent(sessionID string) uint64 {
	if s == nil || sessionID == "" {
		return 0
	}
	s.repairStateMu.Lock()
	if s.repairEpoch == nil {
		s.repairEpoch = map[string]uint64{}
	}
	epoch := s.repairEpoch[sessionID] + 1
	s.repairEpoch[sessionID] = epoch
	s.repairStateMu.Unlock()
	return epoch
}

func (s *Server) captureMaterializationRepairEpoch(sessionID string) {
	if s == nil || sessionID == "" {
		return
	}
	s.repairStateMu.Lock()
	if s.materializationRepairEpoch == nil {
		s.materializationRepairEpoch = map[string]uint64{}
	}
	var current uint64
	if s.repairEpoch != nil {
		current = s.repairEpoch[sessionID]
	}
	s.materializationRepairEpoch[sessionID] = current
	s.repairStateMu.Unlock()
}

type watchdogOldStream struct {
	epoch        uint64
	finalCapable bool
	timer        *time.Timer
	generation   uint64
	inFlight     int
	connector    *connectorConnV2
}

// beginWatchdogRepair atomically records an unconsumed watchdog repair epoch,
// marks its DB persistence as dirty, and remembers that the pre-watchdog
// materialization stream is still open (with inFlight chunk(s) in progress). It
// is called under primingMu before the gate is removed; no DB I/O happens here.
func (s *Server) beginWatchdogRepair(sessionID string, finalCapable bool, inFlight int) uint64 {
	if s == nil || sessionID == "" {
		return 0
	}
	s.repairStateMu.Lock()
	if s.repairEpoch == nil {
		s.repairEpoch = map[string]uint64{}
	}
	if s.watchdogRepairOwed == nil {
		s.watchdogRepairOwed = map[string]uint64{}
	}
	if s.watchdogRepairDirty == nil {
		s.watchdogRepairDirty = map[string]uint64{}
	}
	if s.watchdogOldStreams == nil {
		s.watchdogOldStreams = map[string]*watchdogOldStream{}
	}
	if inFlight < 1 {
		inFlight = 1
	}
	epoch := s.repairEpoch[sessionID] + 1
	s.repairEpoch[sessionID] = epoch
	s.watchdogRepairOwed[sessionID] = epoch
	s.watchdogRepairDirty[sessionID] = epoch
	if old := s.watchdogOldStreams[sessionID]; old != nil && old.timer != nil {
		old.timer.Stop()
	}
	s.watchdogOldStreams[sessionID] = &watchdogOldStream{
		epoch: epoch, finalCapable: finalCapable, inFlight: inFlight,
	}
	s.repairStateMu.Unlock()
	return epoch
}

// beginWatchdogOldStreamChunk reports whether a materialization chunk belongs
// to the pre-watchdog stream still being drained. It pauses quiescence timers
// while the chunk is being persisted.
func (s *Server) beginWatchdogOldStreamChunk(sessionID string) bool {
	s.repairStateMu.Lock()
	defer s.repairStateMu.Unlock()
	stream := s.watchdogOldStreams[sessionID]
	if stream == nil {
		return false
	}
	if stream.timer != nil {
		stream.timer.Stop()
		stream.timer = nil
	}
	stream.generation++
	stream.inFlight++
	return true
}

// finishWatchdogOldStreamChunk accounts for one old-stream chunk. For
// Final-capable connectors the stream only ends on Final (or connector loss);
// legacy streams re-arm idle/quiescence detection after the chunk returns.
func (s *Server) finishWatchdogOldStreamChunk(sessionID string, final bool, wasOld bool, c *connectorConnV2) (old bool, ended bool) {
	s.repairStateMu.Lock()
	defer s.repairStateMu.Unlock()
	stream := s.watchdogOldStreams[sessionID]
	if stream == nil {
		return wasOld, false
	}
	if c != nil {
		stream.connector = c
	}
	if stream.inFlight > 0 {
		stream.inFlight--
	}
	connectorGone := false
	if c != nil {
		select {
		case <-c.done:
			connectorGone = true
		default:
		}
	}
	if final || connectorGone {
		if stream.timer != nil {
			stream.timer.Stop()
		}
		delete(s.watchdogOldStreams, sessionID)
		return true, true
	}
	if stream.inFlight == 0 && !stream.finalCapable {
		if stream.timer != nil {
			stream.timer.Stop()
		}
		stream.generation++
		generation := stream.generation
		stream.timer = time.AfterFunc(s.primingChunkIdle(), func() {
			s.finishWatchdogOldStream(sessionID, stream, generation)
		})
	}
	return true, false
}

// finishWatchdogOldStream runs when a legacy old stream reaches idle/quiescence.
func (s *Server) finishWatchdogOldStream(sessionID string, stream *watchdogOldStream, generation uint64) {
	s.repairStateMu.Lock()
	current := s.watchdogOldStreams[sessionID]
	if current == nil || current != stream || current.generation != generation || current.inFlight > 0 {
		s.repairStateMu.Unlock()
		return
	}
	if current.timer != nil {
		current.timer.Stop()
	}
	delete(s.watchdogOldStreams, sessionID)
	s.repairStateMu.Unlock()
	go s.repairSessionAsync(sessionID)
}

func (s *Server) watchdogOldStreamActive(sessionID string) bool {
	if s == nil || sessionID == "" {
		return false
	}
	s.repairStateMu.Lock()
	_, ok := s.watchdogOldStreams[sessionID]
	s.repairStateMu.Unlock()
	return ok
}

// releaseWatchdogOldStreamsForConnector treats open old streams on a closed
// connector as ended so their repair obligations can proceed/retry.
func (s *Server) releaseWatchdogOldStreamsForConnector(c *connectorConnV2) {
	if s == nil || c == nil {
		return
	}
	var sessions []string
	s.repairStateMu.Lock()
	for sessionID, stream := range s.watchdogOldStreams {
		if stream == nil || stream.connector != c {
			continue
		}
		if stream.timer != nil {
			stream.timer.Stop()
		}
		delete(s.watchdogOldStreams, sessionID)
		sessions = append(sessions, sessionID)
	}
	s.repairStateMu.Unlock()
	for _, sessionID := range sessions {
		go s.repairSessionAsync(sessionID)
	}
}

func (s *Server) watchdogRepairDirtyMatches(sessionID string, epoch uint64) bool {
	s.repairStateMu.Lock()
	defer s.repairStateMu.Unlock()
	dirty, ok := s.watchdogRepairDirty[sessionID]
	return ok && dirty == epoch
}

func (s *Server) repairEpochEquals(sessionID string, epoch uint64) bool {
	s.repairStateMu.Lock()
	defer s.repairStateMu.Unlock()
	return s.repairEpoch[sessionID] == epoch
}

func (s *Server) hasWatchdogRepairOwed(sessionID string) bool {
	if s == nil || sessionID == "" {
		return false
	}
	s.repairStateMu.Lock()
	_, ok := s.watchdogRepairOwed[sessionID]
	s.repairStateMu.Unlock()
	return ok
}

func (s *Server) watchdogRepairOwedSessions() []string {
	if s == nil {
		return nil
	}
	s.repairStateMu.Lock()
	defer s.repairStateMu.Unlock()
	out := make([]string, 0, len(s.watchdogRepairOwed))
	for sessionID := range s.watchdogRepairOwed {
		out = append(out, sessionID)
	}
	return out
}

func (s *Server) markWatchdogRepairPersisted(sessionID string, epoch uint64) {
	s.repairStateMu.Lock()
	if dirty, ok := s.watchdogRepairDirty[sessionID]; ok && dirty == epoch {
		delete(s.watchdogRepairDirty, sessionID)
	}
	s.repairStateMu.Unlock()
}

// consumeWatchdogRepair clears the in-memory watchdog repair obligation once a
// reset/rebuild has consumed it or the repair path explicitly took ownership.
func (s *Server) consumeWatchdogRepair(sessionID string) {
	if s == nil || sessionID == "" {
		return
	}
	s.repairStateMu.Lock()
	delete(s.watchdogRepairOwed, sessionID)
	delete(s.watchdogRepairDirty, sessionID)
	if stream := s.watchdogOldStreams[sessionID]; stream != nil {
		if stream.timer != nil {
			stream.timer.Stop()
		}
		delete(s.watchdogOldStreams, sessionID)
	}
	s.repairStateMu.Unlock()
}

// persistWatchdogRepair persists the watchdog repair flag with bounded retries
// and backoff. The obligation stays in memory (watchdogRepairOwed/Dirty) if all
// attempts fail so the next subscribe/reconnect/repair sweep retries it.
func (s *Server) persistWatchdogRepair(sessionID string, epoch uint64) {
	if s == nil || s.store == nil || sessionID == "" {
		return
	}
	delays := s.watchdogRepairRetryDelaysValue()
	attemptTimeout := s.watchdogRepairAttemptTimeoutValue()
	for attempt := 0; attempt <= len(delays); attempt++ {
		if !s.watchdogRepairDirtyMatches(sessionID, epoch) {
			return
		}
		markCtx, cancel := context.WithTimeout(context.Background(), attemptTimeout)
		err := s.store.MarkSessionWindowNeedsRepair(markCtx, sessionID)
		cancel()
		if err == nil {
			if s.watchdogRepairDirtyMatches(sessionID, epoch) {
				s.markWatchdogRepairPersisted(sessionID, epoch)
				return
			}
			// The obligation was consumed while this DB write was in flight
			// (for example a reset+successful materialization). Do not leave a
			// stale repair flag behind unless a newer repair event exists.
			if s.repairEpochEquals(sessionID, epoch) && !s.hasWatchdogRepairOwed(sessionID) {
				clearCtx, cancelClear := context.WithTimeout(context.Background(), attemptTimeout)
				_ = s.store.ClearSessionWindowNeedsRepair(clearCtx, sessionID)
				cancelClear()
			}
			return
		}
		if attempt == len(delays) {
			s.requestLogger(context.Background()).Warn("persist watchdog repair mark failed after retries",
				"session_id", sessionID, "error", err)
			return
		}
		timer := time.NewTimer(delays[attempt])
		<-timer.C
	}
}

// markSessionWindowNeedsRepair persists the repair flag with a fresh timeout so
// an already-canceled request context cannot lose a reset that has no retained
// window left to rebuild from.
func (s *Server) markSessionWindowNeedsRepair(ctx context.Context, sessionID string) {
	if s == nil || s.store == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	s.noteRepairEvent(sessionID)
	markCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.store.MarkSessionWindowNeedsRepair(markCtx, sessionID); err != nil {
		s.requestLogger(ctx).Warn("mark session window needs repair", "session_id", sessionID, "error", err)
	}
}

// clearSessionWindowNeedsRepair clears the damage flag after a complete Final
// materialization rebuilt the window, using a fresh timeout so a canceled
// connector context cannot leave a speculative repair mark behind.
func (s *Server) clearSessionWindowNeedsRepair(ctx context.Context, sessionID string) {
	if s == nil || s.store == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	clearCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.store.ClearSessionWindowNeedsRepair(clearCtx, sessionID); err != nil {
		s.requestLogger(ctx).Warn("clear session window needs repair", "session_id", sessionID, "error", err)
	}
}

// clearSpeculativeRepairIfOwned clears needs_repair only when the successful
// Final materialization still owns the current repair epoch and no watchdog
// repair obligation is pending. A live conflict or watchdog event advances the
// epoch, so this path cannot wipe its flag.
func (s *Server) clearSpeculativeRepairIfOwned(ctx context.Context, sessionID string) bool {
	if s == nil || s.store == nil || strings.TrimSpace(sessionID) == "" {
		return false
	}
	s.repairStateMu.Lock()
	var current uint64
	if s.repairEpoch != nil {
		current = s.repairEpoch[sessionID]
	}
	captured, ok := s.materializationRepairEpoch[sessionID]
	_, owed := s.watchdogRepairOwed[sessionID]
	_, dirty := s.watchdogRepairDirty[sessionID]
	if !ok || captured != current || owed || dirty {
		s.repairStateMu.Unlock()
		return false
	}
	delete(s.materializationRepairEpoch, sessionID)
	s.repairStateMu.Unlock()
	s.clearSessionWindowNeedsRepair(ctx, sessionID)
	return true
}

// repairDamagedWindows rebuilds damaged live windows as soon as their Host
// connector comes online, without waiting for a browser subscribe. Normal
// windows are left untouched.
func (s *Server) repairDamagedWindows(ctx context.Context, hostID string) {
	if s == nil || s.store == nil || strings.TrimSpace(hostID) == "" {
		return
	}
	candidates, err := s.store.SessionsNeedingWindowRepair(ctx, hostID)
	if err != nil {
		s.requestLogger(ctx).Warn("find damaged session windows", "host", hostID, "error", err)
		return
	}
	for _, candidate := range candidates {
		s.repairSession(ctx, candidate.UserID, hostID, candidate.SessionID)
	}
	// A watchdog recovery whose DB mark could not be persisted yet still lives
	// in memory; the connector-connect sweep retries it even if the flag never
	// reached session_event_coverage.
	for _, sessionID := range s.watchdogRepairOwedSessions() {
		s.repairSessionByID(ctx, sessionID)
	}
}
