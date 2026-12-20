package internal

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
)

func newFakeACPAdapter(t *testing.T, scenario string, opts ACPAdapterOptions) (*ACPAdapter, string) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if opts.Notices == nil {
		manager := NewNoticeManager()
		opts.Notices = manager
		t.Cleanup(manager.Close)
	}
	if opts.DeviceID == "" {
		opts.DeviceID = "dev-acp"
	}
	opts.WorkspaceRoots = []string{root}
	if opts.InitializeTimeout <= 0 {
		opts.InitializeTimeout = 5 * time.Second
	}
	if opts.PromptTimeout <= 0 {
		opts.PromptTimeout = 5 * time.Second
	}
	if opts.PermissionTimeout <= 0 {
		opts.PermissionTimeout = 2 * time.Second
	}
	if opts.RetryInterval <= 0 {
		opts.RetryInterval = 25 * time.Millisecond
	}
	adapter, err := NewACPAdapter(ACPAgentConfig{
		Name: "pi", DisplayName: "Pi test", Command: []string{executable, "-test.run=^$"},
		Cwd: root, Env: map[string]string{
			"AW_ACP_FAKE_SERVER": "1",
			"ACP_FAKE_SCENARIO":  scenario,
		},
	}, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adapter.Close() })
	return adapter, root
}

func requireACPProbe(t *testing.T, adapter *ACPAdapter) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	descriptor := adapter.Probe(ctx)
	if descriptor.GetKind() != "acp" {
		t.Fatalf("kind = %q", descriptor.GetKind())
	}
	if descriptor.GetHarnessId() == "" {
		t.Fatal("harness id is empty")
	}
}

func TestACPProbeCapabilitiesAndDescriptor(t *testing.T) {
	adapter, _ := newFakeACPAdapter(t, "full", ACPAdapterOptions{})
	requireACPProbe(t, adapter)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	descriptor := adapter.Probe(ctx)
	if got := adapter.Entry(); got != "acp-pi" {
		t.Fatalf("entry = %q, want acp-pi", got)
	}
	if descriptor.GetHarnessId() != adapter.harnessID() {
		t.Fatalf("harness id = %q, want %q", descriptor.GetHarnessId(), adapter.harnessID())
	}
	if descriptor.GetRootHint() != "acp:pi" {
		t.Fatalf("root hint = %q", descriptor.GetRootHint())
	}
	if descriptor.GetDisplayName() != "Pi test" || descriptor.GetVersion() != "1.2.3" {
		t.Fatalf("descriptor = %+v", descriptor)
	}
	if descriptor.GetCatalogJson() != "{}" {
		t.Fatalf("catalog = %q, want {}", descriptor.GetCatalogJson())
	}
	if descriptor.GetConfigRevision() == "" {
		t.Fatal("config revision is empty")
	}
	for _, capability := range []string{"discover", "read", "tail", "create", "send", "interrupt", "approve", "resume"} {
		requireCapability(t, descriptor, capability, true)
	}
	for _, capability := range []string{"catalog", "attachments", "selection"} {
		requireCapability(t, descriptor, capability, false)
	}
	// Catalog JSON must not confirm a capability the descriptor cannot use.
	if catalog := harnessCatalogForTest(t, descriptor); len(catalog.Capabilities) != 0 {
		t.Fatalf("catalog capabilities = %v, want empty", catalog.Capabilities)
	}
}

func TestACPProbeHonestCapabilityDowngrade(t *testing.T) {
	cases := []struct {
		name     string
		scenario string
		want     map[string]bool
	}{
		{
			name: "mismatch", scenario: "mismatch",
			want: map[string]bool{"discover": false, "read": false, "create": false, "send": false, "interrupt": false, "approve": false, "resume": false},
		},
		{
			name: "crash init", scenario: "crash_init",
			want: map[string]bool{"discover": false, "read": false, "create": false, "send": false, "interrupt": false, "approve": false, "resume": false},
		},
		{
			name: "no list no load", scenario: "no_list",
			want: map[string]bool{"discover": true, "read": false, "tail": true, "create": true, "send": true, "interrupt": true, "approve": true, "resume": false},
		},
		{
			name: "list only", scenario: "list_only",
			want: map[string]bool{"discover": true, "read": false, "create": true, "resume": false},
		},
		{
			name: "resume only", scenario: "resume_only",
			want: map[string]bool{"discover": true, "read": false, "create": true, "resume": true},
		},
		{
			name: "no permission capability", scenario: "no_permission",
			want: map[string]bool{"discover": true, "read": true, "approve": false, "resume": true},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			adapter, _ := newFakeACPAdapter(t, tc.scenario, ACPAdapterOptions{})
			requireACPProbe(t, adapter)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			descriptor := adapter.Probe(ctx)
			for capability, want := range tc.want {
				requireCapability(t, descriptor, capability, want)
			}
		})
	}
}

func TestACPCreateSendNormalizesUpdates(t *testing.T) {
	adapter, root := newFakeACPAdapter(t, "full", ACPAdapterOptions{})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	session, err := adapter.CreateSession(ctx, root, "normalization")
	if err != nil {
		t.Fatal(err)
	}
	result, err := adapter.Send(ctx, session.NativeSessionID, "hello", "cm-1")
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != "completed" || result.StopReason != "end_turn" || result.NativeSessionID != session.NativeSessionID {
		t.Fatalf("result = %+v", result)
	}
	if result.UserMessageItemID == "" || result.SessionID != session.SessionID {
		t.Fatalf("result ids = %+v session=%+v", result, session)
	}
	if !strings.Contains(result.LastMessage, "Hi there") {
		t.Fatalf("last message = %q, want Hi there", result.LastMessage)
	}

	snapshot := adapter.Session(session.NativeSessionID)
	if snapshot == nil {
		t.Fatal("session snapshot missing")
	}
	counts := map[string]int{}
	messageTexts := map[string][]string{}
	var combined []byte
	seenIDs := map[string]struct{}{}
	for _, item := range snapshot.Items {
		if _, duplicate := seenIDs[item.ItemID]; duplicate {
			t.Fatalf("duplicate item id %q", item.ItemID)
		}
		seenIDs[item.ItemID] = struct{}{}
		if item.Revision < 1 || item.ContentHash == "" {
			t.Fatalf("item %+v has invalid revision/hash", item)
		}
		counts[item.Kind]++
		combined = append(combined, item.PayloadJSON...)
		switch item.Kind {
		case "message":
			role, text := acpTestMessage(t, item)
			messageTexts[role] = append(messageTexts[role], text)
		case "tool_call":
			var payload struct {
				Status  string `json:"status"`
				Output  string `json:"output"`
				CallID  string `json:"callId"`
				Tool    string `json:"toolName"`
				IsError bool   `json:"isError"`
			}
			if err := json.Unmarshal(item.PayloadJSON, &payload); err != nil {
				t.Fatal(err)
			}
			if payload.Status != "completed" || payload.CallID != "call-1" || payload.Tool != "shell" || payload.IsError {
				t.Fatalf("tool payload = %+v", payload)
			}
			if !strings.Contains(payload.Output, "file.txt") {
				t.Fatalf("tool output = %q", payload.Output)
			}
		case "plan":
			var payload struct {
				Steps []map[string]any `json:"steps"`
			}
			if err := json.Unmarshal(item.PayloadJSON, &payload); err != nil {
				t.Fatal(err)
			}
			if len(payload.Steps) != 2 {
				t.Fatalf("plan steps = %+v", payload.Steps)
			}
		}
	}
	if len(messageTexts["user"]) != 1 || messageTexts["user"][0] != "hello" {
		t.Fatalf("user messages = %#v, want exactly one hello", messageTexts["user"])
	}
	if len(messageTexts["assistant"]) != 1 || messageTexts["assistant"][0] != "Hi there" {
		t.Fatalf("assistant messages = %#v", messageTexts["assistant"])
	}
	if counts["reasoning"] != 1 || counts["tool_call"] != 1 || counts["plan"] != 1 {
		t.Fatalf("kind counts = %v", counts)
	}
	if counts["raw"] < 3 {
		t.Fatalf("raw count = %d, want unknown update, image and unknown notification", counts["raw"])
	}
	if metric := adapter.Metrics()["metadata:config_option_update"]; metric != 1 {
		t.Fatalf("config_option_update metric = %d, want 1 (known metadata must be ignored, not raw)", metric)
	}
	if strings.Contains(string(combined), "BASE64DATA_SHOULD_NOT_APPEAR") {
		t.Fatal("image base64 leaked into WTP items")
	}
	if !strings.Contains(string(combined), "future_update") || !strings.Contains(string(combined), "agent/future_notification") {
		t.Fatalf("raw payloads did not include native types: %s", combined)
	}

	// Retrying the same clientMessageId is idempotent and does not create a
	// second user message.
	before := len(adapter.Session(session.NativeSessionID).Items)
	retry, err := adapter.Send(ctx, session.NativeSessionID, "hello", "cm-1")
	if err != nil {
		t.Fatal(err)
	}
	if retry.UserMessageItemID != result.UserMessageItemID {
		t.Fatalf("idempotent user item = %q, want %q", retry.UserMessageItemID, result.UserMessageItemID)
	}
	if after := len(adapter.Session(session.NativeSessionID).Items); after != before {
		t.Fatalf("idempotent retry added items: %d -> %d", before, after)
	}
}

func TestACPSendWithMessageIDUsesAdoptedUserItemAndLastMessage(t *testing.T) {
	adapter, root := newFakeACPAdapter(t, "message_id", ACPAdapterOptions{})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	session, err := adapter.CreateSession(ctx, root, "message-id")
	if err != nil {
		t.Fatal(err)
	}
	result, err := adapter.Send(ctx, session.NativeSessionID, "hello", "cm-message-id")
	if err != nil {
		t.Fatal(err)
	}
	wantUserID := "acp:" + session.SessionID + ":user:msg:user-1"
	if result.UserMessageItemID != wantUserID {
		t.Fatalf("UserMessageItemID = %q, want %q", result.UserMessageItemID, wantUserID)
	}
	if result.LastMessage != "Hi there" {
		t.Fatalf("LastMessage = %q, want Hi there", result.LastMessage)
	}
	snapshot := adapter.Session(session.NativeSessionID)
	if snapshot == nil {
		t.Fatal("session snapshot missing")
	}
	foundUser := false
	for _, item := range snapshot.Items {
		if item.ItemID == wantUserID {
			foundUser = true
		}
		if item.ItemID == "acp:"+session.SessionID+":user:1" {
			t.Fatalf("stale positional optimistic user item survived: %+v", item)
		}
	}
	if !foundUser {
		t.Fatalf("adopted user item %q not found in snapshot", wantUserID)
	}
}

func TestACPListLoadResume(t *testing.T) {
	adapter, _ := newFakeACPAdapter(t, "full", ACPAdapterOptions{})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	requireACPProbe(t, adapter)

	page1, cursor, err := adapter.ListSessions(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(page1) != 2 || cursor != "page2" {
		t.Fatalf("page1 = %d cursor=%q", len(page1), cursor)
	}
	page2, cursor, err := adapter.ListSessions(ctx, cursor)
	if err != nil {
		t.Fatal(err)
	}
	if len(page2) != 1 || cursor != "" {
		t.Fatalf("page2 = %d cursor=%q", len(page2), cursor)
	}
	seen := map[string]struct{}{}
	for _, session := range append(page1, page2...) {
		if _, duplicate := seen[session.SessionID]; duplicate {
			t.Fatalf("duplicate session across pages: %s", session.SessionID)
		}
		seen[session.SessionID] = struct{}{}
	}
	if adapter.Session("native-s1") == nil {
		t.Fatal("listed session was not registered")
	}

	if err := adapter.LoadSession(ctx, "native-s1"); err != nil {
		t.Fatal(err)
	}
	loaded := adapter.Session("native-s1")
	text := acpTestAllMessageText(t, loaded)
	if !strings.Contains(text, "loaded question") || !strings.Contains(text, "loaded answer") {
		t.Fatalf("loaded text = %q", text)
	}
	firstIDs := acpTestItemFingerprint(loaded)
	if err := adapter.LoadSession(ctx, "native-s1"); err != nil {
		t.Fatal(err)
	}
	second := adapter.Session("native-s1")
	if got := acpTestItemFingerprint(second); got != firstIDs {
		t.Fatalf("repeated load changed items:\nfirst=%s\nsecond=%s", firstIDs, got)
	}
	if err := adapter.ResumeSession(ctx, "native-s2"); err != nil {
		t.Fatal(err)
	}
	resumed := adapter.Session("native-s2")
	if resumed == nil {
		t.Fatal("resumed session missing")
	}
	if len(resumed.Items) != 0 {
		t.Fatalf("session/resume should not replay items, got %d", len(resumed.Items))
	}
}

func TestACPPermissionNoticeRespond(t *testing.T) {
	adapter, root := newFakeACPAdapter(t, "full", ACPAdapterOptions{})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	opened := make(chan NoticeSnapshot, 4)
	resolved := make(chan NoticeSnapshot, 4)
	adapter.notices.SetEmitter(func(snapshot NoticeSnapshot) {
		switch snapshot.Status {
		case NoticeStatusOpen:
			opened <- snapshot
		case NoticeStatusResolved:
			resolved <- snapshot
		}
	})
	session, err := adapter.CreateSession(ctx, root, "permission")
	if err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		result ACPRunResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := adapter.Send(ctx, session.NativeSessionID, "please permission", "cm-perm")
		done <- outcome{result: result, err: err}
	}()

	var notice NoticeSnapshot
	select {
	case notice = <-opened:
	case <-ctx.Done():
		t.Fatal("permission notice was not opened")
	}
	if notice.Kind != NoticeKindPermissions || notice.Revision != 1 || notice.SessionID != session.SessionID {
		t.Fatalf("notice = %+v", notice)
	}
	if len(notice.Options) != 2 || notice.Options[0].ID != "allow_once" || notice.Options[1].ID != "reject_once" {
		t.Fatalf("notice options = %+v", notice.Options)
	}
	toolCall, ok := notice.Details["toolCall"].(map[string]any)
	if !ok || toolCall["toolCallId"] != "perm-1" || toolCall["title"] != "Run shell" {
		t.Fatalf("notice toolCall = %#v", notice.Details["toolCall"])
	}
	if err := adapter.RespondPermission(notice.NoticeID, "not-an-option"); commandFailureCode(err) != "invalid_option" {
		t.Fatalf("invalid option error = %v (code %q)", err, commandFailureCode(err))
	}
	if _, _, err := adapter.notices.Respond(ctx, session.SessionID, notice.NoticeID, notice.Revision, "allow_once", ""); err != nil {
		t.Fatal(err)
	}
	var result outcome
	select {
	case result = <-done:
	case <-ctx.Done():
		t.Fatal("prompt did not finish after permission response")
	}
	if result.err != nil || result.result.Status != "completed" {
		t.Fatalf("send = %+v err=%v", result.result, result.err)
	}
	if !strings.Contains(result.result.LastMessage, "permission=selected:allow_once") {
		t.Fatalf("last message = %q", result.result.LastMessage)
	}
	select {
	case snapshot := <-resolved:
		if snapshot.Revision != 2 || snapshot.ResolvedOptionID != "allow_once" {
			t.Fatalf("resolved notice = %+v", snapshot)
		}
	case <-ctx.Done():
		t.Fatal("notice was not resolved")
	}
}

func TestACPCancelStopsActivePrompt(t *testing.T) {
	adapter, root := newFakeACPAdapter(t, "full", ACPAdapterOptions{})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	session, err := adapter.CreateSession(ctx, root, "cancel")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct {
		result ACPRunResult
		err    error
	}, 1)
	go func() {
		result, err := adapter.Send(ctx, session.NativeSessionID, "please wait", "cm-cancel")
		done <- struct {
			result ACPRunResult
			err    error
		}{result, err}
	}()
	waitForACP(t, 5*time.Second, func() bool {
		snapshot := adapter.Session(session.NativeSessionID)
		return snapshot != nil && strings.Contains(acpTestAllMessageText(t, snapshot), "waiting")
	}, "fake agent did not start waiting")
	if _, err := adapter.Send(ctx, session.NativeSessionID, "second", "cm-busy"); commandFailureCode(err) != "session_busy" {
		t.Fatalf("concurrent send error = %v (code %q)", err, commandFailureCode(err))
	}
	status, err := adapter.Cancel(ctx, session.NativeSessionID)
	if err != nil || status != "interrupted" {
		t.Fatalf("cancel = %q err=%v", status, err)
	}
	var outcome struct {
		result ACPRunResult
		err    error
	}
	select {
	case outcome = <-done:
	case <-ctx.Done():
		t.Fatal("cancelled prompt did not finish")
	}
	if outcome.err != nil || outcome.result.Status != "cancelled" || outcome.result.StopReason != "cancelled" {
		t.Fatalf("cancelled prompt = %+v err=%v", outcome.result, outcome.err)
	}
	status, err = adapter.Cancel(ctx, session.NativeSessionID)
	if err != nil || status != "already_stopped" {
		t.Fatalf("second cancel = %q err=%v", status, err)
	}
}

func TestACPTimeoutSendsCancelAndKeepsAgent(t *testing.T) {
	adapter, root := newFakeACPAdapter(t, "full", ACPAdapterOptions{PromptTimeout: 250 * time.Millisecond})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	session, err := adapter.CreateSession(ctx, root, "timeout")
	if err != nil {
		t.Fatal(err)
	}
	_, err = adapter.Send(ctx, session.NativeSessionID, "please timeout", "cm-timeout")
	if commandFailureCode(err) != "agent_timeout" {
		t.Fatalf("timeout error = %v (code %q)", err, commandFailureCode(err))
	}
	descriptor := adapter.Probe(ctx)
	requireCapability(t, descriptor, "create", true)
	requireCapability(t, descriptor, "send", true)
}

func TestACPCrashRestartsOnNextProbe(t *testing.T) {
	adapter, root := newFakeACPAdapter(t, "crash", ACPAdapterOptions{})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	session, err := adapter.CreateSession(ctx, root, "crash")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.Send(ctx, session.NativeSessionID, "crash", "cm-crash"); err == nil {
		t.Fatal("prompt against a crashing agent should fail")
	}
	waitForACP(t, 5*time.Second, func() bool {
		adapter.mu.Lock()
		defer adapter.mu.Unlock()
		return !adapter.started
	}, "agent crash was not observed")
	descriptor := adapter.Probe(ctx)
	requireCapability(t, descriptor, "create", true)
	requireCapability(t, descriptor, "send", true)
	requireCapability(t, descriptor, "interrupt", true)
}

func TestACPProtocolErrorsAreIsolated(t *testing.T) {
	for _, scenario := range []string{"bad_json", "large_frame", "partial_frame"} {
		t.Run(scenario, func(t *testing.T) {
			bad, _ := newFakeACPAdapter(t, scenario, ACPAdapterOptions{})
			good, goodRoot := newFakeACPAdapter(t, "full", ACPAdapterOptions{})
			requireACPProbe(t, bad)
			requireACPProbe(t, good)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, err := bad.CreateSession(ctx, bad.Cwd(), "bad")
			if commandFailureCode(err) != "protocol_error" {
				t.Fatalf("bad agent error = %v (code %q)", err, commandFailureCode(err))
			}
			session, err := good.CreateSession(ctx, goodRoot, "good")
			if err != nil {
				t.Fatalf("good agent was affected by the bad agent: %v", err)
			}
			result, err := good.Send(ctx, session.NativeSessionID, "hello", "cm-good")
			if err != nil || result.Status != "completed" {
				t.Fatalf("good agent send = %+v err=%v", result, err)
			}
		})
	}
}

func TestACPUnknownRequestAndNotification(t *testing.T) {
	adapter, root := newFakeACPAdapter(t, "unknown_request", ACPAdapterOptions{})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	session, err := adapter.CreateSession(ctx, root, "unknown")
	if err != nil {
		t.Fatal(err)
	}
	result, err := adapter.Send(ctx, session.NativeSessionID, "hello", "cm-unknown")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result.LastMessage, "unknown-request-code=-32601") {
		t.Fatalf("agent did not receive -32601 for an unknown request: %q", result.LastMessage)
	}
	snapshot := adapter.Session(session.NativeSessionID)
	found := false
	for _, item := range snapshot.Items {
		if item.Kind == "raw" && strings.Contains(string(item.PayloadJSON), "agent/future_notification") {
			found = true
		}
	}
	if !found {
		t.Fatal("unknown notification did not become a raw item")
	}
}

func acpTestMessage(t *testing.T, item ParsedItem) (string, string) {
	t.Helper()
	var payload struct {
		Role   string `json:"role"`
		Blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"blocks"`
	}
	if err := json.Unmarshal(item.PayloadJSON, &payload); err != nil {
		t.Fatal(err)
	}
	var parts []string
	for _, block := range payload.Blocks {
		if block.Text != "" {
			parts = append(parts, block.Text)
		}
	}
	return payload.Role, strings.Join(parts, "\n\n")
}

func acpTestAllMessageText(t *testing.T, session *ParsedSession) string {
	t.Helper()
	var parts []string
	for _, item := range session.Items {
		if item.Kind != "message" {
			continue
		}
		_, text := acpTestMessage(t, item)
		parts = append(parts, text)
	}
	return strings.Join(parts, "\n")
}

func acpTestItemFingerprint(session *ParsedSession) string {
	var parts []string
	for _, item := range session.Items {
		parts = append(parts, fmt.Sprintf("%s\x00%s\x00%d", item.ItemID, item.ContentHash, item.Revision))
	}
	return strings.Join(parts, "\x01")
}

func waitForACP(t *testing.T, timeout time.Duration, predicate func() bool, message string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if predicate() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal(message)
}

func TestACPReadCapabilityRequiresLoadOrLocalCache(t *testing.T) {
	t.Run("list only sessions are metadata without history", func(t *testing.T) {
		adapter, _ := newFakeACPAdapter(t, "list_only", ACPAdapterOptions{})
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		requireACPProbe(t, adapter)
		if _, _, err := adapter.ListSessions(ctx, ""); err != nil {
			t.Fatal(err)
		}
		descriptor := adapter.Probe(ctx)
		requireCapability(t, descriptor, "discover", true)
		requireCapability(t, descriptor, "read", false)
	})
	t.Run("locally created session is readable even without load", func(t *testing.T) {
		adapter, root := newFakeACPAdapter(t, "no_list", ACPAdapterOptions{})
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		requireACPProbe(t, adapter)
		descriptor := adapter.Probe(ctx)
		requireCapability(t, descriptor, "read", false)
		session, err := adapter.CreateSession(ctx, root, "local cache")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := adapter.Send(ctx, session.NativeSessionID, "hello", "cm-cache"); err != nil {
			t.Fatal(err)
		}
		descriptor = adapter.Probe(ctx)
		requireCapability(t, descriptor, "read", true)
		requireCapability(t, descriptor, "resume", false)
	})
}

func TestACPUnavailableBinaryReportsNoCapabilities(t *testing.T) {
	root := t.TempDir()
	adapter, err := NewACPAdapter(ACPAgentConfig{
		Name: "missing", Command: []string{"waystation-acp-binary-that-does-not-exist"}, Cwd: root,
	}, ACPAdapterOptions{
		DeviceID: "dev-acp", WorkspaceRoots: []string{root},
		Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
		InitializeTimeout: 2 * time.Second, RetryInterval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close()
	descriptor := adapter.Probe(context.Background())
	if descriptor.GetEnabled() != true {
		t.Fatalf("unavailable descriptor enabled = %v", descriptor.GetEnabled())
	}
	if descriptor.GetVersion() != "unknown" {
		t.Fatalf("unavailable descriptor version = %q", descriptor.GetVersion())
	}
	if len(descriptor.GetCapabilities()) != 0 {
		t.Fatalf("unavailable descriptor capabilities = %v", descriptor.GetCapabilities())
	}
}

func TestACPEmptyListStillDiscoverable(t *testing.T) {
	adapter, _ := newFakeACPAdapter(t, "empty_list", ACPAdapterOptions{})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	requireACPProbe(t, adapter)
	sessions, cursor, err := adapter.ListSessions(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 0 || cursor != "" {
		t.Fatalf("empty list = %d cursor=%q", len(sessions), cursor)
	}
	descriptor := adapter.Probe(ctx)
	requireCapability(t, descriptor, "discover", true)
}

func TestACPStaleListedSessionIsNotLive(t *testing.T) {
	adapter, _ := newFakeACPAdapter(t, "list_only", ACPAdapterOptions{})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	requireACPProbe(t, adapter)
	if _, _, err := adapter.ListSessions(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.Send(ctx, "native-s1", "hello", "cm-stale"); commandFailureCode(err) != "session_not_live" {
		t.Fatalf("stale session send error = %v (code %q)", err, commandFailureCode(err))
	}
}

func TestACPCloseReleasesProcessesAndGoroutines(t *testing.T) {
	baseline := runtime.NumGoroutine()
	for index := 0; index < 2; index++ {
		adapter, root := newFakeACPAdapter(t, "full", ACPAdapterOptions{})
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		session, err := adapter.CreateSession(ctx, root, "close")
		if err == nil {
			_, err = adapter.Send(ctx, session.NativeSessionID, "hello", "cm-close")
		}
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		if err := adapter.Close(); err != nil {
			t.Fatal(err)
		}
		adapter.mu.Lock()
		if adapter.started || adapter.client != nil {
			adapter.mu.Unlock()
			t.Fatal("adapter still reports a started client after Close")
		}
		adapter.mu.Unlock()
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= baseline+4 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("goroutines after Close = %d, baseline = %d", runtime.NumGoroutine(), baseline)
}

func TestACPImagePromptCapabilityIsOptIn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	imageAdapter, _ := newFakeACPAdapter(t, "image", ACPAdapterOptions{})
	requireACPProbe(t, imageAdapter)
	imageDescriptor := imageAdapter.Probe(ctx)
	requireCapability(t, imageDescriptor, "attachments", true)
	if err := imageAdapter.EnsureImagePromptSupport(ctx); err != nil {
		t.Fatalf("image-capable agent support check: %v", err)
	}
	// ACP has no catalog: the descriptor is the only place the capability is
	// claimed, and CatalogJson stays an empty object.
	if catalog := harnessCatalogForTest(t, imageDescriptor); len(catalog.Capabilities) != 0 {
		t.Fatalf("ACP catalog capabilities = %v, want empty", catalog.Capabilities)
	}

	textAdapter, _ := newFakeACPAdapter(t, "full", ACPAdapterOptions{})
	requireACPProbe(t, textAdapter)
	textDescriptor := textAdapter.Probe(ctx)
	requireCapability(t, textDescriptor, "attachments", false)
	if err := textAdapter.EnsureImagePromptSupport(ctx); commandFailureCode(err) != "unsupported_capability" {
		t.Fatalf("text-only agent support check = %v (code %q)", err, commandFailureCode(err))
	}
}

func TestACPInitializeDecodesObjectAndBooleanCapabilities(t *testing.T) {
	objectShape := `{
	  "protocolVersion":1,
	  "agentCapabilities":{
	    "promptCapabilities":{"image":true,"embeddedContext":true},
	    "loadSession":true,
	    "sessionCapabilities":{"fork":{},"list":{},"resume":{}}
	  },
	  "agentInfo":{"name":"@zed-industries/claude-code-acp","title":"Claude Code","version":"0.16.2"},
	  "authMethods":[{"id":"claude-login","name":"Log in"}]
	}`
	var result acpInitializeResult
	if err := json.Unmarshal([]byte(objectShape), &result); err != nil {
		t.Fatalf("object capability shape must decode: %v", err)
	}
	if !bool(result.AgentCapabilities.SessionCapabilities.List) || !bool(result.AgentCapabilities.SessionCapabilities.Resume) {
		t.Fatalf("object capabilities were not detected: %+v", result.AgentCapabilities.SessionCapabilities)
	}
	if !result.AgentCapabilities.LoadSession || !result.AgentCapabilities.PromptCapabilities.Image {
		t.Fatalf("loadSession/image lost: %+v", result.AgentCapabilities)
	}
	if result.AgentInfo.Version != "0.16.2" {
		t.Fatalf("agent info = %+v", result.AgentInfo)
	}
	boolShape := `{"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"list":true,"resume":false}}}`
	var legacy acpInitializeResult
	if err := json.Unmarshal([]byte(boolShape), &legacy); err != nil {
		t.Fatalf("boolean capability shape must still decode: %v", err)
	}
	if !bool(legacy.AgentCapabilities.SessionCapabilities.List) || bool(legacy.AgentCapabilities.SessionCapabilities.Resume) {
		t.Fatalf("boolean capabilities = %+v", legacy.AgentCapabilities.SessionCapabilities)
	}
	nullShape := `{"agentCapabilities":{"sessionCapabilities":{"list":null}}}`
	var nulls acpInitializeResult
	if err := json.Unmarshal([]byte(nullShape), &nulls); err != nil {
		t.Fatalf("null capability must decode: %v", err)
	}
	if bool(nulls.AgentCapabilities.SessionCapabilities.List) {
		t.Fatal("null capability decoded as supported")
	}
}
