package internal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// dshWebClient talks to the local DSH Web host's Typert Remote API. DSH Web is
// the only DSH transport that owns a live session-controller and can change a
// session's model/reasoning effort; the headless CLI only accepts a permission
// preset. The API is loopback-only by construction: the launch token from
// web.log is exchanged for an API cookie, and the cookie is sent only to a
// loopback listener.
type dshWebClient struct {
	baseURL  string
	tokenLog string

	mu     sync.Mutex
	cookie string
	token  string
	// catalogEndpoint remembers which DSH Web model-catalog Remote the Host
	// answered. DSH 0.2.3-alpha.4 moved it from session/modelCatalog to the
	// models namespace; older Hosts keep the legacy path.
	catalogEndpoint string
	// eventsCookie is a second API-operator cookie minted with
	// interactions=answer. Only that peer may open the $events stream and answer
	// its waterfalls, so it is kept separate from the cookie used by ordinary
	// API calls (which is refreshed when the Host reports it expired).
	eventsCookie string
	eventsToken  string
	http         *http.Client
}

var dshWebTokenPattern = regexp.MustCompile(`[?&]token=([A-Za-z0-9_-]+)`)

type dshWebRemoteError struct {
	Code    string
	Message string
	Details json.RawMessage
}

// dshWebHTTPError is a non-200 HTTP response from a DSH Web Remote. It is kept
// distinct from a Host-side RemoteError so callers can recognize an endpoint
// that a newer/older Host does not serve (the DSH 0.3.0 model-catalog move).
type dshWebHTTPError struct {
	Endpoint string
	Status   int
	Body     string
}

func (e *dshWebHTTPError) Error() string {
	return fmt.Sprintf("DSH Web %s returned HTTP %d: %s", e.Endpoint, e.Status, e.Body)
}

func (e *dshWebRemoteError) Error() string {
	if e.Code == "" {
		return e.Message
	}
	return e.Code + ": " + e.Message
}

type dshWebSelection struct {
	Provider        string `json:"provider"`
	Model           string `json:"model"`
	ReasoningEffort string `json:"reasoningEffort,omitempty"`
}

type dshWebModel struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Reasoning   *struct {
		Efforts []struct {
			ID          string `json:"id"`
			Name        string `json:"name"`
			Description string `json:"description,omitempty"`
		} `json:"efforts"`
		DefaultEffort string `json:"defaultEffort,omitempty"`
	} `json:"reasoning,omitempty"`
}

type dshWebModelGroup struct {
	ID     string        `json:"id"`
	Name   string        `json:"name"`
	Models []dshWebModel `json:"models"`
}

type dshWebModelCatalog struct {
	Default           dshWebSelection    `json:"default"`
	RoutableProviders []string           `json:"routableProviders"`
	Groups            []dshWebModelGroup `json:"groups"`
	Failures          []struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Message string `json:"message"`
	} `json:"failures"`
}

func newDSHWebClient(cfg Config) *dshWebClient {
	base := strings.TrimRight(strings.TrimSpace(cfg.DSHWebURL), "/")
	if base == "" {
		return nil
	}
	parsed, err := url.Parse(base)
	if err != nil || parsed.Host == "" || !isLoopbackHost(parsed.Hostname()) {
		return nil
	}
	logPath := strings.TrimSpace(cfg.DSHWebTokenLog)
	if logPath == "" {
		logPath = filepath.Join(cfg.DSHHome, "web.log")
	}
	return &dshWebClient{
		baseURL: base, tokenLog: logPath,
		http: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (c *dshWebClient) ensureCookie(ctx context.Context) error {
	c.mu.Lock()
	if c.cookie != "" {
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()
	return c.refreshCookie(ctx)
}

// exchangeCookie mints one API-operator cookie through the launch-token
// exchange. interactions=answer publishes a peer that may open the forwarded
// event stream and answer its waterfalls; an empty value keeps the default
// "none" peer used by ordinary API calls.
func (c *dshWebClient) exchangeCookie(ctx context.Context, interactions string) (string, string, error) {
	raw, err := os.ReadFile(c.tokenLog)
	if err != nil {
		return "", "", fmt.Errorf("read DSH Web token log: %w", err)
	}
	matches := dshWebTokenPattern.FindAllSubmatch(raw, -1)
	if len(matches) == 0 {
		return "", "", errors.New("DSH Web token log has no launch token")
	}
	token := string(matches[len(matches)-1][1])
	target := c.baseURL + "/connect?token=" + url.QueryEscape(token)
	if interactions != "" {
		target += "&interactions=" + url.QueryEscape(interactions)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return "", "", err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("DSH Web token exchange: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusFound && resp.StatusCode != http.StatusSeeOther {
		return "", "", fmt.Errorf("DSH Web token exchange returned HTTP %d", resp.StatusCode)
	}
	var cookie string
	for _, header := range resp.Header.Values("Set-Cookie") {
		value := strings.SplitN(header, ";", 2)[0]
		if strings.HasPrefix(value, "dsh-auth-") {
			cookie = value
			break
		}
	}
	if cookie == "" {
		return "", "", errors.New("DSH Web token exchange returned no API cookie")
	}
	return cookie, token, nil
}

func (c *dshWebClient) refreshCookie(ctx context.Context) error {
	cookie, token, err := c.exchangeCookie(ctx, "")
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.cookie = cookie
	c.token = token
	c.mu.Unlock()
	return nil
}

// eventCookie returns the interactions=answer cookie of the event-stream Peer,
// minting it on first use. The same cookie must be used for the WebSocket
// upgrade and the $events/result RPC: the Host binds results to the Peer that
// opened the stream.
func (c *dshWebClient) eventCookie(ctx context.Context) (string, error) {
	c.mu.Lock()
	cached := c.eventsCookie
	c.mu.Unlock()
	if cached != "" {
		return cached, nil
	}
	cookie, token, err := c.exchangeCookie(ctx, "answer")
	if err != nil {
		return "", err
	}
	c.mu.Lock()
	c.eventsCookie = cookie
	c.eventsToken = token
	c.mu.Unlock()
	return cookie, nil
}

// invalidateEventCookie drops the cached event-stream cookie so the next
// reconnect mints a fresh Peer after the Host rejects the old one.
func (c *dshWebClient) invalidateEventCookie() {
	c.mu.Lock()
	c.eventsCookie = ""
	c.eventsToken = ""
	c.mu.Unlock()
}

// wsURL is the multiplexed Remote stream endpoint of this DSH Web Host.
func (c *dshWebClient) wsURL() string {
	parsed, err := url.Parse(c.baseURL)
	if err != nil || parsed.Host == "" {
		return ""
	}
	scheme := "ws"
	if parsed.Scheme == "https" {
		scheme = "wss"
	}
	return scheme + "://" + parsed.Host + dshEventMuxPath
}

// httpOrigin is the same-authority Origin the Host/Origin fence expects on the
// mux upgrade.
func (c *dshWebClient) httpOrigin() string {
	parsed, err := url.Parse(c.baseURL)
	if err != nil || parsed.Host == "" {
		return ""
	}
	return parsed.Scheme + "://" + parsed.Host
}

func (c *dshWebClient) call(ctx context.Context, endpoint string, args any, out any) error {
	if err := c.ensureCookie(ctx); err != nil {
		return err
	}
	err := c.callOnce(ctx, endpoint, args, out)
	if err == nil {
		return nil
	}
	var remote *dshWebRemoteError
	if !errors.As(err, &remote) || remote.Code != "unauthenticated" {
		return err
	}
	if refreshErr := c.refreshCookie(ctx); refreshErr != nil {
		return refreshErr
	}
	return c.callOnce(ctx, endpoint, args, out)
}

func (c *dshWebClient) callOnce(ctx context.Context, endpoint string, args any, out any) error {
	c.mu.Lock()
	cookie := c.cookie
	c.mu.Unlock()
	return c.postJSON(ctx, cookie, endpoint, args, out)
}

// callWithCookie posts one client-request with an explicit cookie. The
// forwarded-event stream requires the answer RPC to travel over the exact Peer
// that opened the stream, so these calls cannot use the shared API cookie.
func (c *dshWebClient) callWithCookie(ctx context.Context, cookie, endpoint string, args any, out any) error {
	return c.postJSON(ctx, cookie, endpoint, args, out)
}

func (c *dshWebClient) postJSON(ctx context.Context, cookie, endpoint string, args any, out any) error {
	rpcID := "aw-" + uuid.NewString()
	body, err := json.Marshal(map[string]any{
		"type": "client-request", "rpcId": rpcID, "method": endpoint,
		"payload": map[string]any{"args": args},
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/"+endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("DSH Web %s: %w", endpoint, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return &dshWebRemoteError{Code: "unauthenticated", Message: "DSH Web API cookie expired"}
	}
	if resp.StatusCode != http.StatusOK {
		return &dshWebHTTPError{
			Endpoint: endpoint,
			Status:   resp.StatusCode,
			Body:     truncateUTF8(strings.TrimSpace(string(raw)), 512),
		}
	}
	var envelope struct {
		Type   string `json:"type"`
		RPCID  string `json:"rpcId"`
		Result struct {
			OK    bool            `json:"ok"`
			Value json.RawMessage `json:"value"`
			Error *struct {
				Code    string          `json:"code"`
				Message string          `json:"message"`
				Details json.RawMessage `json:"details"`
			} `json:"error"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return fmt.Errorf("DSH Web %s returned invalid JSON: %w", endpoint, err)
	}
	if envelope.Result.Error != nil {
		return &dshWebRemoteError{Code: envelope.Result.Error.Code, Message: envelope.Result.Error.Message, Details: envelope.Result.Error.Details}
	}
	if !envelope.Result.OK {
		return fmt.Errorf("DSH Web %s returned no result", endpoint)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(envelope.Result.Value, out); err != nil {
		return fmt.Errorf("DSH Web %s result: %w", endpoint, err)
	}
	return nil
}

func (c *dshWebClient) modelCatalog(ctx context.Context) (*dshWebModelCatalog, error) {
	const (
		modelsEndpoint = "models/catalog"
		legacyEndpoint = "session/modelCatalog"
	)
	c.mu.Lock()
	preferred := c.catalogEndpoint
	c.mu.Unlock()
	endpoints := []string{modelsEndpoint, legacyEndpoint}
	if preferred == legacyEndpoint {
		endpoints = []string{legacyEndpoint, modelsEndpoint}
	}
	var lastErr error
	for index, endpoint := range endpoints {
		var catalog dshWebModelCatalog
		err := c.call(ctx, endpoint, map[string]any{}, &catalog)
		if err == nil {
			c.mu.Lock()
			c.catalogEndpoint = endpoint
			c.mu.Unlock()
			return &catalog, nil
		}
		lastErr = err
		// Only an endpoint the Host does not serve justifies trying the other
		// dialect. A real failure (auth, transport, Host error) is reported as-is.
		if index == 0 && !dshWebEndpointMissing(err) {
			return nil, err
		}
	}
	return nil, lastErr
}

// dshWebEndpointMissing reports whether the Host rejected the endpoint itself
// rather than failing the operation. Older Hosts answer 404 for models/catalog,
// newer Hosts answer 404 for session/modelCatalog.
func dshWebEndpointMissing(err error) bool {
	var httpErr *dshWebHTTPError
	if errors.As(err, &httpErr) {
		return httpErr.Status == http.StatusNotFound || httpErr.Status == http.StatusMethodNotAllowed
	}
	var remote *dshWebRemoteError
	if errors.As(err, &remote) {
		switch remote.Code {
		case "gateway/not-found", "gateway/method-not-found", "not_found":
			return true
		}
	}
	return false
}

func (c *dshWebClient) selectModel(ctx context.Context, nativeID string, selection dshWebSelection) (dshWebSelection, error) {
	request := map[string]any{"sessionId": nativeID, "provider": selection.Provider, "model": selection.Model}
	if strings.TrimSpace(selection.ReasoningEffort) != "" {
		request["reasoningEffort"] = selection.ReasoningEffort
	}
	var result struct {
		Selected dshWebSelection `json:"selected"`
	}
	if err := c.call(ctx, "session/selectModel", map[string]any{"request": request}, &result); err != nil {
		return dshWebSelection{}, err
	}
	return result.Selected, nil
}

type dshWebImage struct {
	Data     string
	MimeType string
	Name     string
}

func (c *dshWebClient) prompt(ctx context.Context, nativeID, text, requestID string, images []dshWebImage) error {
	return c.promptMode(ctx, nativeID, text, requestID, images, "queue")
}

// steer injects one message into the active DSH Web turn. DSH's session/prompt
// accepts mode=steer while the agent is running and appends the message to the
// current turn instead of starting a new one. requestID (when a UUID, like the
// queue row's client item id) becomes the native user message's rpc id, so the
// durable user/message correlates with the queue row it came from.
func (c *dshWebClient) steer(ctx context.Context, nativeID, text, requestID string, images []dshWebImage) error {
	return c.promptMode(ctx, nativeID, text, requestID, images, "steer")
}

// dshWebPromptRequestID turns a stable command/client message id into the
// requestId DSH Web uses to deduplicate prompts. UUID-formatted ids are kept
// verbatim; any other stable id (for example a queue "req_..." id) maps to a
// deterministic UUIDv5 instead of a fresh random UUID, so redelivering the
// same logical prompt produces the same requestId and DSH does not queue a
// duplicate turn. Only an empty id generates a fresh UUID.
func dshWebPromptRequestID(requestID string) string {
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return uuid.NewString()
	}
	if _, err := uuid.Parse(requestID); err == nil {
		return requestID
	}
	return stableUUID("dsh-web-prompt-request", requestID)
}

func (c *dshWebClient) promptMode(ctx context.Context, nativeID, text, requestID string, images []dshWebImage, mode string) error {
	var result struct {
		Accepted bool `json:"accepted"`
	}
	requestID = dshWebPromptRequestID(requestID)
	content := make([]map[string]string, 0, 1+len(images))
	if strings.TrimSpace(text) != "" {
		content = append(content, map[string]string{"type": "text", "text": text})
	}
	for _, image := range images {
		block := map[string]string{"type": "image", "data": image.Data, "mediaType": image.MimeType}
		if strings.TrimSpace(image.Name) != "" {
			block["name"] = image.Name
		}
		content = append(content, block)
	}
	if len(content) == 0 {
		return errors.New("DSH Web prompt is empty")
	}
	if mode != "steer" {
		mode = "queue"
	}
	request := map[string]any{
		"requestId": requestID, "sessionId": nativeID, "mode": mode,
		"content": content,
	}
	if err := c.call(ctx, "session/prompt", map[string]any{"request": request}, &result); err != nil {
		return err
	}
	if !result.Accepted {
		return errors.New("DSH Web did not accept the prompt")
	}
	return nil
}

type dshWebWaitResult struct {
	Reason string `json:"reason"`
	State  struct {
		Cursor  int64 `json:"cursor"`
		Active  bool  `json:"active"`
		Running bool  `json:"running"`
		// PendingInput lists the kinds of client answers the Host is waiting for
		// ("question", "approval", "other"); only a connected DSH client can answer.
		PendingInput []string `json:"pendingInput"`
	} `json:"state"`
	Output struct {
		Records []struct {
			Type  string `json:"type"`
			Event struct {
				Type string `json:"type"`
				Data struct {
					Message struct {
						Content []struct {
							Type string `json:"type"`
							Text string `json:"text"`
						} `json:"content"`
					} `json:"message"`
				} `json:"data"`
			} `json:"event"`
		} `json:"records"`
	} `json:"output"`
}

func (c *dshWebClient) wait(ctx context.Context, nativeID string, timeout time.Duration) (dshWebWaitResult, error) {
	request := map[string]any{"sessionId": nativeID, "timeoutMs": timeout.Milliseconds()}
	var result dshWebWaitResult
	if err := c.call(ctx, "session/wait", map[string]any{"request": request}, &result); err != nil {
		return result, err
	}
	return result, nil
}

func (r dshWebWaitResult) lastAssistantText() string {
	for _, record := range r.Output.Records {
		if record.Event.Type != "assistant/message" {
			continue
		}
		parts := make([]string, 0, len(record.Event.Data.Message.Content))
		for _, part := range record.Event.Data.Message.Content {
			if part.Type == "text" && part.Text != "" {
				parts = append(parts, part.Text)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}
	return ""
}

func (c *dshWebClient) ensureWorkspace(ctx context.Context, path string) (string, error) {
	var result struct {
		Workspace struct {
			WorkspaceID string `json:"workspaceId"`
		} `json:"workspace"`
	}
	if err := c.call(ctx, "workspace/create", map[string]any{"request": map[string]any{"path": path}}, &result); err != nil {
		return "", err
	}
	if strings.TrimSpace(result.Workspace.WorkspaceID) == "" {
		return "", errors.New("DSH Web did not return a workspace id")
	}
	return result.Workspace.WorkspaceID, nil
}

func (c *dshWebClient) create(ctx context.Context, workspaceID, nativeID string) (string, error) {
	// Joining a workspace (rather than creating from a bare cwd) is what makes
	// the stock DSH Web sidebar group the session under its project.
	request := map[string]any{"workspaceId": workspaceID}
	if strings.TrimSpace(nativeID) != "" {
		request["sessionId"] = nativeID
	}
	var result struct {
		SessionID string `json:"sessionId"`
	}
	if err := c.call(ctx, "session/create", map[string]any{"request": request}, &result); err != nil {
		return "", err
	}
	if strings.TrimSpace(result.SessionID) == "" {
		return "", errors.New("DSH Web did not return a session id")
	}
	return result.SessionID, nil
}

func (c *dshWebClient) cancel(ctx context.Context, nativeID string) error {
	var result struct {
		Accepted bool `json:"accepted"`
	}
	if err := c.call(ctx, "session/cancel", map[string]any{"request": map[string]any{"sessionId": nativeID}}, &result); err != nil {
		return err
	}
	return nil
}

func (c *dshWebClient) executePermission(ctx context.Context, nativeID, preset string) error {
	var result struct {
		Result struct {
			Kind string `json:"kind"`
			Text string `json:"text"`
		} `json:"result"`
	}
	if err := c.call(ctx, "commands/execute", map[string]any{
		"agentId": nativeID, "line": "/permission " + preset, "submittedAttachments": []any{},
	}, &result); err != nil {
		return err
	}
	if result.Result.Kind != "" && result.Result.Kind != "success" {
		return fmt.Errorf("DSH Web permission command failed: %s", result.Result.Text)
	}
	return nil
}

// resolveDSHWebSelection maps a catalog model id to its provider and validates
// the requested effort against that model's advertised efforts.
func resolveDSHWebSelection(catalog *dshWebModelCatalog, modelID, effort string) (dshWebSelection, error) {
	if catalog == nil {
		return dshWebSelection{}, errors.New("DSH Web model catalog is unavailable")
	}
	modelID = strings.TrimSpace(modelID)
	effort = strings.TrimSpace(effort)
	if modelID == "" {
		modelID = strings.TrimSpace(catalog.Default.Model)
	}
	for _, group := range catalog.Groups {
		for _, model := range group.Models {
			if model.ID != modelID {
				continue
			}
			if effort != "" && model.Reasoning != nil {
				found := false
				for _, option := range model.Reasoning.Efforts {
					if option.ID == effort {
						found = true
						break
					}
				}
				if !found {
					return dshWebSelection{}, fmt.Errorf("reasoning effort %q is not advertised for %s", effort, model.ID)
				}
			}
			return dshWebSelection{Provider: group.ID, Model: model.ID, ReasoningEffort: effort}, nil
		}
	}
	return dshWebSelection{}, fmt.Errorf("model %q is not in the DSH Web catalog", modelID)
}
