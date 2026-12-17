package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// mockHarness is the E1 extensibility proof: a complete fourth Agent that is
// one adapter file plus one registration line. It lists one session, streams a
// deterministic reply, answers interrupt by canceling the active run and
// publishes a real Notice whose allow/deny decision changes the reply.
type mockHarness struct {
	mu      sync.Mutex
	session *ParsedSession
	ordinal int
	next    int
	// lastItemTS keeps synthesized item timestamps non-decreasing even when the
	// run loop and the streaming flush append concurrently (the UI/audit must not
	// see an assistant message whose ts is older than its predecessor).
	lastItemTS int64
}

const mockHarnessRoot = "mock://sessions"

// mockSteerEnabled lets local/E2E stacks exercise the durable-queue steer path
// without a real Codex app-server. Production never sets this.
func mockSlowDuration() time.Duration {
	const fallback = 6 * time.Second
	raw := strings.TrimSpace(os.Getenv("WAYSTATION_MOCK_SLOW_MS"))
	if raw == "" {
		return fallback
	}
	ms, err := strconv.Atoi(raw)
	if err != nil || ms <= 0 || ms > 120000 {
		return fallback
	}
	return time.Duration(ms) * time.Millisecond
}

func mockSteerEnabled() bool {
	return strings.TrimSpace(os.Getenv("WAYSTATION_MOCK_STEER")) == "1"
}

func (r *Runtime) mockState() *mockHarness {
	state, _ := r.adapterState("mock", func() any { return &mockHarness{} }).(*mockHarness)
	return state
}

func mockHarnessID(deviceID string) string {
	return HarnessID(deviceID, "mock", mockHarnessRoot)
}

func (r *Runtime) mockHarnessDescriptor() *HarnessDescriptor {
	harnessID := mockHarnessID(r.state.DeviceID)
	roots := make([]string, 0, len(r.cfg.WorkspaceRoots))
	for _, root := range r.cfg.WorkspaceRoots {
		roots = append(roots, root)
	}
	catalog := harnessCatalog{
		Revision: "mock-1",
		Defaults: map[string]string{"permissionMode": "workspace-write"},
		Fields: map[string]catalogField{
			"cwd": {Type: "path", Label: "Working directory", Required: true, Placeholder: "/tmp", Roots: roots},
		},
		Capabilities: capabilitySet{catalog: true, control: true, approve: true, steer: mockSteerEnabled()}.catalogCapabilities(),
	}
	encoded, _ := json.Marshal(catalog)
	return &HarnessDescriptor{
		HarnessId: harnessID, Kind: "mock", Entry: "mock-harness", DisplayName: "Mock (E1)",
		Version: "1.0.0", Enabled: true, SyncPolicy: "on_open", RootHint: mockHarnessRoot,
		CatalogJson: string(encoded), ConfigRevision: "mock-1",
		Capabilities: capabilitySet{catalog: true, control: true, approve: true, steer: mockSteerEnabled()}.list(),
	}
}

func (r *Runtime) mockSession() *ParsedSession {
	state := r.mockState()
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.session != nil {
		return state.session
	}
	harnessID := mockHarnessID(r.state.DeviceID)
	cwd := ""
	if len(r.cfg.WorkspaceRoots) > 0 {
		cwd = r.cfg.WorkspaceRoots[0]
	}
	session := &ParsedSession{
		SessionID: stableUUID(r.state.DeviceID, "mock", "session-1"), NativeSessionID: "mock-session-1",
		HarnessID: harnessID, HarnessKind: "mock", Title: "Mock approval session", Cwd: cwd,
		SourceState: "available", LatestNativeMsgID: "mock-msg-0",
	}
	state.session = session
	state.ordinal = r.mockPublishedOrdinal(session.SessionID)
	state.next = 1
	state.lastItemTS = 0
	r.appendMockItem(state, "assistant", "Mock approval session is ready.", stableUUID(session.SessionID, "mock-ready", "1"))
	return session
}

// mockPublishedOrdinal resumes the synthetic item counter from the events this
// Connector already published for the session. The mock adapter keeps its
// session in memory, so a Connector restart rebuilds it from scratch; restarting
// the item ordinals at zero reused the positional event ids of the previous
// lifetime (user/message identity is "user:<ordinal>"). The durable
// published-event index then treated the first new prompt as already published
// and silently dropped its user/message row. File-backed adapters restore their
// item ordinals from the scan index after a restart; mirroring that here keeps
// a new lifetime's durable identities distinct from the old ones.
func (r *Runtime) mockPublishedOrdinal(sessionID string) int {
	if r == nil || r.index == nil || strings.TrimSpace(sessionID) == "" {
		return 0
	}
	highest, err := r.index.HighestPublishedSourceOrdinal(sessionID)
	if err != nil {
		if r.logger != nil {
			r.logger.Warn("load mock session ordinal watermark", "session", sessionID, "error", err)
		}
		return 0
	}
	if cut := strings.IndexByte(highest, ':'); cut > 0 {
		highest = highest[:cut]
	}
	ordinal, err := strconv.ParseInt(strings.TrimSpace(highest), 10, 64)
	if err != nil || ordinal <= 0 || ordinal > math.MaxInt {
		return 0
	}
	return int(ordinal)
}

// scanMockAdapter returns one deterministic session when the mock harness is
// enabled. It never errors: an operator who did not opt in simply sees nothing.
func (r *Runtime) scanMockAdapter(context.Context) (ScanResult, error) {
	if !r.cfg.MockHarness {
		return ScanResult{ByID: map[string]*ParsedSession{}}, nil
	}
	harness := r.mockHarnessDescriptor()
	session := r.mockSession()
	state := r.mockState()
	state.mu.Lock()
	snapshot := *session
	snapshot.Items = append([]ParsedItem(nil), session.Items...)
	state.mu.Unlock()
	return ScanResult{
		Harness: harness, Harnesses: []*HarnessDescriptor{harness},
		Sessions: []*ParsedSession{&snapshot}, ByID: map[string]*ParsedSession{snapshot.SessionID: &snapshot},
	}, nil
}

// appendMockItem records one parsed session item on the synthetic session. The caller
// must hold state.mu.
func (r *Runtime) appendMockItem(state *mockHarness, role, text, itemID string) {
	session := state.session
	if session == nil {
		return
	}
	state.ordinal++
	state.next++
	nowMS := time.Now().UnixMilli()
	if nowMS <= state.lastItemTS {
		nowMS = state.lastItemTS + 1
	}
	state.lastItemTS = nowMS
	createdAt := createdAtFromUnixMilli(nowMS)
	payload := withCreatedAt(map[string]any{
		"role": role, "blocks": []map[string]any{{"type": "text", "text": text}},
	}, createdAt)
	encoded, _ := json.Marshal(payload)
	session.Items = append(session.Items, ParsedItem{
		ItemID: itemID, Kind: "message", Revision: 1, ContentHash: contentHash(encoded),
		PayloadJSON: encoded, Ordinal: state.ordinal,
	})
	session.LatestNativeMsgID = fmt.Sprintf("mock-msg-%d", state.next)
	session.UpdatedAtMS = time.Now().UnixMilli()
}

func (r *Runtime) runMockSend(ctx context.Context, cmd *Command, session *ParsedSession, payload sessionSendPayload, attachments []attachmentDescriptor) (codexRunResult, error) {
	if strings.TrimSpace(payload.Text) == "" {
		return codexRunResult{}, &commandError{Code: "invalid_payload", Err: errors.New("message text is empty")}
	}
	if len(attachments) > 0 {
		return codexRunResult{}, &commandError{Code: "unsupported_capability", Err: errors.New("the mock harness does not accept attachments")}
	}
	runCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	run := &activeRun{cancel: cancel}
	r.mu.Lock()
	if existing := r.running[session.SessionID]; existing != nil {
		r.mu.Unlock()
		return codexRunResult{}, &commandError{Code: "session_busy", Err: errors.New("this session already has an active mock run")}
	}
	r.running[session.SessionID] = run
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		if r.running[session.SessionID] == run {
			delete(r.running, session.SessionID)
		}
		r.mu.Unlock()
	}()

	state := r.mockState()
	state.mu.Lock()
	r.appendMockItem(state, "user", payload.Text, stableUUID(session.SessionID, "mock-user", cmd.GetCommandId()))
	state.mu.Unlock()
	if mockSteerEnabled() {
		r.mu.Lock()
		run.steer = func(_ context.Context, text, _, _ string, attachments []attachmentDescriptor) error {
			if len(attachments) > 0 {
				return &steerCommandError{Code: "session/steer-unavailable", Err: errors.New("mock steering does not accept attachments")}
			}
			state.mu.Lock()
			r.appendMockItem(state, "assistant", "STEER-OK "+text, stableUUID(session.SessionID, "mock-steer", cmd.GetCommandId(), text))
			state.mu.Unlock()
			r.flushMockEvents(session.SessionID)
			return nil
		}
		r.mu.Unlock()
	}

	// Deterministic E2E modes. [auto] skips approval and completes at once;
	// [slow] keeps a real active turn open for a few seconds so a queue can be
	// built while it runs.
	if strings.Contains(payload.Text, "[auto]") {
		state.mu.Lock()
		r.appendMockItem(state, "assistant", "AUTO-OK "+payload.Text, stableUUID(session.SessionID, "mock-auto", cmd.GetCommandId()))
		state.mu.Unlock()
		r.flushMockEvents(session.SessionID)
		return codexRunResult{SessionID: session.SessionID, NativeSessionID: session.NativeSessionID, Runtime: "mock", Status: "succeeded", LastMessage: "AUTO-OK " + payload.Text}, nil
	}
	if strings.Contains(payload.Text, "[slow]") {
		select {
		case <-time.After(mockSlowDuration()):
		case <-runCtx.Done():
			return codexRunResult{SessionID: session.SessionID, NativeSessionID: session.NativeSessionID, Runtime: "mock", Status: "interrupted"}, nil
		}
		state.mu.Lock()
		r.appendMockItem(state, "assistant", "SLOW-OK "+payload.Text, stableUUID(session.SessionID, "mock-slow", cmd.GetCommandId()))
		state.mu.Unlock()
		r.flushMockEvents(session.SessionID)
		return codexRunResult{SessionID: session.SessionID, NativeSessionID: session.NativeSessionID, Runtime: "mock", Status: "succeeded", LastMessage: "SLOW-OK " + payload.Text}, nil
	}

	decisions := make(chan NoticeDecision, 1)
	notice, err := r.notices.Open(NoticeOpen{
		SessionID: session.SessionID, Kind: NoticeKindCommandApproval,
		Title: "Allow the mock tool?", Body: payload.Text,
		Options: []NoticeOption{
			{ID: "allow", Label: "Allow once", Style: "primary"},
			{ID: "deny", Label: "Deny", Style: "danger"},
		},
		Details:   map[string]any{"toolName": "mock.echo", "text": payload.Text},
		TTL:       2 * time.Minute,
		DedupeKey: "mock|" + cmd.GetCommandId(),
		Respond: func(_ context.Context, decision NoticeDecision) error {
			select {
			case decisions <- decision:
			default:
			}
			return nil
		},
	})
	if err != nil {
		return codexRunResult{}, err
	}
	result := codexRunResult{SessionID: session.SessionID, NativeSessionID: session.NativeSessionID, Runtime: "mock"}
	select {
	case decision := <-decisions:
		allowed := decision.OptionID == "allow" && !decision.TimedOut && !decision.Cancelled
		prefix := "Mock tool denied."
		if allowed {
			prefix = "Mock tool allowed."
		}
		parts := []string{prefix + " " + payload.Text, "Mock run in progress.", "Mock run complete."}
		for index, text := range parts {
			state.mu.Lock()
			r.appendMockItem(state, "assistant", text, stableUUID(session.SessionID, "mock-assistant", cmd.GetCommandId(), fmt.Sprintf("%d", index)))
			state.mu.Unlock()
			result.LastMessage = text
			if index < len(parts)-1 {
				// Emit each item as its own event batch so the six-action E1
				// check observes progressive output, not one batched reply.
				r.flushMockEvents(session.SessionID)
				time.Sleep(150 * time.Millisecond)
			}
		}
		result.Status = "succeeded"
		return result, nil
	case <-runCtx.Done():
		r.notices.Cancel(notice.NoticeID, "the mock run was interrupted")
		result.Status = "interrupted"
		return result, nil
	}
}

// flushMockEvents publishes the mock session's current items when a client has
// materialized it. Best effort: an offline Connector keeps the items for the
// next reconcile/send.
func (r *Runtime) flushMockEvents(sessionID string) {
	r.mu.Lock()
	peer := r.peer
	materialized := r.materialized[sessionID]
	r.mu.Unlock()
	if peer == nil || !materialized {
		return
	}
	r.publishSessionEvents(context.Background(), peer, sessionID, publishOptions{Final: true, Source: "mock-flush"})
}

func (r *Runtime) runMockCreate(ctx context.Context, cmd *Command, payload sessionCreatePayload, attachments []attachmentDescriptor) (codexRunResult, error) {
	if strings.TrimSpace(payload.Cwd) == "" {
		return codexRunResult{}, &commandError{Code: "invalid_workspace", Err: errors.New("cwd is required")}
	}
	if len(attachments) > 0 {
		return codexRunResult{}, &commandError{Code: "unsupported_capability", Err: errors.New("the mock harness does not accept attachments")}
	}
	state := r.mockState()
	state.mu.Lock()
	defer state.mu.Unlock()
	sessionID := stableUUID(r.state.DeviceID, "mock", "session", uuid.Must(uuid.NewV7()).String())
	session := &ParsedSession{
		SessionID: sessionID, NativeSessionID: sessionID, HarnessID: mockHarnessID(r.state.DeviceID),
		HarnessKind: "mock", Title: "Mock session", Cwd: payload.Cwd, SourceState: "available",
	}
	state.session = session
	state.ordinal = 0
	state.next = 1
	text := strings.TrimSpace(payload.InitialText)
	if text == "" {
		text = "Mock session created."
	}
	r.appendMockItem(state, "user", text, stableUUID(sessionID, "mock-user", cmd.GetCommandId()))
	r.appendMockItem(state, "assistant", "Mock session ready.", stableUUID(sessionID, "mock-assistant", cmd.GetCommandId()))
	return codexRunResult{
		SessionID: sessionID, NativeSessionID: sessionID, Status: "created",
		LastMessage: "Mock session ready.", Runtime: "mock",
	}, nil
}
