package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// Connector-side Conversation Event Protocol v2 runtime.
//
// The connection reuses the scanning, command execution, notice and asset
// machinery; this file owns the transport handshake, metadata/runtime frames and
// the server->connector frame dispatch.

// runConnection dials the server with the v2 subprotocol and serves the
// connection until it closes.
func (r *Runtime) runConnection(ctx context.Context, networkChanges <-chan struct{}) error {
	scan, err := r.scanAll(ctx)
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.scan = scan
	r.mu.Unlock()

	wsURL, err := websocketURL(r.cfg.ServerURL)
	if err != nil {
		return err
	}
	header := http.Header{}
	header.Set("Authorization", "Bearer "+r.state.Token)
	dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	ws, _, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{
		HTTPHeader:   header,
		Subprotocols: []string{SubprotocolV2},
	})
	cancel()
	if err != nil {
		return err
	}
	if ws.Subprotocol() != SubprotocolV2 {
		_ = ws.Close(websocket.StatusPolicyViolation, "v2 subprotocol rejected")
		return errors.New("server did not accept the waystation.v2 subprotocol")
	}
	ws.SetReadLimit(4 << 20)
	peer := newPeer(ws)
	r.mu.Lock()
	r.peer = peer
	r.outboxPending = map[string]struct{}{}
	// Preserve metadata retry ordering across reconnects; session frame
	// retries reset so durable rows replay immediately on the new connection.
	retainedRetries := map[string]outboxRetryEntry{}
	for id, entry := range r.outboxRetries {
		if outboxMetadataKind(entry.Kind) {
			retainedRetries[id] = entry
		}
	}
	r.outboxRetries = retainedRetries
	r.outboxBacklog = map[string]bool{}
	r.outboxInflightEvents = map[string]string{}
	r.outboxInflightMetadata = map[string]string{}
	r.lastRuntime = map[string]string{}
	r.mu.Unlock()
	// Load durable resync markers before replaying the outbox so later event
	// batches cannot overtake a pending full-window repair on reconnect.
	r.rebuildOutboxResyncState()

	connCtx, connCancel := context.WithCancel(ctx)
	defer func() {
		connCancel()
		r.mu.Lock()
		if r.peer == peer {
			r.peer = nil
		}
		r.mu.Unlock()
		peer.close("connection ended")
	}()
	go peer.writer(connCtx)
	go func() {
		select {
		case <-connCtx.Done():
			return
		case <-networkChanges:
			r.logger.Info("network changed; reconnecting immediately")
			r.mu.Lock()
			r.networkChanged = true
			r.mu.Unlock()
			peer.close("network changed")
		}
	}()
	r.logger.Info("connector connected (v2)", "server", r.cfg.ServerURL, "host", r.state.Hostname)
	r.statusConnected()
	r.refreshOutboxStatus()

	r.sendHello(peer)
	r.flushOutbox(connCtx, peer)
	r.sendMetadata(connCtx, peer)
	r.replayResyncSessions(connCtx, peer)

	go r.runHostMetrics(connCtx, peer)
	go r.outboxLoop(connCtx, peer)
	go r.scanLoop(connCtx, peer)
	go r.pingLoop(connCtx, peer)

	for {
		_, data, err := ws.Read(connCtx)
		if err != nil {
			return err
		}
		var frame waystationv2.ServerToConnectorFrame
		if err := proto.Unmarshal(data, &frame); err != nil {
			r.logger.Warn("invalid server v2 frame", "error", err)
			continue
		}
		r.handleServerFrame(connCtx, peer, &frame)
	}
}

func (r *Runtime) sendHello(peer *wsPeer) {
	peer.enqueue(&waystationv2.ConnectorFrame{Body: &waystationv2.ConnectorFrame_Hello{Hello: &waystationv2.ConnectorHello{
		ConnectorId: r.state.DeviceID, DeviceId: r.state.DeviceID, Hostname: r.state.Hostname,
		Platform: hostPlatform(), Version: ConnectorVersion,
		HostEpoch: fmt.Sprintf("%d", time.Now().UnixNano()),
		Capabilities: append([]string{
			"steer", "conversation.v2", "history.relay.v1", "uninstall.v1",
			capabilityHostFile, capabilityMaterializationFinal,
		}, r.hostMetricsCapabilities()...),
	}}})
}

// sendMetadata publishes the harness and session catalog plus a baseline
// runtime state for every discovered session.
func (r *Runtime) sendMetadata(ctx context.Context, peer *wsPeer) {
	r.sendMetadataFor(ctx, peer, nil, false)
}

// sendMetadataDelta publishes only the sessions whose summary changed. A full
// catalog re-upsert on every native change was the dominant non-event write on
// the server.
func (r *Runtime) sendMetadataDelta(ctx context.Context, peer *wsPeer, changed []string) {
	if len(changed) == 0 {
		return
	}
	r.sendMetadataFor(ctx, peer, changed, true)
}

func (r *Runtime) sendMetadataFor(ctx context.Context, peer *wsPeer, changed []string, delta bool) {
	r.mu.Lock()
	scan := r.scan
	r.mu.Unlock()
	harnesses := scan.Harnesses
	if len(harnesses) == 0 && scan.Harness != nil {
		harnesses = []*HarnessDescriptor{scan.Harness}
	}
	if len(harnesses) > 0 {
		snapshot := &waystationv2.HarnessSnapshot{Harnesses: make([]*waystationv2.HarnessDescriptor, 0, len(harnesses))}
		for _, harness := range harnesses {
			snapshot.Harnesses = append(snapshot.Harnesses, harnessDescriptorToV2(harness))
		}
		frame := &waystationv2.ConnectorFrame{Body: &waystationv2.ConnectorFrame_Harnesses{Harnesses: snapshot}}
		if err := r.enqueueDurable(peer, "harnesses", "", frame); err != nil {
			r.logger.Error("persist harness metadata v2", "error", err)
		}
	}
	allowed := map[string]struct{}{}
	if delta {
		for _, id := range changed {
			allowed[id] = struct{}{}
		}
	}
	included := make([]*ParsedSession, 0, len(scan.Sessions))
	summaries := make([]*waystationv2.SessionSummary, 0, len(scan.Sessions))
	for _, session := range scan.Sessions {
		if delta {
			if _, ok := allowed[session.SessionID]; !ok {
				continue
			}
		}
		included = append(included, session)
		summaries = append(summaries, sessionSummaryToV2(session.ToSummary()))
	}
	if !delta || len(summaries) > 0 {
		frame := &waystationv2.ConnectorFrame{Body: &waystationv2.ConnectorFrame_Sessions{Sessions: &waystationv2.SessionSnapshot{
			Sessions: summaries, Complete: !delta, Delta: delta,
		}}}
		if err := r.enqueueDurable(peer, "sessions", "", frame); err != nil {
			r.logger.Error("persist session metadata v2", "error", err)
		}
	}
	for _, session := range included {
		state, reason := "idle", "session_discovered"
		r.mu.Lock()
		_, active := r.running[session.SessionID]
		r.mu.Unlock()
		// A scan snapshot can describe a live Codex turn whose in-memory run
		// this process does not hold (connector restart, another Codex client).
		// Reporting idle here published "completed" for a turn that was still
		// running, especially after every reconnect or catalog delta.
		if !active && codexNativeTurnActive(session) {
			active = true
		}
		if !active && r.claudeNativeTurnActive(session) {
			active = true
		}
		if !active && dshNativeTurnActive(session) {
			active = true
		}
		if active {
			state, reason = "running", "session_active"
		}
		r.reportRuntimeForSessionWait(ctx, peer, session.SessionID, state, reason)
	}
}

func harnessDescriptorToV2(harness *HarnessDescriptor) *waystationv2.HarnessDescriptor {
	if harness == nil {
		return nil
	}
	return &waystationv2.HarnessDescriptor{
		HarnessId: harness.GetHarnessId(), Kind: harness.GetKind(), DisplayName: harness.GetDisplayName(),
		Version: harness.GetVersion(), Enabled: harness.GetEnabled(), SyncPolicy: harness.GetSyncPolicy(),
		Capabilities: harness.GetCapabilities(), RootHint: harness.GetRootHint(),
		CatalogJson: harness.GetCatalogJson(), ConfigRevision: harness.GetConfigRevision(), Entry: harness.GetEntry(),
	}
}

func sessionSummaryToV2(summary *SessionSummary) *waystationv2.SessionSummary {
	if summary == nil {
		return nil
	}
	return &waystationv2.SessionSummary{
		SessionId: summary.GetSessionId(), HarnessId: summary.GetHarnessId(),
		NativeSessionId: summary.GetNativeSessionId(), Title: summary.GetTitle(), Cwd: summary.GetCwd(),
		LatestNativeMsgId: summary.GetLatestNativeMsgId(), UpdatedAtUnixMs: summary.GetUpdatedAtUnixMs(),
		SourceState: summary.GetSourceState(), Origin: summary.GetOrigin(),
		Model: summary.GetModel(), ReasoningEffort: summary.GetReasoningEffort(), PermissionMode: summary.GetPermissionMode(),
	}
}

// runtimeStatusFrameForSession resolves and deduplicates one runtime state and
// includes the current turn id so the client can correlate turn completion.
func (r *Runtime) runtimeStatusFrameForSession(sessionID, fallbackState, fallbackReason string) *waystationv2.ConnectorFrame {
	return r.buildRuntimeStatusFrame(sessionID, fallbackState, fallbackReason, false)
}

// buildRuntimeStatusFrame is runtimeStatusFrameForSession with an optional
// forced send. The Server treats a busy runtime state as stale after 30
// minutes without an update, so a long turn needs a periodic refresh even
// when its state did not change.
func (r *Runtime) buildRuntimeStatusFrame(sessionID, fallbackState, fallbackReason string, force bool) *waystationv2.ConnectorFrame {
	if strings.TrimSpace(sessionID) == "" {
		return nil
	}
	state, reason := fallbackState, fallbackReason
	for _, notice := range r.notices.SessionSnapshots(sessionID) {
		if notice.Status != NoticeStatusOpen {
			continue
		}
		state = "waiting_approval"
		reason = "notice_open_approval"
		if notice.Kind == NoticeKindQuestion {
			state = "waiting_input"
			reason = "notice_open_input"
		}
		break
	}
	key := state + "|" + reason
	r.mu.Lock()
	if !force && r.lastRuntime[sessionID] == key {
		r.mu.Unlock()
		return nil
	}
	r.lastRuntime[sessionID] = key
	turnID := r.lastTurnID[sessionID]
	r.mu.Unlock()
	return &waystationv2.ConnectorFrame{Body: &waystationv2.ConnectorFrame_Runtime{Runtime: &waystationv2.RuntimeStatusFrame{
		SessionId: sessionID, TurnId: turnID, State: state, Reason: reason,
		UpdatedAtUnixMs: nowMS(), Source: "connector",
	}}}
}

// refreshActiveRuntimeStatuses re-publishes the busy state of every active run.
// It runs from the ping loop; without it the Server's 30-minute busy-state TTL
// made a genuinely long Codex turn (or a long approval wait) look idle to a
// device that relied on the polled runtime row instead of the open turn.
func (r *Runtime) refreshActiveRuntimeStatuses(peer *wsPeer) {
	if peer == nil || r.notices == nil {
		return
	}
	r.mu.Lock()
	ids := make([]string, 0, len(r.running))
	for sessionID := range r.running {
		ids = append(ids, sessionID)
	}
	r.mu.Unlock()
	for _, sessionID := range ids {
		state, reason := "running", "session_active"
		for _, notice := range r.notices.SessionSnapshots(sessionID) {
			if notice.Status != NoticeStatusOpen {
				continue
			}
			state, reason = "waiting_approval", "notice_open_approval"
			if notice.Kind == NoticeKindQuestion {
				state, reason = "waiting_input", "notice_open_input"
			}
			break
		}
		if frame := r.buildRuntimeStatusFrame(sessionID, state, reason, true); frame != nil {
			peer.enqueue(frame)
		}
	}
}

// sendCommandResultFrame answers one v2 command with a durable result frame.
func (r *Runtime) sendCommandResultFrame(peer *wsPeer, sessionID string, result *CommandResult) {
	frame := &waystationv2.ConnectorFrame{BatchId: uuid.Must(uuid.NewV7()).String(), Body: &waystationv2.ConnectorFrame_CommandResult{
		CommandResult: &waystationv2.CommandResultFrame{
			CommandId: result.GetCommandId(), State: result.GetState(),
			ErrorCode: result.GetErrorCode(), ErrorMessage: result.GetErrorMessage(),
			ResultJson: result.GetResultJson(), ClientMessageId: result.GetClientMessageId(),
		},
	}}
	if err := r.enqueueDurable(peer, "command_result", sessionID, frame); err != nil {
		r.logger.Error("persist command result v2", "commandId", result.GetCommandId(), "error", err)
	}
}

// sendNotice publishes one notice state transition as notice_created/resolved
// v2 events. The v2 path reads the NoticeSnapshot directly; there is no
// intermediate timeline item to decode.
func (r *Runtime) sendNotice(ctx context.Context, peer *wsPeer, snapshot *NoticeSnapshot) {
	if snapshot == nil {
		return
	}
	sessionID := snapshot.SessionID
	ts := noticeEventTime(snapshot.CreatedAt)
	options := make([]*waystationv2.NoticeOption, 0, len(snapshot.Options))
	for _, option := range snapshot.Options {
		options = append(options, &waystationv2.NoticeOption{OptionId: option.ID, Label: option.Label, Kind: option.Style})
	}
	details, _ := json.Marshal(snapshot.Details)
	var event *waystationv2.ConversationEvent
	switch snapshot.Status {
	case NoticeStatusOpen:
		event = NewNoticeCreatedEvent("connector", sessionID, snapshot.NoticeID, snapshot.Revision, snapshot.Kind, snapshot.Title, snapshot.Body, options, string(details), noticeEventTime(snapshot.ExpiresAt), ts)
	default:
		event = NewNoticeResolvedEvent("connector", sessionID, snapshot.NoticeID, snapshot.Revision, snapshot.ResolvedOptionID, snapshot.Status, ts)
	}
	r.publishEventDrafts(ctx, peer, sessionID, []*EventDraft{{Event: event}}, publishOptions{})
}

// publishNotices republishes the current notice state for one session, used
// after a backfill so a late joiner sees pending approvals.
func (r *Runtime) publishNotices(ctx context.Context, peer *wsPeer, sessionID string) {
	for _, snapshot := range r.notices.SessionSnapshots(sessionID) {
		snapshot := snapshot
		r.sendNotice(ctx, peer, &snapshot)
	}
}

func noticeEventTime(value string) int64 {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nowMS()
	}
	parsed, err := time.Parse(time.RFC3339Nano, trimmed)
	if err != nil || parsed.UnixMilli() <= 0 {
		return nowMS()
	}
	return parsed.UnixMilli()
}

// publishStreamingDelta publishes the unsent suffix of a streamed assistant
// answer as assistant/delta events. Deltas are throttled and coalesced; the
// later scan-driven settlement uses the same message id so the client folds the
// stream into one message.
func (r *Runtime) publishStreamingDelta(peer *wsPeer, sessionID, itemID, text string, revision int64) {
	if peer == nil || strings.TrimSpace(text) == "" {
		return
	}
	key := sessionID + "\x00" + itemID
	r.mu.Lock()
	sent := r.streamedSentText[key]
	publishedAt := r.streamedPublishedAt[key]
	session := r.scan.ByID[sessionID]
	r.mu.Unlock()
	harnessKind := ""
	if session != nil {
		harnessKind = session.HarnessKind
	}
	if harnessKind == "" {
		return
	}
	if !strings.HasPrefix(text, sent) {
		// A non-monotonic rewrite cannot be expressed as deltas; the settlement
		// will carry the final text.
		return
	}
	suffix := text[len(sent):]
	if suffix == "" {
		return
	}
	if len(suffix) < 24 && !publishedAt.IsZero() && time.Since(publishedAt) < 100*time.Millisecond {
		return
	}
	if len(suffix) > 32*1024 {
		suffix = truncateUTF8(suffix, 32*1024)
	}
	ordinal := stableOrdinal(nowMS())
	event := NewAssistantDeltaEvent(
		harnessKind, sessionID, itemID, "attempt:"+itemID, 0,
		&waystationv2.ContentDelta{Chunk: &waystationv2.ContentDelta_Text{Text: &waystationv2.TextDelta{Text: suffix}}},
		ordinal+":"+fmt.Sprintf("%d", revision), nowMS(),
	)
	r.mu.Lock()
	r.streamedSentText[key] = text
	r.streamedPublishedAt[key] = time.Now()
	r.mu.Unlock()
	r.publishEventDrafts(context.Background(), peer, sessionID, []*EventDraft{{Event: event}}, publishOptions{})
}

// notePendingClientMessage queues a command's client_message_id so the next
// native user message of that session binds to it. The two-second margin covers
// native event timestamps that are stamped slightly before the handler runs.
// Queueing is idempotent per id: a command delivered twice must not leave two
// copies queued, or the second copy binds to a later, unrelated user message.
func (r *Runtime) notePendingClientMessage(sessionID, clientMessageID string) {
	if strings.TrimSpace(sessionID) == "" || strings.TrimSpace(clientMessageID) == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, queued := range r.pendingClientMessages[sessionID] {
		if queued.ID == clientMessageID {
			return
		}
	}
	noted := nowMS()
	r.pendingClientMessages[sessionID] = append(r.pendingClientMessages[sessionID], pendingClientMessage{
		ID: clientMessageID, SinceMS: noted - pendingClientMessageSinceMarginMS, NotedMS: noted,
	})
}

// handleServerFrame dispatches one server->connector v2 frame.
func (r *Runtime) handleServerFrame(ctx context.Context, peer *wsPeer, frame *waystationv2.ServerToConnectorFrame) {
	switch body := frame.GetBody().(type) {
	case *waystationv2.ServerToConnectorFrame_Backfill:
		r.goBackground(func() { r.handleBackfill(ctx, peer, body.Backfill) })
	case *waystationv2.ServerToConnectorFrame_HistoryPageRequest:
		r.goBackground(func() { r.handleHistoryPage(ctx, peer, frame.GetRequestId(), body.HistoryPageRequest) })
	case *waystationv2.ServerToConnectorFrame_Uninstall:
		r.goBackground(func() { r.handleUninstall(ctx, peer, frame.GetRequestId(), body.Uninstall) })
	case *waystationv2.ServerToConnectorFrame_Command:
		command := v2Command(body.Command)
		if command == nil {
			return
		}
		// Assign receive order before spawning: two command goroutines may run in
		// any order, but a Stop must only cancel a send that arrived before it.
		sequence := r.nextCommandSequence()
		r.goBackground(func() { r.handleCommandSeq(ctx, peer, command, sequence) })
	case *waystationv2.ServerToConnectorFrame_Ack:
		r.acknowledgeOutbox(body.Ack)
	case *waystationv2.ServerToConnectorFrame_Error:
		r.logger.Warn("server v2 error", "code", body.Error.GetCode(), "message", body.Error.GetMessage(), "retryable", body.Error.GetRetryable())
	case *waystationv2.ServerToConnectorFrame_Ping:
		// Liveness only.
	case *waystationv2.ServerToConnectorFrame_HostDetails:
		r.goBackground(func() { r.handleHostDetails(ctx, peer, frame.GetRequestId(), body.HostDetails) })
	case *waystationv2.ServerToConnectorFrame_HostFile:
		r.goBackground(func() { r.handleHostFile(ctx, peer, frame.GetRequestId(), body.HostFile) })
	case *waystationv2.ServerToConnectorFrame_HostFileStat:
		r.goBackground(func() { r.handleHostFileStat(ctx, peer, frame.GetRequestId(), body.HostFileStat) })
	case *waystationv2.ServerToConnectorFrame_Hello:
		// Server hello carries no negotiation the connector must act on.
	}
}

// v2Command converts one wire command into the neutral internal command the
// adapter SPI and executor consume. Field names and JSON payloads are unchanged.
func v2Command(command *waystationv2.ConnectorCommand) *Command {
	if command == nil {
		return nil
	}
	return &Command{
		CommandId: command.GetCommandId(), SessionId: command.GetSessionId(),
		NativeSessionId: command.GetNativeSessionId(), Kind: command.GetKind(),
		PayloadJson: command.GetPayloadJson(), ClientMessageId: command.GetClientMessageId(),
		TurnId: command.GetTurnId(),
	}
}

// handleBackfill materializes the requested conversation window and keeps the
// session streaming afterwards.
func (r *Runtime) handleBackfill(ctx context.Context, peer *wsPeer, request *waystationv2.BackfillRequest) {
	if request == nil || strings.TrimSpace(request.GetSessionId()) == "" {
		return
	}
	sessionID := request.GetSessionId()
	// A backfill request is also an open: refresh the scan when the session is
	// not known yet, so a session created moments ago is visible.
	r.mu.Lock()
	_, known := r.scan.ByID[sessionID]
	r.mu.Unlock()
	if !known {
		if scan, err := r.scanAll(ctx); err == nil {
			r.mu.Lock()
			r.scan = scan
			r.mu.Unlock()
		}
	}
	r.mu.Lock()
	r.materialized[sessionID] = true
	r.mu.Unlock()
	// An adapter may own history materialization (ACP session/load) instead of a
	// file-backed snapshot. The adapter publishes the v2 snapshot/backfill for
	// this connection through its Materialize hook.
	if materialize := r.adapterMaterializer(sessionID); materialize != nil {
		materializeCtx := ctx
		if request.GetMaterialization() {
			materializeCtx = context.WithValue(ctx, materializationRequestKey{}, true)
		}
		materialize(materializeCtx, r, peer, sessionID)
	} else if request.GetMaterialization() {
		// Windowed log: an empty server window is materialized with the newest
		// complete turns plus the open turn. The batch is persisted but not
		// broadcast as live events by the server.
		targetTurns := int(request.GetTargetTurns())
		if targetTurns <= 0 {
			targetTurns = 2
		}
		published, batches := r.publishSessionEventsResult(ctx, peer, sessionID, publishOptions{
			Source:           "materialization",
			Backfill:         true,
			TargetTurns:      targetTurns,
			ClaimNativeStart: true,
			Materialization:  true,
			Final:            true,
		})
		if batches == 0 && !published {
			// An empty native session still has to answer: the server waits for
			// the materialization marker to clear its pending window.
			r.emitMaterializationMarker(peer, sessionID)
		}
	} else {
		// A full request (empty server log: new materialization after retention/
		// cleanup) must replay the ENTIRE native history in native order. Limiting a
		// full backfill to TargetTurns published only the newest turns, marked the
		// log as partially backfilled and could never reach the native start; later
		// repair append then put old turns after new ones and the client window
		// looked incomplete. TargetTurns only applies to bounded older-page fetches.
		targetTurns := int(request.GetTargetTurns())
		beforeOrdinal := request.GetBeforeSourceOrdinal()
		if request.GetFull() {
			targetTurns = 0
			beforeOrdinal = ""
		} else if targetTurns <= 0 {
			targetTurns = 2
		}
		r.publishSessionEvents(ctx, peer, sessionID, publishOptions{
			Source:           "event-runtime",
			Backfill:         true,
			BeforeOrdinal:    beforeOrdinal,
			TargetTurns:      targetTurns,
			ClaimNativeStart: true,
		})
	}
	r.publishNotices(ctx, peer, sessionID)
	// A live session may already be running; keep the client's runtime state in
	// sync after the window arrives.
	state, reason := "idle", "backfill_complete"
	r.mu.Lock()
	session := r.scan.ByID[sessionID]
	if _, active := r.running[sessionID]; active {
		state, reason = "running", "session_active"
	}
	r.mu.Unlock()
	if (state == "idle" || state == "error") &&
		(codexNativeTurnActive(session) || r.claudeNativeTurnActive(session) || dshNativeTurnActive(session)) {
		state, reason = "running", "session_active"
	}
	r.reportRuntimeForSession(peer, sessionID, state, reason)
}

type materializationRequestKey struct{}

// capabilityMaterializationFinal advertises that this Connector sends Final=true
// on the last chunk of every window materialization (file-backed and ACP). The
// server uses its absence to tolerate legacy Connectors that never set Final.
const capabilityMaterializationFinal = "events.materialization.final"

func materializationRequestedFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	requested, _ := ctx.Value(materializationRequestKey{}).(bool)
	return requested
}

// adapterMaterializer resolves the adapter-owned materialization hook for one
// session. It returns nil when the harness has no adapter-specific projection,
// so the caller falls back to the file-backed backfill path.
func (r *Runtime) adapterMaterializer(sessionID string) func(context.Context, *Runtime, *wsPeer, string) {
	r.mu.Lock()
	session := r.scan.ByID[sessionID]
	r.mu.Unlock()
	if session == nil {
		return nil
	}
	// ACP sessions projected onto an ordered native file history (for example
	// the Claude Code transcript) are file-backed for history purposes. Using
	// adapter materialization here replayed the adapter's full session and
	// bypassed the Connector's published-event filter, which could re-append
	// turns the Server had already evicted at the end of the log and make
	// retention evict the wrong turns. The file backfill/history-page paths
	// slice only the requested turn window instead.
	dialect := strings.ToLower(strings.TrimSpace(firstNonEmpty(session.EventDialect, session.HarnessKind)))
	if dialect == "acp" && !strings.EqualFold(session.HarnessKind, "acp") {
		// ACP data folded onto a canonical native Harness (for example a
		// session created through a bound ACP driver). Use the ACP adapter's
		// on-demand load path rather than treating cached scan items as the
		// complete file-backed history.
		if r.boundACPAdapterForSession(session.HarnessKind, session) != nil {
			return func(ctx context.Context, r *Runtime, peer *wsPeer, sessionID string) {
				r.materializeACPSession(ctx, peer, sessionID)
			}
		}
	}
	if session.EventDialect != "" && dialect != strings.ToLower(strings.TrimSpace(session.HarnessKind)) {
		return nil
	}
	adapter := adapterForKind(session.HarnessKind)
	if adapter == nil {
		return nil
	}
	return adapter.Materialize
}
