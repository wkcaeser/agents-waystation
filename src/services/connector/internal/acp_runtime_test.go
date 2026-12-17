package internal

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newACPFakeRuntime(t *testing.T, scenario string) (*Runtime, *ACPAdapter, string) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	configPath := filepath.Join(t.TempDir(), "acp.json")
	config := map[string]any{
		"agents": []map[string]any{{
			"name": "pi", "displayName": "Pi runtime", "command": []string{executable, "-test.run=^$"},
			"cwd": root,
			"env": map[string]string{"WAYSTATION_ACP_FAKE_SERVER": "1", "ACP_FAKE_SCENARIO": scenario},
		}},
	}
	data, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	runtime := NewRuntime(Config{ACPConfig: configPath, WorkspaceRoots: []string{root}, IntervalSec: 1},
		State{DeviceID: "dev-acp-runtime"}, nil, logger)
	manager := runtime.acpManagerFor()
	if manager == nil {
		t.Fatal("ACP manager was not loaded")
	}
	t.Cleanup(func() {
		_ = manager.Close()
		runtime.notices.Close()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	scan, err := manager.Scan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runtime.mu.Lock()
	runtime.scan = scan
	runtime.mu.Unlock()
	adapters := manager.Adapters()
	if len(adapters) != 1 {
		t.Fatalf("adapters = %d, want 1", len(adapters))
	}
	return runtime, adapters[0], root
}

func acpRuntimeCommand(t *testing.T, runtime *Runtime, kind, sessionID, payload string) (string, []byte, error) {
	t.Helper()
	return runtime.executeCommand(context.Background(), &Command{
		CommandId: "cmd-" + kind + "-" + sessionID, SessionId: sessionID, Kind: kind, PayloadJson: payload,
	})
}

func TestACPRuntimeCreateSendInterrupt(t *testing.T) {
	runtime, adapter, root := newACPFakeRuntime(t, "full")
	runtime.mu.Lock()
	harnessID := runtime.scan.Harnesses[0].GetHarnessId()
	runtime.mu.Unlock()
	createPayload := acpConfigJSON(t, map[string]any{
		"cwd": root, "initialText": "hello runtime", "harnessId": harnessID,
	})
	state, raw, err := acpRuntimeCommand(t, runtime, "session.create", "", string(createPayload))
	if err != nil || state != "succeeded" {
		t.Fatalf("create = %q %s err=%v", state, raw, err)
	}
	var created ACPRunResult
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatal(err)
	}
	if created.SessionID == "" || created.NativeSessionID == "" || created.Status != "completed" {
		t.Fatalf("created = %+v", created)
	}
	if !strings.Contains(created.LastMessage, "Hi there") {
		t.Fatalf("create last message = %q", created.LastMessage)
	}
	runtime.mu.Lock()
	_, inScan := runtime.scan.ByID[created.SessionID]
	runtime.mu.Unlock()
	if !inScan {
		t.Fatal("created ACP session was not merged into the runtime scan")
	}

	sendPayload := acpConfigJSON(t, map[string]any{"text": "second"})
	state, raw, err = acpRuntimeCommand(t, runtime, "session.send", created.SessionID, string(sendPayload))
	if err != nil || state != "succeeded" {
		t.Fatalf("send = %q %s err=%v", state, raw, err)
	}
	var sent ACPRunResult
	if err := json.Unmarshal(raw, &sent); err != nil {
		t.Fatal(err)
	}
	if sent.UserMessageItemID == "" || !strings.Contains(sent.LastMessage, "Hi there") {
		t.Fatalf("send = %+v", sent)
	}

	// Attachments are rejected before materialization because ACP advertises
	// attachments=false.
	state, _, err = acpRuntimeCommand(t, runtime, "session.send", created.SessionID, `{"text":"x","attachmentIds":["a1"]}`)
	if state != "failed" || commandFailureCode(err) != "unsupported_capability" {
		t.Fatalf("attachment send = %q err=%v code=%q", state, err, commandFailureCode(err))
	}

	// A prompt with a long wait can be interrupted through session.interrupt.
	type outcome struct {
		state string
		raw   []byte
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		state, raw, err := acpRuntimeCommand(t, runtime, "session.send", created.SessionID, `{"text":"please wait"}`)
		done <- outcome{state, raw, err}
	}()
	waitForACP(t, 5*time.Second, func() bool {
		snapshot := adapter.Session(created.NativeSessionID)
		return snapshot != nil && strings.Contains(acpTestAllMessageText(t, snapshot), "waiting")
	}, "runtime ACP prompt did not start waiting")
	state, raw, err = acpRuntimeCommand(t, runtime, "session.interrupt", created.SessionID, `{}`)
	if err != nil || state != "succeeded" {
		t.Fatalf("interrupt = %q %s err=%v", state, raw, err)
	}
	var interruptResult struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(raw, &interruptResult); err != nil || interruptResult.Status != "interrupted" {
		t.Fatalf("interrupt result = %s err=%v", raw, err)
	}
	select {
	case result := <-done:
		if result.err != nil || result.state != "succeeded" {
			t.Fatalf("interrupted send = %q err=%v", result.state, result.err)
		}
		var sent ACPRunResult
		if err := json.Unmarshal(result.raw, &sent); err != nil || sent.Status != "cancelled" {
			t.Fatalf("interrupted send result = %s err=%v", result.raw, err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("interrupted send did not finish")
	}
}

func TestACPRuntimeNoticeRespond(t *testing.T) {
	runtime, _, root := newACPFakeRuntime(t, "full")
	runtime.mu.Lock()
	harnessID := runtime.scan.Harnesses[0].GetHarnessId()
	runtime.mu.Unlock()
	createPayload := acpConfigJSON(t, map[string]any{"cwd": root, "harnessId": harnessID})
	state, raw, err := acpRuntimeCommand(t, runtime, "session.create", "", string(createPayload))
	if err != nil || state != "succeeded" {
		t.Fatalf("create = %q %s err=%v", state, raw, err)
	}
	var created ACPRunResult
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatal(err)
	}
	opened := make(chan NoticeSnapshot, 4)
	runtime.notices.SetEmitter(func(snapshot NoticeSnapshot) {
		if snapshot.Status == NoticeStatusOpen {
			opened <- snapshot
		}
	})
	type outcome struct {
		state string
		raw   []byte
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		state, raw, err := acpRuntimeCommand(t, runtime, "session.send", created.SessionID, `{"text":"please permission"}`)
		done <- outcome{state, raw, err}
	}()
	var notice NoticeSnapshot
	select {
	case notice = <-opened:
	case <-time.After(10 * time.Second):
		t.Fatal("runtime did not open an ACP permission notice")
	}
	respondPayload := acpConfigJSON(t, map[string]any{
		"noticeId": notice.NoticeID, "noticeRevision": notice.Revision, "optionId": "allow_once",
	})
	state, raw, err = acpRuntimeCommand(t, runtime, "notice.respond", created.SessionID, string(respondPayload))
	if err != nil || state != "succeeded" {
		t.Fatalf("notice.respond = %q %s err=%v", state, raw, err)
	}
	select {
	case result := <-done:
		if result.err != nil || result.state != "succeeded" {
			t.Fatalf("permission prompt = %q err=%v", result.state, result.err)
		}
		var sent ACPRunResult
		if err := json.Unmarshal(result.raw, &sent); err != nil || !strings.Contains(sent.LastMessage, "permission=selected:allow_once") {
			t.Fatalf("permission prompt result = %s err=%v", result.raw, err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("permission prompt did not finish")
	}
}

func acpPromptSummary(t *testing.T, lastMessage string) ([]json.RawMessage, map[string]string) {
	t.Helper()
	index := strings.LastIndex(lastMessage, acpFakePromptSummaryMarker)
	if index < 0 {
		t.Fatalf("last message %q has no ACP prompt summary", lastMessage)
	}
	var summary struct {
		Prompt []json.RawMessage `json:"prompt"`
		Meta   map[string]string `json:"meta"`
	}
	if err := json.Unmarshal([]byte(lastMessage[index+len(acpFakePromptSummaryMarker):]), &summary); err != nil {
		t.Fatalf("decode ACP prompt summary: %v", err)
	}
	return summary.Prompt, summary.Meta
}

func TestACPRuntimeImagePromptContentBlocksAndCleanup(t *testing.T) {
	runtime, adapter, root := newACPFakeRuntime(t, "image")
	runtime.attachments = testAttachmentMaterializer(t)
	body := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x01, 0x02, 0xff}
	var assetRequests atomic.Int32
	assetServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assetRequests.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(body)
	}))
	defer assetServer.Close()
	descriptor := attachmentDescriptorFor(assetServer.URL, body, "image/png", "screen.png")

	runtime.mu.Lock()
	harnessID := runtime.scan.Harnesses[0].GetHarnessId()
	runtime.mu.Unlock()

	// session.create carries the first prompt, including image blocks.
	createPayload := acpConfigJSON(t, map[string]any{
		"cwd": root, "initialText": "what is this", "harnessId": harnessID,
		"attachmentIds": []string{descriptor.ID}, "attachments": []attachmentDescriptor{descriptor},
	})
	createCommand := &Command{
		CommandId: "cmd-acp-image-create", ClientMessageId: "cm-acp-image-create",
		Kind: "session.create", PayloadJson: string(createPayload),
	}
	state, raw, err := runtime.executeCommand(context.Background(), createCommand)
	if err != nil || state != "succeeded" {
		t.Fatalf("create = %q %s err=%v", state, raw, err)
	}
	var created ACPRunResult
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatal(err)
	}
	blocks, meta := acpPromptSummary(t, created.LastMessage)
	if len(blocks) != 2 {
		t.Fatalf("create prompt blocks = %d, want text + image", len(blocks))
	}
	var textBlock struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(blocks[0], &textBlock); err != nil {
		t.Fatal(err)
	}
	var textFields map[string]json.RawMessage
	if err := json.Unmarshal(blocks[0], &textFields); err != nil {
		t.Fatal(err)
	}
	if len(textFields) != 2 || textBlock.Type != "text" || textBlock.Text != "what is this" {
		t.Fatalf("create text block = %s", blocks[0])
	}
	var imageFields map[string]json.RawMessage
	if err := json.Unmarshal(blocks[1], &imageFields); err != nil {
		t.Fatal(err)
	}
	if len(imageFields) != 3 {
		t.Fatalf("image block fields = %d (%s), want exactly type/mimeType/data", len(imageFields), blocks[1])
	}
	var imageBlock struct {
		Type     string `json:"type"`
		MIMEType string `json:"mimeType"`
		Data     string `json:"data"`
	}
	if err := json.Unmarshal(blocks[1], &imageBlock); err != nil {
		t.Fatal(err)
	}
	wantBase64 := base64.StdEncoding.EncodeToString(body)
	if imageBlock.Type != "image" || imageBlock.MIMEType != "image/png" || imageBlock.Data != wantBase64 {
		t.Fatalf("image block = %+v, want mime=image/png data=%q", imageBlock, wantBase64)
	}
	if meta["waystation.clientMessageId"] != "cm-acp-image-create" {
		t.Fatalf("create _meta = %+v", meta)
	}
	if assetRequests.Load() != 1 {
		t.Fatalf("attachment downloads = %d, want 1", assetRequests.Load())
	}
	if _, statErr := os.Stat(filepath.Join(runtime.attachments.tempBase, sanitizeCommandID("cmd-acp-image-create"))); !os.IsNotExist(statErr) {
		t.Fatalf("attachment temp root still exists after create: %v", statErr)
	}

	// The optimistic user item stays text-only; the native image echo is
	// suppressed instead of being copied into WTP.
	snapshot := adapter.Session(created.NativeSessionID)
	userTexts := 0
	for _, item := range snapshot.Items {
		if item.Kind != "message" {
			continue
		}
		role, text := acpTestMessage(t, item)
		if role == "user" {
			userTexts++
			if text != "what is this" {
				t.Fatalf("optimistic user text = %q", text)
			}
			if strings.Contains(string(item.PayloadJSON), wantBase64) {
				t.Fatal("image base64 leaked into the optimistic user item")
			}
		}
	}
	if userTexts != 1 {
		t.Fatalf("user items = %d, want exactly one optimistic item", userTexts)
	}

	// Text-only send on the same image-capable agent keeps the original single
	// text block shape and never synthesizes an image block.
	sendPayload := acpConfigJSON(t, map[string]any{"text": "plain text only"})
	sendCommand := &Command{
		CommandId: "cmd-acp-text-only", SessionId: created.SessionID,
		ClientMessageId: "cm-acp-text-only", Kind: "session.send", PayloadJson: string(sendPayload),
	}
	state, raw, err = runtime.executeCommand(context.Background(), sendCommand)
	if err != nil || state != "succeeded" {
		t.Fatalf("text-only send = %q %s err=%v", state, raw, err)
	}
	var sent ACPRunResult
	if err := json.Unmarshal(raw, &sent); err != nil {
		t.Fatal(err)
	}
	blocks, meta = acpPromptSummary(t, sent.LastMessage)
	if len(blocks) != 1 {
		t.Fatalf("text-only prompt blocks = %s, want exactly one text block", blocks)
	}
	var textOnly struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(blocks[0], &textOnly); err != nil {
		t.Fatal(err)
	}
	if textOnly.Type != "text" || textOnly.Text != "plain text only" {
		t.Fatalf("text-only block = %s", blocks[0])
	}
	if meta["waystation.clientMessageId"] != "cm-acp-text-only" {
		t.Fatalf("send _meta = %+v", meta)
	}
}

func TestACPRuntimeRejectsImagePromptWithoutAdvertisedCapability(t *testing.T) {
	runtime, _, root := newACPFakeRuntime(t, "full")
	runtime.attachments = testAttachmentMaterializer(t)
	body := []byte("not-downloaded")
	assetServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("attachment was downloaded for an agent without image prompt support")
	}))
	defer assetServer.Close()
	descriptor := attachmentDescriptorFor(assetServer.URL, body, "image/png", "screen.png")
	runtime.mu.Lock()
	harnessID := runtime.scan.Harnesses[0].GetHarnessId()
	runtime.mu.Unlock()
	payload := acpConfigJSON(t, map[string]any{
		"cwd": root, "initialText": "image", "harnessId": harnessID,
		"attachmentIds": []string{descriptor.ID}, "attachments": []attachmentDescriptor{descriptor},
	})
	state, _, err := acpRuntimeCommand(t, runtime, "session.create", "", string(payload))
	if state != "failed" || commandFailureCode(err) != "unsupported_capability" {
		t.Fatalf("create = %q err=%v (code %q)", state, err, commandFailureCode(err))
	}
}
