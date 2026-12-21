package internal

import (
	"context"
	"os"
	"testing"
)

const dshDraftTestID = "session-12345678-1111-7111-8111-111111111111"

func dshDraftFixture() []string {
	return []string{
		`{"type":"session","version":4,"id":"` + dshDraftTestID + `","createdAt":1794125000000,"cwd":"/tmp/dsh-project","isSeeded":false}`,
		`{"type":"permission/preset","seq":0,"time":1,"data":{"preset":"read-only"}}`,
		`{"type":"sandbox/mode","seq":1,"time":2,"data":{"mode":"read-only"}}`,
		`{"type":"approval/policy","seq":2,"time":3,"data":{"policy":"ask"}}`,
		`{"type":"team/mode","seq":3,"time":4,"data":{"enabled":false}}`,
		`{"type":"session/end-seed","seq":4,"time":5,"data":{}}`,
		`{"type":"model/selection","seq":5,"time":6,"data":{"provider":"test","model":"test"}}`,
	}
}

func TestDSHBlankDraftReclassifiesLegacyCacheAndPromotesInPlace(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	draft := dshDraftFixture()
	path := compressDSHJSONL(t, home, dshDraftTestID, draft)
	scanner, index := newTestDSHScanner(t, home)
	harnessID := HarnessID(scanner.state.DeviceID, "dsh", dshSessionRoot(home))
	id := SessionID(scanner.state.DeviceID, harnessID, dshDraftTestID)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// The pre-fix Connector indexed the draft as an available empty session.
	// An unchanged file must still be classified on the first upgraded scan.
	if err := index.SaveSessionSnapshot(&ParsedSession{
		SessionID: id, NativeSessionID: dshDraftTestID, HarnessID: harnessID, HarnessKind: "dsh", Path: path,
		Title: "DSH session session-", SourceState: "available", UpdatedAtMS: info.ModTime().UnixMilli(),
	}, FileOffsetRecord{Path: path, SessionID: id, Size: info.Size(), MTimeNS: info.ModTime().UnixNano(), Offset: 6}); err != nil {
		t.Fatal(err)
	}

	restart := func() *DSHScanner {
		t.Helper()
		restarted, err := NewDSHScanner(scanner.cfg, scanner.state, index, scanner.probeFn)
		if err != nil {
			t.Fatal(err)
		}
		return restarted
	}
	check := func(sc *DSHScanner, wantState, wantTitle string) *ParsedSession {
		t.Helper()
		scan, err := sc.Scan(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(scan.Sessions) != 1 || scan.ByID[id] == nil || scan.Sessions[0] != scan.ByID[id] {
			t.Fatalf("draft must keep its address and published summary: %+v", scan)
		}
		session := scan.ByID[id]
		wire := sessionSummaryToV2(session.ToSummary())
		if wire.GetSessionId() != id || wire.GetSourceState() != wantState || wire.GetTitle() != wantTitle {
			t.Fatalf("summary = %+v, want state %q, title %q", wire, wantState, wantTitle)
		}
		return session
	}
	scanner = restart()
	session := check(scanner, "dsh_blank", "DSH session 12345678")
	events, err := dshSessionEvents(session, converterContext{})
	if err != nil || len(events) != 0 {
		t.Fatalf("initialization must not fabricate conversation events: %d events, error %v", len(events), err)
	}

	scanner = restart()
	check(scanner, "dsh_blank", "DSH session 12345678")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	check(scanner, "dsh_blank", "DSH session 12345678") // Not a new, visible "missing" conversation.

	started := append(draft, dshUserMessageLine(6, "First real prompt"))
	compressDSHJSONL(t, home, dshDraftTestID, started)
	session = check(scanner, "available", "First real prompt")
	if !parsedSessionContainsText(session, "First real prompt") {
		t.Fatal("promotion dropped the first message")
	}
	compressDSHJSONL(t, home, dshDraftTestID, append(started, dshUserMessageLine(7, "Keep this out of the title")))
	check(scanner, "available", "First real prompt")
}

func TestDSHBlankClassificationPreservesWorkWithoutChatBubbles(t *testing.T) {
	for _, tc := range []struct {
		name   string
		header string
		event  string
	}{
		{name: "accepted prompt", event: `{"type":"agent/inbox/spliced","seq":6,"data":{"inserted":[{"role":"user"}]}}`},
		{name: "file only", event: `{"type":"user/message","seq":6,"data":{"content":[{"type":"file","attachment":{"name":"notes.txt"}}]}}`},
		{name: "command only", event: `{"type":"command/run","seq":6,"data":{}}`},
		{name: "failed turn", event: `{"type":"turn/end","seq":6,"data":{"turn":1,"reason":{"kind":"error"}}}`},
		{name: "named draft", event: `{"type":"session/title","seq":6,"data":{"title":"Saved for later"}}`},
		{name: "future activity", event: `{"type":"future/event","seq":6,"data":{}}`},
		{name: "malformed record", event: `truncated`},
		{name: "fork", header: `{"type":"session","version":4,"id":"` + dshDraftTestID + `","parentSession":"root","origin":"rewind","isSeeded":true}`},
		{name: "missing header identity", header: `{"type":"session","version":4}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			lines := dshDraftFixture()
			if tc.header != "" {
				lines[0] = tc.header
			}
			if tc.event != "" {
				lines = append(lines, tc.event)
			}
			compressDSHJSONL(t, home, dshDraftTestID, lines)
			scanner, _ := newTestDSHScanner(t, home)
			scan, err := scanner.Scan(context.Background())
			if err != nil || len(scan.Sessions) != 1 || scan.Sessions[0].SourceState != "available" {
				t.Fatalf("activity must remain visible: %+v, error %v", scan.Sessions, err)
			}
		})
	}
}
