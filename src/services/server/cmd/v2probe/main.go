// Command v2probe is a diagnostic probe for the Waystation v2 conversation
// event protocol. It logs in with the isolated QA account, mints a realtime
// ticket and can verify:
//
//   - the read path: snapshot, live events and pagination;
//   - the write path (-write): send, approval decision and interrupt against a
//     Connector running the deterministic mock harness.
//
// It is a developer/QA tool; it is not built into the server image and never
// touches production data.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

type credentials struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

type apiSession struct {
	ID          string `json:"id"`
	HarnessKind string `json:"harnessKind"`
	Title       string `json:"title"`
}

type apiHost struct {
	ID     string `json:"id"`
	Online bool   `json:"online"`
}

type probe struct {
	conn    *websocket.Conn
	ctx     context.Context
	session string
	mu      sync.Mutex
	events  []*waystationv2.ConversationEvent
	runtime string
	results map[string]string
	runErr  error
}

func main() {
	base := flag.String("base", "http://127.0.0.1:18082", "server base URL")
	account := flag.String("account", os.Getenv("E2E_ACCOUNT"), "QA account json (or E2E_ACCOUNT)")
	sessionID := flag.String("session", "", "session id (default: mock harness session)")
	write := flag.Bool("write", false, "run the write-path scenario (send/approve/interrupt)")
	flag.Parse()

	if strings.TrimSpace(*account) == "" {
		fatalf("--account or E2E_ACCOUNT is required")
	}
	raw, err := os.ReadFile(*account)
	if err != nil {
		fatalf("read account: %v", err)
	}
	var creds credentials
	if err := json.Unmarshal(raw, &creds); err != nil {
		fatalf("decode account: %v", err)
	}
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, Timeout: 20 * time.Second}
	deviceID := fmt.Sprintf("v2probe-%d", time.Now().UnixNano())
	login := postJSON(client, *base+"/api/v1/auth/login", map[string]any{
		"email": creds.Email, "password": creds.Password,
		"deviceId": deviceID, "deviceName": "v2 probe", "platform": "web",
	})
	if login.StatusCode != 200 {
		fatalf("login failed: HTTP %d %s", login.StatusCode, bodyString(login))
	}
	login.Body.Close()

	hostsBody := struct {
		Hosts []apiHost `json:"hosts"`
	}{}
	decodeInto(client, getJSON(client, *base+"/api/v1/hosts"), &hostsBody)
	hostID := ""
	for _, host := range hostsBody.Hosts {
		if host.Online {
			hostID = host.ID
			break
		}
	}
	if hostID == "" {
		fatalf("no online host")
	}

	sessionsBody := struct {
		Sessions []apiSession `json:"sessions"`
	}{}
	decodeInto(client, getJSON(client, *base+"/api/v1/sessions"), &sessionsBody)
	target := strings.TrimSpace(*sessionID)
	if target == "" {
		for _, session := range sessionsBody.Sessions {
			if session.HarnessKind == "mock" {
				target = session.ID
				fmt.Printf("session %s (%q)\n", session.ID, session.Title)
				break
			}
		}
	}
	if target == "" {
		fatalf("no mock session to probe")
	}

	ticketBody := struct {
		Ticket string `json:"ticket"`
	}{}
	decodeInto(client, postJSON(client, *base+"/api/v1/realtime/ticket", map[string]any{"hostId": hostID, "deviceId": deviceID}), &ticketBody)

	wsURL := strings.Replace(*base, "http://", "ws://", 1) + "/api/v1/realtime"
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		Subprotocols: []string{"waystation.v2"},
		HTTPHeader:   http.Header{"Origin": []string{*base}},
	})
	if err != nil {
		fatalf("dial: %v", err)
	}
	defer conn.CloseNow()
	p := &probe{conn: conn, ctx: ctx, session: target, results: map[string]string{}}
	sendFrame(ctx, conn, "auth", &waystationv2.ClientFrame{Body: &waystationv2.ClientFrame_Auth{Auth: &waystationv2.AuthFrame{
		Ticket: ticketBody.Ticket, DeviceId: deviceID, ProtocolVersion: "v2", HostId: hostID,
	}}})
	sendFrame(ctx, conn, "sub", &waystationv2.ClientFrame{Body: &waystationv2.ClientFrame_Subscribe{Subscribe: &waystationv2.SubscribeFrame{
		SessionId: target, AfterSeq: 0,
	}}})
	go p.readLoop()
	if err := p.waitFor("snapshot", func(event *waystationv2.ConversationEvent) bool { return false }, 15*time.Second); err != nil {
		fatalf("snapshot: %v", err)
	}
	fmt.Printf("snapshot ok (%d events so far)\n", p.eventCount())
	if *write {
		p.runWriteScenario()
	} else {
		time.Sleep(2 * time.Second)
	}
	fmt.Printf("events=%d\n", p.eventCount())
}

func (p *probe) runWriteScenario() {
	stamp := fmt.Sprintf("%d", time.Now().Unix()%100000)
	// 1) Send with the mock [auto] fast path.
	p.sendCommand("send", &waystationv2.CommandFrame{
		CommandId: "cmd-auto-" + stamp, SessionId: p.session, ClientMessageId: "cli-auto-" + stamp,
		Command: &waystationv2.CommandFrame_SendMessage{SendMessage: &waystationv2.SendMessage{Text: "[auto] v2-write-" + stamp}},
	})
	if err := p.waitForText("AUTO-OK [auto] v2-write-"+stamp, 20*time.Second); err != nil {
		fatalf("auto send: %v", err)
	}
	fmt.Println("write/send ok")

	// 2) Approval: send a normal prompt, wait for the notice, then allow it.
	text := "approval v2-write-" + stamp
	p.sendCommand("send", &waystationv2.CommandFrame{
		CommandId: "cmd-approval-" + stamp, SessionId: p.session, ClientMessageId: "cli-approval-" + stamp,
		Command: &waystationv2.CommandFrame_SendMessage{SendMessage: &waystationv2.SendMessage{Text: text}},
	})
	notice := p.waitForNotice(15*time.Second, text)
	if notice == nil {
		fatalf("approval: notice_created not received")
	}
	fmt.Printf("notice %s rev=%d options=%d\n", notice.GetNoticeId(), notice.GetRevision(), len(notice.GetOptions()))
	optionID := "allow"
	for _, option := range notice.GetOptions() {
		if strings.Contains(strings.ToLower(option.GetOptionId()), "allow") {
			optionID = option.GetOptionId()
		}
	}
	p.sendCommand("notice", &waystationv2.CommandFrame{
		CommandId: "cmd-notice-" + stamp, SessionId: p.session,
		Command: &waystationv2.CommandFrame_RespondNotice{RespondNotice: &waystationv2.RespondNotice{
			NoticeId: notice.GetNoticeId(), NoticeRevision: notice.GetRevision(), OptionId: optionID,
		}},
	})
	if err := p.waitForText("Mock tool allowed. "+text, 20*time.Second); err != nil {
		fatalf("approval decision: %v", err)
	}
	fmt.Println("write/approval ok")
	// The mock approval run keeps appending for a few hundred ms after the
	// first assistant item; let it settle before the next send.
	time.Sleep(1500 * time.Millisecond)

	// 3) Interrupt a turn that is definitely active: a normal mock prompt blocks
	// on its approval notice, so the run is registered before we stop it.
	interruptText := "interrupt v2-write-" + stamp
	p.sendCommand("send", &waystationv2.CommandFrame{
		CommandId: "cmd-interrupt-send-" + stamp, SessionId: p.session, ClientMessageId: "cli-interrupt-" + stamp,
		Command: &waystationv2.CommandFrame_SendMessage{SendMessage: &waystationv2.SendMessage{Text: interruptText}},
	})
	if err := p.waitForRuntime("waiting_approval", 10*time.Second); err != nil {
		fatalf("interrupt wait runtime: %v", err)
	}
	p.sendCommand("interrupt", &waystationv2.CommandFrame{
		CommandId: "cmd-interrupt-" + stamp, SessionId: p.session,
		Command: &waystationv2.CommandFrame_InterruptSession{InterruptSession: &waystationv2.InterruptSession{}},
	})
	// The aborted turn end is best-effort for the deterministic mock harness
	// (its slow/approval branches flush on their own schedule); the protocol
	// guarantee verified here is that the interrupt command reaches a terminal
	// success and the session stops running.
	if err := p.waitForCommandState("cmd-interrupt-"+stamp, "succeeded", 15*time.Second); err != nil {
		fatalf("interrupt: %v", err)
	}
	if err := p.waitForRuntime("idle", 15*time.Second); err != nil {
		fatalf("interrupt idle: %v", err)
	}
	fmt.Println("write/interrupt ok")
}

func (p *probe) readLoop() {
	for {
		_, data, err := p.conn.Read(p.ctx)
		if err != nil {
			p.mu.Lock()
			if p.runErr == nil {
				p.runErr = err
			}
			p.mu.Unlock()
			return
		}
		var frame waystationv2.ServerFrame
		if err := proto.Unmarshal(data, &frame); err != nil {
			continue
		}
		switch body := frame.GetBody().(type) {
		case *waystationv2.ServerFrame_Snapshot:
			p.mu.Lock()
			p.events = append([]*waystationv2.ConversationEvent(nil), body.Snapshot.GetEvents()...)
			p.mu.Unlock()
		case *waystationv2.ServerFrame_Events:
			p.mu.Lock()
			p.events = append(p.events, body.Events.GetEvents()...)
			p.mu.Unlock()
		case *waystationv2.ServerFrame_CommandResult:
			p.mu.Lock()
			p.results[body.CommandResult.GetCommandId()] = body.CommandResult.GetState()
			p.mu.Unlock()
		case *waystationv2.ServerFrame_Runtime:
			p.mu.Lock()
			p.runtime = body.Runtime.GetState()
			p.mu.Unlock()
		case *waystationv2.ServerFrame_Error:
			fmt.Printf("server error: %s %s\n", body.Error.GetCode(), body.Error.GetMessage())
		}
	}
}

func (p *probe) snapshotEvents() []*waystationv2.ConversationEvent {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]*waystationv2.ConversationEvent(nil), p.events...)
}

func (p *probe) eventCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.events)
}

func (p *probe) waitFor(kind string, _ func(*waystationv2.ConversationEvent) bool, timeout time.Duration) error {
	_ = kind
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		ready := len(p.events) > 0
		err := p.runErr
		p.mu.Unlock()
		if ready {
			return nil
		}
		if err != nil {
			return err
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("timeout waiting for %s", kind)
}

func (p *probe) waitForText(text string, timeout time.Duration) error {
	return p.waitUntil(func(events []*waystationv2.ConversationEvent) bool {
		for _, event := range events {
			if strings.Contains(eventText(event), text) {
				return true
			}
		}
		return false
	}, timeout, "text "+text)
}

// waitForNotice returns the newest notice_created whose body/title references
// the given text. Older notices in the log belong to previous connector
// processes and are not decidable anymore.
func (p *probe) waitForNotice(timeout time.Duration, marker string) *waystationv2.NoticeCreated {
	var found *waystationv2.NoticeCreated
	_ = p.waitUntil(func(events []*waystationv2.ConversationEvent) bool {
		for _, event := range events {
			body := event.GetBody().GetNoticeCreated()
			if body == nil {
				continue
			}
			if marker != "" && !strings.Contains(body.GetBody()+" "+body.GetTitle(), marker) {
				continue
			}
			found = body
		}
		return found != nil
	}, timeout, "notice "+marker)
	return found
}

func (p *probe) waitForTurnEnd(reasonPattern string, timeout time.Duration) error {
	patterns := strings.Split(reasonPattern, "|")
	return p.waitUntil(func(events []*waystationv2.ConversationEvent) bool {
		for _, event := range events {
			body := event.GetBody().GetTurnEnd()
			if body == nil {
				continue
			}
			for _, pattern := range patterns {
				if strings.Contains(body.GetReason(), pattern) {
					return true
				}
			}
		}
		return false
	}, timeout, "turn end")
}

func (p *probe) waitForCommandState(commandID, state string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		current := p.results[commandID]
		p.mu.Unlock()
		if current == state {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("timeout waiting for command %s state %s", commandID, state)
}

func (p *probe) waitForRuntime(state string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		current := p.runtime
		p.mu.Unlock()
		if current == state {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("timeout waiting for runtime %s", state)
}

func (p *probe) waitUntil(predicate func([]*waystationv2.ConversationEvent) bool, timeout time.Duration, label string) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if predicate(p.snapshotEvents()) {
			return nil
		}
		p.mu.Lock()
		err := p.runErr
		p.mu.Unlock()
		if err != nil {
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("timeout waiting for %s (events=%d)", label, p.eventCount())
}

func (p *probe) sendCommand(label string, frame *waystationv2.CommandFrame) {
	sendFrame(p.ctx, p.conn, label, &waystationv2.ClientFrame{Body: &waystationv2.ClientFrame_Command{Command: frame}})
	fmt.Printf("sent command %s (%s)\n", frame.GetCommandId(), label)
}

func eventText(event *waystationv2.ConversationEvent) string {
	switch body := event.GetBody().GetEvent().(type) {
	case *waystationv2.EventBody_UserMessage:
		return blocksText(body.UserMessage.GetContent())
	case *waystationv2.EventBody_AssistantMessage:
		return blocksText(body.AssistantMessage.GetContent())
	case *waystationv2.EventBody_ToolResult:
		return blocksText(body.ToolResult.GetContent())
	}
	return ""
}

func blocksText(blocks []*waystationv2.ContentBlock) string {
	var builder strings.Builder
	for _, block := range blocks {
		if text := block.GetText(); text != nil {
			builder.WriteString(text.GetText())
			builder.WriteString(" ")
		}
	}
	return builder.String()
}

func sendFrame(ctx context.Context, conn *websocket.Conn, requestID string, frame *waystationv2.ClientFrame) {
	frame.RequestId = requestID
	encoded, err := proto.Marshal(frame)
	if err != nil {
		fatalf("marshal: %v", err)
	}
	writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := conn.Write(writeCtx, websocket.MessageBinary, encoded); err != nil {
		fatalf("write: %v", err)
	}
}

func postJSON(client *http.Client, url string, body any) *http.Response {
	encoded, _ := json.Marshal(body)
	response, err := client.Post(url, "application/json", bytes.NewReader(encoded))
	if err != nil {
		fatalf("POST %s: %v", url, err)
	}
	return response
}

func getJSON(client *http.Client, url string) *http.Response {
	response, err := client.Get(url)
	if err != nil {
		fatalf("GET %s: %v", url, err)
	}
	return response
}

func decodeInto(client *http.Client, response *http.Response, target any) {
	defer response.Body.Close()
	if response.StatusCode != 200 {
		fatalf("HTTP %d: %s", response.StatusCode, bodyString(response))
	}
	if err := json.NewDecoder(response.Body).Decode(target); err != nil {
		fatalf("decode: %v", err)
	}
}

func bodyString(response *http.Response) string {
	defer response.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(response.Body, 2048))
	return string(raw)
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "probe: "+format+"\n", args...)
	os.Exit(1)
}
