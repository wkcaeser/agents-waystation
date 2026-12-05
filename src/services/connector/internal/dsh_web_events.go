package internal

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// The DSH Web Host forwards human-interaction waterfalls (ask_user_question and
// tool approvals) to every connected DSH client through one gateway-owned
// remote-event stream. The Connector is not a DSH browser client, so it opens
// the same stream, turns each waterfall for an AW-visible session into a
// Notice, and answers the waterfall through the HTTP result RPC when the user
// decides.
const (
	dshEventMuxPath        = "/api/remote.mux"
	dshEventStreamID       = "aw-events"
	dshEventStreamEndpoint = "$events"
	dshEventResultEndpoint = "$events/result"

	dshEventReconnectMin = time.Second
	dshEventReconnectMax = 30 * time.Second
	dshEventReadLimit    = 4 << 20
	// dshEventAnswerTimeout bounds one result RPC; answers never run on the
	// frame loop, but a wedged Host must not hold a user response forever.
	dshEventAnswerTimeout = 10 * time.Second
	// dshEventStableGeneration is how long a generation must live before its
	// reconnect backoff resets, so a Host that accepts and immediately drops
	// the stream still backs off.
	dshEventStableGeneration = 30 * time.Second

	dshQuestionCancelMessage  = "the user cancelled ask_user_question"
	dshQuestionTimeoutMessage = "ask_user_question timed out before the user answered"

	// A DSH question blocks the turn until answered, so its notice must outlive
	// a short mobile interruption: the Host itself cancels on a real deadline
	// and that cancel frame settles the notice, so a long local TTL only covers
	// the connector losing track of it. Approvals block a tool call and get a
	// shorter patience.
	dshQuestionNoticeTTL = 30 * time.Minute
	dshApprovalNoticeTTL = 10 * time.Minute
)

type dshMuxFrame struct {
	Type     string          `json:"type"`
	StreamID string          `json:"streamId"`
	Value    json.RawMessage `json:"value"`
	Error    *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type dshEventDownlink struct {
	Type     string          `json:"type"`
	ClientID string          `json:"clientId"`
	Event    string          `json:"event"`
	EventID  string          `json:"eventId"`
	AgentID  string          `json:"agentId"`
	Request  json.RawMessage `json:"request"`
}

// dshWaterfall is one Host-to-Client invocation pending a result.
type dshWaterfall struct {
	Event   string
	EventID string
	AgentID string
	Request json.RawMessage
}

// dshEventNotice is the connector-local correlation between one waterfall and
// the Notice that represents it. The generation is part of the correlation
// because a waterfall re-delivered after a reconnect belongs to the new
// generation: the old notice is cancelled and cannot be answered anymore.
type dshEventNotice struct {
	noticeID   string
	generation uint64
}

// dshRemoteEvents owns the Connector's DSH gateway remote-event stream. One
// stream carries every Agent's waterfalls; answering routes back through the
// same Peer, so the cookie and clientId of the live generation are kept here.
type dshRemoteEvents struct {
	runtime *Runtime
	client  *dshWebClient
	logger  *slog.Logger

	// reconnectMin/Max are fields so tests can shorten the backoff.
	reconnectMin time.Duration
	reconnectMax time.Duration

	mu         sync.Mutex
	cancel     context.CancelFunc
	done       chan struct{}
	conn       *websocket.Conn
	clientID   string
	cookie     string
	generation uint64
	notices    map[string]dshEventNotice
	// created maps a just-created DSH Web session's native id to its AW session
	// id. The filesystem scan may not list that session yet when the first turn
	// asks a question, and an unmapped waterfall would be left to the DSH UI.
	created map[string]string
	// follows holds the live `session/follow` logical streams opened on the mux
	// socket (one per streaming DSH Web turn), demultiplexed by stream id.
	follows map[string]*dshAssistantStream
	// followSeq allocates logical follow stream ids.
	followSeq int
}

func newDSHRemoteEvents(runtime *Runtime) *dshRemoteEvents {
	return &dshRemoteEvents{
		runtime:      runtime,
		client:       runtime.dshWeb,
		logger:       runtime.logger,
		reconnectMin: dshEventReconnectMin,
		reconnectMax: dshEventReconnectMax,
		notices:      map[string]dshEventNotice{},
		created:      map[string]string{},
		follows:      map[string]*dshAssistantStream{},
	}
}

// Start launches the stream loop. It never blocks the caller. Repeated calls
// are no-ops while one loop runs.
func (e *dshRemoteEvents) Start(ctx context.Context) {
	e.mu.Lock()
	if e.cancel != nil {
		e.mu.Unlock()
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	e.cancel = cancel
	e.done = done
	e.mu.Unlock()
	go func() {
		defer close(done)
		e.run(runCtx)
	}()
}

// Close stops the stream and waits for the loop to release its connection and
// pending notices. It is safe to call more than once.
func (e *dshRemoteEvents) Close() {
	e.mu.Lock()
	cancel := e.cancel
	done := e.done
	conn := e.conn
	e.cancel = nil
	e.done = nil
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if conn != nil {
		_ = conn.CloseNow()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			e.logger.Warn("DSH event stream did not stop in time")
		}
	}
}

// run keeps one stream generation alive, reconnecting with backoff. Every
// generation loss cancels the notices it opened: the old DSH client generation
// can no longer accept their answers, and the Host re-delivers still-pending
// waterfalls to the next generation.
func (e *dshRemoteEvents) run(ctx context.Context) {
	backoff := e.reconnectMin
	// A Host that is simply not running must not flood the log at warning
	// level; the first failure of a streak is reported, later ones stay debug.
	failures := 0
	for {
		if ctx.Err() != nil {
			e.dropGeneration("DSH 事件流已停止")
			return
		}
		startedAt := time.Now()
		err := e.runGeneration(ctx)
		e.dropGeneration("DSH 事件流已断开，请重试")
		if ctx.Err() != nil {
			return
		}
		if time.Since(startedAt) >= dshEventStableGeneration {
			failures = 0
			backoff = e.reconnectMin
		} else {
			failures++
		}
		if err != nil {
			if failures <= 1 {
				e.logger.Warn("DSH event stream unavailable; reconnecting", "error", err, "backoff", backoff)
			} else {
				e.logger.Debug("DSH event stream still unavailable", "error", err, "backoff", backoff)
			}
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff *= 2
		if backoff > e.reconnectMax {
			backoff = e.reconnectMax
		}
	}
}

// dialMux upgrades one mux socket. The cached event cookie belongs to the Peer
// of the previous socket, which the Host disposes when that socket closes, so a
// 401/403 means exactly that stale cache: mint a fresh interactions=answer
// cookie and retry once instead of waiting a whole backoff cycle.
func (e *dshRemoteEvents) dialMux(ctx context.Context) (*websocket.Conn, string, error) {
	cookie, err := e.client.eventCookie(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("DSH event stream cookie: %w", err)
	}
	conn, resp, err := e.dialMuxWithCookie(ctx, cookie)
	if err == nil {
		return conn, cookie, nil
	}
	if resp == nil || (resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden) {
		return nil, "", fmt.Errorf("dial DSH event stream: %w", err)
	}
	e.client.invalidateEventCookie()
	cookie, err = e.client.eventCookie(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("DSH event stream cookie: %w", err)
	}
	conn, _, err = e.dialMuxWithCookie(ctx, cookie)
	if err != nil {
		return nil, "", fmt.Errorf("dial DSH event stream: %w", err)
	}
	return conn, cookie, nil
}

func (e *dshRemoteEvents) dialMuxWithCookie(ctx context.Context, cookie string) (*websocket.Conn, *http.Response, error) {
	header := http.Header{}
	header.Set("Cookie", cookie)
	// The Host/Origin fence accepts a same-authority Origin only; a loopback
	// Host header passes the independent Host fence.
	header.Set("Origin", e.client.httpOrigin())
	dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return websocket.Dial(dialCtx, e.client.wsURL(), &websocket.DialOptions{HTTPHeader: header})
}

// runGeneration dials the mux, opens the forwarded-event stream, and serves its
// frames until the carrier or the logical stream ends.
func (e *dshRemoteEvents) runGeneration(ctx context.Context) error {
	conn, cookie, err := e.dialMux(ctx)
	if err != nil {
		return err
	}
	conn.SetReadLimit(dshEventReadLimit)
	e.mu.Lock()
	e.conn = conn
	e.generation++
	generation := e.generation
	e.clientID = ""
	e.cookie = cookie
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		if e.conn == conn {
			e.conn = nil
		}
		e.mu.Unlock()
		_ = conn.CloseNow()
	}()

	openFrame, err := json.Marshal(map[string]any{
		"type": "open", "streamId": dshEventStreamID,
		"endpoint": dshEventStreamEndpoint, "payload": map[string]any{"args": map[string]any{}},
	})
	if err != nil {
		return err
	}
	writeCtx, writeCancel := context.WithTimeout(ctx, 10*time.Second)
	err = conn.Write(writeCtx, websocket.MessageText, openFrame)
	writeCancel()
	if err != nil {
		return fmt.Errorf("open DSH event stream: %w", err)
	}
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		if typ != websocket.MessageText {
			e.logger.Debug("ignoring non-text DSH mux frame", "generation", generation)
			continue
		}
		var frame dshMuxFrame
		if err := json.Unmarshal(data, &frame); err != nil {
			e.logger.Debug("ignoring malformed DSH mux frame", "error", err)
			continue
		}
		// The mux can carry several logical streams per socket; the Connector's
		// own streams are the forwarded-event stream and live session follows.
		if frame.StreamID != "" && frame.StreamID != dshEventStreamID {
			e.dispatchFollowFrame(frame)
			continue
		}
		switch frame.Type {
		case "item":
			if err := e.handleItem(generation, frame.Value); err != nil {
				e.logger.Warn("handle DSH remote event", "generation", generation, "error", err)
			}
		case "end":
			return fmt.Errorf("DSH event stream %q ended", dshEventStreamID)
		case "error":
			if frame.Error != nil {
				return fmt.Errorf("DSH event stream failed: %s: %s", frame.Error.Code, frame.Error.Message)
			}
			return fmt.Errorf("DSH event stream failed")
		default:
			e.logger.Debug("ignoring unknown DSH mux frame", "frameType", frame.Type)
		}
	}
}

func (e *dshRemoteEvents) handleItem(generation uint64, raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	var downlink dshEventDownlink
	if err := json.Unmarshal(raw, &downlink); err != nil {
		return err
	}
	switch downlink.Type {
	case "ready":
		e.mu.Lock()
		if e.generation == generation {
			e.clientID = downlink.ClientID
		}
		e.mu.Unlock()
		e.logger.Info("DSH event stream ready", "clientId", downlink.ClientID)
	case "emit":
		// Notifications are not interactions; nothing to bridge.
	case "waterfall":
		e.handleWaterfall(generation, dshWaterfall{
			Event: downlink.Event, EventID: downlink.EventID,
			AgentID: downlink.AgentID, Request: downlink.Request,
		})
	case "cancel":
		e.handleCancel(downlink.EventID)
	default:
		e.logger.Debug("ignoring unknown DSH remote event frame", "frameType", downlink.Type)
	}
	return nil
}

func (e *dshRemoteEvents) handleWaterfall(generation uint64, waterfall dshWaterfall) {
	if strings.TrimSpace(waterfall.EventID) == "" || strings.TrimSpace(waterfall.Event) == "" {
		return
	}
	sessionID, ok := e.sessionIDForAgent(waterfall.AgentID)
	if !ok {
		// No AW session shows this Agent: leave the waterfall to the DSH Web UI
		// instead of answering on the user's behalf.
		e.logger.Debug("ignoring DSH waterfall for an unknown agent",
			"event", waterfall.Event, "agentId", waterfall.AgentID)
		return
	}
	var err error
	switch waterfall.Event {
	case "user-questions/request":
		err = e.openQuestionNotice(generation, sessionID, waterfall)
	case "approval/request":
		err = e.openApprovalNotice(generation, sessionID, waterfall)
	default:
		e.logger.Debug("ignoring unsupported DSH waterfall", "event", waterfall.Event)
		return
	}
	if err != nil {
		e.logger.Warn("open DSH notice", "event", waterfall.Event, "eventId", waterfall.EventID, "session", sessionID, "error", err)
	}
}

// dshEventDedupeKey scopes a notice to one waterfall delivery. The generation
// is part of the key because a reconnect re-delivers a still-pending waterfall
// under the same eventId; the previous notice was cancelled with its stream and
// must not block the fresh one.
func dshEventDedupeKey(prefix, eventID string, generation uint64) string {
	return fmt.Sprintf("%s|%s|%d", prefix, eventID, generation)
}

func (e *dshRemoteEvents) rememberEvent(eventID string, generation uint64, noticeID string) {
	e.mu.Lock()
	e.notices[eventID] = dshEventNotice{noticeID: noticeID, generation: generation}
	e.mu.Unlock()
}

// forgetEvent drops one correlation after its answer was delivered (or the
// waterfall was cancelled). It reports whether the event still belonged to the
// given generation; a stale responder must not answer a dead stream.
func (e *dshRemoteEvents) forgetEvent(eventID string, generation uint64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	entry, ok := e.notices[eventID]
	if !ok || entry.generation != generation {
		return false
	}
	delete(e.notices, eventID)
	return true
}

// eventRegistered reports whether the event is still pending on the live
// generation, without changing it.
func (e *dshRemoteEvents) eventRegistered(eventID string, generation uint64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	entry, ok := e.notices[eventID]
	return ok && entry.generation == generation
}

// dropGeneration cancels the notices opened from the dead generation: the Host
// cannot accept their answers anymore. Waterfalls that are still pending are
// re-delivered to the next generation.
func (e *dshRemoteEvents) dropGeneration(reason string) {
	e.mu.Lock()
	pending := e.notices
	e.notices = map[string]dshEventNotice{}
	e.clientID = ""
	e.cookie = ""
	e.mu.Unlock()
	for eventID, entry := range pending {
		e.runtime.notices.Cancel(entry.noticeID, reason)
		e.logger.Info("cancelled DSH notice from a closed event stream", "eventId", eventID, "noticeId", entry.noticeID)
	}
	// Logical follow streams share the mux socket, so a generation loss ends
	// them too; their sessions keep settling through the durable scan.
	e.closeFollowStreams(reason)
}

func (e *dshRemoteEvents) handleCancel(eventID string) {
	eventID = strings.TrimSpace(eventID)
	if eventID == "" {
		return
	}
	e.mu.Lock()
	entry, ok := e.notices[eventID]
	if ok {
		delete(e.notices, eventID)
	}
	e.mu.Unlock()
	if !ok {
		return
	}
	// Another DSH client answered first; the Host cancelled our delivery. The
	// notice must disappear, and no answer may be sent from this generation.
	e.runtime.notices.Cancel(entry.noticeID, "DSH 端已取消该请求")
	e.logger.Info("DSH waterfall cancelled", "eventId", eventID, "noticeId", entry.noticeID)
}

// answerWaterfall delivers one result for a waterfall through the live
// generation's Peer. It returns nil when the generation that delivered the
// waterfall is gone: the Host treats a result from an unknown client as a
// no-op, and the next generation re-delivers the waterfall.
func (e *dshRemoteEvents) answerWaterfall(ctx context.Context, eventID string, generation uint64, outcome map[string]any) error {
	e.mu.Lock()
	current := e.generation == generation && e.clientID != "" && e.cookie != ""
	clientID, cookie := e.clientID, e.cookie
	e.mu.Unlock()
	if !current {
		e.logger.Debug("dropping answer for a closed DSH event stream", "eventId", eventID)
		return nil
	}
	result := map[string]any{"clientId": clientID, "eventId": eventID, "outcome": outcome}
	if err := e.client.callWithCookie(ctx, cookie, dshEventResultEndpoint, result, nil); err != nil {
		return fmt.Errorf("answer DSH waterfall: %w", err)
	}
	return nil
}

func dshResultOutcome(value any) map[string]any {
	return map[string]any{"kind": "result", "value": value}
}

func dshRejectedOutcome(name, message, code string) map[string]any {
	return map[string]any{
		"kind": "rejected",
		"error": map[string]any{
			"name": name, "message": message, "code": code,
		},
	}
}

// dshAnswerContext bounds one answer delivery: a notice responder must be safe
// to call after the turn that opened it is gone.
func dshAnswerContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), dshEventAnswerTimeout)
}

type dshAskUserQuestionOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

type dshAskUserQuestion struct {
	ID          string                     `json:"id"`
	Header      string                     `json:"header,omitempty"`
	Question    string                     `json:"question"`
	Detail      string                     `json:"detail,omitempty"`
	Options     []dshAskUserQuestionOption `json:"options,omitempty"`
	MultiSelect bool                       `json:"multiSelect,omitempty"`
}

type dshUserQuestionsRequest struct {
	Questions []json.RawMessage `json:"questions"`
}

// questionFields projects the DSH questions into the codex-style field list the
// existing question clients already render.
func dshQuestionFields(questions []dshAskUserQuestion) []any {
	fields := make([]any, 0, len(questions))
	for _, question := range questions {
		label := strings.TrimSpace(question.Header)
		if label == "" {
			label = strings.TrimSpace(question.Question)
		}
		field := map[string]any{"name": question.ID, "label": label, "type": "input", "required": true}
		if len(question.Options) > 0 {
			options := make([]any, 0, len(question.Options))
			for _, option := range question.Options {
				options = append(options, map[string]any{
					"value": option.Label, "label": option.Label, "description": option.Description,
				})
			}
			field["type"] = "select"
			field["options"] = options
		}
		fields = append(fields, field)
	}
	return fields
}

func dshDecodeQuestions(raw []json.RawMessage) ([]dshAskUserQuestion, []any, error) {
	questions := make([]dshAskUserQuestion, 0, len(raw))
	details := make([]any, 0, len(raw))
	for _, item := range raw {
		var question dshAskUserQuestion
		if err := json.Unmarshal(item, &question); err != nil {
			return nil, nil, fmt.Errorf("decode DSH question: %w", err)
		}
		var detail any
		if err := json.Unmarshal(item, &detail); err != nil {
			return nil, nil, fmt.Errorf("decode DSH question detail: %w", err)
		}
		questions = append(questions, question)
		details = append(details, detail)
	}
	return questions, details, nil
}

// sessionIDForAgent maps a DSH Agent id to the AW session whose timeline can
// show its notices. Sessions just created through the Connector are remembered
// until the filesystem scan lists them.
func (e *dshRemoteEvents) sessionIDForAgent(agentID string) (string, bool) {
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		return "", false
	}
	if sessionID, ok := e.runtime.dshEventSessionID(agentID); ok {
		e.mu.Lock()
		delete(e.created, agentID)
		e.mu.Unlock()
		return sessionID, true
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	sessionID, ok := e.created[agentID]
	return sessionID, ok
}

// rememberCreatedSession pins the native/AW session pair of a session the
// Connector just created in DSH Web. The next scan replaces it.
func (e *dshRemoteEvents) rememberCreatedSession(nativeID, sessionID string) {
	nativeID, sessionID = strings.TrimSpace(nativeID), strings.TrimSpace(sessionID)
	if nativeID == "" || sessionID == "" {
		return
	}
	e.mu.Lock()
	if e.created == nil {
		e.created = map[string]string{}
	}
	e.created[nativeID] = sessionID
	e.mu.Unlock()
}

// rememberDSHWebCreatedSession is the Runtime entry point used by the DSH Web
// create path; it is a no-op without the remote-event bridge.
func (r *Runtime) rememberDSHWebCreatedSession(nativeID, sessionID string) {
	if r.dshEvents != nil {
		r.dshEvents.rememberCreatedSession(nativeID, sessionID)
	}
}

func (e *dshRemoteEvents) openQuestionNotice(generation uint64, sessionID string, waterfall dshWaterfall) error {
	var request dshUserQuestionsRequest
	if err := json.Unmarshal(waterfall.Request, &request); err != nil {
		return fmt.Errorf("decode user-questions request: %w", err)
	}
	if len(request.Questions) == 0 {
		return nil
	}
	questions, detailQuestions, err := dshDecodeQuestions(request.Questions)
	if err != nil {
		return err
	}
	title := "需要你的确认"
	for _, question := range questions {
		if header := strings.TrimSpace(question.Header); header != "" {
			title = header
			break
		}
	}
	body := strings.TrimSpace(questions[0].Question)
	if body == "" {
		body = strings.TrimSpace(questions[0].Detail)
	}
	details := map[string]any{
		"source": "dsh", "eventId": waterfall.EventID, "agentId": waterfall.AgentID,
		"questions": detailQuestions, "fields": dshQuestionFields(questions),
	}
	snapshot, err := e.runtime.notices.Open(NoticeOpen{
		SessionID: sessionID, Kind: NoticeKindQuestion, Title: title, Body: body,
		// The client-side contract is a single synthetic submit option; the
		// responseJson object carries the answers (see dshQuestionAnswerValue).
		Options:   []NoticeOption{{ID: "submit", Label: "提交", Style: "primary"}},
		Details:   details,
		DedupeKey: dshEventDedupeKey("dsh-question", waterfall.EventID, generation),
		TTL:       dshQuestionNoticeTTL,
		Respond: func(_ context.Context, decision NoticeDecision) error {
			if decision.Cancelled || decision.TimedOut {
				return e.finishQuestionWithoutAnswer(waterfall.EventID, generation, decision.TimedOut)
			}
			if decision.OptionID != "submit" {
				return noticeCommandError("invalid_option", "question notice only supports submit")
			}
			value, err := dshQuestionAnswerValue(questions, decision.ResponseJSON)
			if err != nil {
				return err
			}
			answerCtx, cancel := dshAnswerContext()
			defer cancel()
			if err := e.answerWaterfall(answerCtx, waterfall.EventID, generation, dshResultOutcome(value)); err != nil {
				return err
			}
			e.forgetEvent(waterfall.EventID, generation)
			return nil
		},
	})
	if err != nil {
		return err
	}
	e.rememberEvent(waterfall.EventID, generation, snapshot.NoticeID)
	e.logger.Info("DSH question notice opened",
		"session", sessionID, "eventId", waterfall.EventID, "noticeId", snapshot.NoticeID,
		"questions", len(questions))
	return nil
}

func (e *dshRemoteEvents) finishQuestionWithoutAnswer(eventID string, generation uint64, timedOut bool) error {
	// A Host cancel frame already settled this waterfall and dropped the
	// correlation; only an expired notice still needs a rejecting answer.
	if !e.eventRegistered(eventID, generation) {
		return nil
	}
	code, message := "ASK_CANCELLED", dshQuestionCancelMessage
	if timedOut {
		code, message = "ASK_TIMED_OUT", dshQuestionTimeoutMessage
	}
	answerCtx, cancel := dshAnswerContext()
	defer cancel()
	err := e.answerWaterfall(answerCtx, eventID, generation, dshRejectedOutcome("UserQuestionError", message, code))
	e.forgetEvent(eventID, generation)
	return err
}

// dshQuestionAnswerValue converts the client's provider-neutral answer object
// `{questionId: label | [label...], "custom:<questionId>": text}` into DSH's
// AskUserQuestionAnswer. Every question of the request gets one answer item so
// a skipped question travels as an empty selection.
func dshQuestionAnswerValue(questions []dshAskUserQuestion, responseJSON string) (map[string]any, error) {
	var response map[string]json.RawMessage
	if err := json.Unmarshal([]byte(responseJSON), &response); err != nil || response == nil {
		return nil, noticeCommandError("invalid_payload", "question responseJson must be a JSON object")
	}
	byID := make(map[string]*dshAskUserQuestion, len(questions))
	order := make([]string, 0, len(questions))
	for index := range questions {
		byID[questions[index].ID] = &questions[index]
		order = append(order, questions[index].ID)
	}
	selected := map[string][]string{}
	custom := map[string]string{}
	for key, raw := range response {
		if strings.HasPrefix(key, "custom:") {
			questionID := strings.TrimPrefix(key, "custom:")
			question, ok := byID[questionID]
			if !ok || question == nil {
				return nil, noticeCommandError("invalid_payload", "question response contains an unknown question id")
			}
			var text string
			if err := json.Unmarshal(raw, &text); err != nil {
				return nil, noticeCommandError("invalid_payload", "a custom question answer must be a string")
			}
			if strings.TrimSpace(text) != "" {
				custom[questionID] = text
			}
			continue
		}
		question, ok := byID[key]
		if !ok || question == nil {
			return nil, noticeCommandError("invalid_payload", "question response contains an unknown question id")
		}
		labels, err := dshQuestionLabels(raw)
		if err != nil {
			return nil, err
		}
		if err := dshValidateQuestionLabels(question, labels); err != nil {
			return nil, err
		}
		selected[key] = labels
	}
	answers := make([]any, 0, len(order))
	for _, id := range order {
		labels := selected[id]
		if labels == nil {
			labels = []string{}
		}
		item := map[string]any{"id": id, "selected": labels}
		if text, ok := custom[id]; ok {
			item["custom"] = text
		}
		answers = append(answers, item)
	}
	return map[string]any{"answers": answers}, nil
}

func dshQuestionLabels(raw json.RawMessage) ([]string, error) {
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		if strings.TrimSpace(single) == "" {
			return nil, nil
		}
		return []string{single}, nil
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err == nil {
		labels := make([]string, 0, len(many))
		for _, label := range many {
			if strings.TrimSpace(label) != "" {
				labels = append(labels, label)
			}
		}
		return labels, nil
	}
	return nil, noticeCommandError("invalid_payload", "question answers must be strings or arrays of strings")
}

func dshValidateQuestionLabels(question *dshAskUserQuestion, labels []string) error {
	if len(labels) == 0 {
		return nil
	}
	if !question.MultiSelect && len(labels) > 1 {
		return noticeCommandError("invalid_payload", "a single-select question accepts one selected label")
	}
	for _, label := range labels {
		found := false
		for _, option := range question.Options {
			if option.Label == label {
				found = true
				break
			}
		}
		if !found {
			return noticeCommandError("invalid_payload", "question answer names an option the request did not offer")
		}
	}
	return nil
}

type dshApprovalRequest struct {
	ToolName      string            `json:"toolName"`
	CallID        string            `json:"callId,omitempty"`
	Reason        string            `json:"reason,omitempty"`
	DisplayReason map[string]string `json:"displayReason,omitempty"`
}

// dshApprovalReason picks the human-readable reason, preferring the raw reason
// and falling back to the localized display copy.
func dshApprovalReason(request dshApprovalRequest) string {
	if reason := strings.TrimSpace(request.Reason); reason != "" {
		return reason
	}
	for _, locale := range []string{"zh", "en"} {
		if text := strings.TrimSpace(request.DisplayReason[locale]); text != "" {
			return text
		}
	}
	return ""
}

func (e *dshRemoteEvents) openApprovalNotice(generation uint64, sessionID string, waterfall dshWaterfall) error {
	var request dshApprovalRequest
	if err := json.Unmarshal(waterfall.Request, &request); err != nil {
		// signal/agent are projected out of the wire request, but a malformed
		// request must not break the frame loop.
		return fmt.Errorf("decode approval request: %w", err)
	}
	toolName := strings.TrimSpace(request.ToolName)
	title := "需要批准"
	if toolName != "" {
		title = "需要批准：" + toolName
	}
	body := dshApprovalReason(request)
	details := map[string]any{
		"source": "dsh", "eventId": waterfall.EventID, "agentId": waterfall.AgentID,
		"toolName": toolName, "reason": body,
	}
	if request.CallID != "" {
		details["callId"] = request.CallID
	}
	snapshot, err := e.runtime.notices.Open(NoticeOpen{
		SessionID: sessionID, Kind: "approval", Title: title, Body: body,
		Options:   []NoticeOption{{ID: "approve", Label: "允许"}, {ID: "reject", Label: "拒绝"}},
		Details:   details,
		DedupeKey: dshEventDedupeKey("dsh-approval", waterfall.EventID, generation),
		TTL:       dshApprovalNoticeTTL,
		Respond: func(_ context.Context, decision NoticeDecision) error {
			outcome := "cancelled"
			if !decision.Cancelled && !decision.TimedOut {
				switch decision.OptionID {
				case "approve":
					outcome = "allowed-once"
				case "reject":
					outcome = "rejected"
				default:
					return noticeCommandError("invalid_option", "approval notice only supports approve or reject")
				}
			} else if !e.eventRegistered(waterfall.EventID, generation) {
				// The Host already settled this waterfall (another client
				// answered); a cancelled notice needs no answer.
				return nil
			}
			answerCtx, cancel := dshAnswerContext()
			defer cancel()
			if err := e.answerWaterfall(answerCtx, waterfall.EventID, generation, dshResultOutcome(outcome)); err != nil {
				return err
			}
			e.forgetEvent(waterfall.EventID, generation)
			return nil
		},
	})
	if err != nil {
		return err
	}
	e.rememberEvent(waterfall.EventID, generation, snapshot.NoticeID)
	e.logger.Info("DSH approval notice opened",
		"session", sessionID, "eventId", waterfall.EventID, "noticeId", snapshot.NoticeID,
		"toolName", toolName)
	return nil
}

// dshEventSessionID maps a DSH Agent id (equal to the DSH session id) to the AW
// session id that can display its notices. Native ids are matched first; an
// Agent whose id is itself an AW session id is matched as a fallback.
func (r *Runtime) dshEventSessionID(agentID string) (string, bool) {
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		return "", false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, session := range r.scan.Sessions {
		if session != nil && strings.TrimSpace(session.NativeSessionID) == agentID {
			return session.SessionID, true
		}
	}
	for _, session := range r.scan.Sessions {
		if session != nil && session.SessionID == agentID {
			return session.SessionID, true
		}
	}
	// Sessions added by a direct upsert may be missing from the slice.
	for _, session := range r.scan.ByID {
		if session != nil && (strings.TrimSpace(session.NativeSessionID) == agentID || session.SessionID == agentID) {
			return session.SessionID, true
		}
	}
	return "", false
}

// dshEventApprovalsAvailable reports whether the DSH remote-event bridge is
// configured. It is the adapter fallback for the notice.respond capability gate:
// DSH sessions never advertise the CLI "approve" capability, yet their
// question and approval notices are answerable through this bridge.
func (r *Runtime) dshEventApprovalsAvailable() bool {
	return r.dshEvents != nil
}

// startDSHRemoteEvents starts the remote-event stream for the lifetime of the
// Connector run. It is a no-op when DSH Web is not configured.
func (r *Runtime) startDSHRemoteEvents(ctx context.Context) {
	if r.dshEvents != nil {
		r.dshEvents.Start(ctx)
	}
}

func (r *Runtime) stopDSHRemoteEvents() {
	if r.dshEvents != nil {
		r.dshEvents.Close()
	}
}
