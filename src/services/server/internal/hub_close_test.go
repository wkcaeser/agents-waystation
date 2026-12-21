package internal

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func TestSlowWebSocketCloseDoesNotBlockEnqueue(t *testing.T) {
	accepted := make(chan *websocket.Conn, 1)
	release := make(chan struct{})
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		accepted <- ws
		<-release
		_ = ws.CloseNow()
	}))
	defer func() {
		close(release)
		httpServer.Close()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(httpServer.URL, "http")
	peer, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial websocket: %v", err)
	}
	defer peer.CloseNow()
	var serverWS *websocket.Conn
	select {
	case serverWS = <-accepted:
	case <-ctx.Done():
		t.Fatal("timed out waiting for accepted websocket")
	}

	conn := newClientConnV2(serverWS, "user-1", "device-1")
	conn.send = make(chan []byte) // full: no writer draining it
	start := time.Now()
	conn.enqueue(&waystationv2.ServerFrame{Body: &waystationv2.ServerFrame_Pong{Pong: &waystationv2.PongFrame{}}})
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("enqueue on a non-reading socket blocked for %v", elapsed)
	}
	select {
	case <-conn.done:
	default:
		t.Fatal("full send queue did not close the connection")
	}
}
