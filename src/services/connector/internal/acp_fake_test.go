package internal

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
)

// TestMain doubles as the fake ACP agent entry point. The child is the same
// test binary with AW_ACP_FAKE_SERVER=1 set by the adapter config, so
// tests exercise the real os/exec + NDJSON path without relying on Pi or the
// network. The env check happens before m.Run so the test framework writes
// nothing to the JSON-RPC stdout stream.
func TestMain(m *testing.M) {
	if os.Getenv("AW_ACP_FAKE_SERVER") == "1" {
		os.Exit(runACPFakeServer())
	}
	os.Exit(m.Run())
}

type fakeACP struct {
	scenario string
	scanner  *bufio.Scanner
	writeMu  sync.Mutex

	initDone        bool
	sessionCount    int
	permissionCount int
	permissionSeq   int
	prompts         map[string]fakeACPPrompt
	deferredPrompt  *fakeACPPrompt
	permissions     map[string]fakeACPPrompt
	waiting         map[string]fakeACPPrompt
	timedOut        map[string]fakeACPPrompt
	unknownCode     int
}

type fakeACPPrompt struct {
	id        json.RawMessage
	sessionID string
	text      string
	prompt    json.RawMessage
	meta      json.RawMessage
}

type fakeACPMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func runACPFakeServer() int {
	server := &fakeACP{
		scenario: os.Getenv("ACP_FAKE_SCENARIO"),
		scanner:  bufio.NewScanner(os.Stdin),
		prompts:  map[string]fakeACPPrompt{}, permissions: map[string]fakeACPPrompt{},
		waiting: map[string]fakeACPPrompt{}, timedOut: map[string]fakeACPPrompt{},
	}
	server.scanner.Buffer(make([]byte, 64*1024), 2*1024*1024)
	for server.scanner.Scan() {
		line := bytes.TrimSpace(server.scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var message fakeACPMessage
		if err := json.Unmarshal(line, &message); err != nil {
			continue
		}
		if message.Method == "" {
			server.handleResponse(message)
			continue
		}
		if !server.handleRequest(message) {
			return 0
		}
	}
	return 0
}

func (f *fakeACP) handleRequest(message fakeACPMessage) bool {
	switch message.Method {
	case "initialize":
		if f.scenario == "crash_init" {
			os.Exit(1)
		}
		f.initDone = true
		version := 1
		if f.scenario == "mismatch" {
			version = 2
		}
		capabilities := map[string]any{
			"loadSession": true,
			"sessionCapabilities": map[string]any{
				"list":   true,
				"resume": true,
			},
		}
		switch f.scenario {
		case "no_list":
			capabilities = map[string]any{}
		case "list_only":
			capabilities = map[string]any{"sessionCapabilities": map[string]any{"list": true}}
		case "resume_only":
			capabilities = map[string]any{"sessionCapabilities": map[string]any{"resume": true}}
		}
		if f.scenario == "no_permission" {
			capabilities["permissionRequests"] = false
		}
		if f.scenario == "image" {
			capabilities["promptCapabilities"] = map[string]any{"image": true, "audio": false, "embeddedContext": false}
		}
		f.respond(message.ID, map[string]any{
			"protocolVersion": version, "agentCapabilities": capabilities,
			"agentInfo": map[string]any{"name": "fake-acp", "version": "1.2.3"},
		})
		if f.scenario == "unknown_request" {
			f.request("srv-unknown", "agent/unsupported", map[string]any{})
		}
	case "session/new":
		if f.scenario == "bad_json" {
			f.writeRaw("{\"jsonrpc\":\"2.0\",\"id\":\n")
			return true
		}
		if f.scenario == "partial_frame" {
			f.writeRaw(`{"jsonrpc":"2.0","result":{"sessionId":"partial"}}`)
			os.Exit(0)
		}
		if f.scenario == "large_frame" {
			f.writeRaw(`{"jsonrpc":"2.0","result":{"pad":"` + strings.Repeat("x", acpMaxFrameBytes+128) + `"}}` + "\n")
			return true
		}
		f.sessionCount++
		f.respond(message.ID, map[string]any{"sessionId": fmt.Sprintf("native-new-%d", f.sessionCount)})
	case "session/list":
		var params struct {
			Cursor string `json:"cursor"`
		}
		_ = json.Unmarshal(message.Params, &params)
		if f.scenario == "empty_list" {
			f.respond(message.ID, map[string]any{"sessions": []any{}})
			return true
		}
		if params.Cursor == "" {
			f.respond(message.ID, map[string]any{
				"sessions": []map[string]any{
					{"sessionId": "native-s1", "cwd": "/tmp", "title": "Listed one"},
					{"sessionId": "native-s2", "cwd": "/tmp", "title": "Listed two"},
				},
				"nextCursor": "page2",
			})
			return true
		}
		f.respond(message.ID, map[string]any{
			"sessions": []map[string]any{{"sessionId": "native-s3", "cwd": "/tmp", "title": "Listed three"}},
		})
	case "session/load":
		var params struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(message.Params, &params)
		f.notify("session/update", map[string]any{
			"sessionId": params.SessionID,
			"update": map[string]any{
				"sessionUpdate": "user_message_chunk",
				"content":       map[string]any{"type": "text", "text": "loaded question"},
			},
		})
		f.notify("session/update", map[string]any{
			"sessionId": params.SessionID,
			"update": map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content":       map[string]any{"type": "text", "text": "loaded answer"},
			},
		})
		f.respond(message.ID, map[string]any{})
	case "session/resume":
		f.respond(message.ID, map[string]any{})
	case "session/prompt":
		var params struct {
			SessionID string          `json:"sessionId"`
			Prompt    json.RawMessage `json:"prompt"`
			Meta      json.RawMessage `json:"_meta"`
		}
		if err := json.Unmarshal(message.Params, &params); err != nil {
			f.respondError(message.ID, -32602, "invalid prompt")
			return true
		}
		var blocks []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			MIMEType string `json:"mimeType"`
			Data     string `json:"data"`
		}
		if err := json.Unmarshal(params.Prompt, &blocks); err != nil {
			f.respondError(message.ID, -32602, "prompt is not a content block array")
			return true
		}
		text := ""
		for _, block := range blocks {
			if block.Type == "text" {
				text += block.Text
			}
			if block.Type == "image" && (block.MIMEType == "" || block.Data == "") {
				f.respondError(message.ID, -32602, "image content requires mimeType and data")
				return true
			}
		}
		prompt := fakeACPPrompt{
			id: message.ID, sessionID: params.SessionID, text: text,
			prompt: params.Prompt, meta: params.Meta,
		}
		switch {
		case f.scenario == "crash" || strings.Contains(text, "crash"):
			os.Exit(1)
		case strings.Contains(text, "timeout"):
			f.timedOut[params.SessionID] = prompt
		case strings.Contains(text, "permission"):
			f.startPermission(prompt)
		case strings.Contains(text, "wait"):
			f.waiting[params.SessionID] = prompt
			f.notify("session/update", map[string]any{
				"sessionId": params.SessionID,
				"update": map[string]any{
					"sessionUpdate": "agent_message_chunk",
					"content":       map[string]any{"type": "text", "text": "waiting"},
				},
			})
		default:
			if f.scenario == "unknown_request" && f.unknownCode == 0 {
				f.deferredPrompt = &prompt
				return true
			}
			f.sendNormalUpdates(prompt)
			f.respond(prompt.id, map[string]any{"stopReason": "end_turn"})
		}
	case "session/cancel":
		var params struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(message.Params, &params)
		if prompt, ok := f.waiting[params.SessionID]; ok {
			delete(f.waiting, params.SessionID)
			f.respond(prompt.id, map[string]any{"stopReason": "cancelled"})
		}
		if prompt, ok := f.timedOut[params.SessionID]; ok {
			delete(f.timedOut, params.SessionID)
			f.respond(prompt.id, map[string]any{"stopReason": "cancelled"})
		}
	default:
		f.respondError(message.ID, -32601, "method not found")
	}
	return true
}

func (f *fakeACP) handleResponse(message fakeACPMessage) {
	if string(message.ID) == `"srv-unknown"` {
		if message.Error != nil {
			f.unknownCode = message.Error.Code
		}
		if f.deferredPrompt != nil {
			prompt := *f.deferredPrompt
			f.deferredPrompt = nil
			f.sendNormalUpdates(prompt)
			f.respond(prompt.id, map[string]any{"stopReason": "end_turn"})
		}
		return
	}
	var permissionPrompt fakeACPPrompt
	found := false
	for id, prompt := range f.permissions {
		if string(message.ID) == id {
			permissionPrompt = prompt
			delete(f.permissions, id)
			found = true
			break
		}
	}
	if !found {
		return
	}
	outcome := "cancelled"
	option := ""
	var result struct {
		Outcome struct {
			Outcome  string `json:"outcome"`
			OptionID string `json:"optionId"`
		} `json:"outcome"`
	}
	if json.Unmarshal(message.Result, &result) == nil {
		outcome = result.Outcome.Outcome
		option = result.Outcome.OptionID
	}
	f.notify("session/update", map[string]any{
		"sessionId": permissionPrompt.sessionID,
		"update": map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"content":       map[string]any{"type": "text", "text": "permission=" + outcome + ":" + option},
		},
	})
	stopReason := "end_turn"
	if outcome != "selected" {
		stopReason = "cancelled"
	}
	f.respond(permissionPrompt.id, map[string]any{"stopReason": stopReason})
}

func (f *fakeACP) startPermission(prompt fakeACPPrompt) {
	f.permissionCount++
	f.permissionSeq++
	toolCallID := fmt.Sprintf("perm-%d", f.permissionSeq)
	requestID := fmt.Sprintf("permission-%d", f.permissionSeq)
	f.permissions[fakeIDKey(requestID)] = prompt
	f.request(requestID, "session/request_permission", map[string]any{
		"sessionId": prompt.sessionID,
		"toolCall": map[string]any{
			"toolCallId": toolCallID, "title": "Run shell", "kind": "execute", "status": "pending",
			"rawInput":  map[string]any{"command": []string{"ls", "-la"}},
			"locations": []map[string]any{{"path": "/tmp/file.txt"}},
		},
		"options": []map[string]any{
			{"optionId": "allow_once", "name": "Allow once", "kind": "allow_once"},
			{"optionId": "reject_once", "name": "Reject", "kind": "reject_once"},
		},
	})
}

func (f *fakeACP) sendNormalUpdates(prompt fakeACPPrompt) {
	if f.scenario == "message_id" {
		f.notify("session/update", map[string]any{
			"sessionId": prompt.sessionID,
			"update": map[string]any{
				"sessionUpdate": "user_message_chunk",
				"messageId":     "user-1",
				"content":       map[string]any{"type": "text", "text": prompt.text},
			},
		})
		f.notify("session/update", map[string]any{
			"sessionId": prompt.sessionID,
			"update": map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"messageId":     "assistant-1",
				"content":       map[string]any{"type": "text", "text": "Hi "},
			},
		})
		f.notify("session/update", map[string]any{
			"sessionId": prompt.sessionID,
			"update": map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"messageId":     "assistant-1",
				"content":       map[string]any{"type": "text", "text": "there"},
			},
		})
		return
	}
	f.notify("session/update", map[string]any{
		"sessionId": prompt.sessionID,
		"update": map[string]any{
			"sessionUpdate": "user_message_chunk",
			"content":       map[string]any{"type": "text", "text": prompt.text},
		},
	})
	f.notify("session/update", map[string]any{
		"sessionId": prompt.sessionID,
		"update": map[string]any{
			"sessionUpdate": "agent_thought_chunk",
			"content":       map[string]any{"type": "text", "text": "thinking about " + prompt.text},
		},
	})
	f.notify("session/update", map[string]any{
		"sessionId": prompt.sessionID,
		"update": map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"content":       map[string]any{"type": "text", "text": "Hi "},
		},
	})
	f.notify("session/update", map[string]any{
		"sessionId": prompt.sessionID,
		"update": map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"content":       map[string]any{"type": "text", "text": "there"},
		},
	})
	// Repeated identical chunk: the adapter must not append a second "there".
	f.notify("session/update", map[string]any{
		"sessionId": prompt.sessionID,
		"update": map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"content":       map[string]any{"type": "text", "text": "there"},
		},
	})
	if f.unknownCode != 0 {
		f.notify("session/update", map[string]any{
			"sessionId": prompt.sessionID,
			"update": map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content":       map[string]any{"type": "text", "text": fmt.Sprintf("unknown-request-code=%d", f.unknownCode)},
			},
		})
	}
	f.notify("session/update", map[string]any{
		"sessionId": prompt.sessionID,
		"update": map[string]any{
			"sessionUpdate": "tool_call", "toolCallId": "call-1", "title": "shell",
			"kind": "execute", "status": "pending",
			"rawInput": map[string]any{"command": []string{"ls", "-la"}},
		},
	})
	f.notify("session/update", map[string]any{
		"sessionId": prompt.sessionID,
		"update": map[string]any{
			"sessionUpdate": "tool_call_update", "toolCallId": "call-1", "status": "completed",
			"rawOutput": "file.txt\n",
			"content":   []map[string]any{{"type": "content", "content": map[string]any{"type": "text", "text": "file.txt"}}},
		},
	})
	f.notify("session/update", map[string]any{
		"sessionId": prompt.sessionID,
		"update": map[string]any{
			"sessionUpdate": "plan",
			"entries": []map[string]any{
				{"content": "step one", "priority": "high", "status": "pending"},
				{"content": "step two", "priority": "low", "status": "completed"},
			},
		},
	})
	f.notify("session/update", map[string]any{
		"sessionId": prompt.sessionID,
		"update":    map[string]any{"sessionUpdate": "future_update", "secret": "keep"},
	})
	f.notify("session/update", map[string]any{
		"sessionId": prompt.sessionID,
		"update":    map[string]any{"sessionUpdate": "config_option_update", "configOptions": []any{}},
	})
	f.notify("session/update", map[string]any{
		"sessionId": prompt.sessionID,
		"update": map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"content": map[string]any{
				"type": "image", "mimeType": "image/png", "uri": "file:///tmp/image.png",
				"data": "BASE64DATA_SHOULD_NOT_APPEAR",
			},
		},
	})
	f.notify("agent/future_notification", map[string]any{
		"sessionId": prompt.sessionID, "detail": "unknown notification",
	})
	if f.scenario == "image" {
		// Echo the raw prompt blocks and _meta so the parent test can assert the
		// exact wire shape without any agent-specific decoding.
		summary, _ := json.Marshal(map[string]any{
			"prompt": json.RawMessage(prompt.prompt),
			"meta":   json.RawMessage(prompt.meta),
		})
		f.notify("session/update", map[string]any{
			"sessionId": prompt.sessionID,
			"update": map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content":       map[string]any{"type": "text", "text": acpFakePromptSummaryMarker + string(summary)},
			},
		})
	}
}

const acpFakePromptSummaryMarker = "acp-prompt-summary:"

func fakeIDKey(value any) string {
	data, _ := json.Marshal(value)
	return string(data)
}

func (f *fakeACP) respond(id json.RawMessage, result any) {
	f.write(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (f *fakeACP) respondError(id json.RawMessage, code int, message string) {
	f.write(map[string]any{
		"jsonrpc": "2.0", "id": id,
		"error": map[string]any{"code": code, "message": message},
	})
}

func (f *fakeACP) request(id any, method string, params any) {
	f.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
}

func (f *fakeACP) notify(method string, params any) {
	f.write(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

func (f *fakeACP) write(value any) {
	data, err := json.Marshal(value)
	if err != nil {
		return
	}
	f.writeRaw(string(data) + "\n")
}

func (f *fakeACP) writeRaw(line string) {
	f.writeMu.Lock()
	defer f.writeMu.Unlock()
	_, _ = os.Stdout.WriteString(line)
}
