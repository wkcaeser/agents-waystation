package internal

import (
	"context"
	"sync"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// WTP v2 connection state. The v1 hub in hub.go stays untouched so both wire
// versions can be served side by side; this file owns the v2 browser
// subscribers and the single v2 connector per host.

// clientConnV2 is one browser connection speaking waystation.v2. Frames are
// serialized by one writer goroutine; enqueue is non-blocking and closes a slow
// consumer, which forces the client to reconnect and resync instead of silently
// accumulating a gap.
type clientConnV2 struct {
	ws       *websocket.Conn
	userID   string
	deviceID string
	reqID    string
	// remoteIP/userAgent capture the upgrade request for best-effort audit
	// attribution; both may be empty in tests or synthetic connections.
	remoteIP  string
	userAgent string
	// authMu guards the connection-level auth revalidation state. The read loop,
	// the periodic revalidation ticker and command handling can all touch it.
	authMu         sync.Mutex
	tokenExpiresAt time.Time
	lastAuthCheck  time.Time
	send           chan []byte
	done           chan struct{}
	closeOne       sync.Once
	// rateLimitStrikes is only touched by the read loop.
	rateLimitStrikes int

	mu   sync.Mutex
	subs map[string]*v2Subscription
}

func newClientConnV2(ws *websocket.Conn, userID, deviceID string) *clientConnV2 {
	return &clientConnV2{
		ws: ws, userID: userID, deviceID: deviceID,
		send: make(chan []byte, 64), done: make(chan struct{}),
		subs: map[string]*v2Subscription{},
	}
}

// enqueueCommandResult / enqueueError are the command state machine's output
// helpers: a v2 browser consumes canonical v2 frames directly.
func (c *clientConnV2) enqueueCommandResult(result *waystationv2.CommandResultFrame) {
	if result == nil {
		return
	}
	c.enqueue(&waystationv2.ServerFrame{Body: &waystationv2.ServerFrame_CommandResult{CommandResult: result}})
}

func (c *clientConnV2) enqueueError(requestID, code, message string, retryable bool) {
	c.enqueue(v2ErrorFrame(requestID, code, message, retryable))
}

func (c *clientConnV2) resetCommandRateLimitStrikes() { c.rateLimitStrikes = 0 }

func (c *clientConnV2) commandRateLimitStrike() bool {
	c.rateLimitStrikes++
	if c.rateLimitStrikes < wsCommandRateLimitCloseAfter {
		return false
	}
	c.close(websocket.StatusPolicyViolation, "command rate limit exceeded")
	return true
}

func (c *clientConnV2) enqueue(frame *waystationv2.ServerFrame) {
	if c == nil || frame == nil {
		return
	}
	select {
	case <-c.done:
		return
	default:
	}
	data, err := proto.Marshal(frame)
	if err != nil {
		return
	}
	select {
	case c.send <- data:
	case <-c.done:
	default:
		c.close(websocket.StatusPolicyViolation, "slow consumer")
	}
}

// enqueueWait is the backpressured variant for multi-frame replay/fetch.
func (c *clientConnV2) enqueueWait(ctx context.Context, frame *waystationv2.ServerFrame) bool {
	if c == nil || frame == nil {
		return false
	}
	select {
	case <-c.done:
		return false
	default:
	}
	data, err := proto.Marshal(frame)
	if err != nil {
		return false
	}
	select {
	case c.send <- data:
		return true
	case <-c.done:
		return false
	case <-ctx.Done():
		return false
	}
}

func (c *clientConnV2) writer(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.done:
			return
		case data := <-c.send:
			writeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := c.ws.Write(writeCtx, websocket.MessageBinary, data)
			cancel()
			if err != nil {
				c.close(websocket.StatusGoingAway, "write failed")
				return
			}
		}
	}
}

func (c *clientConnV2) close(code websocket.StatusCode, reason string) {
	if c == nil {
		return
	}
	c.closeOne.Do(func() {
		close(c.done)
		if c.ws != nil {
			// coder/websocket Close performs a close handshake and can block for
			// seconds on a peer that stopped reading. Callers may hold sub.mu or
			// the per-session write lock, so never block them on network I/O.
			go func(ws *websocket.Conn) { _ = ws.Close(code, reason) }(c.ws)
		}
	})
}

// connectorConnV2 is one connector speaking waystation.v2. One host has at most
// one such connection; a new hello supersedes the old socket like v1 does.
type connectorConnV2 struct {
	ws           *websocket.Conn
	hostID       string
	userID       string
	deviceID     string
	requestID    string
	capabilities []string
	hostEpoch    string
	capsMu       sync.RWMutex
	scanReady    chan struct{}
	scanReadyOne sync.Once
	send         chan []byte
	done         chan struct{}
	closeOne     sync.Once

	pendingMu sync.Mutex
	// pendingBackfill remembers sessions the server asked an older page for, so
	// the next event batch can trigger a window refresh for subscribers.
	pendingBackfill map[string]bool

	harnessMu sync.RWMutex
	// harnessIDs maps the connector's harness key (kind:root) to the server
	// harness id, so session summaries can be attributed without guessing.
	harnessIDs map[string]string
}

func newConnectorConnV2(ws *websocket.Conn, hostID, userID, deviceID string) *connectorConnV2 {
	return &connectorConnV2{
		ws: ws, hostID: hostID, userID: userID, deviceID: deviceID,
		send: make(chan []byte, 64), done: make(chan struct{}),
		scanReady:       make(chan struct{}),
		pendingBackfill: map[string]bool{}, harnessIDs: map[string]string{},
	}
}

// enqueue hands one frame to the connector writer without blocking. It reports
// whether the frame was accepted into the writer queue; callers that change
// durable command state must not claim "dispatched" when this returns false.
func (c *connectorConnV2) enqueue(frame *waystationv2.ServerToConnectorFrame) bool {
	if c == nil || frame == nil {
		return false
	}
	select {
	case <-c.done:
		return false
	default:
	}
	data, err := proto.Marshal(frame)
	if err != nil {
		return false
	}
	select {
	case c.send <- data:
		return true
	case <-c.done:
		return false
	default:
		c.close(websocket.StatusPolicyViolation, "slow connector")
		return false
	}
}

func (c *connectorConnV2) writer(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.done:
			return
		case data := <-c.send:
			writeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := c.ws.Write(writeCtx, websocket.MessageBinary, data)
			cancel()
			if err != nil {
				c.close(websocket.StatusGoingAway, "write failed")
				return
			}
		}
	}
}

func (c *connectorConnV2) close(code websocket.StatusCode, reason string) {
	if c == nil {
		return
	}
	c.closeOne.Do(func() {
		close(c.done)
		if c.ws != nil {
			go func(ws *websocket.Conn) { _ = ws.Close(code, reason) }(c.ws)
		}
	})
}

// setCapabilities replaces the advertised capability set (hello and repeated
// hello frames).
func (c *connectorConnV2) setCapabilities(capabilities []string) {
	if c == nil {
		return
	}
	c.capsMu.Lock()
	c.capabilities = append([]string(nil), capabilities...)
	c.capsMu.Unlock()
}

// supportsCapability reports whether this connector advertised capability in
// its hello frame.
func (c *connectorConnV2) supportsCapability(capability string) bool {
	if c == nil || capability == "" {
		return false
	}
	c.capsMu.RLock()
	defer c.capsMu.RUnlock()
	for _, advertised := range c.capabilities {
		if advertised == capability {
			return true
		}
	}
	return false
}

// markScanReady closes the readiness channel once the connector has published
// a complete (non-delta) session catalog. Command redispatch waits for this so
// it cannot race the connector's asynchronous initial scan.
func (c *connectorConnV2) markScanReady() {
	if c == nil {
		return
	}
	c.scanReadyOne.Do(func() {
		if c.scanReady != nil {
			close(c.scanReady)
		}
	})
}

func (c *connectorConnV2) scanReadyChan() <-chan struct{} {
	if c == nil {
		return nil
	}
	return c.scanReady
}

func (c *connectorConnV2) markBackfillPending(sessionID string) {
	if c == nil || sessionID == "" {
		return
	}
	c.pendingMu.Lock()
	c.pendingBackfill[sessionID] = true
	c.pendingMu.Unlock()
}

// setHarnessIDs refreshes the harness key -> server id map from a snapshot.
func (c *connectorConnV2) setHarnessIDs(ids map[string]string) {
	if c == nil {
		return
	}
	c.harnessMu.Lock()
	c.harnessIDs = ids
	c.harnessMu.Unlock()
}

// harnessIDMap returns a copy of the harness key mapping for session upserts.
func (c *connectorConnV2) harnessIDMap() map[string]string {
	if c == nil {
		return nil
	}
	c.harnessMu.RLock()
	defer c.harnessMu.RUnlock()
	if len(c.harnessIDs) == 0 {
		return nil
	}
	out := make(map[string]string, len(c.harnessIDs))
	for key, id := range c.harnessIDs {
		out[key] = id
	}
	return out
}

// ack sends a ConnectorAckFrame for one inbound connector batch or snapshot.
func (c *connectorConnV2) ack(batchID, state, code, message string, highestSeq int64) {
	if c == nil || batchID == "" {
		return
	}
	c.enqueue(&waystationv2.ServerToConnectorFrame{Body: &waystationv2.ServerToConnectorFrame_Ack{Ack: &waystationv2.ConnectorAckFrame{
		BatchId: batchID, State: state, ErrorCode: code, ErrorMessage: message, HighestSeq: highestSeq,
	}}})
}

func (c *connectorConnV2) takeBackfillPending(sessionID string) bool {
	if c == nil || sessionID == "" {
		return false
	}
	c.pendingMu.Lock()
	pending := c.pendingBackfill[sessionID]
	delete(c.pendingBackfill, sessionID)
	c.pendingMu.Unlock()
	return pending
}

const (
	// v2SubPendingMaxFrames / v2SubPendingMaxBytes bound the frames buffered
	// while a subscription's initial snapshot/replay is in flight. Live
	// broadcasts only append to this buffer and never wait on the network, so a
	// slow subscriber cannot stall ingest; an overflow closes the socket so the
	// client reconnects and resyncs instead of silently missing events.
	v2SubPendingMaxFrames = 256
	v2SubPendingMaxBytes  = 2 * 1024 * 1024
)

// v2Subscription is one browser's view of one session. A subscribe registers
// it inactive with a bounded pending buffer while the handler reads and sends
// the initial snapshot/replay. Live broadcasts append to the buffer (or to the
// socket once active) without blocking; finish(headSeq) atomically activates
// the subscription, publishes the watermark and flushes buffered frames in
// order, dropping timeline events already covered by the snapshot/replay.
type v2Subscription struct {
	mu        sync.Mutex
	sessionID string
	conn      *clientConnV2
	lastSeq   int64
	// active is true once the initial snapshot/replay has been published and
	// buffered live frames have been flushed.
	active bool
	// closed is true when the subscription failed or overflowed; broadcasts
	// skip it.
	closed       bool
	pending      []*waystationv2.ServerFrame
	pendingBytes int
}

// bufferLocked appends one frame while the subscription is still inactive.
// It returns false when the bounded pending buffer overflowed; the caller then
// closes the connection so the client reconnects and resyncs.
func (s *v2Subscription) bufferLocked(frame *waystationv2.ServerFrame) bool {
	if s == nil || frame == nil {
		return true
	}
	size := proto.Size(frame) + 64
	if len(s.pending) >= v2SubPendingMaxFrames || s.pendingBytes+size > v2SubPendingMaxBytes {
		s.closed = true
		s.pending = nil
		s.pendingBytes = 0
		return false
	}
	s.pending = append(s.pending, frame)
	s.pendingBytes += size
	return true
}

// observeSnapshotLocked advances the watermark to the seqs a snapshot already
// covers so a subsequent live broadcast cannot re-send events the snapshot
// carried. Snapshots are full-window replacements, so everything at or below
// their head is represented.
func (s *v2Subscription) observeSnapshotLocked(snapshot *waystationv2.SnapshotFrame) {
	if s == nil || snapshot == nil {
		return
	}
	if to := snapshot.GetToSeq(); to > s.lastSeq {
		s.lastSeq = to
	}
	if coverage := snapshot.GetCoverage(); coverage != nil && coverage.GetLatestSeq() > s.lastSeq {
		s.lastSeq = coverage.GetLatestSeq()
	}
}

// deliverFrameLocked enqueues one frame on an active subscription, filtering
// EventsFrames by the watermark so a broadcast can never duplicate an event
// already covered by the snapshot/replay. enqueue is non-blocking, so holding
// the subscription mutex here never applies backpressure to ingest.
func (s *v2Subscription) deliverFrameLocked(frame *waystationv2.ServerFrame) {
	if s == nil || frame == nil || s.conn == nil {
		return
	}
	switch body := frame.GetBody().(type) {
	case *waystationv2.ServerFrame_Events:
		events := body.Events.GetEvents()
		filtered := make([]*waystationv2.ConversationEvent, 0, len(events))
		for _, event := range events {
			if event.GetSeq() <= s.lastSeq {
				continue
			}
			filtered = append(filtered, event)
			s.lastSeq = event.GetSeq()
		}
		if len(filtered) == 0 {
			return
		}
		if len(filtered) == len(events) {
			s.conn.enqueue(frame)
			return
		}
		s.conn.enqueue(&waystationv2.ServerFrame{Body: &waystationv2.ServerFrame_Events{Events: &waystationv2.EventsFrame{
			SessionId: body.Events.GetSessionId(), Events: filtered,
		}}})
	case *waystationv2.ServerFrame_Snapshot:
		s.conn.enqueue(frame)
		s.observeSnapshotLocked(body.Snapshot)
	default:
		s.conn.enqueue(frame)
	}
}

// finish publishes the replay/snapshot high-water mark, activates the
// subscription and flushes buffered frames in order. It returns false when the
// subscription was already closed/overflowed or activated earlier.
func (s *v2Subscription) finish(headSeq int64) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	if s.closed || s.active {
		s.mu.Unlock()
		return false
	}
	if headSeq > s.lastSeq {
		s.lastSeq = headSeq
	}
	pending := s.pending
	s.pending = nil
	s.pendingBytes = 0
	if !s.closed {
		for _, frame := range pending {
			s.deliverFrameLocked(frame)
		}
	}
	activated := !s.closed
	s.active = activated
	s.mu.Unlock()
	return activated
}

// abandon disables the subscription without publishing a watermark (subscribe
// failed) and drops any buffered frames.
func (s *v2Subscription) abandon() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.closed = true
	s.active = false
	s.pending = nil
	s.pendingBytes = 0
	s.mu.Unlock()
}

// closeSlowSubscriber drops the socket of a subscriber whose pending buffer
// overflowed so the client reconnects and resyncs.
func closeSlowSubscriber(sub *v2Subscription) {
	if sub == nil || sub.conn == nil {
		return
	}
	sub.conn.close(websocket.StatusPolicyViolation, "slow subscriber")
}

// v2Hub is the additive v2 broadcast table. It does not replace or mutate the
// v1 hub; a connection is registered in exactly one of them based on the
// negotiated subprotocol.
type v2Hub struct {
	mu         sync.RWMutex
	clients    map[string]map[*clientConnV2]struct{}
	connectors map[string]*connectorConnV2
	subs       map[string]map[*v2Subscription]struct{}
	// frameByteBudget bounds one outbound EventsFrame payload; set from the
	// server's MaxFrameBytes at construction.
	frameByteBudget int
}

func newV2Hub() *v2Hub {
	return &v2Hub{
		clients:         map[string]map[*clientConnV2]struct{}{},
		connectors:      map[string]*connectorConnV2{},
		subs:            map[string]map[*v2Subscription]struct{}{},
		frameByteBudget: sessionWindowMaxBytes,
	}
}

func (h *v2Hub) AddClient(c *clientConnV2) {
	if h == nil || c == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.clients[c.userID] == nil {
		h.clients[c.userID] = map[*clientConnV2]struct{}{}
	}
	h.clients[c.userID][c] = struct{}{}
}

func (h *v2Hub) RemoveClient(c *clientConnV2) {
	if h == nil || c == nil {
		return
	}
	h.mu.Lock()
	if set := h.clients[c.userID]; set != nil {
		delete(set, c)
		if len(set) == 0 {
			delete(h.clients, c.userID)
		}
	}
	for sessionID, subs := range h.subs {
		for sub := range subs {
			if sub.conn == c {
				delete(subs, sub)
			}
		}
		if len(subs) == 0 {
			delete(h.subs, sessionID)
		}
	}
	h.mu.Unlock()
	c.close(websocket.StatusNormalClosure, "closed")
}

// AddConnector registers the v2 connector for a host and returns the previous
// connection, if any, so the caller can close it.
func (h *v2Hub) AddConnector(c *connectorConnV2) *connectorConnV2 {
	if h == nil || c == nil {
		return nil
	}
	h.mu.Lock()
	old := h.connectors[c.hostID]
	h.connectors[c.hostID] = c
	h.mu.Unlock()
	return old
}

// RemoveConnector removes the connection only when it is still the registered
// one, so a superseded socket cannot evict its replacement.
func (h *v2Hub) RemoveConnector(c *connectorConnV2) bool {
	if h == nil || c == nil {
		return false
	}
	h.mu.Lock()
	removed := h.connectors[c.hostID] == c
	if removed {
		delete(h.connectors, c.hostID)
	}
	h.mu.Unlock()
	c.close(websocket.StatusNormalClosure, "closed")
	return removed
}

func (h *v2Hub) Connector(hostID string) *connectorConnV2 {
	if h == nil {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.connectors[hostID]
}

func (h *v2Hub) ConnectorOnline(hostID string) bool {
	return h.Connector(hostID) != nil
}

// ConnectorCapabilities returns the capabilities advertised by the v2
// connector of a host, or nil when the host has no v2 connection.
func (h *v2Hub) ConnectorCapabilities(hostID string) []string {
	c := h.Connector(hostID)
	if c == nil {
		return nil
	}
	c.capsMu.RLock()
	defer c.capsMu.RUnlock()
	return append([]string(nil), c.capabilities...)
}

// Subscribe registers a session subscription in the inactive/pending state.
// Live broadcasts are buffered until the caller finishes the initial
// snapshot/replay and calls finish or abandon. The caller must call finish or
// abandon exactly once.
func (h *v2Hub) Subscribe(c *clientConnV2, sessionID string) *v2Subscription {
	sub := &v2Subscription{sessionID: sessionID, conn: c, lastSeq: -1}
	if h == nil || c == nil || sessionID == "" {
		return sub
	}
	// Replace an earlier subscription of the same connection so a re-subscribe
	// (for example after resync) cannot double-deliver.
	c.mu.Lock()
	old := c.subs[sessionID]
	c.subs[sessionID] = sub
	c.mu.Unlock()
	if old != nil {
		h.removeSub(old)
		old.abandon()
	}
	h.mu.Lock()
	if h.subs[sessionID] == nil {
		h.subs[sessionID] = map[*v2Subscription]struct{}{}
	}
	h.subs[sessionID][sub] = struct{}{}
	h.mu.Unlock()
	return sub
}

// Unsubscribe removes one connection's subscription (client-initiated).
func (h *v2Hub) Unsubscribe(c *clientConnV2, sessionID string) {
	if h == nil || c == nil {
		return
	}
	c.mu.Lock()
	sub := c.subs[sessionID]
	delete(c.subs, sessionID)
	c.mu.Unlock()
	if sub != nil {
		h.removeSub(sub)
	}
}

func (h *v2Hub) removeSub(sub *v2Subscription) {
	h.mu.Lock()
	if set := h.subs[sub.sessionID]; set != nil {
		delete(set, sub)
		if len(set) == 0 {
			delete(h.subs, sub.sessionID)
		}
	}
	h.mu.Unlock()
}

// SubscribedSessionIDs returns the ids with at least one live v2 subscriber.
// A connector restart or reconnect uses this to resume materialization for
// conversations a browser still has open.
func (h *v2Hub) SubscribedSessionIDs() []string {
	if h == nil {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	ids := make([]string, 0, len(h.subs))
	for sessionID, set := range h.subs {
		if len(set) > 0 {
			ids = append(ids, sessionID)
		}
	}
	return ids
}

// sessionSubscribers snapshots the subscription set of a session without
// holding the hub lock while enqueuing frames.
func (h *v2Hub) sessionSubscribers(sessionID string) []*v2Subscription {
	if h == nil {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	set := h.subs[sessionID]
	if len(set) == 0 {
		return nil
	}
	subs := make([]*v2Subscription, 0, len(set))
	for sub := range set {
		subs = append(subs, sub)
	}
	return subs
}

// BroadcastSessionEvents delivers accepted events to the session's subscribers
// in seq order. Events at or below a subscriber's high-water mark are skipped;
// a slow consumer is closed (forcing resync) instead of dropping one event and
// leaving a hole. While a subscription's initial snapshot/replay is in flight
// the frames are appended to its bounded pending buffer instead of waiting on
// the network, so ingest never blocks behind a slow subscriber. Frames are
// bounded by both the event-count chunk and the configured frame byte budget.
func (h *v2Hub) BroadcastSessionEvents(sessionID string, events []*waystationv2.ConversationEvent) {
	if h == nil || len(events) == 0 {
		return
	}
	subs := h.sessionSubscribers(sessionID)
	if len(subs) == 0 {
		return
	}
	budget := h.frameByteBudget
	if budget <= 0 {
		budget = sessionWindowMaxBytes
	}
	for _, sub := range subs {
		sub.mu.Lock()
		if sub.closed {
			sub.mu.Unlock()
			continue
		}
		if !sub.active {
			overflowed := false
			for _, frame := range chunkSessionEventFrames(sessionID, events, budget) {
				if !sub.bufferLocked(frame) {
					overflowed = true
					break
				}
			}
			sub.mu.Unlock()
			if overflowed {
				closeSlowSubscriber(sub)
			}
			continue
		}
		filtered := make([]*waystationv2.ConversationEvent, 0, len(events))
		highest := sub.lastSeq
		for _, event := range events {
			if event.GetSeq() <= highest {
				continue
			}
			filtered = append(filtered, event)
			highest = event.GetSeq()
		}
		for _, frame := range chunkSessionEventFrames(sessionID, filtered, budget) {
			sub.conn.enqueue(frame)
		}
		if highest > sub.lastSeq {
			sub.lastSeq = highest
		}
		sub.mu.Unlock()
	}
}

// BroadcastSessionFrame delivers a non-timeline frame (runtime, queue, snapshot
// refresh) to the session's subscribers. For an active subscription it is
// enqueued immediately; for one whose initial snapshot/replay is still in
// flight it joins the bounded pending buffer in arrival order.
func (h *v2Hub) BroadcastSessionFrame(sessionID string, frame *waystationv2.ServerFrame) {
	if h == nil || frame == nil {
		return
	}
	for _, sub := range h.sessionSubscribers(sessionID) {
		sub.mu.Lock()
		if sub.closed {
			sub.mu.Unlock()
			continue
		}
		if !sub.active {
			if !sub.bufferLocked(frame) {
				sub.mu.Unlock()
				closeSlowSubscriber(sub)
				continue
			}
			sub.mu.Unlock()
			continue
		}
		sub.deliverFrameLocked(frame)
		sub.mu.Unlock()
	}
}

// BroadcastUser delivers a frame to every v2 browser connection of one account
// (command results are account-scoped, like v1).
func (h *v2Hub) BroadcastUser(userID string, frame *waystationv2.ServerFrame) {
	if h == nil || frame == nil {
		return
	}
	h.mu.RLock()
	clients := make([]*clientConnV2, 0, len(h.clients[userID]))
	for c := range h.clients[userID] {
		clients = append(clients, c)
	}
	h.mu.RUnlock()
	for _, c := range clients {
		c.enqueue(frame)
	}
}

// UserOnline reports whether any v2 browser connection is open for the account.
func (h *v2Hub) UserOnline(userID string) bool {
	if h == nil {
		return false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.clients[userID]) > 0
}

// writeV2FrameOnce writes a single frame before the connection has a writer
// goroutine (auth/handshake rejections).
func writeV2FrameOnce(ctx context.Context, ws *websocket.Conn, frame *waystationv2.ServerFrame) error {
	if ws == nil || frame == nil {
		return nil
	}
	data, err := proto.Marshal(frame)
	if err != nil {
		return err
	}
	writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return ws.Write(writeCtx, websocket.MessageBinary, data)
}
