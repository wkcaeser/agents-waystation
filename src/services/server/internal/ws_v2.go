package internal

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// Browser WTP v2 handler. The connection is negotiated by the coder/websocket
// subprotocol: ws.go accepts "waystation.v1" or "waystation.v2" and routes the
// socket here when the client asked for v2. The v1 code path stays untouched.
//
// Frame order on the wire:
//
//	auth -> hello -> (subscribe -> events|snapshot) -> live events
//	 -> fetch -> fetch_result -> ack -> command -> command_result
//	 -> runtime / queue frames at any time after the initial window.

// v2ReplayMaxEvents bounds a cursor replay. A larger gap is answered with a
// snapshot so one reconnect cannot push an unbounded burst.
const v2ReplayMaxEvents = 2000

// v2BackfillRequestCooldown stops a slow subscriber from requesting the same
// older page on every reconnect.
const v2BackfillRequestCooldown = 30 * time.Second

// v2ServerCapabilities is advertised in the HelloFrame.
func (s *Server) v2ServerCapabilities() []string {
	capabilities := []string{
		"events.v2", "snapshot.v2", "fetch.v2", "ack.v2", "runtime.v2",
		"backfill.v2", "command.v2", "session.selection", "notice.v2",
	}
	// Advertise the durable host queue only when it is actually enabled: a
	// client that trusts a stale `queue.v2` would send every mid-turn prompt to
	// HTTP queue routes that answer 404 host_queue_disabled.
	if s.queueFeatureEnabled() {
		capabilities = append(capabilities, "queue.v2", "steer")
	}
	return capabilities
}

// serveClientWSV2 handles one authenticated browser socket speaking
// waystation.v2. The first client frame must be auth (same 60s allowance as v1
// for a cold fused-client bundle).
func (s *Server) serveClientWSV2(ctx context.Context, ws *websocket.Conn, r *http.Request) {
	readCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	firstData, err := readBinary(readCtx, ws)
	cancel()
	if err != nil {
		_ = ws.Close(websocket.StatusPolicyViolation, "auth frame required")
		return
	}
	var first waystationv2.ClientFrame
	if err := proto.Unmarshal(firstData, &first); err != nil || first.GetAuth() == nil {
		_ = ws.Close(websocket.StatusPolicyViolation, "auth frame required")
		return
	}
	auth := first.GetAuth()
	user, device, tokenExpiresAt, err := s.authenticateV2Viewer(ctx, r, auth)
	if err != nil {
		_ = writeV2FrameOnce(ctx, ws, v2ErrorFrame(first.GetRequestId(), "unauthorized", "authentication failed", false))
		_ = ws.Close(websocket.StatusPolicyViolation, "authentication required")
		return
	}
	if !acceptV2ProtocolVersion(auth.GetProtocolVersion()) {
		_ = writeV2FrameOnce(ctx, ws, v2ErrorFrame(first.GetRequestId(), "protocol_mismatch", "this server speaks waystation v2", false))
		_ = ws.Close(websocket.StatusPolicyViolation, "protocol mismatch")
		return
	}

	client := newClientConnV2(ws, user.ID, device.ID)
	client.tokenExpiresAt = tokenExpiresAt
	client.reqID = requestIDFromContext(ctx)
	client.remoteIP = truncateAuditText(s.clientIP(r), auditMaxIPLen)
	client.userAgent = truncateAuditText(strings.TrimSpace(r.UserAgent()), auditMaxUserAgentLen)
	client.enqueue(&waystationv2.ServerFrame{Body: &waystationv2.ServerFrame_Hello{Hello: &waystationv2.HelloFrame{
		ProtocolVersion:    wireProtocolVersion,
		EventSchemaVersion: eventSchemaVersion,
		ServerTime:         time.Now().UTC().Format(time.RFC3339),
		Capabilities:       s.v2ServerCapabilities(),
		MaxFrameBytes:      int32(s.cfg.MaxFrameBytes),
		DeviceId:           device.ID,
	}}})
	s.hubV2.AddClient(client)
	if s.metrics != nil {
		s.metrics.WSClientConnections.Inc()
	}
	go client.writer(ctx)
	go s.watchClientAuth(ctx, client)
	defer func() {
		s.hubV2.RemoveClient(client)
		if s.metrics != nil {
			s.metrics.WSClientConnections.Dec()
		}
	}()
	s.requestLogger(ctx).Info("client websocket v2 online", "user_id", user.ID, "device_id", device.ID)

	for {
		data, err := readBinary(ctx, ws)
		if err != nil {
			return
		}
		var frame waystationv2.ClientFrame
		if err := proto.Unmarshal(data, &frame); err != nil {
			client.enqueue(v2ErrorFrame(frame.GetRequestId(), "invalid_frame", "could not decode client frame", false))
			continue
		}
		s.handleV2ClientFrame(frameContext(ctx, frame.GetRequestId()), client, &frame)
	}
}

// authenticateV2Viewer authenticates the v2 AuthFrame. A cookie session wins
// over a ticket. When the credential carries a device claim (access token or
// realtime ticket), that device is authoritative: a differing AuthFrame device
// id is ignored (browsers legitimately send their local viewer id), a missing
// claimed device is not provisioned, and revalidation checks the claimed
// device. Legacy credentials without a device claim retain AuthFrame device
// provisioning. Ticket expiry is checked when the ticket is consumed; the
// established ticket-authenticated socket is not bounded by the 60s handoff
// ticket lifetime.
func (s *Server) authenticateV2Viewer(ctx context.Context, r *http.Request, auth *waystationv2.AuthFrame) (User, Device, time.Time, error) {
	var cookieUser User
	var tokenExpiresAt time.Time
	credentialDeviceID := ""
	if u, err := s.userFromRequest(r); err == nil {
		cookieUser = u
		claims, parseErr := s.auth.Parse(accessTokenFromRequest(r))
		if parseErr != nil {
			// The token expired/rotated between userFromRequest and this parse;
			// do not downgrade to an unbound AuthFrame device.
			return User{}, Device{}, time.Time{}, ErrUnauthorized
		}
		if claims.ExpiresAt != nil {
			tokenExpiresAt = claims.ExpiresAt.Time
		}
		credentialDeviceID = strings.TrimSpace(claims.DeviceID)
	}
	var user User
	ticketDeviceID := ""
	if cookieUser.ID != "" {
		user = cookieUser
	} else if auth.GetTicket() != "" {
		if ticketUser, ticketDevice, ok := s.consumeRealtimeTicket(ctx, auth.GetTicket(), auth.GetHostId()); ok {
			user, ticketDeviceID = ticketUser, strings.TrimSpace(ticketDevice)
			credentialDeviceID = ticketDeviceID
		} else {
			claims, err := s.auth.Parse(auth.GetTicket())
			if err != nil {
				return User{}, Device{}, time.Time{}, ErrUnauthorized
			}
			if err := s.verifyAccessDevice(ctx, claims); err != nil {
				return User{}, Device{}, time.Time{}, err
			}
			user, err = s.store.GetUserByID(ctx, claims.UserID)
			if err != nil {
				return User{}, Device{}, time.Time{}, err
			}
			if claims.ExpiresAt != nil {
				tokenExpiresAt = claims.ExpiresAt.Time
			}
			credentialDeviceID = strings.TrimSpace(claims.DeviceID)
		}
	} else {
		return User{}, Device{}, time.Time{}, ErrUnauthorized
	}
	deviceID := strings.TrimSpace(auth.GetDeviceId())
	if credentialDeviceID != "" {
		// The credential binds the device. Ignore a differing client-reported
		// AuthFrame device id instead of rejecting normal web logins whose
		// localStorage viewer id differs from the server-minted device.
		deviceID = credentialDeviceID
	} else if deviceID == "" {
		deviceID = ticketDeviceID
	}
	if deviceID == "" {
		return User{}, Device{}, time.Time{}, ErrNotFound
	}
	device, err := s.store.GetDevice(ctx, user.ID, deviceID)
	if errors.Is(err, ErrNotFound) {
		if credentialDeviceID != "" {
			return User{}, Device{}, time.Time{}, ErrUnauthorized
		}
		// Only legacy credentials without a device claim may provision a new
		// viewer device; a claimed device row must already exist.
		device, err = s.store.UpsertViewerDevice(ctx, user.ID, deviceID, "Web viewer", "web")
	}
	if err != nil {
		return User{}, Device{}, time.Time{}, err
	}
	if device.RevokedAt != nil {
		return User{}, Device{}, time.Time{}, ErrUnauthorized
	}
	return user, device, tokenExpiresAt, nil
}

func accessTokenFromRequest(r *http.Request) string {
	if r == nil {
		return ""
	}
	if cookie, err := r.Cookie("ws_session"); err == nil && cookie.Value != "" {
		return cookie.Value
	}
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	}
	return ""
}

const wsAuthRevalidateInterval = 30 * time.Second

// nextAuthRevalidateDelay returns the smaller of the periodic interval and the
// time until the connection's access/ticket expiry, so an idle socket cannot
// keep receiving events past its credential lifetime.
func (s *Server) nextAuthRevalidateDelay(c *clientConnV2) time.Duration {
	delay := wsAuthRevalidateInterval
	if c == nil {
		return delay
	}
	c.authMu.Lock()
	if !c.tokenExpiresAt.IsZero() {
		until := time.Until(c.tokenExpiresAt)
		switch {
		case until <= 0:
			delay = 0
		case until < delay:
			delay = until
		}
	}
	c.authMu.Unlock()
	return delay
}

// watchClientAuth revalidates an idle authenticated socket periodically and at
// credential expiry.
func (s *Server) watchClientAuth(ctx context.Context, c *clientConnV2) {
	for {
		delay := s.nextAuthRevalidateDelay(c)
		if delay <= 0 {
			if err := s.revalidateClientAuth(ctx, c, true); err != nil {
				c.close(websocket.StatusPolicyViolation, "authentication expired")
			}
			return
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-c.done:
			timer.Stop()
			return
		case <-timer.C:
			if err := s.revalidateClientAuth(ctx, c, true); err != nil {
				c.close(websocket.StatusPolicyViolation, "authentication expired")
				return
			}
		}
	}
}

// revalidateClientAuth rechecks the connection's token expiry and device/user
// state. The read loop calls it on every non-command frame (throttled to
// wsAuthRevalidateInterval) and a ticker calls it while idle; commands force a
// fresh DB check. A revoked device or expired access token therefore stops an
// already-open socket instead of remaining valid for the socket's lifetime.
func (s *Server) revalidateClientAuth(ctx context.Context, c *clientConnV2, force bool) error {
	if c == nil {
		return nil
	}
	c.authMu.Lock()
	defer c.authMu.Unlock()
	now := time.Now()
	if !c.tokenExpiresAt.IsZero() && !now.Before(c.tokenExpiresAt) {
		return ErrUnauthorized
	}
	if !force && !c.lastAuthCheck.IsZero() && now.Sub(c.lastAuthCheck) < wsAuthRevalidateInterval {
		return nil
	}
	if s == nil || s.store == nil {
		return nil
	}
	if _, err := s.store.GetUserByID(ctx, c.userID); err != nil {
		if errors.Is(err, ErrNotFound) {
			return ErrUnauthorized
		}
		// A transient store outage is not proof the credential was revoked.
		// Keep the socket and retry on the next tick/command instead of
		// disconnecting every client as "authentication expired".
		s.requestLogger(ctx).Warn("revalidate websocket auth: transient user lookup error",
			"user_id", c.userID, "error", err)
		c.lastAuthCheck = now
		return nil
	}
	device, err := s.store.GetDevice(ctx, c.userID, c.deviceID)
	if errors.Is(err, ErrNotFound) {
		return ErrUnauthorized
	}
	if err != nil {
		s.requestLogger(ctx).Warn("revalidate websocket auth: transient device lookup error",
			"user_id", c.userID, "device_id", c.deviceID, "error", err)
		c.lastAuthCheck = now
		return nil
	}
	if device.RevokedAt != nil {
		return ErrUnauthorized
	}
	c.lastAuthCheck = now
	return nil
}

// acceptV2ProtocolVersion accepts a missing version (legacy client) and any
// major version 2 spelling; a v1 major version is rejected.
func acceptV2ProtocolVersion(version string) bool {
	version = strings.TrimSpace(strings.ToLower(version))
	if version == "" {
		return true
	}
	version = strings.TrimPrefix(version, "v")
	if index := strings.IndexByte(version, '.'); index >= 0 {
		version = version[:index]
	}
	return version == "2"
}

func (s *Server) handleV2ClientFrame(ctx context.Context, c *clientConnV2, frame *waystationv2.ClientFrame) {
	if _, isCommand := frame.GetBody().(*waystationv2.ClientFrame_Command); !isCommand {
		if err := s.revalidateClientAuth(ctx, c, false); err != nil {
			c.close(websocket.StatusPolicyViolation, "authentication expired")
			return
		}
	}
	switch body := frame.GetBody().(type) {
	case *waystationv2.ClientFrame_Subscribe:
		s.handleV2Subscribe(ctx, c, body.Subscribe)
	case *waystationv2.ClientFrame_Unsubscribe:
		sessionID := body.Unsubscribe.GetSessionId()
		if resolved, err := s.store.ResolveSessionID(ctx, c.userID, sessionID); err == nil {
			sessionID = resolved
		}
		s.hubV2.Unsubscribe(c, sessionID)
	case *waystationv2.ClientFrame_Ack:
		s.handleV2Ack(ctx, c, body.Ack)
	case *waystationv2.ClientFrame_Fetch:
		s.handleV2Fetch(ctx, c, body.Fetch)
	case *waystationv2.ClientFrame_Command:
		s.handleV2Command(ctx, c, body.Command, frame.GetRequestId())
	case *waystationv2.ClientFrame_Ping:
		c.enqueue(&waystationv2.ServerFrame{RequestId: frame.GetRequestId(), Body: &waystationv2.ServerFrame_Pong{Pong: &waystationv2.PongFrame{ServerTime: time.Now().UTC().Format(time.RFC3339)}}})
	case *waystationv2.ClientFrame_Auth:
		c.enqueue(v2ErrorFrame(frame.GetRequestId(), "invalid_frame", "connection is already authenticated", false))
	}
}

// handleV2Subscribe answers a subscribe with either a seq replay (cursor inside
// the retained window) or a complete-turn window snapshot. Live events cannot
// overtake the initial frames: the hub buffers them in the inactive
// subscription's bounded pending buffer until this function publishes the
// high-water mark and atomically activates it.
func (s *Server) handleV2Subscribe(ctx context.Context, c *clientConnV2, sub *waystationv2.SubscribeFrame) {
	sessionID := strings.TrimSpace(sub.GetSessionId())
	s.requestLogger(ctx).Debug("v2 subscribe", "session_id", sessionID, "after_seq", sub.GetAfterSeq())
	if sessionID == "" {
		c.enqueue(v2ErrorFrame("", "invalid_frame", "sessionId is required", false))
		return
	}
	session, err := s.store.GetSession(ctx, c.userID, sessionID)
	if err != nil {
		c.enqueue(v2ErrorFrame("", "session_not_found", "session does not exist", false))
		return
	}
	sessionID = session.ID
	subscription := s.hubV2.Subscribe(c, sessionID)
	committed := false
	priming := false
	var primingClaim *primingClaim
	repairReset := false
	defer func() {
		if !committed {
			subscription.abandon()
			if repairReset {
				// ResetSessionWindow cleared the damage flag and removed the
				// old rows; without a successful materialization request the
				// next subscribe/reconnect must still know to rebuild.
				s.markSessionWindowNeedsRepair(ctx, sessionID)
			}
			if priming {
				s.releasePriming(primingClaim)
			}
			s.hubV2.Unsubscribe(c, sessionID)
		}
	}()
	_ = s.store.MarkSessionOpened(ctx, c.deviceID, sessionID)
	coverage, err := s.store.SessionCoverageFor(ctx, sessionID)
	if err != nil {
		c.enqueue(v2ErrorFrame("", "internal", "could not load session coverage", true))
		return
	}
	hostOnline := s.hostOnline(session.HostID)
	canMaterialize := hostOnline && !s.watchdogOldStreamActive(sessionID)
	repaired := false
	coverageStale := false
	// Self-heal a live window damaged by a late full-snapshot replay: older
	// turns had been appended above the live window and retention then evicted
	// the real newest complete turns, so recent user messages disappeared. Hold
	// live ingest, clear the broken window, and let the normal materialization
	// path rebuild the newest complete turns plus the open turn.
	if canMaterialize {
		needsRepair, repairErr := s.store.SessionWindowNeedsRepair(ctx, sessionID)
		if repairErr != nil {
			s.requestLogger(ctx).Warn("inspect v2 window", "session", sessionID, "error", repairErr)
		} else if needsRepair || s.hasWatchdogRepairOwed(sessionID) {
			primingClaim = s.beginPriming(sessionID)
			priming = primingClaim != nil
			if resetErr := s.store.ResetSessionWindow(ctx, sessionID); resetErr != nil {
				s.releasePriming(primingClaim)
				primingClaim = nil
				priming = false
				s.requestLogger(ctx).Warn("reset damaged v2 window", "session", sessionID, "error", resetErr)
			} else {
				repairReset = true
				s.consumeWatchdogRepair(sessionID)
				if reloaded, reloadErr := s.store.SessionCoverageFor(ctx, sessionID); reloadErr != nil {
					// Do not continue with the pre-reset coverage: its head
					// would make afterSeq look replayable against rows that
					// ResetSessionWindow just deleted. Keep the priming claim
					// and force the pending materialization path.
					coverageStale = true
					s.markSessionWindowNeedsRepair(ctx, sessionID)
					s.requestLogger(ctx).Warn("reload v2 coverage after repair", "session", sessionID, "error", reloadErr)
				} else {
					coverage = reloaded
					repaired = true
				}
			}
		}
	}
	head := coverage.LatestSeq
	afterSeq := sub.GetAfterSeq()
	replayable := !repaired && !coverageStale && afterSeq > 0 && afterSeq <= head &&
		(coverage.EarliestSeq == 0 || afterSeq+1 >= coverage.EarliestSeq) &&
		head-afterSeq <= v2ReplayMaxEvents
	if replayable {
		if err := s.replayV2Events(ctx, c, sessionID, afterSeq, head); err != nil {
			return
		}
		// Replay does not carry non-timeline state; send it explicitly.
		// These frames go out before activation so live events buffered during
		// replay are flushed strictly after them.
		if runtime := s.v2RuntimeStatusFrame(ctx, sessionID); runtime != nil {
			if !c.enqueueWait(ctx, &waystationv2.ServerFrame{Body: &waystationv2.ServerFrame_Runtime{Runtime: runtime}}) {
				return
			}
		}
		if queue := s.queueSnapshotFor(ctx, c.userID, sessionID); queue != nil {
			if !c.enqueueWait(ctx, &waystationv2.ServerFrame{Body: &waystationv2.ServerFrame_Queue{Queue: &waystationv2.QueueSnapshotFrame{Queue: queue, Cause: "subscribe"}}}) {
				return
			}
		}
		if !subscription.finish(head) {
			return
		}
		committed = true
		// A connector restart clears its materialized set; nudge it so live
		// publishing resumes for this already-complete log.
		s.requestV2TailReconcile(ctx, sessionID, session.HostID)
		return
	}

	empty := coverage.LatestSeq == 0 || coverage.HotFromSeq > coverage.LatestSeq
	pending := false
	if empty && canMaterialize {
		// Block live ingest until the tail materialization lands, otherwise a
		// live batch would be sequenced before the older tail it follows.
		if !priming {
			primingClaim = s.beginPriming(sessionID)
			priming = primingClaim != nil
		}
		pending = true
	}

	window, err := s.store.WindowForClient(ctx, c.userID, sessionID, sessionWindowDefaultTurns, sessionWindowDefaultEvents)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			c.enqueue(v2ErrorFrame("", "session_not_found", "session does not exist", false))
		} else {
			c.enqueue(v2ErrorFrame("", "internal", "could not load session window", true))
		}
		return
	}
	windowCoverage := window.Coverage
	emptyWindow := windowCoverage.LatestSeq == 0 || windowCoverage.HotFromSeq > windowCoverage.LatestSeq
	if emptyWindow && canMaterialize && !pending {
		if !priming {
			primingClaim = s.beginPriming(sessionID)
			priming = primingClaim != nil
		}
		pending = true
	}
	emptySnapshot := empty || emptyWindow
	events := window.Events
	from, to := window.FromSeq, window.ToSeq
	if emptySnapshot {
		// Empty-window convention: from_seq=0/to_seq=0 so the client accepts the
		// snapshot; the pushed materialization snapshot replaces it wholesale.
		from, to, events = 0, 0, nil
	} else if kept := fitSnapshotToBudget(events, s.v2FrameByteBudget()); len(kept) != len(events) {
		events = kept
		from = kept[0].GetSeq()
	}
	s.hydrateConversationEvents(ctx, c.userID, events)
	// Without a window floor there is no cursor to page from, so a session whose
	// log was seeded/inserted without materialization never advertises older
	// history. Normal sessions get the floor from the materialization ingest.
	historyAvailable := !windowCoverage.HistoryKnownToStart && hostOnline && windowCoverage.HistoryFloorTurnID != ""
	hasOlder := historyAvailable || (!emptySnapshot && window.HasOlder)
	snapshot := &waystationv2.SnapshotFrame{
		SessionId: sessionID,
		FromSeq:   from,
		ToSeq:     to,
		Events:    events,
		HasOlder:  hasOlder,
		Coverage: &waystationv2.Coverage{
			EarliestSeq:         windowCoverage.EarliestSeq,
			LatestSeq:           windowCoverage.LatestSeq,
			BackfillComplete:    windowCoverage.BackfillComplete,
			HotFromSeq:          windowCoverage.HotFromSeq,
			HistoryKnownToStart: windowCoverage.HistoryKnownToStart,
			HistoryFloorTurnId:  windowCoverage.HistoryFloorTurnID,
		},
		Runtime:          s.v2RuntimeStatusFrame(ctx, sessionID),
		Queue:            s.queueSnapshotFor(ctx, c.userID, sessionID),
		HistoryCursor:    historyCursorFor(events),
		HistoryAvailable: historyAvailable,
		HostOnline:       hostOnline,
		Pending:          pending,
	}
	s.requestLogger(ctx).Debug("v2 snapshot", "session_id", sessionID, "from_seq", from, "to_seq", to,
		"events", len(events), "has_older", hasOlder, "pending", pending, "host_online", hostOnline)
	if !c.enqueueWait(ctx, &waystationv2.ServerFrame{Body: &waystationv2.ServerFrame_Snapshot{Snapshot: snapshot}}) {
		return
	}
	watermark := head
	if !emptySnapshot {
		if to > watermark {
			watermark = to
		}
		if windowCoverage.LatestSeq > watermark {
			watermark = windowCoverage.LatestSeq
		}
	}
	if !subscription.finish(watermark) {
		return
	}
	committed = true
	if pending {
		if !s.requestTailMaterialization(ctx, session, s.cfg.EventRetainTurns) {
			if repairReset {
				s.markSessionWindowNeedsRepair(ctx, sessionID)
			}
			// Release only this subscriber's claim; another subscriber's
			// materialization may still own the gate. Only a last, unrequested
			// claim publishes a refreshed non-pending snapshot.
			s.resolveFailedPriming(ctx, sessionID, primingClaim)
			primingClaim = nil
			priming = false
		}
		return
	}
	if priming {
		s.releasePriming(primingClaim)
		primingClaim = nil
		priming = false
	}
	// Resume live materialization for an already-open conversation even when the
	// window is complete (a connector restart clears its materialized set).
	s.requestV2TailReconcile(ctx, sessionID, session.HostID)
}

// v2FrameByteBudget returns the payload budget for one outbound frame, leaving
// room for the protobuf envelope inside the configured max frame size.
func (s *Server) v2FrameByteBudget() int {
	budget := s.cfg.MaxFrameBytes
	if budget <= 0 {
		budget = sessionWindowMaxBytes
	}
	if budget <= 1024 {
		return budget
	}
	return budget - 1024
}

// chunkSessionEventFrames splits accepted events into EventsFrames bounded by
// both the event-count chunk and the protocol byte budget (overhead included),
// mirroring the trim helpers' per-event size estimate. A single event larger
// than the budget is still sent alone: the store rejects events above
// maxEventBytes, and splitting one event is not representable on the wire.
func chunkSessionEventFrames(sessionID string, events []*waystationv2.ConversationEvent, budget int) []*waystationv2.ServerFrame {
	if len(events) == 0 {
		return nil
	}
	if budget <= 0 {
		budget = sessionWindowMaxBytes
	}
	frames := make([]*waystationv2.ServerFrame, 0, (len(events)+sessionEventChunk-1)/sessionEventChunk)
	for start := 0; start < len(events); {
		end := start
		total := 0
		for end < len(events) && end-start < sessionEventChunk {
			size := proto.Size(events[end]) + 64
			if end > start && total+size > budget {
				break
			}
			total += size
			end++
		}
		frames = append(frames, &waystationv2.ServerFrame{Body: &waystationv2.ServerFrame_Events{Events: &waystationv2.EventsFrame{
			SessionId: sessionID, Events: events[start:end],
		}}})
		start = end
	}
	return frames
}

// trimEventsPrefixToBudget keeps the oldest events that fit in budget (at least
// one) so a replay can send the page and continue from the returned cursor.
func trimEventsPrefixToBudget(events []*waystationv2.ConversationEvent, budget int) ([]*waystationv2.ConversationEvent, bool) {
	if len(events) == 0 {
		return events, false
	}
	total := 0
	for index, event := range events {
		size := proto.Size(event) + 64
		if index > 0 && total+size > budget {
			return events[:index], true
		}
		total += size
	}
	return events, false
}

// alignTrimmedWindowToTurnStart moves a budget-trimmed window forward to the
// next turn/start so it never begins in the middle of a turn. When the trimmed
// suffix contains no turn/start (a single oversized turn) the slice is returned
// unchanged; the transport budget then still keeps at least one event.
func alignTrimmedWindowToTurnStart(events []*waystationv2.ConversationEvent) []*waystationv2.ConversationEvent {
	for index, event := range events {
		if event.GetType() == eventTurnStart {
			return events[index:]
		}
	}
	return events
}

// fitSnapshotToBudget trims a snapshot suffix to the frame budget only when
// the trimmed slice can start at a later turn/start. If the cut lands inside
// the newest turn and no later turn boundary exists, keeping the trimmed tail
// would render an answer without its user prompt; keep the whole bounded turn
// window instead (the transport/frame layer allows one oversized turn).
func fitSnapshotToBudget(events []*waystationv2.ConversationEvent, budget int) []*waystationv2.ConversationEvent {
	kept, trimmed := trimEventsSuffixToBudget(events, budget)
	if !trimmed {
		return events
	}
	aligned := alignTrimmedWindowToTurnStart(kept)
	if len(aligned) == 0 || aligned[0].GetType() != eventTurnStart {
		return events
	}
	return aligned
}

// trimEventsSuffixToBudget keeps the newest events that fit in budget (at least
// one) so a fetch page stays contiguous and can be paged further with
// before_seq = kept[0].seq.
func trimEventsSuffixToBudget(events []*waystationv2.ConversationEvent, budget int) ([]*waystationv2.ConversationEvent, bool) {
	if len(events) == 0 {
		return events, false
	}
	total := 0
	cut := len(events)
	for index := len(events) - 1; index >= 0; index-- {
		size := proto.Size(events[index]) + 64
		if index < len(events)-1 && total+size > budget {
			cut = index + 1
			break
		}
		total += size
	}
	if cut >= len(events) {
		return events, false
	}
	return events[cut:], true
}

// replayV2Events streams events (cursor, head] as bounded EventsFrames using
// the backpressured enqueue so a large reconnect does not close the socket.
func (s *Server) replayV2Events(ctx context.Context, c *clientConnV2, sessionID string, cursor, head int64) error {
	replayCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for cursor < head {
		page, err := s.store.SessionEventsAfter(ctx, sessionID, cursor, head, sessionEventChunk)
		if err != nil {
			c.enqueue(v2ErrorFrame("", "internal", "could not load replay window", true))
			return err
		}
		if len(page) == 0 {
			// A hole in the retained log cannot be replayed contiguously; the
			// client must resync to a snapshot instead of receiving a gap.
			c.enqueue(&waystationv2.ServerFrame{Body: &waystationv2.ServerFrame_Resync{Resync: &waystationv2.ResyncFrame{
				SessionId: sessionID, Reason: "log_hole", RequiredFromSeq: head,
			}}})
			return errors.New("event log hole during replay")
		}
		page, _ = trimEventsPrefixToBudget(page, s.v2FrameByteBudget())
		s.hydrateConversationEvents(ctx, c.userID, page)
		frame := &waystationv2.ServerFrame{Body: &waystationv2.ServerFrame_Events{Events: &waystationv2.EventsFrame{SessionId: sessionID, Events: page}}}
		if !c.enqueueWait(replayCtx, frame) {
			return replayCtx.Err()
		}
		cursor = page[len(page)-1].GetSeq()
	}
	return nil
}

// handleV2Ack persists the device-scoped read/delivery cursor. It never moves
// another device's cursor, matching the v1 view_sync semantics.
func (s *Server) handleV2Ack(ctx context.Context, c *clientConnV2, ack *waystationv2.ClientAckFrame) {
	sessionID := strings.TrimSpace(ack.GetSessionId())
	if sessionID == "" || ack.GetSeq() < 0 {
		c.enqueue(v2ErrorFrame("", "invalid_frame", "sessionId and seq are required", false))
		return
	}
	if _, err := s.store.GetSession(ctx, c.userID, sessionID); err != nil {
		c.enqueue(v2ErrorFrame("", "session_not_found", "session does not exist", false))
		return
	}
	if resolved, err := s.store.ResolveSessionID(ctx, c.userID, sessionID); err == nil {
		sessionID = resolved
	}
	if err := s.store.UpdateViewSync(ctx, c.deviceID, sessionID, ack.GetSeq(), "", ""); err != nil {
		s.requestLogger(ctx).Warn("ack view sync v2", "session_id", sessionID, "error", err)
	}
}

// handleV2Fetch returns the newest page before a seq. The page is served from
// the retained window first and then from the Host: the relayed part is
// numbered backwards from the anchor so the client still sees one contiguous
// log.
func (s *Server) handleV2Fetch(ctx context.Context, c *clientConnV2, fetch *waystationv2.FetchFrame) {
	sessionID := strings.TrimSpace(fetch.GetSessionId())
	if sessionID == "" {
		c.enqueue(v2ErrorFrame("", "invalid_frame", "sessionId is required", false))
		return
	}
	session, err := s.store.GetSession(ctx, c.userID, sessionID)
	if err != nil {
		c.enqueue(v2ErrorFrame("", "session_not_found", "session does not exist", false))
		return
	}
	sessionID = session.ID
	coverage, err := s.store.SessionCoverageFor(ctx, sessionID)
	if err != nil {
		c.enqueue(v2ErrorFrame("", "internal", "could not load session coverage", true))
		return
	}
	limit := int(fetch.GetLimit())
	if limit <= 0 {
		limit = sessionFetchDefaultLimit
	}
	cursor := strings.TrimSpace(fetch.GetCursor())
	beforeSeq := fetch.GetBeforeSeq()
	if beforeSeq <= 0 {
		beforeSeq = coverage.LatestSeq + 1
	}
	hotFrom := coverage.HotFromSeq
	if hotFrom == 0 {
		hotFrom = coverage.EarliestSeq
	}
	historyAvailable := !coverage.HistoryKnownToStart && s.hostOnline(session.HostID) && coverage.HistoryFloorTurnID != ""
	s.requestLogger(ctx).Debug("v2 fetch", "session", sessionID, "before_seq", beforeSeq,
		"cursor", cursor, "hot_from", coverage.HotFromSeq, "earliest", coverage.EarliestSeq,
		"floor_turn", coverage.HistoryFloorTurnID, "known_start", coverage.HistoryKnownToStart,
		"host_online", s.hostOnline(session.HostID))

	var hot []*waystationv2.ConversationEvent
	if beforeSeq > hotFrom {
		page, hasMoreHot, fetchErr := s.store.SessionEventsBeforeAligned(ctx, sessionID, beforeSeq, limit)
		if fetchErr != nil {
			c.enqueue(v2ErrorFrame("", "internal", "could not load older events", true))
			return
		}
		hot = page
		reachedFloor := len(hot) == 0 || hot[0].GetSeq() <= hotFrom
		if len(hot) > 0 && (hasMoreHot || !reachedFloor) {
			s.hydrateConversationEvents(ctx, c.userID, hot)
			hasMore := hasMoreHot
			next := ""
			if hasMore {
				next = historyCursorFor(hot)
			}
			fetchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			s.sendFetchParts(fetchCtx, c, sessionID, hot, hasMore, next)
			return
		}
	}

	anchor := beforeSeq
	if beforeSeq > hotFrom {
		anchor = hotFrom
	}
	cursorTurn := parseHistoryCursor(cursor)
	if cursorTurn == "" {
		// Older clients do not send the cursor. Anchor at the oldest event this
		// response already carries, not at before_seq: when the retained window
		// still holds the turn containing before_seq, anchoring there relays a
		// turn the same response serves from PostgreSQL. The relay would arrive
		// under a second seq range with the same event ids, and the client's fold
		// (which drops repeated ids) then mixes the two copies, losing answer
		// messages and collapsing the turn.
		cursorTurn, _ = s.store.SessionTurnIDForSeq(ctx, sessionID, historyAnchorSeq(beforeSeq, hot))
	}
	if cursorTurn == "" {
		cursorTurn = coverage.HistoryFloorTurnID
	}
	if cursorTurn == "" {
		s.requestLogger(ctx).Warn("v2 fetch: no history anchor", "session", sessionID, "cursor", cursor)
		// No host anchor: the retained window is all this session has.
		s.hydrateConversationEvents(ctx, c.userID, hot)
		fetchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		s.sendFetchParts(fetchCtx, c, sessionID, hot, false, "")
		return
	}
	if !containsString(s.hostCapabilities(session.HostID), "history.relay.v1") {
		s.requestLogger(ctx).Warn("v2 fetch: connector lacks history.relay.v1", "session", sessionID)
		c.enqueue(v2ErrorFrame("", "history_unavailable", "this connector cannot replay older history", false))
		return
	}
	started := time.Now()
	s.requestLogger(ctx).Debug("v2 fetch: requesting history page", "session", sessionID, "before_turn", cursorTurn, "turns", s.cfg.EventRetainTurns)
	page, err := s.requestHistoryPage(ctx, session, cursorTurn, s.cfg.EventRetainTurns, 1<<20)
	s.requestLogger(ctx).Debug("v2 fetch: history page result", "session", sessionID, "events", len(page.events), "has_more", page.hasMore, "elapsed_ms", time.Since(started).Milliseconds(), "error", err)
	if err != nil {
		switch {
		case errors.Is(err, errHostOffline):
			s.recordHistoryPage("host_offline", 0)
			c.enqueue(v2ErrorFrame("", "host_offline", "the host is offline; older history needs the host", true))
		case errors.Is(err, errHostTimeout):
			s.recordHistoryPage("host_timeout", 0)
			c.enqueue(v2ErrorFrame("", "host_timeout", "the host did not answer; try again", true))
		case errors.Is(err, errHistoryBusy):
			s.recordHistoryPage("host_busy", 0)
			c.enqueue(v2ErrorFrame("", "host_busy", "the host is busy; try again", true))
		case errors.Is(err, errHistoryUnavailable):
			if len(hot) > 0 {
				// The retained page already reaches the log floor and the Host
				// has no older native history (for example an ACP session that
				// precedes the file projection). Do not throw away the fully
				// available older turn just because the deeper relay missed.
				s.recordHistoryPage("history_unavailable_retained", len(hot))
				s.requestLogger(ctx).Debug("v2 fetch: serving retained page after history unavailable",
					"session", sessionID, "events", len(hot))
				s.hydrateConversationEvents(ctx, c.userID, hot)
				fetchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
				defer cancel()
				s.sendFetchParts(fetchCtx, c, sessionID, hot, false, "")
				return
			}
			s.recordHistoryPage("history_unavailable", 0)
			c.enqueue(v2ErrorFrame("", "history_unavailable", "the host no longer has that history", false))
		default:
			s.recordHistoryPage("error", 0)
			c.enqueue(v2ErrorFrame("", "internal", "could not load older history", true))
		}
		return
	}
	s.recordHistoryPage("ok", len(page.events))
	if len(page.events) == 0 {
		s.hydrateConversationEvents(ctx, c.userID, hot)
		fetchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		s.sendFetchParts(fetchCtx, c, sessionID, hot, false, "")
		return
	}
	if int64(len(page.events)) >= anchor {
		c.enqueue(v2ErrorFrame("", "history_unavailable", "older history exceeds the local seq space", false))
		return
	}
	start := anchor - int64(len(page.events))
	for index, event := range page.events {
		event.Seq = start + int64(index)
	}
	combined := make([]*waystationv2.ConversationEvent, 0, len(page.events)+len(hot))
	combined = append(combined, page.events...)
	combined = append(combined, hot...)
	s.hydrateConversationEvents(ctx, c.userID, combined)
	next := ""
	if page.hasMore {
		next = historyCursorFor(page.events)
	}
	fetchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if !s.sendFetchParts(fetchCtx, c, sessionID, combined, page.hasMore, next) {
		return
	}
	// An empty page that still has older native history means the host has not
	// materialized it; nothing else to do — the client shows the explicit
	// has_more terminator.
	_ = historyAvailable
}

// handleV2Command drives the shared, v2-typed command state machine directly:
// persistence, idempotency, attachment validation, dispatch and queue
// integration are one implementation for both browser protocols.
func (s *Server) handleV2Command(ctx context.Context, c *clientConnV2, cmd *waystationv2.CommandFrame, requestID string) {
	s.handleClientCommand(ctx, c, cmd, requestID)
}

func v2ErrorFrame(requestID, code, message string, retryable bool) *waystationv2.ServerFrame {
	return &waystationv2.ServerFrame{RequestId: requestID, Body: &waystationv2.ServerFrame_Error{Error: &waystationv2.ErrorFrame{
		Code: code, Message: message, Retryable: retryable, RequestId: requestID,
	}}}
}

// v2RuntimeStatusFrame returns the authoritative runtime for a session: the
// persisted row (which survives restarts and connector disconnects) with a TTL,
// falling back to the in-memory map for a v1 connector that never wrote the new
// table.
func (s *Server) v2RuntimeStatusFrame(ctx context.Context, sessionID string) *waystationv2.RuntimeStatusFrame {
	runtime, err := s.store.SessionRuntimeState(ctx, sessionID)
	if err == nil && runtime != nil {
		return runtime
	}
	if err != nil {
		s.requestLogger(ctx).Warn("load session runtime", "session_id", sessionID, "error", err)
	}
	frame := s.runtimeStatus(sessionID)
	if frame == nil {
		return nil
	}
	if runtimeStateIsBusy(frame.GetState()) && frame.GetUpdatedAtUnixMs() > 0 &&
		time.Since(time.UnixMilli(frame.GetUpdatedAtUnixMs())) > runtimeStateTTL {
		frame.State = stateUnknown
		frame.Reason = "runtime_expired"
		frame.Source = "server"
	}
	return frame
}

// runtimeStateIsBusy reports whether a runtime state claims an active turn.
func runtimeStateIsBusy(state string) bool {
	return eventExpiredRuntimeState(strings.ToLower(strings.TrimSpace(state)))
}

// requestV2Backfill asks the host's v2 connector for older events. It is a
// best-effort request: when the host is offline the client keeps the explicit
// has_older/backfill_complete flags instead of a silent empty window.
func (s *Server) requestV2Backfill(ctx context.Context, session Session, targetTurns int, full bool) bool {
	connector := s.hubV2.Connector(session.HostID)
	if connector == nil {
		return false
	}
	coverage, err := s.store.SessionCoverageFor(ctx, session.ID)
	if err != nil {
		s.requestLogger(ctx).Warn("load coverage for backfill", "session_id", session.ID, "error", err)
		return false
	}
	if coverage.BackfillPending && !full && !coverage.BackfillRequestedAt.IsZero() &&
		time.Since(coverage.BackfillRequestedAt) < v2BackfillRequestCooldown {
		return true
	}
	if full {
		// A full backfill replays from the native start; a turn cap would leave the
		// log partial forever.
		targetTurns = 0
	} else if targetTurns <= 0 {
		targetTurns = sessionWindowDefaultTurns
	}
	if err := s.store.MarkBackfillRequested(ctx, session.ID); err != nil {
		s.requestLogger(ctx).Warn("mark backfill requested", "session_id", session.ID, "error", err)
		return false
	}
	connector.markBackfillPending(session.ID)
	connector.enqueue(&waystationv2.ServerToConnectorFrame{RequestId: uuid.Must(uuid.NewV7()).String(),
		Body: &waystationv2.ServerToConnectorFrame_Backfill{Backfill: &waystationv2.BackfillRequest{
			SessionId: session.ID, BeforeSourceOrdinal: coverage.NativeFirstOrder,
			TargetTurns: uint32(targetTurns), Full: full,
		}}})
	return true
}

// resumeSubscribedSessions re-materializes open conversations after a connector
// (re)connect. Without it, a connector restart silently freezes live updates for
// every already-open session whose server log is already complete.
func (s *Server) resumeSubscribedSessions(ctx context.Context, hostID string) {
	for _, sessionID := range s.hubV2.SubscribedSessionIDs() {
		owner, sessionHost, err := s.store.SessionOwner(ctx, sessionID)
		if err != nil || sessionHost != hostID {
			continue
		}
		if s.watchdogOldStreamActive(sessionID) {
			// Wait for the watchdog-recovery old stream to end before starting a
			// fresh materialization on this session.
			continue
		}
		// The damaged-window sweep has its own reset+materialization path.
		if needs, err := s.store.SessionWindowNeedsRepair(ctx, sessionID); err == nil && needs {
			continue
		}
		if session, err := s.store.GetSession(ctx, owner, sessionID); err == nil {
			if coverage, coverageErr := s.store.SessionCoverageFor(ctx, sessionID); coverageErr == nil &&
				(coverage.LatestSeq == 0 || coverage.HotFromSeq > coverage.LatestSeq) {
				// A connector restart can lose an in-flight materialization for
				// an already-open empty window. Re-arm the gate and request the
				// materialization again so the subscriber does not sit pending.
				var claim *primingClaim
				if !s.isPriming(sessionID) {
					claim = s.beginPriming(sessionID)
				}
				if s.requestTailMaterialization(ctx, session, s.cfg.EventRetainTurns) {
					s.requestLogger(ctx).Info("resumed materialization for open session", "session_id", sessionID, "host", hostID)
				} else {
					if claim != nil {
						s.resolveFailedPriming(ctx, sessionID, claim)
					}
					// A failed enqueue means the connector cannot answer the
					// materialization (or the old request was lost with the
					// reconnect). Make sure an already-pending subscriber gets
					// a non-pending snapshot instead of waiting forever.
					if s.isPriming(sessionID) {
						s.notifyV2BackfillWindow(ctx, sessionID)
						_ = s.endPriming(sessionID)
					}
				}
				continue
			}
		}
		if s.requestV2TailReconcile(ctx, sessionID, hostID) {
			s.requestLogger(ctx).Info("resumed materialization for open session", "session_id", sessionID, "host", hostID)
		}
	}
}

// requestV2TailReconcile nudges the connector to rescan the native tail after a
// terminal send/create command, mirroring v1's "scan after terminal command".
// It cannot carry new events by itself; the connector re-publishes drafts and
// the server de-duplicates by event_id.
func (s *Server) requestV2TailReconcile(ctx context.Context, sessionID, hostID string) bool {
	connector := s.hubV2.Connector(hostID)
	if connector == nil || sessionID == "" {
		return false
	}
	if s.watchdogOldStreamActive(sessionID) {
		return false
	}
	return connector.enqueue(&waystationv2.ServerToConnectorFrame{RequestId: uuid.Must(uuid.NewV7()).String(),
		Body: &waystationv2.ServerToConnectorFrame_Backfill{Backfill: &waystationv2.BackfillRequest{
			SessionId: sessionID, TargetTurns: sessionWindowDefaultTurns,
		}}})
}

// notifyV2BackfillWindow re-sends the window snapshot to a session's v2
// subscribers after a tail materialization, so a client that opened an empty
// window receives the complete turns instead of the live tail alone.
func (s *Server) notifyV2BackfillWindow(ctx context.Context, sessionID string) {
	owner, hostID, err := s.store.SessionOwner(ctx, sessionID)
	if err != nil {
		return
	}
	// Serialize the window read and its broadcast with session-log writes so a
	// refreshed snapshot cannot be overtaken by (or hide) a concurrent ingest.
	unlock := s.store.LockSessionWrite(sessionID)
	defer unlock()
	window, err := s.store.WindowForClient(ctx, owner, sessionID, sessionWindowDefaultTurns, sessionWindowDefaultEvents)
	if err != nil {
		s.requestLogger(ctx).Warn("recompute backfill window", "session_id", sessionID, "error", err)
		return
	}
	empty := window.Coverage.LatestSeq == 0 || window.Coverage.HotFromSeq > window.Coverage.LatestSeq
	from, to := window.FromSeq, window.ToSeq
	events := window.Events
	if empty {
		from, to, events = 0, 0, nil
	}
	s.hydrateConversationEvents(ctx, owner, events)
	hostOnline := s.hostOnline(hostID)
	historyAvailable := !window.Coverage.HistoryKnownToStart && hostOnline && window.Coverage.HistoryFloorTurnID != ""
	hasOlder := historyAvailable || (!empty && window.HasOlder)
	s.hubV2.BroadcastSessionFrame(sessionID, &waystationv2.ServerFrame{Body: &waystationv2.ServerFrame_Snapshot{Snapshot: &waystationv2.SnapshotFrame{
		SessionId: sessionID, FromSeq: from, ToSeq: to, Events: events,
		HasOlder: hasOlder,
		Coverage: &waystationv2.Coverage{
			EarliestSeq:         window.Coverage.EarliestSeq,
			LatestSeq:           window.Coverage.LatestSeq,
			BackfillComplete:    window.Coverage.BackfillComplete,
			HotFromSeq:          window.Coverage.HotFromSeq,
			HistoryKnownToStart: window.Coverage.HistoryKnownToStart,
			HistoryFloorTurnId:  window.Coverage.HistoryFloorTurnID,
		},
		Runtime:          s.v2RuntimeStatusFrame(ctx, sessionID),
		Queue:            s.queueSnapshotFor(ctx, owner, sessionID),
		HistoryCursor:    historyCursorFor(events),
		HistoryAvailable: historyAvailable,
		HostOnline:       hostOnline,
	}}})
}

// broadcastV2RuntimeFrame persists one canonical runtime frame and fans it out
// to the session's v2 subscribers. The runtime table is the authoritative copy;
// the in-memory map is its hot cache.
func (s *Server) broadcastV2RuntimeFrame(ctx context.Context, frame *waystationv2.RuntimeStatusFrame) error {
	if frame == nil || strings.TrimSpace(frame.GetSessionId()) == "" {
		return errors.New("runtime frame session_id is required")
	}
	// Serialize with snapshot window reads/broadcasts and event ingest so a
	// snapshot cannot overwrite a newer runtime frame with an older copy.
	unlock := s.store.LockSessionWrite(frame.GetSessionId())
	defer unlock()
	if err := s.store.UpsertSessionRuntime(ctx, frame); err != nil {
		return err
	}
	s.setRuntimeStatus(frame)
	s.hubV2.BroadcastSessionFrame(frame.GetSessionId(), &waystationv2.ServerFrame{Body: &waystationv2.ServerFrame_Runtime{Runtime: frame}})
	return nil
}
