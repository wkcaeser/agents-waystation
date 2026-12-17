package internal

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func writeClaudeNativeTranscript(t *testing.T, lines []string) (string, string) {
	t.Helper()
	home := t.TempDir()
	dir := filepath.Join(home, "projects", "-tmp-claude-native")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "01a27f74-bac1-7eb9-9571-c201d9cede84.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return home, path
}

func claudeNativeRows() []string {
	return []string{
		`{"type":"user","uuid":"u-1","sessionId":"01a27f74-bac1-7eb9-9571-c201d9cede84","cwd":"/tmp/waystation-e2e/work","timestamp":"2026-12-16T15:24:50Z","message":{"role":"user","content":[{"type":"text","text":"检查模型"}]}}`,
		`{"type":"assistant","uuid":"a-think-1","timestamp":"2026-12-16T15:24:51Z","message":{"id":"msg_one","role":"assistant","model":"deepseek-v4.1-flash","stop_reason":"tool_use","content":[{"type":"thinking","thinking":"first thought"}]}}`,
		`{"type":"assistant","uuid":"a-tool-1","timestamp":"2026-12-16T15:24:52Z","message":{"id":"msg_one","role":"assistant","model":"deepseek-v4.1-flash","stop_reason":"tool_use","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"pwd"}}]}}`,
		`{"type":"user","uuid":"u-result-1","timestamp":"2026-12-16T15:24:53Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"/tmp/waystation-e2e/work"}]}}`,
		`{"type":"assistant","uuid":"a-think-2","timestamp":"2026-12-16T15:24:54Z","message":{"id":"msg_two","role":"assistant","model":"deepseek-v4.1-flash","stop_reason":"end_turn","content":[{"type":"thinking","thinking":"final thought"}]}}`,
		`{"type":"assistant","uuid":"a-text-2","timestamp":"2026-12-16T15:24:55Z","message":{"id":"msg_two","role":"assistant","model":"deepseek-v4.1-flash","stop_reason":"end_turn","content":[{"type":"text","text":"final answer"}]}}`,
		`{"type":"assistant","uuid":"a-synthetic","timestamp":"2026-12-16T15:24:51Z","message":{"id":"msg_synthetic","role":"assistant","model":"<synthetic>","stop_reason":"stop_sequence","content":[{"type":"text","text":"No response requested."}]}}`,
	}
}

// TestParseClaudeSeparateContentRowsAndSynthetic covers Claude Code's real
// transcript shape: one JSONL row per content block, all rows of one API
// response sharing message.id, plus synthetic bookkeeping rows that must not
// become replies or session model metadata.
func TestParseClaudeSeparateContentRowsAndSynthetic(t *testing.T) {
	rows := claudeNativeRows()
	home, path := writeClaudeNativeTranscript(t, rows[:5])
	partial, err := ParseClaudeSession("dev-1", home, path)
	if err != nil {
		t.Fatal(err)
	}
	if partial.Model != "deepseek-v4.1-flash" {
		t.Fatalf("model = %q", partial.Model)
	}
	if !partial.NativeTurnOpen {
		t.Fatal("a trailing reasoning row with end_turn must keep the native turn open until its text row arrives")
	}

	home, path = writeClaudeNativeTranscript(t, rows)
	session, err := ParseClaudeSession("dev-1", home, path)
	if err != nil {
		t.Fatal(err)
	}
	if session.NativeTurnOpen {
		t.Fatal("a final text row with end_turn must settle the native turn")
	}
	if session.Model != "deepseek-v4.1-flash" {
		t.Fatalf("synthetic row changed model to %q", session.Model)
	}
	for _, item := range session.Items {
		if item.Kind == "message" && strings.Contains(string(item.PayloadJSON), "No response requested.") {
			t.Fatalf("synthetic assistant row became a message item: %s", item.PayloadJSON)
		}
	}
	var userPayload struct {
		Role   string `json:"role"`
		Blocks []struct {
			Text string `json:"text"`
		} `json:"blocks"`
	}
	if user := findClaudeItem(session, "claude_u-1"); user == nil {
		t.Fatal("user message item missing")
	} else if err := json.Unmarshal(user.PayloadJSON, &userPayload); err != nil || userPayload.Blocks[0].Text != "检查模型" {
		t.Fatalf("user payload = %s err=%v", user.PayloadJSON, err)
	}
	if think := findClaudeItem(session, "claude_a-think-2_thinking_0"); think == nil {
		t.Fatal("second response reasoning item missing")
	} else {
		var payload claudeEventReasoningPayload
		if err := json.Unmarshal(think.PayloadJSON, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.MessageID != "msg_two" || payload.StopReason != "end_turn" {
			t.Fatalf("reasoning identity = %+v", payload)
		}
	}
}

// TestClaudeSessionEventsHoldsReasoningUntilResponseRenders reproduces the
// missing-final-reply path: a scan sees only msg_two's reasoning row, later
// scans see its text row. The converter must not publish a reasoning-only
// settlement under the response identity that would make the server drop the
// final text as a duplicate event id.
func TestClaudeSessionEventsHoldsReasoningUntilResponseRenders(t *testing.T) {
	rows := claudeNativeRows()
	home, path := writeClaudeNativeTranscript(t, rows[:5])
	partial, err := ParseClaudeSession("dev-1", home, path)
	if err != nil {
		t.Fatal(err)
	}
	drafts, err := claudeSessionEvents(partial, converterContext{Running: true, FallbackTS: partial.UpdatedAtMS})
	if err != nil {
		t.Fatal(err)
	}
	convRequireValid(t, drafts)
	for _, draft := range drafts {
		if draft.Event.GetType() != EventAssistantMessage {
			continue
		}
		for _, block := range draft.Event.GetBody().GetAssistantMessage().GetContent() {
			if strings.Contains(block.GetReasoning().GetText(), "final thought") ||
				strings.Contains(block.GetText().GetText(), "final thought") {
				t.Fatalf("unrendered final reasoning was published before its text row: %s", draft.Event.GetType())
			}
		}
	}

	home, path = writeClaudeNativeTranscript(t, rows)
	full, err := ParseClaudeSession("dev-1", home, path)
	if err != nil {
		t.Fatal(err)
	}
	drafts, err = claudeSessionEvents(full, converterContext{Running: false, FallbackTS: full.UpdatedAtMS})
	if err != nil {
		t.Fatal(err)
	}
	convRequireValid(t, drafts)
	var final *waystationv2.ConversationEvent
	assistantCount := 0
	for _, draft := range drafts {
		if draft.Event.GetType() == EventAssistantMessage {
			assistantCount++
			final = draft.Event
		}
	}
	if assistantCount != 2 {
		t.Fatalf("assistant messages = %d, want one for the tool response and one final response", assistantCount)
	}
	if final.GetMessageId() != nativeMessageID("claude", full.SessionID, "claude_a-text-2") {
		t.Fatalf("final assistant message id = %q", final.GetMessageId())
	}
	var finalText, finalReasoning string
	for _, block := range final.GetBody().GetAssistantMessage().GetContent() {
		if block.GetText() != nil {
			finalText += block.GetText().GetText()
		}
		if block.GetReasoning() != nil {
			finalReasoning += block.GetReasoning().GetText()
		}
	}
	if finalText != "final answer" || finalReasoning != "final thought" {
		t.Fatalf("final settlement text=%q reasoning=%q", finalText, finalReasoning)
	}
}

func TestClaudeNativeTurnOpen(t *testing.T) {
	item := func(ordinal int, kind, payload string) ParsedItem {
		return ParsedItem{ItemID: strings.Repeat("x", ordinal), Kind: kind, Ordinal: ordinal, PayloadJSON: []byte(payload)}
	}
	user := item(1, "message", `{"role":"user","blocks":[{"type":"text","text":"go"}]}`)
	reasonTool := item(2, "reasoning", `{"text":"thinking","messageId":"m1","stopReason":"tool_use"}`)
	call := item(3, "tool_call", `{"toolName":"Bash","callId":"t1","status":"running","messageId":"m1","stopReason":"tool_use"}`)
	result := item(3, "tool_call", `{"toolName":"Bash","callId":"t1","status":"completed","messageId":"m1","stopReason":"tool_use"}`)
	thinkFinal := item(4, "reasoning", `{"text":"almost","messageId":"m2","stopReason":"end_turn"}`)
	textFinal := item(5, "message", `{"role":"assistant","messageId":"m2","stopReason":"end_turn","blocks":[{"type":"text","text":"answer"}]}`)
	legacyText := item(2, "message", `{"role":"assistant","blocks":[{"type":"text","text":"answer"}]}`)
	legacyThink := item(3, "reasoning", `{"text":"thought"}`)

	cases := []struct {
		name  string
		items []ParsedItem
		want  bool
	}{
		{name: "tool use open", items: []ParsedItem{user, reasonTool, call}, want: true},
		{name: "tool result still open", items: []ParsedItem{user, reasonTool, result}, want: true},
		{name: "reasoning-only final stays open", items: []ParsedItem{user, reasonTool, result, thinkFinal}, want: true},
		{name: "final text settles", items: []ParsedItem{user, reasonTool, result, thinkFinal, textFinal}, want: false},
		{name: "new user opens", items: []ParsedItem{user, result, thinkFinal, textFinal, {ItemID: "u2", Kind: "message", Ordinal: 6, PayloadJSON: []byte(`{"role":"user","blocks":[{"type":"text","text":"again"}]}`)}}, want: true},
		{name: "legacy closed", items: []ParsedItem{user, legacyText}, want: false},
		{name: "legacy reasoning closed", items: []ParsedItem{user, legacyText, legacyThink}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := claudeNativeTurnOpen(tc.items); got != tc.want {
				t.Fatalf("claudeNativeTurnOpen = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestClaudeNativeTurnActiveRequiresRecentUpdate(t *testing.T) {
	now := time.Now().UnixMilli()
	items := []ParsedItem{
		{ItemID: "u", Kind: "message", Ordinal: 1, PayloadJSON: []byte(`{"role":"user","blocks":[{"type":"text","text":"go"}]}`)},
		{ItemID: "r", Kind: "reasoning", Ordinal: 2, PayloadJSON: []byte(`{"text":"thinking","messageId":"m1","stopReason":"tool_use"}`)},
	}
	session := &ParsedSession{HarnessKind: "claude", UpdatedAtMS: now, Items: items}
	if !claudeNativeTurnActive(session) {
		t.Fatal("recent open Claude turn must be active")
	}
	session.UpdatedAtMS = now - int64((maxClaudeNativeOpenTurnAge+time.Second)/time.Millisecond)
	if claudeNativeTurnActive(session) {
		t.Fatal("stale open Claude turn must not stay running forever")
	}
	acp := &ParsedSession{HarnessKind: "acp", EventDialect: "claude", UpdatedAtMS: now, Items: items}
	if !claudeNativeTurnActive(acp) {
		t.Fatal("ACP session projected onto Claude history must use the Claude native open turn")
	}
}

func TestClaudeClosedMarkerSuppressesStaleOpenTurnUntilTranscriptAdvances(t *testing.T) {
	runtime, _ := newCommandTestRuntime(t)
	now := time.Now().UnixMilli()
	items := []ParsedItem{
		{ItemID: "u", Kind: "message", Ordinal: 1, PayloadJSON: []byte(`{"role":"user","blocks":[{"type":"text","text":"go"}]}`)},
		{ItemID: "r", Kind: "reasoning", Ordinal: 2, PayloadJSON: []byte(`{"text":"thinking","messageId":"m1","stopReason":"tool_use"}`)},
	}
	session := &ParsedSession{SessionID: "ses-1", HarnessKind: "claude", UpdatedAtMS: now, Items: items}
	if !runtime.claudeNativeTurnActive(session) {
		t.Fatal("open native turn should be active before a failed-run marker")
	}
	runtime.mu.Lock()
	runtime.claudeTurnClosedAt[session.SessionID] = now
	runtime.mu.Unlock()
	if runtime.claudeNativeTurnActive(session) {
		t.Fatal("a closed failed-run marker must suppress the stale open turn")
	}
	session.UpdatedAtMS = now + 1
	if !runtime.claudeNativeTurnActive(session) {
		t.Fatal("a transcript that advanced should be allowed to open a new turn")
	}
	runtime.mu.Lock()
	_, stillSet := runtime.claudeTurnClosedAt[session.SessionID]
	runtime.mu.Unlock()
	if stillSet {
		t.Fatal("closed marker should be dropped after the transcript advances")
	}
}

func TestClaudeInterruptMarkerClosesNativeTurn(t *testing.T) {
	rows := []string{
		`{"type":"user","uuid":"u-1","timestamp":"2026-12-16T15:24:50Z","message":{"role":"user","content":[{"type":"text","text":"go"}]}}`,
		`{"type":"assistant","uuid":"a-1","timestamp":"2026-12-16T15:24:51Z","message":{"id":"msg_one","role":"assistant","model":"deepseek-v4.1-flash","stop_reason":"tool_use","content":[{"type":"thinking","thinking":"working"}]}}`,
		`{"type":"user","uuid":"u-int","timestamp":"2026-12-16T15:24:52Z","message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user]"}]}}`,
	}
	home, path := writeClaudeNativeTranscript(t, rows)
	session, err := ParseClaudeSession("dev-1", home, path)
	if err != nil {
		t.Fatal(err)
	}
	if session.NativeTurnOpen {
		t.Fatal("the synthetic user interrupt row must close the native turn")
	}
}
