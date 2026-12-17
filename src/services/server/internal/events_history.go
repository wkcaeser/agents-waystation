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
	if turns <= 0 {
		turns = sessionWindowDefaultTurns
	}
	// Older Connectors do not know the materialization marker or the relay
	// frame. Fall back to a full backfill (turn retention trims it immediately)
	// and open the priming gate so queued live batches can flow.
	if !containsString(s.hostCapabilities(session.HostID), "history.relay.v1") {
		s.endPriming(session.ID)
		connector.enqueue(&waystationv2.ServerToConnectorFrame{RequestId: uuid.Must(uuid.NewV7()).String(),
			Body: &waystationv2.ServerToConnectorFrame_Backfill{Backfill: &waystationv2.BackfillRequest{
				SessionId: session.ID, Full: true,
			}}})
		return true
	}
	connector.enqueue(&waystationv2.ServerToConnectorFrame{RequestId: uuid.Must(uuid.NewV7()).String(),
		Body: &waystationv2.ServerToConnectorFrame_Backfill{Backfill: &waystationv2.BackfillRequest{
			SessionId: session.ID, TargetTurns: uint32(turns), Materialization: true,
		}}})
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
		session, err := s.store.GetSession(ctx, candidate.UserID, candidate.SessionID)
		if err != nil {
			s.requestLogger(ctx).Warn("load damaged session", "session_id", candidate.SessionID, "error", err)
			continue
		}
		s.beginPriming(session.ID)
		if err := s.store.ResetSessionWindow(ctx, session.ID); err != nil {
			s.endPriming(session.ID)
			s.requestLogger(ctx).Warn("reset damaged session window", "session_id", session.ID, "error", err)
			continue
		}
		if !s.requestTailMaterialization(ctx, session, s.cfg.EventRetainTurns) {
			s.endPriming(session.ID)
			continue
		}
		s.requestLogger(ctx).Info("re-materializing damaged session window", "session_id", session.ID, "host", hostID)
	}
}
