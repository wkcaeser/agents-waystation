package internal

import (
	"context"
	"fmt"
	"strconv"
	"time"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// Server-authored state events keep non-timeline state (host queue, session
// selection) durable and replayable: every mutation appends one event to the
// session log, and subscribers receive it through the normal events stream. The
// legacy queue frame stays as a compatibility fallback for clients that do not
// fold queue_state yet.

// appendServerStateEvent stores and broadcasts one server-authored event. It
// returns the stored event, or nil when the deterministic event id was already
// stored (idempotent retry).
func (s *Server) appendServerStateEvent(ctx context.Context, sessionID string, event *waystationv2.ConversationEvent) *waystationv2.ConversationEvent {
	// Conversation ingest also assigns seq under this per-session mutex; server
	// state events must take it too or two writers could race on latest_seq.
	// Hold the ordering lock across commit and broadcast so a concurrent ingest
	// cannot broadcast a higher seq before this event and strand it below a
	// subscriber's lastSeq watermark.
	unlock := s.store.LockSessionWrite(sessionID)
	defer unlock()
	stored, duplicate, err := s.store.AppendServerSessionEvent(ctx, sessionID, event)
	if err != nil {
		s.requestLogger(ctx).Warn("append server state event", "session_id", sessionID, "type", event.GetType(), "error", err)
		return nil
	}
	if duplicate || stored == nil {
		return nil
	}
	s.hubV2.BroadcastSessionEvents(sessionID, []*waystationv2.ConversationEvent{stored})
	return stored
}

// queueStateEvent builds the durable queue_state event for one queue snapshot.
// The revision is the event identity component, so repeated broadcasts of the
// same queue state cannot duplicate log entries.
func queueStateEvent(sessionID string, snapshot *waystationv2.QueueSnapshot, cause string) *waystationv2.ConversationEvent {
	if snapshot == nil {
		return nil
	}
	items := snapshot.GetItems()
	queue := &waystationv2.QueueState{
		Revision: snapshot.GetRevision(),
		Cause:    cause,
		Items:    append([]*waystationv2.QueueItem(nil), items...),
	}
	return &waystationv2.ConversationEvent{
		EventId:   "queue_state_" + sessionID + "_" + strconv.FormatUint(snapshot.GetRevision(), 10),
		TsUnixMs:  time.Now().UnixMilli(),
		Type:      eventQueueState,
		Body:      &waystationv2.EventBody{Event: &waystationv2.EventBody_QueueState{QueueState: queue}},
		Surface:   &waystationv2.SurfaceOp{Op: &waystationv2.SurfaceOp_Append{Append: &waystationv2.AppendSurface{}}},
		Synthetic: true,
	}
}

// sessionMetaEvent builds the durable session_meta event for an explicit
// selection change. commandID makes the event id stable across result retries.
func sessionMetaEvent(sessionID, commandID, model, reasoningEffort, permissionMode string) *waystationv2.ConversationEvent {
	if sessionID == "" || commandID == "" {
		return nil
	}
	meta := &waystationv2.SessionMeta{
		Model:           model,
		ReasoningEffort: reasoningEffort,
		PermissionMode:  permissionMode,
	}
	return &waystationv2.ConversationEvent{
		EventId:   fmt.Sprintf("session_meta_%s_%s", sessionID, commandID),
		TsUnixMs:  time.Now().UnixMilli(),
		Type:      eventSessionMeta,
		Body:      &waystationv2.EventBody{Event: &waystationv2.EventBody_SessionMeta{SessionMeta: meta}},
		Surface:   &waystationv2.SurfaceOp{Op: &waystationv2.SurfaceOp_Append{Append: &waystationv2.AppendSurface{}}},
		Synthetic: true,
	}
}
