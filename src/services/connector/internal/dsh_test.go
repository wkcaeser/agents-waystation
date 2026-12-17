package internal

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

func compressDSHJSONL(t *testing.T, home, nativeID string, lines []string) string {
	t.Helper()
	dir := filepath.Join(home, "sessions", "--tmp-dsh-project--", nativeID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	var compressed bytes.Buffer
	writer, err := zstd.NewWriter(&compressed)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range lines {
		if _, err := writer.Write([]byte(line + "\n")); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "session.v4.jsonl.zstd")
	if err := os.WriteFile(path, compressed.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func dshFixtureLines() []string {
	return []string{
		`{"type":"session","version":4,"id":"session-11111111-1111-7111-8111-111111111111","createdAt":1794125000000,"cwd":"/tmp/dsh-project","agentPreset":"default"}`,
		`{"type":"permission/preset","seq":0,"time":1,"data":{"preset":"read-only"}}`,
		`{"type":"sandbox/mode","seq":1,"time":2,"data":{"mode":"read-only"}}`,
		`{"type":"approval/policy","seq":2,"time":3,"data":{"policy":"ask"}}`,
		`{"type":"session/title","seq":3,"time":4,"data":{"title":"DSH fixture title","messageSeqs":[4],"source":{"kind":"fallback"}}}`,
		`{"type":"user/message","seq":4,"time":5,"data":{"content":[{"type":"text","text":"hello dsh"}],"role":"user","id":"m1"}}`,
		`{"type":"assistant/message","seq":5,"time":6,"data":{"message":{"role":"assistant","content":[{"type":"reasoning","text":"think"},{"type":"text","text":"answer"},{"type":"tool-call","id":"call-1","name":"bash","arguments":"{\"command\":\"ls\"}"}],"id":"m2","source":{"kind":"assistant","model":"deepseek-v4"}}}}`,
		`{"type":"tool/call","seq":6,"time":7,"data":{"callId":"call-1","name":"bash","arguments":"{\"command\":\"ls\"}"}}`,
		`{"type":"tool/result","seq":7,"time":8,"data":{"message":{"toolCallId":"call-1","content":[{"type":"text","text":"file.txt"}],"isError":false,"id":"m3"},"meta":{"cwd":"/tmp/dsh-project"}}}`,
		`{"type":"system/message","seq":8,"time":9,"data":{"message":{"role":"system","content":[{"type":"text","text":"secret system prompt"}]}}}`,
		`{"type":"mystery/event","seq":9,"time":10,"data":{"foo":"bar"}}`,
		`this is not json`,
		`{"type":"todo/write","seq":10,"time":11,"data":{"todos":[{"content":"task","status":"pending"}]}}`,
	}
}

func newTestDSHScanner(t *testing.T, home string) (*DSHScanner, *Index) {
	t.Helper()
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = index.Close() })
	scanner, err := NewDSHScanner(Config{DSHHome: home, WorkspaceRoots: []string{home}}, State{DeviceID: "dev-1"}, index, func(context.Context, Config) dshProbe {
		return dshProbe{Available: true, Version: "0.2.2-rc.1", Control: true, SupportsSessionID: true, SupportsApprovalPolicy: true}
	})
	if err != nil {
		t.Fatal(err)
	}
	return scanner, index
}

func TestDSHParseAndScan(t *testing.T) {
	home := t.TempDir()
	path := compressDSHJSONL(t, home, "session-11111111-1111-7111-8111-111111111111", dshFixtureLines())
	parsed, err := parseDSHFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.header.ID != "session-11111111-1111-7111-8111-111111111111" || parsed.header.Cwd != "/tmp/dsh-project" {
		t.Fatalf("header = %+v", parsed.header)
	}
	if parsed.title != "DSH fixture title" || parsed.maxSeq != 10 || parsed.malformed != 1 {
		t.Fatalf("file metadata = title %q maxSeq %d malformed %d", parsed.title, parsed.maxSeq, parsed.malformed)
	}
	scanner, _ := newTestDSHScanner(t, home)
	result, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Harnesses) != 1 || result.Harnesses[0].GetKind() != "dsh" {
		t.Fatalf("harnesses = %+v", result.Harnesses)
	}
	if len(result.Sessions) != 1 {
		t.Fatalf("sessions = %d", len(result.Sessions))
	}
	session := result.Sessions[0]
	if session.Title != "DSH fixture title" || session.Cwd != "/tmp/dsh-project" || session.Model != "deepseek-v4" || session.PermissionMode != "read-only" {
		t.Fatalf("session metadata = title %q cwd %q model %q permission %q", session.Title, session.Cwd, session.Model, session.PermissionMode)
	}
	kinds := []string{}
	for _, item := range session.Items {
		kinds = append(kinds, item.Kind)
	}
	joined := strings.Join(kinds, ",")
	for _, want := range []string{"message", "reasoning", "tool_call", "raw"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("item kinds %v missing %s", kinds, want)
		}
	}
	for _, item := range session.Items {
		if strings.Contains(string(item.PayloadJSON), "secret system prompt") {
			t.Fatalf("system/message leaked into timeline: %+v", item)
		}
	}
	tool := findParsedByID(session.Items, "tool:call-1")
	if tool == nil || tool.Kind != "tool_call" || tool.Revision != 2 {
		t.Fatalf("tool item = %+v", tool)
	}
	var toolPayload map[string]any
	if err := json.Unmarshal(tool.PayloadJSON, &toolPayload); err != nil {
		t.Fatal(err)
	}
	if toolPayload["status"] != "succeeded" || !strings.Contains(toolPayload["output"].(string), "file.txt") {
		t.Fatalf("tool payload = %+v", toolPayload)
	}
	if findParsedByID(session.Items, "tool:call-1") == nil {
		t.Fatal("tool item missing")
	}
	if session.LatestNativeMsgID == "" {
		t.Fatal("latest native msg id is empty")
	}
	record, ok, err := scanner.index.FileOffset(path)
	if err != nil || !ok {
		t.Fatalf("file offset = %+v ok=%v err=%v", record, ok, err)
	}
	if record.Offset != 11 || record.SessionID != session.SessionID {
		t.Fatalf("file offset record = %+v", record)
	}
}

func findParsedByID(items []ParsedItem, id string) *ParsedItem {
	for i := range items {
		if items[i].ItemID == id {
			return &items[i]
		}
	}
	return nil
}

// assertItemCreatedAt proves the additive payload field is present, parses as
// RFC3339, and carries the native event time in UTC.
func assertItemCreatedAt(t *testing.T, item *ParsedItem, wantMS int64) {
	t.Helper()
	if item == nil {
		t.Fatal("createdAt assertion target item is missing")
	}
	var payload struct {
		CreatedAt string `json:"createdAt"`
	}
	if err := json.Unmarshal(item.PayloadJSON, &payload); err != nil {
		t.Fatalf("item %s payload is not JSON: %v", item.ItemID, err)
	}
	want := time.UnixMilli(wantMS).UTC().Format(time.RFC3339Nano)
	if payload.CreatedAt != want {
		t.Fatalf("item %s createdAt = %q, want %q", item.ItemID, payload.CreatedAt, want)
	}
	parsed, err := time.Parse(time.RFC3339Nano, payload.CreatedAt)
	if err != nil {
		t.Fatalf("item %s createdAt %q is not RFC3339: %v", item.ItemID, payload.CreatedAt, err)
	}
	if parsed.Location() != time.UTC {
		t.Fatalf("item %s createdAt %q is not UTC", item.ItemID, payload.CreatedAt)
	}
}

func TestParseDSHMessageCreatedAt(t *testing.T) {
	home := t.TempDir()
	const (
		nativeID        = "session-44444444-4444-7444-8444-444444444444"
		userTimeMS      = int64(1794125000123)
		assistantTimeMS = int64(1794125001500)
	)
	lines := []string{
		`{"type":"session","version":4,"id":"` + nativeID + `","createdAt":1794125000000,"cwd":"/tmp/dsh-project","agentPreset":"default"}`,
		fmt.Sprintf(`{"type":"user/message","seq":1,"time":%d,"data":{"content":[{"type":"text","text":"hello dsh"}],"role":"user","id":"m1"}}`, userTimeMS),
		fmt.Sprintf(`{"type":"assistant/message","seq":2,"time":%d,"data":{"message":{"role":"assistant","content":[{"type":"reasoning","text":"think"},{"type":"text","text":"answer"}],"id":"m2","source":{"kind":"assistant","model":"deepseek-v4"}}}}`, assistantTimeMS),
	}
	compressDSHJSONL(t, home, nativeID, lines)
	scanner, _ := newTestDSHScanner(t, home)
	result, err := scanner.Scan(context.Background())
	if err != nil || len(result.Sessions) != 1 {
		t.Fatalf("scan = %+v, %v", result, err)
	}
	var userItem, assistantItem, reasoningItem *ParsedItem
	for i := range result.Sessions[0].Items {
		item := &result.Sessions[0].Items[i]
		switch item.Kind {
		case "reasoning":
			reasoningItem = item
		case "message":
			var payload struct {
				Role string `json:"role"`
			}
			if json.Unmarshal(item.PayloadJSON, &payload) != nil {
				continue
			}
			if payload.Role == "user" {
				userItem = item
			} else if payload.Role == "assistant" {
				assistantItem = item
			}
		}
	}
	assertItemCreatedAt(t, userItem, userTimeMS)
	assertItemCreatedAt(t, assistantItem, assistantTimeMS)
	assertItemCreatedAt(t, reasoningItem, assistantTimeMS)
}

func TestDSHParsePreservesUserSourceRpcID(t *testing.T) {
	home := t.TempDir()
	const (
		nativeID = "session-55555555-5555-7555-8555-555555555555"
		rpcID    = "6f1f5a86-3c6d-4a26-9a31-5c1f9d3b7e42"
	)
	lines := []string{
		`{"type":"session","version":4,"id":"` + nativeID + `","createdAt":1794125000000,"cwd":"/tmp/dsh-project","agentPreset":"default"}`,
		`{"type":"user/message","seq":1,"time":2,"data":{"content":[{"type":"text","text":"hello dsh"}],"role":"user","id":"m1","source":{"kind":"user","rpcId":"` + rpcID + `"}}}`,
	}
	compressDSHJSONL(t, home, nativeID, lines)
	scanner, _ := newTestDSHScanner(t, home)
	result, err := scanner.Scan(context.Background())
	if err != nil || len(result.Sessions) != 1 {
		t.Fatalf("scan = %+v, %v", result, err)
	}
	for _, item := range result.Sessions[0].Items {
		if item.Kind != "message" {
			continue
		}
		var payload struct {
			Role  string `json:"role"`
			RpcID string `json:"rpcId"`
		}
		if json.Unmarshal(item.PayloadJSON, &payload) != nil || payload.Role != "user" {
			continue
		}
		if payload.RpcID != rpcID {
			t.Fatalf("user rpcId = %q, want %q", payload.RpcID, rpcID)
		}
		return
	}
	t.Fatal("user message item missing")
}

func TestDSHScannerIncrementalAndMissing(t *testing.T) {
	home := t.TempDir()
	lines := dshFixtureLines()
	path := compressDSHJSONL(t, home, "session-11111111-1111-7111-8111-111111111111", lines[:8])
	scanner, _ := newTestDSHScanner(t, home)
	first, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	before := len(first.Sessions[0].Items)
	toolBefore := findParsedByID(first.Sessions[0].Items, "tool:call-1")
	if toolBefore == nil || toolBefore.Revision != 1 {
		t.Fatalf("initial tool = %+v", toolBefore)
	}

	// Rewrite the zstd file with the old events, the tool result, and a new
	// append-only assistant message.
	updatedLines := append([]string(nil), lines[:9]...)
	updatedLines = append(updatedLines,
		`{"type":"assistant/message","seq":11,"time":12,"data":{"message":{"role":"assistant","content":[{"type":"text","text":"follow-up"}],"id":"m4","source":{"kind":"assistant","model":"deepseek-v4"}}}}`,
	)
	path = compressDSHJSONL(t, home, "session-11111111-1111-7111-8111-111111111111", updatedLines)
	second, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	session := second.Sessions[0]
	if len(session.Items) != before+1 {
		t.Fatalf("items after incremental rewrite = %d, want %d", len(session.Items), before+1)
	}
	tool := findParsedByID(session.Items, "tool:call-1")
	if tool == nil || tool.Revision != 2 {
		t.Fatalf("tool item was not merged incrementally: %+v", tool)
	}
	if findParsedByID(session.Items, "dsh_session-11111111-1111-7111-8111-111111111111_assistant_message_11") == nil {
		t.Fatalf("new assistant item missing from %+v", session.Items)
	}
	record, ok, err := scanner.index.FileOffset(path)
	if err != nil || !ok || record.Offset != 12 {
		t.Fatalf("offset after append = %+v ok=%v err=%v", record, ok, err)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	third, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if third.Sessions[0].SourceState != "missing" {
		t.Fatalf("source state after remove = %q", third.Sessions[0].SourceState)
	}
}

func TestRealDSHScanSmoke(t *testing.T) {
	if os.Getenv("WAYSTATION_DSH_SMOKE") != "1" {
		t.Skip("set WAYSTATION_DSH_SMOKE=1 to scan the local ~/.dsh read-only")
	}
	home := os.Getenv("DSH_HOME")
	if home == "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		home = filepath.Join(userHome, ".dsh")
	}
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	scanner, err := NewDSHScanner(Config{DSHHome: home}, State{DeviceID: "dsh-smoke"}, index, func(context.Context, Config) dshProbe {
		return dshProbe{Available: true, Version: "smoke", Control: false}
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Sessions) == 0 {
		t.Fatal("no real DSH sessions found")
	}
	itemCount := 0
	kinds := map[string]int{}
	for _, session := range result.Sessions {
		if session.NativeSessionID == "" || session.Cwd == "" || session.Title == "" || session.HarnessKind != "dsh" {
			t.Fatalf("real DSH session metadata is incomplete (content not logged)")
		}
		itemCount += len(session.Items)
		for _, item := range session.Items {
			kinds[item.Kind]++
		}
	}
	t.Logf("real DSH scan: harnesses=%d sessions=%d items=%d kinds=%v (content not logged)", len(result.Harnesses), len(result.Sessions), itemCount, kinds)
}

func TestParseDSHSkipsSyntheticContextAndKeepsUserImage(t *testing.T) {
	home := t.TempDir()
	lines := []string{
		`{"type":"session","version":4,"id":"session-22222222-2222-7222-8222-222222222222","createdAt":1794125000000,"cwd":"/tmp/dsh-project","agentPreset":"default"}`,
		`{"type":"user/message","seq":1,"time":1,"data":{"role":"user","id":"synthetic","source":{"kind":"time-context"},"content":[{"type":"text","text":"Time sampled while preparing turn 1, step 1: 2026-11-09T10:00:00+08:00"}]}}`,
		`{"type":"user/message","seq":2,"time":2,"data":{"role":"user","id":"real","source":{"kind":"user"},"content":[{"type":"image","attachment":{"name":"shot.png","attachmentId":"sha256:x"}},{"type":"text","text":"看看这张图"}]}}`,
	}
	compressDSHJSONL(t, home, "session-22222222-2222-7222-8222-222222222222", lines)
	scanner, _ := newTestDSHScanner(t, home)
	result, err := scanner.Scan(context.Background())
	if err != nil || len(result.Sessions) != 1 {
		t.Fatalf("scan = %+v, %v", result, err)
	}
	userMessages := 0
	for _, item := range result.Sessions[0].Items {
		if item.Kind != "message" {
			continue
		}
		var payload struct {
			Role   string `json:"role"`
			Blocks []struct {
				Type string `json:"type"`
				Text string `json:"text"`
				Name string `json:"name"`
				Path string `json:"path"`
			} `json:"blocks"`
		}
		if json.Unmarshal(item.PayloadJSON, &payload) != nil || payload.Role != "user" {
			continue
		}
		userMessages++
		if len(payload.Blocks) != 2 || payload.Blocks[0].Type != "image" || payload.Blocks[0].Name != "shot.png" ||
			payload.Blocks[0].Path != "" || payload.Blocks[1].Text != "看看这张图" {
			t.Fatalf("user blocks = %+v", payload.Blocks)
		}
	}
	if userMessages != 1 {
		t.Fatalf("user messages = %d, items=%+v", userMessages, result.Sessions[0].Items)
	}
}

func TestDSHHeaderIsSubagent(t *testing.T) {
	tests := []struct {
		name   string
		header dshHeader
		want   bool
	}{
		{name: "root session", header: dshHeader{ID: "session-root"}},
		{name: "root with delegation depth zero", header: dshHeader{ID: "session-root", DelegationDepth: 0}},
		{name: "parent session alone is not enough", header: dshHeader{ID: "session-child", ParentSession: "session-root"}},
		{name: "subagent origin", header: dshHeader{ID: "child", Origin: "subagent"}, want: true},
		{name: "subagent origin is normalized", header: dshHeader{ID: "child", Origin: " SubAgent "}, want: true},
		{name: "delegation depth alone", header: dshHeader{ID: "child", DelegationDepth: 2}, want: true},
		{name: "origin and depth", header: dshHeader{ID: "child", Origin: "subagent", DelegationDepth: 1, ParentSession: "session-root"}, want: true},
		{name: "unrelated origin", header: dshHeader{ID: "session-root", Origin: "user"}},
		{name: "negative depth is not delegation", header: dshHeader{ID: "session-root", DelegationDepth: -1}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := dshHeaderIsSubagent(test.header); got != test.want {
				t.Fatalf("dshHeaderIsSubagent(%+v) = %v, want %v", test.header, got, test.want)
			}
		})
	}
}

func TestDSHParseHeaderSubagentSignals(t *testing.T) {
	home := t.TempDir()
	const childID = "b65566de-116d-44ff-8cf2-09ad8171abf3"
	compressDSHJSONL(t, home, childID, []string{
		`{"type":"session","version":4,"id":"` + childID + `","createdAt":1794125000000,"cwd":"/tmp/dsh-project","parentSession":"session-root","isSeeded":false,"origin":"subagent","delegationDepth":1,"agentPreset":"standard"}`,
		`{"type":"user/message","seq":1,"time":1,"data":{"content":[{"type":"text","text":"do the subtask"}],"role":"user","id":"m1"}}`,
	})
	parsed, err := parseDSHFile(filepath.Join(home, "sessions", "--tmp-dsh-project--", childID, "session.v4.jsonl.zstd"))
	if err != nil {
		t.Fatal(err)
	}
	if parsed.header.Origin != "subagent" || parsed.header.ParentSession != "session-root" || parsed.header.DelegationDepth != 1 {
		t.Fatalf("parsed subagent header = %+v", parsed.header)
	}
	if !dshHeaderIsSubagent(parsed.header) {
		t.Fatalf("parsed subagent header was not classified: %+v", parsed.header)
	}

	const rootID = "session-33333333-3333-7333-8333-333333333333"
	compressDSHJSONL(t, home, rootID, []string{
		`{"type":"session","version":4,"id":"` + rootID + `","createdAt":1794125000000,"cwd":"/tmp/dsh-project","isSeeded":false,"delegationDepth":0}`,
	})
	root, err := parseDSHFile(filepath.Join(home, "sessions", "--tmp-dsh-project--", rootID, "session.v4.jsonl.zstd"))
	if err != nil {
		t.Fatal(err)
	}
	if dshHeaderIsSubagent(root.header) || root.header.DelegationDepth != 0 {
		t.Fatalf("root header was classified as a subagent: %+v", root.header)
	}
}

func dshUserMessageLine(seq int, text string) string {
	return fmt.Sprintf(`{"type":"user/message","seq":%d,"time":%d,"data":{"content":[{"type":"text","text":%q}],"role":"user","id":"m%d"}}`, seq, seq+1, text, seq+1)
}

func parsedSessionContainsText(session *ParsedSession, want string) bool {
	for _, item := range session.Items {
		if strings.Contains(string(item.PayloadJSON), want) {
			return true
		}
	}
	return false
}

func cachedSessionsByNative(t *testing.T, index *Index) map[string]*ParsedSession {
	t.Helper()
	sessions, err := index.LoadSessions()
	if err != nil {
		t.Fatal(err)
	}
	byNative := make(map[string]*ParsedSession, len(sessions))
	for _, session := range sessions {
		byNative[session.NativeSessionID] = session
	}
	return byNative
}

func TestDSHScannerExcludesSubagentSessions(t *testing.T) {
	home := t.TempDir()
	const (
		rootID        = "session-44444444-4444-7444-8444-444444444444"
		originChildID = "aaaaaaaa-1111-4111-8111-111111111111"
		depthChildID  = "bbbbbbbb-2222-4222-8222-222222222222"
	)
	compressDSHJSONL(t, home, rootID, []string{
		`{"type":"session","version":4,"id":"` + rootID + `","createdAt":1794125000000,"cwd":"/tmp/dsh-project","isSeeded":false,"delegationDepth":0}`,
		dshUserMessageLine(1, "root conversation"),
	})
	compressDSHJSONL(t, home, originChildID, []string{
		`{"type":"session","version":4,"id":"` + originChildID + `","createdAt":1794125000001,"cwd":"/tmp/dsh-project","parentSession":"` + rootID + `","isSeeded":false,"origin":"subagent","delegationDepth":1}`,
		dshUserMessageLine(1, "child conversation"),
	})
	compressDSHJSONL(t, home, depthChildID, []string{
		`{"type":"session","version":4,"id":"` + depthChildID + `","createdAt":1794125000002,"cwd":"/tmp/dsh-project","parentSession":"` + rootID + `","isSeeded":false,"delegationDepth":2}`,
		dshUserMessageLine(1, "grandchild conversation"),
	})

	scanner, index := newTestDSHScanner(t, home)
	result, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Harnesses) != 1 || result.Harnesses[0].GetKind() != "dsh" {
		t.Fatalf("harnesses = %+v", result.Harnesses)
	}
	if len(result.Sessions) != 1 || result.Sessions[0].NativeSessionID != rootID {
		t.Fatalf("sessions = %+v, want only root %s", result.Sessions, rootID)
	}
	if len(result.ByID) != 1 {
		t.Fatalf("ByID = %+v, want only root", result.ByID)
	}
	root := result.Sessions[0]
	if root.SourceState != "available" || !parsedSessionContainsText(root, "root conversation") {
		t.Fatalf("root session = %+v", root)
	}
	if cached := cachedSessionsByNative(t, index); len(cached) != 3 ||
		cached[originChildID] == nil || cached[originChildID].SourceState != dshSubagentSourceState ||
		cached[depthChildID] == nil || cached[depthChildID].SourceState != dshSubagentSourceState ||
		cached[rootID] == nil || cached[rootID].SourceState != "available" {
		t.Fatalf("cached sessions = %+v", cached)
	}

	// A Connector restart reloads the local cache. Hidden sessions must stay
	// hidden without being reported as missing.
	restarted, err := NewDSHScanner(scanner.cfg, scanner.state, index, scanner.probeFn)
	if err != nil {
		t.Fatal(err)
	}
	second, err := restarted.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Sessions) != 1 || second.Sessions[0].NativeSessionID != rootID || len(second.ByID) != 1 {
		t.Fatalf("sessions after restart = %+v byID=%+v", second.Sessions, second.ByID)
	}
}

func TestDSHScannerReclassifiesCachedVisibleSubagent(t *testing.T) {
	home := t.TempDir()
	const childID = "cccccccc-3333-4333-8333-333333333333"
	path := compressDSHJSONL(t, home, childID, []string{
		`{"type":"session","version":4,"id":"` + childID + `","createdAt":1794125000000,"cwd":"/tmp/dsh-project","parentSession":"session-root","isSeeded":false,"origin":"subagent","delegationDepth":1}`,
		dshUserMessageLine(1, "child conversation"),
	})
	index, err := OpenIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = index.Close() })
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	root := dshSessionRoot(home)
	harnessID := HarnessID("dev-1", "dsh", root)
	sessionID := SessionID("dev-1", harnessID, childID)

	// Simulate a cache row written by a Connector version that did not know
	// about DSH delegated sessions: same file, same size/mtime, but the local
	// row is still marked available.
	stale := &ParsedSession{
		SessionID: sessionID, NativeSessionID: childID, HarnessID: harnessID, HarnessKind: "dsh",
		Path: path, Title: "Stale child", Cwd: "/tmp/dsh-project", UpdatedAtMS: info.ModTime().UnixMilli(),
		SourceState: "available",
	}
	if err := index.SaveSessionSnapshot(stale, FileOffsetRecord{
		Path: path, SessionID: sessionID, Size: info.Size(), MTimeNS: info.ModTime().UnixNano(), Offset: 2,
	}); err != nil {
		t.Fatal(err)
	}

	scanner, err := NewDSHScanner(Config{DSHHome: home}, State{DeviceID: "dev-1"}, index, func(context.Context, Config) dshProbe {
		return dshProbe{Available: true, Version: "test"}
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Sessions) != 0 || len(result.ByID) != 0 {
		t.Fatalf("stale subagent leaked into results: sessions=%+v byID=%+v", result.Sessions, result.ByID)
	}
	if cached := cachedSessionsByNative(t, index)[childID]; cached == nil || cached.SourceState != dshSubagentSourceState {
		t.Fatalf("stale cache was not reclassified: %+v", cached)
	}

	// A stale row whose file disappeared must not surface as a "missing"
	// user-visible session either.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	third, err := scanner.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(third.Sessions) != 0 {
		t.Fatalf("removed subagent surfaced as %+v", third.Sessions)
	}
}
