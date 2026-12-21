package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// Live assistant streaming for DSH Web turns.
//
// The durable DSH session log only records assistant content when a model step
// settles, so the scan-driven event stream shows nothing while a long step
// runs. DSH Web itself streams the same model output through the gateway
// `session/follow` remote stream. This bridge opens one follow stream per
// active DSH Web turn on the existing event mux socket, turns text/reasoning
// chunks into provisional `assistant/delta` events, and stops when the turn
// ends. The later durable `assistant/message` settlement keeps its own message
// id; the client fold adopts the provisional message through the
// `stream:<turnId>:<stepId>` identity.
//
// The stream is strictly best-effort. Any failure (mux unavailable, unknown
// protocol frame, missing session mapping) just stops live streaming: the
// durable scan still publishes the settlement and the turn renders unchanged.
const (
	dshStreamEndpoint = "session/follow"
	dshStreamIDPrefix = "aw-stream-"
	// dshStreamFlushInterval bounds how often transient deltas are published.
	// Live text reaches subscribers every 100 ms, but only a 5 s durable
	// checkpoint enters the append-only log.
	dshStreamFlushInterval = 100 * time.Millisecond
	// dshStreamCheckpointInterval is how often streamed text is also written as
	// a durable assistant/delta event. A missed transient frame is repaired by
	// the next checkpoint; the settlement still replaces the whole message.
	dshStreamCheckpointInterval = 5 * time.Second
	// dshStreamFlushBytes flushes early once enough text accumulated.
	dshStreamFlushBytes = 8 * 1024
	// dshStreamMaxFragmentBytes bounds one delta event (the wire event budget is
	// 200 KiB); oversized chunks are split at a UTF-8 boundary.
	dshStreamMaxFragmentBytes = 64 * 1024
	// dshStreamInboxDepth absorbs a burst while the consumer resolves the
	// durable step identity; the mux read loop never blocks on a follower.
	dshStreamInboxDepth = 256
	// dshStreamOpenTimeout bounds the mux write that opens one logical stream.
	dshStreamOpenTimeout = 10 * time.Second
	// dshStreamTargetRetry/Poll bound how long a start frame waits for the
	// durable scan to expose the turn the model call belongs to. The caller
	// skips that model step when the identity stays unknown.
	dshStreamTargetRetry = 2 * time.Second
	dshStreamTargetPoll  = 50 * time.Millisecond
	// dshStreamingEnvVar disables the live stream for troubleshooting; the
	// durable scan path is unaffected.
	dshStreamingEnvVar = "WAYSTATION_DSH_STREAMING"
	// dshStreamHarnessKind is the event-identity namespace of the DSH adapter.
	dshStreamHarnessKind = "dsh"
)

// dshFollowDelivery is one demultiplexed item of a follow logical stream. The
// mux read loop only hands frames over; one consumer goroutine owns all stream
// state and publishes from there.
type dshFollowDelivery struct {
	kind   string
	value  json.RawMessage
	reason string
}

const (
	dshFollowItemDelivery = "item"
	dshFollowEndDelivery  = "end"
)

// dshFollowItem is one value yielded by the `session/follow` remote stream.
// Only the opening snapshot, durable event cursors, and live assistant frames
// matter to the bridge; durable event bodies are already published by the scan
// converter.
type dshFollowItem struct {
	Type            string                   `json:"type"`
	Frame           *dshAssistantStreamFrame `json:"frame"`
	AssistantStream *dshAssistantStreamOpen  `json:"assistantStream"`
	Event           *struct {
		Seq int64 `json:"seq"`
	} `json:"event"`
}

// dshAssistantStreamOpen is the opening baseline of the process-local stream.
// It lets a stream that opened after a model call started keep streaming that
// call instead of skipping it.
type dshAssistantStreamOpen struct {
	Revision      int64 `json:"revision"`
	ActiveAttempt *struct {
		AttemptID       string `json:"attemptId"`
		StartedAfterSeq int64  `json:"startedAfterSeq"`
		Turn            int    `json:"turn"`
		Step            int    `json:"step"`
	} `json:"activeAttempt"`
}

// dshAssistantStreamFrame mirrors SessionAssistantStreamFrame. Every chunk is a
// raw model StreamChunk; only text and reasoning delta shapes are understood,
// anything else is ignored so a newer Host dialect cannot break the stream.
type dshAssistantStreamFrame struct {
	Type      string          `json:"type"`
	AttemptID string          `json:"attemptId"`
	Revision  int64           `json:"revision"`
	Turn      int             `json:"turn"`
	Step      int             `json:"step"`
	Index     int             `json:"index"`
	Time      int64           `json:"time"`
	Chunk     json.RawMessage `json:"chunk"`
}

// dshStreamChunk is the subset of a model StreamChunk this bridge consumes.
type dshStreamChunk struct {
	Type  string `json:"type"`
	Index int    `json:"index"`
	Text  string `json:"text"`
}

// dshDeltaFragment is one contiguous run of text or reasoning to publish.
type dshDeltaFragment struct {
	blockIndex uint32
	reasoning  bool
	text       string
}

// dshAssistantStream owns one `session/follow` logical stream. All mutable
// fields are owned by the run goroutine.
type dshAssistantStream struct {
	events    *dshRemoteEvents
	runtime   *Runtime
	logger    *slog.Logger
	sessionID string
	nativeID  string
	streamID  string

	inbox chan dshFollowDelivery
	stop  chan struct{}
	once  sync.Once

	attemptID string
	// lastDurableSeq is the newest committed durable Session seq the Host has
	// announced on this stream. The native file lags the live Session, so it
	// bounds how fresh a parsed session must be before its ids are trusted.
	lastDurableSeq int64
	// turnID/stepID are the durable ids the settlement of the current model
	// step will carry. They stay empty until the scan exposes the open turn, and
	// no delta is published in that state.
	turnID string
	stepID string

	fragments     []dshDeltaFragment
	fragmentBytes int
	ordinal       int64
	// transientOrdinal numbers throwaway live frames without disturbing the
	// deterministic durable ordinals.
	transientOrdinal int64
	// checkpoint accumulates text published since the last durable checkpoint.
	checkpoint   []dshDeltaFragment
	checkpointAt time.Time
	loggedFirst  bool
}

func newDSHAssistantStream(events *dshRemoteEvents, sessionID, nativeID, streamID string) *dshAssistantStream {
	return &dshAssistantStream{
		events:    events,
		runtime:   events.runtime,
		logger:    events.logger,
		sessionID: sessionID,
		nativeID:  nativeID,
		streamID:  streamID,
		inbox:     make(chan dshFollowDelivery, dshStreamInboxDepth),
		stop:      make(chan struct{}),
	}
}

// Stop ends the live stream and publishes its remaining text. It is safe to
// call more than once and from any goroutine.
func (s *dshAssistantStream) Stop() {
	s.abandon()
}

func (s *dshAssistantStream) abandon() {
	s.once.Do(func() { close(s.stop) })
}

// deliver hands one mux item to the consumer. A follower that falls behind is
// dropped instead of blocking the shared read loop; its durable settlement is
// still published by the scan.
func (s *dshAssistantStream) deliver(delivery dshFollowDelivery) {
	select {
	case <-s.stop:
		return
	default:
	}
	select {
	case s.inbox <- delivery:
	case <-s.stop:
	default:
		s.logger.Debug("DSH live stream consumer fell behind; stopping live streaming", "session", s.sessionID)
		s.abandon()
	}
}

func (s *dshAssistantStream) run() {
	ticker := time.NewTicker(dshStreamFlushInterval)
	defer ticker.Stop()
	defer s.events.finishFollowStream(s)
	defer s.flush()
	for {
		select {
		case <-s.stop:
			return
		case delivery := <-s.inbox:
			if !s.consume(delivery) {
				return
			}
		case <-ticker.C:
			s.flush()
		}
	}
}

// consume handles one delivery; it reports whether the stream should continue.
func (s *dshAssistantStream) consume(delivery dshFollowDelivery) bool {
	switch delivery.kind {
	case dshFollowEndDelivery:
		if delivery.reason != "" {
			s.logger.Debug("DSH live assistant stream ended", "session", s.sessionID, "reason", delivery.reason)
		}
		return false
	case dshFollowItemDelivery:
	default:
		return true
	}
	var item dshFollowItem
	if err := json.Unmarshal(delivery.value, &item); err != nil {
		s.logger.Debug("decode DSH follow item", "session", s.sessionID, "error", err)
		return true
	}
	switch item.Type {
	case "snapshot":
		s.consumeSnapshot(item)
	case "event":
		if item.Event != nil && item.Event.Seq > s.lastDurableSeq {
			s.lastDurableSeq = item.Event.Seq
		}
	case "assistant-stream":
		if item.Frame != nil {
			s.consumeAssistantFrame(*item.Frame)
		}
	default:
		// Unknown frame kinds are the scan's business.
	}
	return true
}

func (s *dshAssistantStream) consumeSnapshot(item dshFollowItem) {
	baseline := item.AssistantStream
	if baseline == nil || baseline.ActiveAttempt == nil {
		return
	}
	// The model call started before this stream opened; its accumulated chunks
	// are already in the client's final settlement, so only later chunks are
	// published, under the identity of the step that is still streaming.
	s.attemptID = baseline.ActiveAttempt.AttemptID
	s.resolveStepTarget(baseline.ActiveAttempt.Turn, baseline.ActiveAttempt.Step, baseline.ActiveAttempt.StartedAfterSeq)
}

func (s *dshAssistantStream) consumeAssistantFrame(frame dshAssistantStreamFrame) {
	switch frame.Type {
	case "start":
		s.attemptID = frame.AttemptID
		s.turnID, s.stepID = "", ""
		s.resolveStepTarget(frame.Turn, frame.Step, s.lastDurableSeq)
	case "chunk":
		s.consumeChunk(frame)
	case "end":
		s.flush()
		s.checkpointNow()
		// Late chunks of an ended attempt must not resurrect its provisional
		// message after the settlement was adopted.
		s.turnID, s.stepID = "", ""
	}
}

// resolveStepTarget derives the durable turn/step ids the settlement of the
// streaming model step will carry. The Host's turn/step numbers are not used
// directly: the converter assigns its own indexes, and the client fold depends
// on the delta and settlement agreeing exactly.
func (s *dshAssistantStream) resolveStepTarget(turn, step int, requiredSeq int64) {
	ctx, cancel := context.WithTimeout(context.Background(), dshStreamTargetRetry+time.Second)
	defer cancel()
	turnID, stepID, ok := s.runtime.dshStreamTargetIDs(ctx, s.sessionID, requiredSeq)
	if !ok {
		s.logger.Debug("DSH live stream target step is not known yet; skipping this model step",
			"session", s.sessionID, "turn", turn, "step", step)
		return
	}
	s.turnID, s.stepID = turnID, stepID
	s.logger.Debug("DSH live stream step mapped to durable ids",
		"session", s.sessionID, "turn", turn, "step", step, "turnId", turnID, "stepId", stepID)
}

func (s *dshAssistantStream) consumeChunk(frame dshAssistantStreamFrame) {
	if s.turnID == "" || s.stepID == "" {
		return
	}
	var chunk dshStreamChunk
	if err := json.Unmarshal(frame.Chunk, &chunk); err != nil {
		return
	}
	if !s.loggedFirst {
		s.loggedFirst = true
		s.logger.Debug("DSH live stream chunk received", "session", s.sessionID, "chunkType", chunk.Type)
	}
	switch chunk.Type {
	case "text-delta", "reasoning-delta":
		s.appendFragment(chunk)
		if s.fragmentBytes >= dshStreamFlushBytes {
			s.flush()
		}
	case "block-end":
		// Publish the block's text before a later block of the same message
		// starts, so per-block ordering survives coalescing.
		s.flush()
	}
}

func (s *dshAssistantStream) appendFragment(chunk dshStreamChunk) {
	blockIndex := uint32(0)
	if chunk.Index > 0 {
		blockIndex = uint32(chunk.Index)
	}
	reasoning := chunk.Type == "reasoning-delta"
	text := chunk.Text
	for len(text) > 0 {
		piece, rest := dshStreamSplitPrefix(text, dshStreamMaxFragmentBytes)
		text = rest
		if index := len(s.fragments) - 1; index >= 0 {
			last := &s.fragments[index]
			if last.blockIndex == blockIndex && last.reasoning == reasoning &&
				len(last.text)+len(piece) <= dshStreamMaxFragmentBytes {
				last.text += piece
				s.fragmentBytes += len(piece)
				continue
			}
		}
		s.fragments = append(s.fragments, dshDeltaFragment{blockIndex: blockIndex, reasoning: reasoning, text: piece})
		s.fragmentBytes += len(piece)
	}
}

// dshStreamSplitPrefix cuts one UTF-8 safe prefix of at most max bytes. A
// single rune larger than the budget is kept whole instead of emitting invalid
// UTF-8.
func dshStreamSplitPrefix(text string, max int) (string, string) {
	if len(text) <= max {
		return text, ""
	}
	end := max
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	if end == 0 {
		_, size := utf8.DecodeRuneInString(text)
		end = size
	}
	return text[:end], text[end:]
}

// flush publishes the coalesced fragments twice: a durable checkpoint when one
// is due, then a transient frame so subscribers see the text immediately. The
// checkpoint goes first so a client that clears its transient overlay on a
// durable event never loses text that arrived in the same flush.
func (s *dshAssistantStream) flush() {
	if len(s.fragments) == 0 {
		return
	}
	fragments := s.fragments
	s.fragments = nil
	s.fragmentBytes = 0
	if s.turnID == "" || s.stepID == "" {
		return
	}
	peer := s.runtime.currentPeer()
	if peer == nil {
		return
	}
	s.checkpoint = appendDeltaFragments(s.checkpoint, fragments)
	if s.checkpointAt.IsZero() || time.Since(s.checkpointAt) >= dshStreamCheckpointInterval {
		s.publishCheckpoint(peer)
	}
	s.publishTransient(peer, fragments)
}

// checkpointNow forces a durable checkpoint, used when the model step ends so
// the settlement never arrives before the text it replaces.
func (s *dshAssistantStream) checkpointNow() {
	peer := s.runtime.currentPeer()
	if peer == nil {
		return
	}
	s.publishCheckpoint(peer)
}

func (s *dshAssistantStream) publishCheckpoint(peer *wsPeer) {
	if len(s.checkpoint) == 0 || s.turnID == "" || s.stepID == "" {
		return
	}
	fragments := s.checkpoint
	s.checkpoint = nil
	s.checkpointAt = time.Now()
	ts := nowMS()
	drafts := make([]*EventDraft, 0, len(fragments))
	for _, fragment := range fragments {
		s.ordinal++
		drafts = append(drafts, provisionalDeltaDraft(s, fragment, fmt.Sprintf("%020d", s.ordinal), ts))
	}
	s.runtime.publishEventDrafts(context.Background(), peer, s.sessionID, drafts, publishOptions{Source: "dsh-checkpoint"})
}

func (s *dshAssistantStream) publishTransient(peer *wsPeer, fragments []dshDeltaFragment) {
	if len(fragments) == 0 || s.turnID == "" || s.stepID == "" {
		return
	}
	ts := nowMS()
	events := make([]*waystationv2.ConversationEvent, 0, len(fragments))
	for _, fragment := range fragments {
		s.transientOrdinal++
		events = append(events, provisionalDeltaDraft(s, fragment, fmt.Sprintf("t%020d", s.transientOrdinal), ts).Event)
	}
	peer.enqueue(&waystationv2.ConnectorFrame{Body: &waystationv2.ConnectorFrame_TransientDelta{
		TransientDelta: &waystationv2.EventBatch{SessionId: s.sessionID, Events: events},
	}})
}

func provisionalDeltaDraft(s *dshAssistantStream, fragment dshDeltaFragment, ordinal string, ts int64) *EventDraft {
	delta := &waystationv2.ContentDelta{}
	if fragment.reasoning {
		delta.Chunk = &waystationv2.ContentDelta_Reasoning{
			Reasoning: &waystationv2.ReasoningDelta{Text: fragment.text, Summary: true},
		}
	} else {
		delta.Chunk = &waystationv2.ContentDelta_Text{Text: &waystationv2.TextDelta{Text: fragment.text}}
	}
	return &EventDraft{Event: NewProvisionalAssistantDeltaEvent(
		dshStreamHarnessKind, s.sessionID, s.turnID, s.stepID, s.attemptID,
		fragment.blockIndex, delta, ordinal, ts,
	)}
}

// appendDeltaFragments coalesces adjacent fragments of the same block so a
// checkpoint carries one event per block run instead of one per 100 ms flush.
func appendDeltaFragments(dst []dshDeltaFragment, src []dshDeltaFragment) []dshDeltaFragment {
	for _, fragment := range src {
		if index := len(dst) - 1; index >= 0 {
			last := &dst[index]
			if last.blockIndex == fragment.blockIndex && last.reasoning == fragment.reasoning &&
				len(last.text)+len(fragment.text) <= dshStreamMaxFragmentBytes {
				last.text += fragment.text
				continue
			}
		}
		dst = append(dst, fragment)
	}
	return dst
}

// startDSHWebAssistantStream opens the live assistant follow stream for one DSH
// Web turn. It returns nil when streaming is disabled or unavailable; callers
// always keep the durable scan as the source of truth.
func (r *Runtime) startDSHWebAssistantStream(ctx context.Context, sessionID, nativeID string) *dshAssistantStream {
	if !envBool(dshStreamingEnvVar, true) {
		return nil
	}
	if r.dshEvents == nil || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(nativeID) == "" {
		return nil
	}
	// Only sessions the AW Server is mirroring are worth streaming into; the
	// reconnect backfill covers the rest after the turn.
	r.mu.Lock()
	materialized := r.materialized[sessionID]
	r.mu.Unlock()
	if !materialized {
		r.logger.Debug("DSH live stream skipped: session is not materialized", "session", sessionID)
		return nil
	}
	stream, err := r.dshEvents.openFollowStream(ctx, sessionID, nativeID)
	if err != nil {
		r.logger.Debug("DSH live assistant stream unavailable", "session", sessionID, "error", err)
		return nil
	}
	r.logger.Info("DSH live assistant stream opened", "session", sessionID, "nativeSession", nativeID, "streamId", stream.streamID)
	return stream
}

// openFollowStream opens one `session/follow` logical stream on the live mux
// socket. The gateway carries any number of logical streams per socket; the
// read loop demultiplexes them by stream id.
func (e *dshRemoteEvents) openFollowStream(ctx context.Context, sessionID, nativeID string) (*dshAssistantStream, error) {
	e.mu.Lock()
	conn := e.conn
	if conn == nil {
		e.mu.Unlock()
		return nil, errors.New("DSH event stream is not connected")
	}
	e.followSeq++
	streamID := fmt.Sprintf("%s%d", dshStreamIDPrefix, e.followSeq)
	stream := newDSHAssistantStream(e, sessionID, nativeID, streamID)
	if e.follows == nil {
		e.follows = map[string]*dshAssistantStream{}
	}
	e.follows[streamID] = stream
	e.mu.Unlock()
	openFrame, err := json.Marshal(map[string]any{
		"type": "open", "streamId": streamID, "endpoint": dshStreamEndpoint,
		"payload": map[string]any{"args": map[string]any{"request": map[string]any{
			"address":         map[string]any{"kind": "session", "sessionId": nativeID},
			"activate":        true,
			"assistantStream": true,
			// The snapshot history window is unused; bounding it keeps the
			// shared mux message small.
			"maxMessages": 1,
		}}},
	})
	if err != nil {
		e.finishFollowStream(stream)
		return nil, err
	}
	writeCtx, cancel := context.WithTimeout(ctx, dshStreamOpenTimeout)
	defer cancel()
	if err := conn.Write(writeCtx, websocket.MessageText, openFrame); err != nil {
		e.finishFollowStream(stream)
		return nil, fmt.Errorf("open DSH session follow stream: %w", err)
	}
	go stream.run()
	return stream, nil
}

// finishFollowStream unregisters one logical follow stream. The stream
// goroutine and a generation loss can both call it.
func (e *dshRemoteEvents) finishFollowStream(stream *dshAssistantStream) {
	if stream == nil {
		return
	}
	e.mu.Lock()
	if current, ok := e.follows[stream.streamID]; ok && current == stream {
		delete(e.follows, stream.streamID)
	}
	e.mu.Unlock()
}

// dispatchFollowFrame routes one mux frame of a follow logical stream to its
// consumer without ever blocking the shared read loop.
func (e *dshRemoteEvents) dispatchFollowFrame(frame dshMuxFrame) {
	e.mu.Lock()
	stream := e.follows[frame.StreamID]
	e.mu.Unlock()
	if stream == nil {
		return
	}
	switch frame.Type {
	case "item":
		stream.deliver(dshFollowDelivery{kind: dshFollowItemDelivery, value: frame.Value})
	case "end":
		stream.deliver(dshFollowDelivery{kind: dshFollowEndDelivery})
	case "error":
		reason := "stream failed"
		if frame.Error != nil {
			reason = strings.TrimSpace(frame.Error.Code + ": " + frame.Error.Message)
		}
		stream.deliver(dshFollowDelivery{kind: dshFollowEndDelivery, reason: reason})
	default:
		e.logger.Debug("ignoring unknown DSH follow mux frame", "frameType", frame.Type)
	}
}

// closeFollowStreams ends every live follow stream; a mux generation loss means
// their frames can never arrive. The durable scan keeps publishing.
func (e *dshRemoteEvents) closeFollowStreams(reason string) {
	e.mu.Lock()
	streams := make([]*dshAssistantStream, 0, len(e.follows))
	for streamID, stream := range e.follows {
		delete(e.follows, streamID)
		streams = append(streams, stream)
	}
	e.mu.Unlock()
	for _, stream := range streams {
		stream.logger.Debug("DSH live assistant stream closed", "session", stream.sessionID, "reason", reason)
		stream.abandon()
	}
}

// dshStreamTargetIDs resolves the durable turn/step ids the converter will
// assign to the model step that is currently streaming. It re-reads the native
// DSH session when a warm DSH scanner exists so a freshly committed step is
// visible, and retries briefly because the Host commits durable events before
// its session file flush, so the start frame can arrive while the parsed file
// still shows the previous turn. requiredSeq is the durable Session watermark
// the parse must reach before its ids are trusted. A cold full scan is never
// started here: it can take seconds and live streaming is optional.
func (r *Runtime) dshStreamTargetIDs(ctx context.Context, sessionID string, requiredSeq int64) (string, string, bool) {
	deadline := time.Now().Add(dshStreamTargetRetry)
	warmScanner := r.dshStreamScannerAvailable()
	sessionFound, turnOpen, fresh := false, false, false
	for {
		var session *ParsedSession
		if warmScanner {
			session = r.dshStreamRefreshSession(ctx, sessionID)
		} else {
			session = r.dshStreamSessionSnapshot(sessionID)
		}
		if session != nil {
			sessionFound = true
			turnOpen = session.NativeTurnOpen
			fresh = r.dshStreamParseFresh(session, requiredSeq)
			if turnOpen && fresh {
				if turnID, stepID, ok := dshStreamTargetIDsForSession(session); ok {
					return turnID, stepID, true
				}
			}
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			r.logger.Debug("DSH live stream target step is not known",
				"session", sessionID, "sessionFound", sessionFound, "nativeTurnOpen", turnOpen,
				"parseFresh", fresh, "requiredSeq", requiredSeq, "warmScanner", warmScanner)
			return "", "", false
		}
		select {
		case <-ctx.Done():
			return "", "", false
		case <-time.After(dshStreamTargetPoll):
		}
	}
}

// dshStreamParseFresh reports whether the parsed session reached the durable
// Session watermark the live stream is waiting for. Without an index watermark
// the check passes: streaming is best-effort and must never be blocked by a
// missing local cache record.
func (r *Runtime) dshStreamParseFresh(session *ParsedSession, requiredSeq int64) bool {
	if requiredSeq <= 0 || session == nil || session.Path == "" || r.index == nil {
		return true
	}
	record, ok, err := r.index.FileOffset(session.Path)
	if err != nil || !ok {
		return true
	}
	return record.Offset-1 >= requiredSeq
}

// dshStreamSession returns the freshest parsed view of one DSH session for
// diagnostics: a warm-scanner re-read when possible, then the last reconcile
// snapshot.
func (r *Runtime) dshStreamSession(ctx context.Context, sessionID string) *ParsedSession {
	if r.dshStreamScannerAvailable() {
		if session := r.dshStreamRefreshSession(ctx, sessionID); session != nil {
			return session
		}
	}
	return r.dshStreamSessionSnapshot(sessionID)
}

func (r *Runtime) dshStreamScannerAvailable() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dshScanner != nil
}

func (r *Runtime) dshStreamSessionSnapshot(sessionID string) *ParsedSession {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.scan.ByID[sessionID]
}

func (r *Runtime) dshStreamRefreshSession(ctx context.Context, sessionID string) *ParsedSession {
	r.scanMu.Lock()
	defer r.scanMu.Unlock()
	r.mu.Lock()
	scanner := r.dshScanner
	r.mu.Unlock()
	if scanner == nil {
		return nil
	}
	scanned, err := scanner.Scan(ctx)
	if err != nil {
		return nil
	}
	return scanned.ByID[sessionID]
}

// dshStreamDurableTurnKey returns the turn key of the last turn the durable
// converter will emit: native-turn:<n> when that turn was opened by a turn_start
// boundary with a positive native turn number, otherwise empty (positional
// turn:<index> fallback). This keeps predicted streaming step ids aligned with
// the converter's native turn/step ids.
func dshStreamDurableTurnKey(session *ParsedSession) string {
	if session == nil || len(session.Items) == 0 {
		return ""
	}
	items := append([]ParsedItem(nil), session.Items...)
	sort.SliceStable(items, func(i, j int) bool { return items[i].Ordinal < items[j].Ordinal })
	open := false
	lastTurnKey := ""
	for _, item := range items {
		switch item.Kind {
		case "turn_start":
			var payload dshEventTurnBoundaryPayload
			if json.Unmarshal(item.PayloadJSON, &payload) != nil {
				continue
			}
			lastTurnKey = dshNativeTurnKey(payload.Turn)
			open = true
		case "turn_end":
			if open {
				open = false
			}
		case "message", "reasoning", "tool_call":
			if !open {
				lastTurnKey = ""
				open = true
			}
		}
	}
	return lastTurnKey
}

// dshStreamTargetIDsForSession walks the durable conversion of one parsed
// session and returns the ids of the turn/step that the next assistant
// settlement will be assigned. The last open turn is the turn being streamed.
func dshStreamTargetIDsForSession(session *ParsedSession) (string, string, bool) {
	if session == nil {
		return "", "", false
	}
	drafts, err := dshSessionEvents(session, converterContext{Running: true, FallbackTS: session.UpdatedAtMS})
	if err != nil {
		return "", "", false
	}
	turnID := ""
	turnIndex := 0
	stepID := ""
	stepIndex := 0
	stepOpen := false
	stepTools := false
	foundTurn := false
	for _, draft := range drafts {
		event := draft.Event
		switch event.GetType() {
		case EventTurnStart:
			turnID = event.GetTurnId()
			turnIndex = int(event.GetBody().GetTurnStart().GetTurnIndex())
			foundTurn = true
			stepID, stepIndex = "", 0
			stepOpen, stepTools = false, false
		case EventStepStart:
			stepID = event.GetStepId()
			stepIndex = int(event.GetBody().GetStepStart().GetStepIndex())
			stepOpen, stepTools = true, false
		case EventStepEnd:
			if stepID != "" && event.GetStepId() == stepID {
				stepOpen = false
			}
		case EventToolCall:
			if stepOpen && stepID != "" && event.GetStepId() == stepID {
				stepTools = true
			}
		}
	}
	if !foundTurn {
		return "", "", false
	}
	harnessKind := firstNonEmpty(session.HarnessKind, dshStreamHarnessKind)
	turnKey := dshStreamDurableTurnKey(session)
	if turnKey == "" {
		turnKey = fmt.Sprintf("turn:%d", turnIndex)
	}
	if turnID == "" {
		turnID = nativeTurnID(harnessKind, session.SessionID, turnKey)
	}
	if stepOpen && !stepTools && stepID != "" {
		// The converter keeps one step open until a tool call or the turn ends;
		// the next assistant content of such a step extends it.
		return turnID, stepID, true
	}
	nextStep := stepIndex + 1
	if nextStep < 1 {
		nextStep = 1
	}
	return turnID, nativeStepID(harnessKind, session.SessionID, fmt.Sprintf("%s.step:%d", turnKey, nextStep)), true
}
