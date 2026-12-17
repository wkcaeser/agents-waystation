package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// dshEventsFake is a hermetic DSH Web host: it serves the launch-token
// exchange, upgrades /api/remote.mux to a WebSocket that speaks the forwarded
// event protocol, and records the $events/result RPCs the Connector posts.
type dshEventsFake struct {
	mu              sync.Mutex
	connectQueries  []string
	cookieSeq       int
	staleCookies    map[string]struct{}
	acceptedCookies []string
	results         []map[string]any
	resultCookies   []string
	conns           []*dshEventsFakeConn
	opened          chan map[string]any
	// follows carries every open frame received after the first one, so tests
	// can drive the logical `session/follow` streams opened on the same socket.
	followOpens chan map[string]any
}

// dshEventsFakeConn is one accepted mux socket. Frames are pushed to the
// latest connection so a dropped generation cannot consume frames meant for
// its replacement.
type dshEventsFakeConn struct {
	ws     *websocket.Conn
	cookie string
	frames chan any
	done   chan struct{}
}

func newDSHEventsFake(t *testing.T) (*dshEventsFake, Config) {
	t.Helper()
	fake := &dshEventsFake{
		opened:       make(chan map[string]any, 16),
		followOpens:  make(chan map[string]any, 16),
		staleCookies: map[string]struct{}{},
	}
	server := httptest.NewServer(http.HandlerFunc(fake.handle))
	t.Cleanup(server.Close)
	home := t.TempDir()
	logPath := filepath.Join(home, "web.log")
	if err := os.WriteFile(logPath, []byte("dsh web: "+server.URL+"/?token=test-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return fake, Config{DSHHome: home, DSHWebURL: server.URL, DSHWebTokenLog: logPath, WorkspaceRoots: []string{home}}
}

func (f *dshEventsFake) handle(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/connect":
		f.mu.Lock()
		f.connectQueries = append(f.connectQueries, r.URL.RawQuery)
		f.mu.Unlock()
		if r.URL.Query().Get("token") != "test-token" {
			http.Error(w, "bad token", http.StatusUnauthorized)
			return
		}
		// Every exchange mints a distinct operator cookie, like the real Host. A
		// socket close disposes that Peer, so its cookie becomes stale.
		f.mu.Lock()
		f.cookieSeq++
		cookie := fmt.Sprintf("dsh-auth-events=peer-%d", f.cookieSeq)
		f.mu.Unlock()
		w.Header().Set("Set-Cookie", cookie+"; Path=/; HttpOnly")
		w.WriteHeader(http.StatusFound)
	case dshEventMuxPath:
		f.serveMux(w, r)
	case "/api/" + dshEventResultEndpoint:
		f.recordResult(r)
		_, _ = io.WriteString(w, `{"type":"server-response","rpcId":"x","result":{"ok":true}}`)
	default:
		http.NotFound(w, r)
	}
}

func (f *dshEventsFake) serveMux(w http.ResponseWriter, r *http.Request) {
	cookie := r.Header.Get("Cookie")
	f.mu.Lock()
	_, stale := f.staleCookies[cookie]
	if !stale {
		f.acceptedCookies = append(f.acceptedCookies, cookie)
	}
	f.mu.Unlock()
	if stale {
		// The Host rejects a cookie whose Peer was disposed with the old socket.
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	registered := &dshEventsFakeConn{ws: conn, cookie: cookie, frames: make(chan any, 32), done: make(chan struct{})}
	f.mu.Lock()
	f.conns = append(f.conns, registered)
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.staleCookies[registered.cookie] = struct{}{}
		f.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	typ, data, err := conn.Read(ctx)
	if err != nil || typ != websocket.MessageText {
		return
	}
	var open map[string]any
	if err := json.Unmarshal(data, &open); err != nil {
		return
	}
	select {
	case f.opened <- open:
	default:
	}
	ready := map[string]any{"type": "item", "streamId": dshEventStreamID, "value": map[string]any{
		"type": "ready", "clientId": "client-1", "host": map[string]any{"home": "/home/user"},
	}}
	if err := f.writeFrame(ctx, conn, ready); err != nil {
		return
	}
	// Every later logical stream (session follows) opens with another client
	// frame on the same socket; record them so tests can address the streams.
	go func() {
		for {
			typ, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			if typ != websocket.MessageText {
				continue
			}
			var open map[string]any
			if json.Unmarshal(data, &open) != nil {
				continue
			}
			select {
			case f.followOpens <- open:
			default:
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-registered.done:
			return
		case frame := <-registered.frames:
			if err := f.writeFrame(ctx, conn, frame); err != nil {
				return
			}
		}
	}
}

func (f *dshEventsFake) writeFrame(ctx context.Context, conn *websocket.Conn, frame any) error {
	data, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return conn.Write(writeCtx, websocket.MessageText, data)
}

func (f *dshEventsFake) recordResult(r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return
	}
	var envelope struct {
		Type    string `json:"type"`
		Method  string `json:"method"`
		Payload struct {
			Args map[string]any `json:"args"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil || envelope.Method != dshEventResultEndpoint {
		return
	}
	f.mu.Lock()
	f.results = append(f.results, envelope.Payload.Args)
	f.resultCookies = append(f.resultCookies, r.Header.Get("Cookie"))
	f.mu.Unlock()
}

func (f *dshEventsFake) waitOpen(t *testing.T) map[string]any {
	t.Helper()
	select {
	case open := <-f.opened:
		return open
	case <-time.After(5 * time.Second):
		t.Fatal("DSH event stream never opened")
		return nil
	}
}

// waitFollowOpen returns the next logical-stream open frame received on the
// accepted mux socket after the forwarded-event stream.
func (f *dshEventsFake) waitFollowOpen(t *testing.T) map[string]any {
	t.Helper()
	select {
	case open := <-f.followOpens:
		return open
	case <-time.After(5 * time.Second):
		t.Fatal("DSH follow stream never opened")
		return nil
	}
}

func (f *dshEventsFake) push(t *testing.T, frame any) {
	t.Helper()
	f.mu.Lock()
	if len(f.conns) == 0 {
		f.mu.Unlock()
		t.Fatal("no DSH event stream connection to push to")
	}
	conn := f.conns[len(f.conns)-1]
	f.mu.Unlock()
	select {
	case conn.frames <- frame:
	case <-time.After(5 * time.Second):
		t.Fatal("DSH event stream did not accept a frame")
	}
}

func (f *dshEventsFake) waitResult(t *testing.T) (map[string]any, string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		if len(f.results) > 0 {
			result, cookie := f.results[0], f.resultCookies[0]
			f.mu.Unlock()
			return result, cookie
		}
		f.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("DSH event result was never posted")
	return nil, ""
}

func (f *dshEventsFake) resultCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.results)
}

func (f *dshEventsFake) connectionCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.conns)
}

func (f *dshEventsFake) dropConnections() {
	f.mu.Lock()
	conns := append([]*dshEventsFakeConn(nil), f.conns...)
	f.mu.Unlock()
	for _, conn := range conns {
		select {
		case <-conn.done:
		default:
			close(conn.done)
		}
		_ = conn.ws.CloseNow()
	}
}

// lastAcceptedCookie is the cookie of the newest accepted mux socket.
func (f *dshEventsFake) lastAcceptedCookie() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.acceptedCookies) == 0 {
		return ""
	}
	return f.acceptedCookies[len(f.acceptedCookies)-1]
}

// waitsForActions reports the interactions declarations the fake minted
// cookies for, in token-exchange order.
func (f *dshEventsFake) waitsForActions() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	queries := append([]string(nil), f.connectQueries...)
	return queries
}

func startDSHEventsStream(t *testing.T, fake *dshEventsFake, runtime *Runtime) {
	t.Helper()
	if runtime.dshEvents == nil {
		t.Fatal("runtime has no DSH event stream")
	}
	runtime.dshEvents.reconnectMin = 10 * time.Millisecond
	runtime.dshEvents.reconnectMax = 40 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	runtime.dshEvents.Start(ctx)
	t.Cleanup(func() {
		cancel()
		runtime.dshEvents.Close()
	})
	open := fake.waitOpen(t)
	if open["type"] != "open" || open["streamId"] != dshEventStreamID || open["endpoint"] != dshEventStreamEndpoint {
		t.Fatalf("open frame = %#v", open)
	}
	waitDSHStreamReady(t, runtime)
}

func waitDSHStreamReady(t *testing.T, runtime *Runtime) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		runtime.dshEvents.mu.Lock()
		ready := runtime.dshEvents.clientID != ""
		runtime.dshEvents.mu.Unlock()
		if ready {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("DSH event stream never became ready")
}

func waitOpenNotice(t *testing.T, runtime *Runtime, sessionID string) NoticeSnapshot {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, snapshot := range runtime.notices.SessionSnapshots(sessionID) {
			if snapshot.Status == NoticeStatusOpen {
				return snapshot
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no open notice for session %s", sessionID)
	return NoticeSnapshot{}
}

func waitNoticeStatus(t *testing.T, runtime *Runtime, sessionID, noticeID, status string) NoticeSnapshot {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if snapshot, ok := runtime.notices.Snapshot(noticeID); ok && snapshot.Status == status {
			return snapshot
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("notice %s never reached status %q", noticeID, status)
	return NoticeSnapshot{}
}

func waitConnectionCount(t *testing.T, fake *dshEventsFake, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if fake.connectionCount() >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("DSH event stream never reached %d connections", want)
}

// respondDSHNotice answers a notice through the real notice.respond command, so
// the test also covers the capability gate that decides whether a DSH session
// may answer interactive notices at all.
func respondDSHNotice(t *testing.T, runtime *Runtime, sessionID string, notice NoticeSnapshot, optionID, responseJSON string) {
	t.Helper()
	payload := fmt.Sprintf(`{"noticeId":%q,"noticeRevision":%d,"optionId":%q,"responseJson":%q}`,
		notice.NoticeID, notice.Revision, optionID, responseJSON)
	state, raw, err := runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-notice-" + notice.NoticeID, SessionId: sessionID,
		Kind: "notice.respond", PayloadJson: payload,
	})
	if err != nil {
		t.Fatalf("notice.respond: %v", err)
	}
	if state != "succeeded" {
		t.Fatalf("notice.respond state = %q raw = %s", state, raw)
	}
}

func mustJSON(t *testing.T, raw string) any {
	t.Helper()
	var value any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		t.Fatalf("invalid test JSON: %v", err)
	}
	return value
}

func assertJSONEqual(t *testing.T, want string, got any) {
	t.Helper()
	var wantValue any
	if err := json.Unmarshal([]byte(want), &wantValue); err != nil {
		t.Fatalf("invalid expected JSON: %v", err)
	}
	wantBytes, err := json.Marshal(wantValue)
	if err != nil {
		t.Fatal(err)
	}
	gotBytes, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if string(wantBytes) != string(gotBytes) {
		t.Fatalf("wire value\n want: %s\n  got: %s", wantBytes, gotBytes)
	}
}

func dshWaterfallFrame(event, eventID, agentID string, request any) map[string]any {
	return map[string]any{"type": "item", "streamId": dshEventStreamID, "value": map[string]any{
		"type": "waterfall", "event": event, "eventId": eventID, "agentId": agentID, "request": request,
	}}
}

func dshCancelFrame(eventID string) map[string]any {
	return map[string]any{"type": "item", "streamId": dshEventStreamID, "value": map[string]any{
		"type": "cancel", "eventId": eventID,
	}}
}

const dshQuestionRequestJSON = `{"questions":[{"id":"scope","header":"确认清理范围","question":"清理哪些内容？",` +
	`"detail":"选中的缓存会被删除","options":[{"label":"缓存","description":"仅清理缓存"},` +
	`{"label":"日志","description":"仅清理日志"}]}],"wait":{"callId":"call_1","timed":true}}`

func TestDSHEventsQuestionWaterfallAnswers(t *testing.T) {
	fake, cfg := newDSHEventsFake(t)
	runtime := dshWebTestRuntime(t, cfg)
	startDSHEventsStream(t, fake, runtime)

	fake.push(t, dshWaterfallFrame("user-questions/request", "evt-question", "session-native-1",
		mustJSON(t, dshQuestionRequestJSON)))
	notice := waitOpenNotice(t, runtime, "dsh-session-1")
	if notice.Kind != NoticeKindQuestion {
		t.Fatalf("kind = %q, want question", notice.Kind)
	}
	if notice.Title != "确认清理范围" || notice.Body != "清理哪些内容？" {
		t.Fatalf("title/body = %q / %q", notice.Title, notice.Body)
	}
	if len(notice.Options) != 1 || notice.Options[0].ID != "submit" || notice.Options[0].Label != "提交" {
		t.Fatalf("options = %#v", notice.Options)
	}
	if notice.Details["source"] != "dsh" || notice.Details["eventId"] != "evt-question" {
		t.Fatalf("details = %#v", notice.Details)
	}
	questions, _ := notice.Details["questions"].([]any)
	if len(questions) != 1 {
		t.Fatalf("details.questions = %#v", notice.Details["questions"])
	}
	if question, _ := questions[0].(map[string]any); question["id"] != "scope" || question["header"] != "确认清理范围" {
		t.Fatalf("details.questions[0] = %#v", questions[0])
	}
	fields, _ := notice.Details["fields"].([]any)
	if len(fields) != 1 {
		t.Fatalf("details.fields = %#v", notice.Details["fields"])
	}
	if field, _ := fields[0].(map[string]any); field["name"] != "scope" || field["type"] != "select" {
		t.Fatalf("details.fields[0] = %#v", fields[0])
	}

	respondDSHNotice(t, runtime, "dsh-session-1", notice, "submit", `{"scope":"缓存"}`)
	result, cookie := fake.waitResult(t)
	if cookie == "" || cookie != fake.lastAcceptedCookie() {
		t.Fatalf("result cookie = %q, want the accepted event-stream cookie %q", cookie, fake.lastAcceptedCookie())
	}
	assertJSONEqual(t, `{"clientId":"client-1","eventId":"evt-question","outcome":{"kind":"result",`+
		`"value":{"answers":[{"id":"scope","selected":["缓存"]}]}}}`, result)
	queries := fake.waitsForActions()
	if len(queries) == 0 || !strings.Contains(queries[0], "interactions=answer") {
		t.Fatalf("connect exchange = %#v, want interactions=answer", queries)
	}
}

func TestDSHEventsApprovalWaterfallAnswers(t *testing.T) {
	fake, cfg := newDSHEventsFake(t)
	runtime := dshWebTestRuntime(t, cfg)
	startDSHEventsStream(t, fake, runtime)

	fake.push(t, dshWaterfallFrame("approval/request", "evt-approval", "session-native-1",
		mustJSON(t, `{"toolName":"bash","callId":"call-9","reason":"run the test suite"}`)))
	notice := waitOpenNotice(t, runtime, "dsh-session-1")
	if notice.Kind != "approval" || notice.Title != "需要批准：bash" || notice.Body != "run the test suite" {
		t.Fatalf("notice = %+v", notice)
	}
	if len(notice.Options) != 2 || notice.Options[0].ID != "approve" || notice.Options[1].ID != "reject" {
		t.Fatalf("options = %#v", notice.Options)
	}
	if notice.Details["toolName"] != "bash" || notice.Details["eventId"] != "evt-approval" {
		t.Fatalf("details = %#v", notice.Details)
	}
	respondDSHNotice(t, runtime, "dsh-session-1", notice, "approve", "")
	result, _ := fake.waitResult(t)
	assertJSONEqual(t, `{"clientId":"client-1","eventId":"evt-approval","outcome":{"kind":"result","value":"allowed-once"}}`, result)
}

func TestDSHEventsApprovalRejectAnswersRejected(t *testing.T) {
	fake, cfg := newDSHEventsFake(t)
	runtime := dshWebTestRuntime(t, cfg)
	startDSHEventsStream(t, fake, runtime)

	fake.push(t, dshWaterfallFrame("approval/request", "evt-reject", "session-native-1",
		mustJSON(t, `{"toolName":"bash","reason":"run the test suite"}`)))
	notice := waitOpenNotice(t, runtime, "dsh-session-1")
	respondDSHNotice(t, runtime, "dsh-session-1", notice, "reject", "")
	result, _ := fake.waitResult(t)
	assertJSONEqual(t, `{"clientId":"client-1","eventId":"evt-reject","outcome":{"kind":"result","value":"rejected"}}`, result)
}

func TestDSHEventsCancelFrameCancelsNotice(t *testing.T) {
	fake, cfg := newDSHEventsFake(t)
	runtime := dshWebTestRuntime(t, cfg)
	startDSHEventsStream(t, fake, runtime)

	fake.push(t, dshWaterfallFrame("user-questions/request", "evt-cancel", "session-native-1",
		mustJSON(t, dshQuestionRequestJSON)))
	notice := waitOpenNotice(t, runtime, "dsh-session-1")
	fake.push(t, dshCancelFrame("evt-cancel"))
	cancelled := waitNoticeStatus(t, runtime, "dsh-session-1", notice.NoticeID, NoticeStatusCancelled)
	if !strings.Contains(cancelled.Body, "DSH") {
		t.Fatalf("cancelled body = %q", cancelled.Body)
	}
	time.Sleep(100 * time.Millisecond)
	if got := fake.resultCount(); got != 0 {
		t.Fatalf("a cancelled waterfall must not be answered; %d results posted", got)
	}
}

func TestDSHEventsUnknownAgentIsIgnored(t *testing.T) {
	fake, cfg := newDSHEventsFake(t)
	runtime := dshWebTestRuntime(t, cfg)
	startDSHEventsStream(t, fake, runtime)

	fake.push(t, dshWaterfallFrame("user-questions/request", "evt-unknown", "agent-not-ours",
		mustJSON(t, dshQuestionRequestJSON)))
	fake.push(t, dshWaterfallFrame("user-questions/request", "evt-known", "session-native-1",
		mustJSON(t, dshQuestionRequestJSON)))
	notice := waitOpenNotice(t, runtime, "dsh-session-1")
	// Frames are handled in order, so the known waterfall was processed.
	if notice.Details["eventId"] != "evt-known" {
		t.Fatalf("eventId = %v, want evt-known", notice.Details["eventId"])
	}
	if snapshots := runtime.notices.SessionSnapshots("dsh-session-1"); len(snapshots) != 1 {
		t.Fatalf("unknown agent must not open a notice; snapshots = %d", len(snapshots))
	}
	time.Sleep(100 * time.Millisecond)
	if got := fake.resultCount(); got != 0 {
		t.Fatalf("no waterfall may be answered before the user decides; %d results posted", got)
	}
}

func TestDSHEventsGenerationLossCancelsAndRedeliveryReopens(t *testing.T) {
	fake, cfg := newDSHEventsFake(t)
	runtime := dshWebTestRuntime(t, cfg)
	startDSHEventsStream(t, fake, runtime)

	fake.push(t, dshWaterfallFrame("user-questions/request", "evt-retry", "session-native-1",
		mustJSON(t, dshQuestionRequestJSON)))
	first := waitOpenNotice(t, runtime, "dsh-session-1")
	fake.dropConnections()
	waitNoticeStatus(t, runtime, "dsh-session-1", first.NoticeID, NoticeStatusCancelled)

	waitConnectionCount(t, fake, 2)
	fake.waitOpen(t)
	waitDSHStreamReady(t, runtime)
	// The old cookie's Peer was disposed with its socket, so the stream minted a
	// fresh interactions=answer cookie instead of failing the first dial.
	if got := len(fake.waitsForActions()); got < 2 {
		t.Fatalf("token exchanges = %d, want at least 2 (one per generation)", got)
	}
	// The Host re-delivers the still-pending waterfall to the new generation.
	fake.push(t, dshWaterfallFrame("user-questions/request", "evt-retry", "session-native-1",
		mustJSON(t, dshQuestionRequestJSON)))
	second := waitOpenNotice(t, runtime, "dsh-session-1")
	if second.NoticeID == first.NoticeID {
		t.Fatalf("a re-delivered waterfall must open a fresh notice, got the cancelled %s", second.NoticeID)
	}
}

func TestDSHEventSessionMapping(t *testing.T) {
	_, cfg := newDSHEventsFake(t)
	runtime := dshWebTestRuntime(t, cfg)
	if sessionID, ok := runtime.dshEventSessionID("session-native-1"); !ok || sessionID != "dsh-session-1" {
		t.Fatalf("native id mapping = %q, %v", sessionID, ok)
	}
	if sessionID, ok := runtime.dshEventSessionID("dsh-session-1"); !ok || sessionID != "dsh-session-1" {
		t.Fatalf("session id fallback = %q, %v", sessionID, ok)
	}
	if _, ok := runtime.dshEventSessionID("agent-not-ours"); ok {
		t.Fatal("unknown agent must not map to a session")
	}
	if _, ok := runtime.dshEventSessionID(""); ok {
		t.Fatal("an empty agent id must not map to a session")
	}
	// Sessions upserted without being present in the slice still map.
	runtime.scan.Sessions = nil
	if sessionID, ok := runtime.dshEventSessionID("session-native-1"); !ok || sessionID != "dsh-session-1" {
		t.Fatalf("ByID mapping = %q, %v", sessionID, ok)
	}
}

func TestDSHEventsCreatedSessionMapping(t *testing.T) {
	fake, cfg := newDSHEventsFake(t)
	runtime := dshWebTestRuntime(t, cfg)
	startDSHEventsStream(t, fake, runtime)

	// A session created through the Connector may not be in the filesystem
	// scan yet when its first turn asks a question.
	runtime.rememberDSHWebCreatedSession("agent-new", "dsh-session-new")
	fake.push(t, dshWaterfallFrame("user-questions/request", "evt-new", "agent-new",
		mustJSON(t, dshQuestionRequestJSON)))
	notice := waitOpenNotice(t, runtime, "dsh-session-new")
	if notice.Kind != NoticeKindQuestion {
		t.Fatalf("kind = %q", notice.Kind)
	}
	// Once the scan knows the session, the pinned mapping is dropped.
	session := &ParsedSession{SessionID: "dsh-session-new", NativeSessionID: "agent-new", HarnessKind: "dsh"}
	runtime.mu.Lock()
	runtime.scan.ByID[session.SessionID] = session
	runtime.scan.Sessions = append(runtime.scan.Sessions, session)
	runtime.mu.Unlock()
	if sessionID, ok := runtime.dshEvents.sessionIDForAgent("agent-new"); !ok || sessionID != "dsh-session-new" {
		t.Fatalf("scan mapping = %q, %v", sessionID, ok)
	}
	runtime.dshEvents.mu.Lock()
	_, pinned := runtime.dshEvents.created["agent-new"]
	runtime.dshEvents.mu.Unlock()
	if pinned {
		t.Fatal("scan mapping must replace the pinned session")
	}
}

func TestDSHQuestionAnswerValue(t *testing.T) {
	questions := []dshAskUserQuestion{
		{ID: "scope", Question: "清理哪些内容？", Options: []dshAskUserQuestionOption{{Label: "缓存"}, {Label: "日志"}}},
		{ID: "multi", Question: "选择多个", MultiSelect: true, Options: []dshAskUserQuestionOption{{Label: "a"}, {Label: "b"}}},
		{ID: "free", Question: "补充说明"},
	}
	tests := []struct {
		name     string
		response string
		want     string
		wantErr  bool
	}{
		{
			name: "single select string", response: `{"scope":"缓存"}`,
			want: `{"answers":[{"id":"scope","selected":["缓存"]},{"id":"multi","selected":[]},{"id":"free","selected":[]}]}`,
		},
		{
			name: "multi select array", response: `{"multi":["a","b"]}`,
			want: `{"answers":[{"id":"scope","selected":[]},{"id":"multi","selected":["a","b"]},{"id":"free","selected":[]}]}`,
		},
		{
			name: "custom free text", response: `{"free":"","custom:free":"自定义说明"}`,
			want: `{"answers":[{"id":"scope","selected":[]},{"id":"multi","selected":[]},{"id":"free","selected":[],"custom":"自定义说明"}]}`,
		},
		{
			name: "custom with multi select", response: `{"multi":["a"],"custom:multi":"额外"}`,
			want: `{"answers":[{"id":"scope","selected":[]},{"id":"multi","selected":["a"],"custom":"额外"},{"id":"free","selected":[]}]}`,
		},
		{name: "unknown question id", response: `{"other":"缓存"}`, wantErr: true},
		{name: "unknown label", response: `{"scope":"不存在"}`, wantErr: true},
		{name: "too many labels for single select", response: `{"scope":["缓存","日志"]}`, wantErr: true},
		{name: "non-object response", response: `["缓存"]`, wantErr: true},
		{name: "invalid JSON", response: `{"scope":`, wantErr: true},
		{name: "unknown custom id", response: `{"custom:other":"x"}`, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			value, err := dshQuestionAnswerValue(questions, test.response)
			if test.wantErr {
				if err == nil {
					t.Fatalf("want error, got %#v", value)
				}
				var commandErr *commandError
				if !errors.As(err, &commandErr) || commandErr.Code != "invalid_payload" {
					t.Fatalf("error = %v, want invalid_payload", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			assertJSONEqual(t, test.want, value)
		})
	}
}
