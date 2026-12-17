package internal

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const (
	appServerMaxLineBytes = 16 * 1024 * 1024
	appServerInitTimeout  = 20 * time.Second
)

// appServerStarter is replaceable in tests so the JSON-RPC path can be
// exercised over pipes without launching a real Codex process.
type appServerStarter func(context.Context) (*appServerClient, error)

type appServerRPCError struct {
	Code    int64
	Message string
}

func (e *appServerRPCError) Error() string {
	return fmt.Sprintf("codex app-server error %d: %s", e.Code, e.Message)
}

type appServerResponse struct {
	result json.RawMessage
	err    error
}

// appServerClient is a minimal JSON-RPC-over-stdio client for one
// `codex app-server` process. It intentionally implements only the methods the
// connector needs; unknown server requests are rejected without crashing the
// adapter.
type appServerClient struct {
	reader  io.Reader
	writer  io.Writer
	closer  func() error
	process *exec.Cmd
	stderr  *boundedBuffer
	logger  *slog.Logger

	writeMu   sync.Mutex
	mu        sync.Mutex
	nextID    int64
	pending   map[int64]chan appServerResponse
	onReq     func(json.RawMessage, string, json.RawMessage)
	onNote    func(string, json.RawMessage)
	onClose   func(error)
	closed    chan struct{}
	done      chan struct{}
	err       error
	once      sync.Once
	closeOnce sync.Once
	closeErr  error
}

func newAppServerClient(reader io.Reader, writer io.Writer, closer func() error) *appServerClient {
	return &appServerClient{
		reader: reader, writer: writer, closer: closer,
		pending: map[int64]chan appServerResponse{},
		closed:  make(chan struct{}),
		done:    make(chan struct{}),
	}
}

func startCodexAppServer(ctx context.Context, cfg Config, logger *slog.Logger) (*appServerClient, error) {
	binary, err := exec.LookPath("codex")
	if err != nil {
		return nil, errors.New("codex CLI is not installed or not in PATH")
	}
	cmd := exec.Command(binary, "app-server")
	cmd.Env = codexEnv(cfg.CodexHome)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr := &boundedBuffer{limit: 8 * 1024}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start codex app-server: %w", err)
	}
	client := newAppServerClient(stdout, stdin, nil)
	client.process = cmd
	client.stderr = stderr
	client.logger = logger
	client.start()
	go func() {
		select {
		case <-ctx.Done():
			_ = client.Close()
		case <-client.done:
		}
	}()
	return client, nil
}

func (c *appServerClient) start() {
	go c.readLoop()
}

// SetHandlers installs the server-request and notification callbacks. They run
// on the reader goroutine, so they must not block for long.
func (c *appServerClient) SetHandlers(onRequest func(json.RawMessage, string, json.RawMessage), onNotification func(string, json.RawMessage)) {
	c.mu.Lock()
	c.onReq = onRequest
	c.onNote = onNotification
	c.mu.Unlock()
}

func (c *appServerClient) SetOnClose(fn func(error)) {
	c.mu.Lock()
	c.onClose = fn
	c.mu.Unlock()
}

func (c *appServerClient) Done() <-chan struct{} { return c.done }

func (c *appServerClient) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// Initialize performs the one-time handshake. experimentalApi is required for
// requestUserInput and permission approval requests.
func (c *appServerClient) Initialize(ctx context.Context) error {
	var response json.RawMessage
	err := c.Call(ctx, "initialize", map[string]any{
		"clientInfo":   map[string]any{"name": "waystation-connector", "version": ConnectorVersion},
		"capabilities": map[string]any{"experimentalApi": true},
	}, &response)
	if err != nil {
		return err
	}
	return c.Notify("initialized", nil)
}

// Call sends a request and waits for the matching response.
func (c *appServerClient) Call(ctx context.Context, method string, params any, result any) error {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	ch := make(chan appServerResponse, 1)
	c.pending[id] = ch
	closed := c.closed
	c.mu.Unlock()

	message := map[string]any{"id": id, "method": method}
	if params != nil {
		message["params"] = params
	}
	if err := c.writeJSON(message); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return err
	}

	select {
	case response := <-ch:
		if response.err != nil {
			return response.err
		}
		if result == nil || len(response.result) == 0 {
			return nil
		}
		if raw, ok := result.(*json.RawMessage); ok {
			*raw = append((*raw)[:0], response.result...)
			return nil
		}
		if err := json.Unmarshal(response.result, result); err != nil {
			return fmt.Errorf("decode app-server %s response: %w", method, err)
		}
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return ctx.Err()
	case <-closed:
		return c.closedError()
	}
}

func (c *appServerClient) Notify(method string, params any) error {
	message := map[string]any{"method": method}
	if params != nil {
		message["params"] = params
	}
	return c.writeJSON(message)
}

func (c *appServerClient) Reply(id json.RawMessage, result any) error {
	return c.writeJSON(map[string]any{"id": id, "result": result})
}

func (c *appServerClient) ReplyError(id json.RawMessage, code int64, message string) error {
	return c.writeJSON(map[string]any{"id": id, "error": map[string]any{"code": code, "message": message}})
}

func (c *appServerClient) writeJSON(value any) error {
	payload, err := json.Marshal(value)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if _, err := c.writer.Write(append(payload, '\n')); err != nil {
		return err
	}
	return nil
}

func (c *appServerClient) readLoop() {
	defer c.shutdown(nil)
	reader := bufio.NewReaderSize(c.reader, 64*1024)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > appServerMaxLineBytes {
			c.shutdown(errors.New("codex app-server frame exceeds the connector limit"))
			return
		}
		if len(bytes.TrimSpace(line)) > 0 {
			c.handleMessage(line)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return
			}
			c.shutdown(err)
			return
		}
	}
}

type appServerIncoming struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int64           `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	} `json:"error"`
}

func (c *appServerClient) handleMessage(line []byte) {
	var message appServerIncoming
	if err := json.Unmarshal(line, &message); err != nil {
		if c.logger != nil {
			c.logger.Warn("discard malformed codex app-server frame", "error", err)
		}
		return
	}
	hasID := len(bytes.TrimSpace(message.ID)) > 0
	switch {
	case message.Method != "" && hasID:
		c.mu.Lock()
		handler := c.onReq
		c.mu.Unlock()
		if handler == nil {
			_ = c.ReplyError(message.ID, -32601, "method not supported by connector")
			return
		}
		handler(message.ID, message.Method, message.Params)
	case message.Method != "":
		c.mu.Lock()
		handler := c.onNote
		c.mu.Unlock()
		if handler != nil {
			handler(message.Method, message.Params)
		}
	case hasID:
		var id int64
		if err := json.Unmarshal(message.ID, &id); err != nil {
			return
		}
		c.mu.Lock()
		ch := c.pending[id]
		delete(c.pending, id)
		c.mu.Unlock()
		if ch == nil {
			return
		}
		if message.Error != nil {
			ch <- appServerResponse{err: &appServerRPCError{Code: message.Error.Code, Message: message.Error.Message}}
			return
		}
		ch <- appServerResponse{result: message.Result}
	}
}

// shutdown closes the stream and resolves pending calls exactly once. It does
// not wait for the process; Close does that.
func (c *appServerClient) shutdown(err error) {
	c.once.Do(func() {
		c.mu.Lock()
		if err == nil {
			err = errors.New("codex app-server connection closed")
		}
		if c.stderr != nil && strings.TrimSpace(c.stderr.String()) != "" {
			err = fmt.Errorf("%w: %s", err, truncateUTF8(strings.TrimSpace(c.stderr.String()), 2*1024))
		}
		c.err = err
		pending := c.pending
		c.pending = map[int64]chan appServerResponse{}
		onClose := c.onClose
		closeNotify := c.closed
		c.mu.Unlock()
		for _, ch := range pending {
			ch <- appServerResponse{err: err}
		}
		close(closeNotify)
		close(c.done)
		if onClose != nil {
			onClose(err)
		}
	})
}

func (c *appServerClient) closedError() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return c.err
	}
	return errors.New("codex app-server connection closed")
}

// Close stops the process (or test pipes) and waits briefly for it to exit.
// It is safe to call more than once; the first result is cached.
func (c *appServerClient) Close() error {
	c.closeOnce.Do(func() { c.closeErr = c.close() })
	return c.closeErr
}

func (c *appServerClient) close() error {
	c.shutdown(nil)
	var waitErr error
	if c.process != nil {
		if stdin, ok := c.writer.(io.Closer); ok {
			_ = stdin.Close()
		}
		wait := make(chan error, 1)
		go func() { wait <- c.process.Wait() }()
		select {
		case waitErr = <-wait:
		case <-time.After(3 * time.Second):
			_ = c.process.Process.Kill()
			waitErr = <-wait
		}
	}
	if c.closer != nil {
		if err := c.closer(); err != nil && waitErr == nil {
			waitErr = err
		}
	}
	return waitErr
}

// probeCodexAppServer performs a real initialize handshake. The capability
// catalog only advertises approve=true when this succeeds.
func probeCodexAppServer(ctx context.Context, cfg Config) error {
	probeCtx, cancel := context.WithTimeout(ctx, appServerInitTimeout)
	defer cancel()
	client, err := startCodexAppServer(probeCtx, cfg, nil)
	if err != nil {
		return err
	}
	defer client.Close()
	return client.Initialize(probeCtx)
}

// boundedBuffer keeps the tail of Codex stderr for diagnostics without holding
// unbounded output or logging it by default.
type boundedBuffer struct {
	mu    sync.Mutex
	buf   []byte
	limit int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if len(b.buf) > b.limit {
		b.buf = append([]byte(nil), b.buf[len(b.buf)-b.limit:]...)
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}
