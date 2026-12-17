package internal

import (
	"context"
	"errors"
	"strings"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// Relay of native history pages.
//
// A history page turns the native session into canonical events, slices out the
// requested complete turns and sends them to the server, which numbers them and
// forwards them to the client. Nothing here touches the durable outbox or the
// published index: these events are read-only projections, and marking them
// published would make live publishing drop their ids.

// errHistoryUnavailable marks a page boundary that no longer exists in the
// native session (the file was rewritten or trimmed).
var errHistoryUnavailable = errors.New("history_unavailable")

// historySelection is one selected, turn-aligned page of drafts.
type historySelection struct {
	drafts        []*EventDraft
	hasMore       bool
	atNativeStart bool
}

// selectHistoryPage picks the complete turns that precede beforeTurnID. The
// boundary is a turn id, so a page never starts mid-turn and paging stays
// stable even when the native file grows.
func selectHistoryPage(drafts []*EventDraft, beforeTurnID string, turns int) (historySelection, error) {
	if turns <= 0 {
		turns = 2
	}
	starts := make([]int, 0, len(drafts))
	for index, draft := range drafts {
		if draft.Event.GetType() == EventTurnStart {
			starts = append(starts, index)
		}
	}
	selected := drafts
	if beforeTurnID != "" {
		cut := -1
		for _, index := range starts {
			if drafts[index].Event.GetTurnId() == beforeTurnID {
				cut = index
				break
			}
		}
		if cut < 0 {
			return historySelection{}, errHistoryUnavailable
		}
		selected = drafts[:cut]
		starts = starts[:0]
		for index, draft := range selected {
			if draft.Event.GetType() == EventTurnStart {
				starts = append(starts, index)
			}
		}
	}
	if len(starts) == 0 {
		return historySelection{atNativeStart: true}, nil
	}
	pick := len(starts) - turns
	if pick < 0 {
		pick = 0
	}
	pageStart := starts[pick]
	// Hidden prelude records (api-request/queue-operation/title bookkeeping in
	// a Claude transcript) can precede the first turn/start. They are not older
	// conversation turns, so reaching the first turn is the native start even
	// though its slice offset is non-zero.
	return historySelection{
		drafts:        selected[pageStart:],
		hasMore:       pick > 0,
		atNativeStart: pick == 0,
	}, nil
}

// handleHistoryPage serves one HistoryPageRequest. It echoes requestID on the
// reply so the server can correlate multipart pages.
func (r *Runtime) handleHistoryPage(ctx context.Context, peer *wsPeer, requestID string, request *waystationv2.HistoryPageRequest) {
	sessionID := ""
	if request != nil {
		sessionID = strings.TrimSpace(request.GetSessionId())
	}
	reply := func(frame *waystationv2.HistoryPageFrame) {
		if frame == nil {
			return
		}
		peer.enqueue(&waystationv2.ConnectorFrame{
			RequestId: requestID,
			Body:      &waystationv2.ConnectorFrame_HistoryPage{HistoryPage: frame},
		})
	}
	replyError := func(code, message string) {
		reply(&waystationv2.HistoryPageFrame{
			SessionId: sessionID, ErrorCode: code, ErrorMessage: message, Done: true,
		})
	}
	if sessionID == "" {
		replyError("invalid_request", "session_id is required")
		return
	}
	// Single-flight per session: a page conversion can be CPU heavy and a
	// double-click must not queue two scans behind the live publisher.
	r.historyMu.Lock()
	if r.historyBusy == nil {
		r.historyBusy = map[string]bool{}
	}
	if r.historyBusy[sessionID] {
		r.historyMu.Unlock()
		replyError("busy", "a history page is already being built")
		return
	}
	r.historyBusy[sessionID] = true
	r.historyMu.Unlock()
	defer func() {
		r.historyMu.Lock()
		delete(r.historyBusy, sessionID)
		r.historyMu.Unlock()
	}()

	r.mu.Lock()
	session := r.scan.ByID[sessionID]
	r.mu.Unlock()
	if session == nil {
		scan, err := r.scanAll(ctx)
		if err != nil {
			replyError("history_unavailable", "could not scan the session")
			return
		}
		r.mu.Lock()
		r.scan = scan
		session = scan.ByID[sessionID]
		r.mu.Unlock()
	}
	if session == nil {
		replyError("history_unavailable", "session is not available on this host")
		return
	}
	// Adapter-owned materialization (ACP session/load) has no file-backed
	// snapshot to slice here; the control plane still works, only deep history is
	// unavailable. ACP sessions projected onto an ordered file history (the
	// Claude Code transcript) do have that snapshot, so their older turns are
	// relayable just like the native Claude harness.
	dialect := firstNonEmpty(session.EventDialect, session.HarnessKind)
	if materialize := r.adapterMaterializer(sessionID); materialize != nil && strings.EqualFold(dialect, "acp") {
		replyError("history_unavailable", "this harness cannot replay older history")
		return
	}

	drafts, err := r.buildSessionEventDrafts(session, false, false)
	if err != nil {
		r.logger.Warn("build history page", "session", sessionID, "error", err)
		replyError("history_unavailable", "could not convert the native session")
		return
	}
	if len(drafts) == 0 {
		reply(&waystationv2.HistoryPageFrame{SessionId: sessionID, HasMore: false, AtNativeStart: true, Done: true})
		return
	}

	selection, err := selectHistoryPage(drafts, request.GetBeforeTurnId(), int(request.GetTurns()))
	if err != nil {
		replyError("history_unavailable", "the requested history is no longer on this host")
		return
	}
	page := selection.drafts
	if len(page) == 0 {
		reply(&waystationv2.HistoryPageFrame{SessionId: sessionID, HasMore: false, AtNativeStart: true, Done: true})
		return
	}

	events, err := r.resolveEventAssets(ctx, sessionID, page)
	if err != nil {
		r.logger.Warn("resolve history assets", "session", sessionID, "error", err)
	}
	nextTurnID := page[0].Event.GetTurnId()

	maxBytes := int(request.GetMaxBytes())
	if maxBytes <= 0 || maxBytes > 200*1024 {
		maxBytes = 200 * 1024
	}
	parts := chunkConversationEvents(events, maxBytes)
	if len(parts) == 0 {
		reply(&waystationv2.HistoryPageFrame{
			SessionId: sessionID, HasMore: selection.hasMore, NextCursor: nextTurnID,
			AtNativeStart: selection.atNativeStart, Done: true,
		})
		return
	}
	for index, part := range parts {
		reply(&waystationv2.HistoryPageFrame{
			SessionId:     sessionID,
			Events:        part,
			HasMore:       selection.hasMore,
			NextCursor:    nextTurnID,
			AtNativeStart: selection.atNativeStart,
			Done:          index == len(parts)-1,
		})
	}
}
