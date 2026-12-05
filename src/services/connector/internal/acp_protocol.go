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
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// acpProtocolVersion is the only ACP wire version this adapter negotiates.
	acpProtocolVersion = 1
	// acpMaxFrameBytes bounds one NDJSON frame. A bigger frame is a protocol
	// error for that agent only; the Connector and other agents keep running.
	acpMaxFrameBytes   = 1 << 20
	acpStderrTailBytes = 4 << 10
	acpCloseWait       = 3 * time.Second
)

type acpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func (e *acpRPCError) Error() string {
	return fmt.Sprintf("ACP JSON-RPC error %d: %s", e.Code, e.Message)
}

type acpRemoteError struct {
	Method  string
	Code    int
	Message string
}

func (e *acpRemoteError) Error() string {
	return fmt.Sprintf("ACP %s failed (%d): %s", e.Method, e.Code, e.Message)
}

type acpRPCResponse struct {
	result json.RawMessage
	err    error
}

type acpClientOptions struct {
	Command             []string
	Dir                 string
	Env                 []string
	Logger              *slog.Logger
	RequestHandler      func(context.Context, json.RawMessage, string, json.RawMessage) (any, *acpRPCError)
	NotificationHandler func(string, json.RawMessage)
	CloseTimeout        time.Duration
}

// acpClient is a minimal JSON-RPC 2.0 stdio client for one ACP agent process.
// It deliberately owns only transport concerns: request correlation, framing,
// cancellation, and process teardown. The ACP session semantics live in
// acp_adapter.go.
type acpClient struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr *boundedBuffer
	logger *slog.Logger

	requestHandler      func(context.Context, json.RawMessage, string, json.RawMessage) (any, *acpRPCError)
	notificationHandler func(string, json.RawMessage)

	writeMu sync.Mutex
	mu      sync.Mutex
	nextID  int64
	pending map[string]chan acpRPCResponse

	lifetime  context.Context
	cancel    context.CancelFunc
	closed    chan struct{}
	done      chan struct{}
	waitDone  chan struct{}
	waitErr   error
	err       error
	closing   bool
	closeWait time.Duration
	once      sync.Once
	closeOnce sync.Once
	closeErr  error
}

func startACPClient(opts acpClientOptions) (*acpClient, error) {
	if len(opts.Command) == 0 {
		return nil, errors.New("ACP command is empty")
	}
	cmd := exec.Command(opts.Command[0], opts.Command[1:]...)
	cmd.Dir = opts.Dir
	cmd.Env = opts.Env
	configureACPProcess(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("open ACP stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("open ACP stdout: %w", err)
	}
	stderr := &boundedBuffer{limit: acpStderrTailBytes}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("start ACP agent: %w", err)
	}
	lifetime, cancel := context.WithCancel(context.Background())
	if opts.CloseTimeout <= 0 {
		opts.CloseTimeout = acpCloseWait
	}
	client := &acpClient{
		cmd: cmd, stdin: stdin, stdout: stdout, stderr: stderr, logger: opts.Logger,
		requestHandler: opts.RequestHandler, notificationHandler: opts.NotificationHandler,
		pending:  map[string]chan acpRPCResponse{},
		lifetime: lifetime, cancel: cancel, closed: make(chan struct{}), done: make(chan struct{}),
		waitDone: make(chan struct{}),
	}
	go client.readLoop()
	go func() {
		waitErr := cmd.Wait()
		client.mu.Lock()
		client.waitErr = waitErr
		client.mu.Unlock()
		close(client.waitDone)
		// The stdout reader owns shutdown: it must get a chance to see a
		// trailing partial line (protocol_error) before EOF becomes a plain
		// connection-closed error.
	}()
	return client, nil
}

func (c *acpClient) Done() <-chan struct{} { return c.done }

func (c *acpClient) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *acpClient) Call(ctx context.Context, method string, params any, result any) error {
	c.mu.Lock()
	if c.closing || c.err != nil {
		err := c.err
		closing := c.closing
		c.mu.Unlock()
		if err == nil {
			if closing {
				err = errors.New("ACP agent connection is closed")
			} else {
				err = errors.New("ACP agent connection is not available")
			}
		}
		return err
	}
	c.nextID++
	id := c.nextID
	key := strconv.FormatInt(id, 10)
	ch := make(chan acpRPCResponse, 1)
	c.pending[key] = ch
	c.mu.Unlock()

	message := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		message["params"] = params
	}
	if err := c.writeJSON(message); err != nil {
		c.mu.Lock()
		delete(c.pending, key)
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
			return fmt.Errorf("decode ACP %s response: %w", method, err)
		}
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		return ctx.Err()
	case <-c.closed:
		c.mu.Lock()
		err := c.err
		c.mu.Unlock()
		if err == nil {
			err = errors.New("ACP agent connection is closed")
		}
		return err
	}
}

func (c *acpClient) Notify(method string, params any) error {
	message := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		message["params"] = params
	}
	return c.writeJSON(message)
}

func (c *acpClient) reply(id json.RawMessage, result any) error {
	return c.writeJSON(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (c *acpClient) replyError(id json.RawMessage, code int, message string) error {
	return c.writeJSON(map[string]any{
		"jsonrpc": "2.0", "id": id,
		"error": map[string]any{"code": code, "message": message},
	})
}

func (c *acpClient) writeJSON(value any) error {
	payload, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if len(payload)+1 > acpMaxFrameBytes {
		return &commandError{Code: "frame_too_large", Err: errors.New("ACP request exceeds the 1 MiB frame limit")}
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if _, err := c.stdin.Write(append(payload, '\n')); err != nil {
		return err
	}
	return nil
}

func (c *acpClient) readLoop() {
	defer c.shutdown(nil)
	reader := bufio.NewReaderSize(c.stdout, acpMaxFrameBytes+2)
	for {
		line, err := reader.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			c.failProtocol(errors.New("ACP frame exceeds the 1 MiB limit"))
			return
		}
		if err != nil {
			// NDJSON only accepts newline-terminated frames. A complete-looking
			// JSON object at EOF without a newline is still a partial frame.
			if errors.Is(err, io.EOF) {
				if len(bytes.TrimSpace(line)) > 0 {
					c.failProtocol(errors.New("unterminated ACP frame at end of stream"))
				}
				return
			}
			if len(bytes.TrimSpace(line)) > 0 {
				c.failProtocol(fmt.Errorf("read ACP frame: %w", err))
				return
			}
			c.shutdown(fmt.Errorf("read ACP frame: %w", err))
			return
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > acpMaxFrameBytes {
			c.failProtocol(errors.New("ACP frame exceeds the 1 MiB limit"))
			return
		}
		if len(trimmed) > 0 {
			if handleErr := c.handleMessage(trimmed); handleErr != nil {
				c.failProtocol(handleErr)
				return
			}
		}
	}
}

func (c *acpClient) failProtocol(err error) {
	wrapped := &commandError{Code: "protocol_error", Err: fmt.Errorf("ACP protocol error: %w", err)}
	if c.logger != nil {
		c.logger.Warn("closing ACP agent connection after a protocol error", "error", err)
	}
	c.shutdown(wrapped)
	_ = c.Close()
}

type acpIncomingMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	} `json:"error"`
}

func (c *acpClient) handleMessage(line []byte) error {
	var message acpIncomingMessage
	if err := json.Unmarshal(line, &message); err != nil {
		return fmt.Errorf("malformed JSON frame: %w", err)
	}
	hasID := len(bytes.TrimSpace(message.ID)) > 0 && string(bytes.TrimSpace(message.ID)) != "null"
	switch {
	case message.Method != "" && hasID:
		handler := c.requestHandler
		go c.handleRequest(message.ID, message.Method, message.Params, handler)
	case message.Method != "":
		if c.notificationHandler != nil {
			c.notificationHandler(message.Method, message.Params)
		}
	case hasID:
		key := rpcIDKey(message.ID)
		c.mu.Lock()
		ch := c.pending[key]
		delete(c.pending, key)
		c.mu.Unlock()
		if ch == nil {
			return nil
		}
		if message.Error != nil {
			ch <- acpRPCResponse{err: &acpRemoteError{Code: message.Error.Code, Message: message.Error.Message}}
			return nil
		}
		ch <- acpRPCResponse{result: append(json.RawMessage(nil), message.Result...)}
	default:
		return errors.New("JSON-RPC frame has neither method nor id")
	}
	return nil
}

func rpcIDKey(id json.RawMessage) string {
	var compact bytes.Buffer
	if err := json.Compact(&compact, id); err != nil {
		return strings.TrimSpace(string(id))
	}
	return compact.String()
}

func (c *acpClient) handleRequest(id json.RawMessage, method string, params json.RawMessage, handler func(context.Context, json.RawMessage, string, json.RawMessage) (any, *acpRPCError)) {
	if handler == nil {
		_ = c.replyError(id, -32601, "method not found")
		return
	}
	result, rpcErr := handler(c.lifetime, id, method, params)
	if rpcErr != nil {
		_ = c.replyError(id, rpcErr.Code, rpcErr.Message)
		return
	}
	_ = c.reply(id, result)
}

func (c *acpClient) shutdown(err error) {
	c.once.Do(func() {
		c.mu.Lock()
		if err == nil {
			err = errors.New("ACP agent connection is closed")
		}
		if c.err == nil {
			c.err = err
		}
		pending := c.pending
		c.pending = map[string]chan acpRPCResponse{}
		c.mu.Unlock()
		c.cancel()
		for _, ch := range pending {
			ch <- acpRPCResponse{err: err}
		}
		close(c.closed)
		close(c.done)
	})
}

func (c *acpClient) Close() error {
	c.closeOnce.Do(func() { c.closeErr = c.close() })
	return c.closeErr
}

func (c *acpClient) close() error {
	c.mu.Lock()
	c.closing = true
	c.mu.Unlock()

	_ = c.stdin.Close()
	timeout := c.closeWait
	if timeout <= 0 {
		timeout = acpCloseWait
	}
	select {
	case <-c.waitDone:
	case <-time.After(timeout):
		if c.logger != nil {
			c.logger.Warn("ACP agent did not exit after stdin closed; terminating it")
		}
		terminateACPProcess(c.cmd)
		select {
		case <-c.waitDone:
		case <-time.After(2 * time.Second):
			killACPProcess(c.cmd)
			select {
			case <-c.waitDone:
			case <-time.After(2 * time.Second):
			}
		}
	}
	c.shutdown(nil)
	return nil
}

func (c *acpClient) stderrTail() string {
	if c.stderr == nil {
		return ""
	}
	return strings.TrimSpace(c.stderr.String())
}
