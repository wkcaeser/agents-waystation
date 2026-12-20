package internal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	meshcall "github.com/t4wefan/meshcall/meshcall-go"
)

const (
	dshBridgeService     = "aa.dsh.v2.Bridge"
	dshBridgeProtocol    = "2.0"
	dshBridgeProbeMaxAge = 15 * time.Second
	dshBridgeMaxInFlight = 4
)

// dshBridgeCapabilities is the only capability surface another package sees.
// Attachments is true only when the plugin identified itself as a 2.x DSH
// bridge, answered getRuntimeCapabilities, and reported runtime.attachment and
// session.send_message as supported, available and allowed. Interrupt is true
// once the same 2.x handshake succeeds and sending is available: the 2.0 Bridge
// contract always includes interruptSession.
type dshBridgeCapabilities struct {
	// Configured means a bridge was requested. For an explicit request the
	// headless CLI is not a fallback; for an auto-detected bridge Optional is
	// true and headless remains the fallback when the probe fails.
	Configured   bool
	Optional     bool
	Available    bool
	Send         bool
	Interrupt    bool
	Attachments  bool
	AllowedMIMEs []string
	Reason       string
}

type dshBridgeTurnRequest struct {
	PlatformSessionID string
	NativeSessionID   string
	Content           string
	ClientMessageID   string
	Cwd               string
	Attachments       []dshBridgeAttachment
}

type dshBridgeCreateRequest struct {
	PlatformSessionID string
	Content           string
	ClientMessageID   string
	Cwd               string
	Permission        string
	Attachments       []dshBridgeAttachment
}

// dshBridgeInterruptRequest identifies one accepted Bridge turn to stop. The
// Bridge resolves it by externalSessionId plus the matching sessionId, or by
// sessionId alone.
type dshBridgeInterruptRequest struct {
	PlatformSessionID string
	NativeSessionID   string
}

type dshBridgeTurnResult struct {
	Accepted          bool
	PlatformSessionID string
	NativeSessionID   string
}

type dshBridgeRPCError struct {
	Code      string
	Message   string
	Retryable bool
}

func (e *dshBridgeRPCError) Error() string {
	if e.Message == "" {
		return e.Code
	}
	return e.Message
}

// Integration ownership note (important): Agents Anywhere's DSH plugin only
// reads the rendezvous that its own Connector publishes, so Waystation can be
// a *second client* on that already-running MeshCall Router but must never
// publish, replace or delete that rendezvous. It also must not touch the
// plugin's session writer or call aa.dsh.v2.Sync. When the rendezvous names a
// live owner PID, both connectors can submit turns to the same DSH session;
// the plugin serializes writes, but a human should not drive one session from
// both clients at once. This transport intentionally has no fallback to the
// headless CLI while configured, because that would create a second writer.
//
// dshBridge is the narrow seam used by the runtime and by tests. The concrete
// transport only exposes unary Bridge RPCs; it never opens aa.dsh.v2.Sync,
// never asks for history and never reads native session JSONL.
type dshBridge interface {
	Probe(ctx context.Context, force bool) dshBridgeCapabilities
	StartTurn(ctx context.Context, request dshBridgeTurnRequest) (dshBridgeTurnResult, error)
	CreateAndStart(ctx context.Context, request dshBridgeCreateRequest) (dshBridgeTurnResult, error)
	Interrupt(ctx context.Context, request dshBridgeInterruptRequest) error
	StageAttachments(ctx context.Context, commandID string, descriptors []attachmentDescriptor) ([]dshBridgeAttachment, func(), error)
}

type dshBridgeTransport struct {
	options      dshBridgeOptions
	materializer *attachmentMaterializer
	logger       *slog.Logger

	clientMu   sync.Mutex
	client     *meshcall.Client
	clientKey  string
	probeMu    sync.Mutex
	probeAt    time.Time
	probe      dshBridgeCapabilities
	probeLog   string
	presetMu   sync.Mutex
	preset     string
	presetAt   time.Time
	inflightCh chan struct{}
	// routerMu guards the Router this Connector owns (ownRouter mode). It is
	// started on first use so a broken meshcall-router cannot fail startup.
	routerMu  sync.Mutex
	router    *dshBridgeRouter
	routerErr error
	// selectionMu guards the cached create defaults (model + permission).
	selectionMu sync.Mutex
	selection   dshBridgeSelections
	// failureMu records the last MeshCall failure code so a probe can explain a
	// permission_denied instead of reporting a generic unavailable.
	failureMu   sync.Mutex
	failureCode string
}

func newDSHBridgeTransport(cfg Config, namespace string, materializer *attachmentMaterializer, logger *slog.Logger) (dshBridge, error) {
	options, err := newDSHBridgeOptions(cfg, namespace)
	if err != nil {
		return nil, err
	}
	if !options.enabled {
		return nil, nil
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &dshBridgeTransport{
		options: options, materializer: materializer, logger: logger,
		inflightCh: make(chan struct{}, dshBridgeMaxInFlight),
	}, nil
}

func (t *dshBridgeTransport) Probe(ctx context.Context, force bool) dshBridgeCapabilities {
	t.probeMu.Lock()
	defer t.probeMu.Unlock()
	if !force && t.probe.Available && time.Since(t.probeAt) < dshBridgeProbeMaxAge {
		return t.probe
	}
	result := t.probeLocked(ctx)
	t.probe = result
	t.probeAt = time.Now()
	t.logProbeTransitionLocked(result)
	return result
}

func (t *dshBridgeTransport) probeLocked(ctx context.Context) dshBridgeCapabilities {
	initCtx, cancel := context.WithTimeout(ctx, dshBridgeProbeTimeout)
	defer cancel()
	raw, err := t.callUnary(initCtx, "initialize", map[string]any{
		"protocolVersion": dshBridgeProtocol,
		"runtime":         "dsh",
		"clientInfo":      map[string]string{"name": "waystation-connector", "version": "1"},
	}, dshBridgeProbeTimeout)
	if err != nil {
		// A rendezvous published by another Connector carries the plugin role
		// key, which may not call aa.dsh.v2.Bridge at all. Saying so is the
		// difference between a dead end and a fixable configuration.
		if !t.options.ownRouter && t.lastFailureCode() == meshcall.CodePermissionDenied {
			return dshBridgeCapabilities{Configured: true, Reason: "the DSH Desktop rendezvous key cannot call aa.dsh.v2.Bridge; enable --dsh-bridge-own-router"}
		}
		return dshBridgeCapabilities{Configured: true, Reason: "DSH Desktop Bridge is unavailable"}
	}
	var initialized struct {
		Identity struct {
			Runtime         string `json:"runtime"`
			ProtocolVersion string `json:"protocolVersion"`
		} `json:"identity"`
		Features struct {
			Attachments bool `json:"attachments"`
			ReadOnly    bool `json:"readOnly"`
		} `json:"features"`
	}
	if err := json.Unmarshal(raw, &initialized); err != nil {
		return dshBridgeCapabilities{Configured: true, Reason: "DSH Desktop Bridge returned an invalid identity"}
	}
	if initialized.Identity.Runtime != "dsh" || !strings.HasPrefix(initialized.Identity.ProtocolVersion, "2.") {
		return dshBridgeCapabilities{Configured: true, Reason: "DSH Desktop Bridge protocol is incompatible"}
	}

	capCtx, cancel := context.WithTimeout(ctx, dshBridgeProbeTimeout)
	defer cancel()
	raw, err = t.callUnary(capCtx, "getRuntimeCapabilities", map[string]any{}, dshBridgeProbeTimeout)
	if err != nil {
		return dshBridgeCapabilities{Configured: true, Reason: "DSH Desktop Bridge capabilities could not be read"}
	}
	var payload struct {
		Capabilities []struct {
			CapabilityID string `json:"capabilityId"`
			Supported    bool   `json:"supported"`
			Available    bool   `json:"available"`
			Allowed      bool   `json:"allowed"`
			Metadata     struct {
				AllowedMimeTypes []string `json:"allowedMimeTypes"`
			} `json:"metadata"`
		} `json:"capabilities"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return dshBridgeCapabilities{Configured: true, Reason: "DSH Desktop Bridge capabilities are invalid"}
	}
	send, attachments := false, false
	var allowed []string
	for _, capability := range payload.Capabilities {
		enabled := capability.Supported && capability.Available && capability.Allowed
		switch capability.CapabilityID {
		case "session.send_message":
			send = enabled
		case "runtime.attachment":
			attachments = enabled
			allowed = append(allowed, capability.Metadata.AllowedMimeTypes...)
		}
	}
	if !send {
		return dshBridgeCapabilities{Configured: true, Reason: "DSH Desktop Bridge cannot send messages"}
	}
	allowed = normalizeDSHBridgeMIMEList(allowed)
	if len(allowed) == 0 {
		allowed = normalizeDSHBridgeMIMEList(defaultDSHBridgeImageMIMEs)
	}
	// initialize.features.attachments is the plugin's own admission check; a
	// stale/partial capability table must not advertise attachments alone.
	if !initialized.Features.Attachments || !attachments || strings.TrimSpace(t.options.stagingDirOrEmpty()) == "" {
		return dshBridgeCapabilities{Configured: true, Available: true, Send: true, Interrupt: true, Reason: "DSH Desktop Bridge attachments are unavailable"}
	}
	return dshBridgeCapabilities{Configured: true, Available: true, Send: true, Interrupt: true, Attachments: true, AllowedMIMEs: allowed}
}

func (t *dshBridgeTransport) logProbeTransitionLocked(result dshBridgeCapabilities) {
	state := "unavailable"
	if result.Available && result.Attachments {
		state = "attachments"
	} else if result.Available && result.Send {
		state = "text-only"
	}
	if state == t.probeLog {
		return
	}
	t.probeLog = state
	switch state {
	case "attachments":
		t.logger.Info("DSH Desktop Bridge ready", "attachments", true)
	case "text-only":
		t.logger.Warn("DSH Desktop Bridge connected without attachment support", "reason", result.Reason)
	default:
		t.logger.Warn("DSH Desktop Bridge unavailable; DSH create/send stay on this transport", "reason", result.Reason)
	}
}

func (t *dshBridgeTransport) StartTurn(ctx context.Context, request dshBridgeTurnRequest) (dshBridgeTurnResult, error) {
	if strings.TrimSpace(request.PlatformSessionID) == "" || strings.TrimSpace(request.NativeSessionID) == "" {
		return dshBridgeTurnResult{}, &dshBridgeRPCError{Code: "invalid_payload", Message: "DSH session identity is missing"}
	}
	if strings.TrimSpace(request.Content) == "" && len(request.Attachments) == 0 {
		return dshBridgeTurnResult{}, &dshBridgeRPCError{Code: "invalid_payload", Message: "message text is empty"}
	}
	if len(request.Content) > 1_000_000 {
		return dshBridgeTurnResult{}, &dshBridgeRPCError{Code: "invalid_payload", Message: "message text is too large"}
	}
	if len(request.Attachments) > 0 {
		capabilities := t.Probe(ctx, true)
		if !capabilities.Attachments {
			return dshBridgeTurnResult{}, &dshBridgeRPCError{Code: "unsupported_capability", Message: "the DSH Desktop Bridge does not accept attachments"}
		}
	}
	params := map[string]any{
		"sessionId":         request.PlatformSessionID,
		"externalSessionId": request.NativeSessionID,
		"content":           request.Content,
		"clientMessageId":   request.ClientMessageID,
		"selections":        map[string]string{},
	}
	if strings.TrimSpace(request.Cwd) != "" {
		params["cwd"] = request.Cwd
	}
	if len(request.Attachments) > 0 {
		params["attachments"] = request.Attachments
	}
	raw, err := t.callBounded(ctx, "startTurn", params)
	if err != nil {
		return dshBridgeTurnResult{}, err
	}
	var payload struct {
		Accepted          bool   `json:"accepted"`
		OK                *bool  `json:"ok"`
		Code              string `json:"code"`
		Message           string `json:"message"`
		SessionID         string `json:"sessionId"`
		ExternalSessionID string `json:"externalSessionId"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return dshBridgeTurnResult{}, &dshBridgeRPCError{Code: "dsh_bridge_protocol_error", Message: "DSH Desktop Bridge returned an invalid response"}
	}
	if payload.OK != nil && !*payload.OK {
		return dshBridgeTurnResult{}, dshBridgeApplicationError(payload.Code, payload.Message)
	}
	if !payload.Accepted {
		return dshBridgeTurnResult{}, &dshBridgeRPCError{Code: "dsh_bridge_rejected", Message: "the DSH Desktop Bridge did not accept the turn"}
	}
	return dshBridgeTurnResult{Accepted: true, PlatformSessionID: request.PlatformSessionID, NativeSessionID: request.NativeSessionID}, nil
}

func (t *dshBridgeTransport) CreateAndStart(ctx context.Context, request dshBridgeCreateRequest) (dshBridgeTurnResult, error) {
	if strings.TrimSpace(request.PlatformSessionID) == "" ||
		(strings.TrimSpace(request.Content) == "" && len(request.Attachments) == 0) {
		return dshBridgeTurnResult{}, &dshBridgeRPCError{Code: "invalid_payload", Message: "a new DSH session needs an identity and text"}
	}
	if len(request.Content) > 1_000_000 {
		return dshBridgeTurnResult{}, &dshBridgeRPCError{Code: "invalid_payload", Message: "message text is too large"}
	}
	if len(request.Attachments) > 0 {
		capabilities := t.Probe(ctx, true)
		if !capabilities.Attachments {
			return dshBridgeTurnResult{}, &dshBridgeRPCError{Code: "unsupported_capability", Message: "the DSH Desktop Bridge does not accept attachments"}
		}
	}
	preset, err := t.defaultAgentPreset(ctx)
	if err != nil {
		return dshBridgeTurnResult{}, err
	}
	params := map[string]any{
		"sessionId":       request.PlatformSessionID,
		"content":         request.Content,
		"clientMessageId": request.ClientMessageID,
		"selections":      t.dshBridgeDefaultSelections(ctx, request.Permission),
		"planningIntent":  false,
		"agentPreset":     preset,
	}
	if strings.TrimSpace(request.Cwd) != "" {
		params["cwd"] = request.Cwd
	}
	if len(request.Attachments) > 0 {
		params["attachments"] = request.Attachments
	}
	raw, err := t.callBounded(ctx, "createAndStartSession", params)
	if err != nil {
		return dshBridgeTurnResult{}, err
	}
	var payload struct {
		Accepted          bool   `json:"accepted"`
		OK                *bool  `json:"ok"`
		Code              string `json:"code"`
		Message           string `json:"message"`
		SessionID         string `json:"sessionId"`
		ExternalSessionID string `json:"externalSessionId"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return dshBridgeTurnResult{}, &dshBridgeRPCError{Code: "dsh_bridge_protocol_error", Message: "DSH Desktop Bridge returned an invalid response"}
	}
	if payload.OK != nil && !*payload.OK {
		return dshBridgeTurnResult{}, dshBridgeApplicationError(payload.Code, payload.Message)
	}
	if !payload.Accepted {
		return dshBridgeTurnResult{}, &dshBridgeRPCError{Code: "dsh_bridge_rejected", Message: "the DSH Desktop Bridge did not create the session"}
	}
	nativeID := strings.TrimSpace(payload.ExternalSessionID)
	if nativeID == "" {
		nativeID = dshBridgeNativeSessionID(t.options.namespace, request.PlatformSessionID)
	}
	if !isDSHBridgeSessionIdentity(nativeID) {
		return dshBridgeTurnResult{}, &dshBridgeRPCError{Code: "dsh_bridge_protocol_error", Message: "the DSH Desktop Bridge returned an invalid native session id"}
	}
	if platform := strings.TrimSpace(payload.SessionID); platform != "" && platform != request.PlatformSessionID {
		return dshBridgeTurnResult{}, &dshBridgeRPCError{Code: "dsh_bridge_protocol_error", Message: "the DSH Desktop Bridge returned a different session identity"}
	}
	return dshBridgeTurnResult{Accepted: true, PlatformSessionID: request.PlatformSessionID, NativeSessionID: nativeID}, nil
}

// Interrupt asks the plugin to stop the currently running turn for one
// accepted Bridge session. The Bridge contract has no turn-status subscription,
// only this unary interrupt RPC; an application error (ok:false) or a MeshCall
// rejection is surfaced with the same mapping as startTurn so callers can tell
// "the turn is gone" from "the bridge cannot cancel".
func (t *dshBridgeTransport) Interrupt(ctx context.Context, request dshBridgeInterruptRequest) error {
	if strings.TrimSpace(request.PlatformSessionID) == "" || strings.TrimSpace(request.NativeSessionID) == "" {
		return &dshBridgeRPCError{Code: "invalid_payload", Message: "DSH session identity is missing"}
	}
	raw, err := t.callBounded(ctx, "interruptSession", map[string]any{
		"sessionId":         request.PlatformSessionID,
		"externalSessionId": request.NativeSessionID,
	})
	if err != nil {
		return err
	}
	var payload struct {
		Accepted          bool   `json:"accepted"`
		OK                *bool  `json:"ok"`
		Code              string `json:"code"`
		Message           string `json:"message"`
		SessionID         string `json:"sessionId"`
		ExternalSessionID string `json:"externalSessionId"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return &dshBridgeRPCError{Code: "dsh_bridge_protocol_error", Message: "DSH Desktop Bridge returned an invalid response"}
	}
	if payload.OK != nil && !*payload.OK {
		return dshBridgeApplicationError(payload.Code, payload.Message)
	}
	if !payload.Accepted {
		return &dshBridgeRPCError{Code: "dsh_bridge_rejected", Message: "the DSH Desktop Bridge did not interrupt the turn"}
	}
	if platform := strings.TrimSpace(payload.SessionID); platform != "" && platform != request.PlatformSessionID {
		return &dshBridgeRPCError{Code: "dsh_bridge_protocol_error", Message: "the DSH Desktop Bridge returned a different session identity"}
	}
	if native := strings.TrimSpace(payload.ExternalSessionID); native != "" && native != request.NativeSessionID {
		return &dshBridgeRPCError{Code: "dsh_bridge_protocol_error", Message: "the DSH Desktop Bridge returned a different native session id"}
	}
	return nil
}

// defaultAgentPreset mirrors Agents Anywhere: 2.x requires an explicit Agent
// mode for createAndStartSession, and the plugin's catalog publishes the mode
// DSH itself treats as the default. It is cached briefly because it only
// changes when the user edits DSH configuration.
func (t *dshBridgeTransport) defaultAgentPreset(ctx context.Context) (string, error) {
	t.presetMu.Lock()
	defer t.presetMu.Unlock()
	if t.preset != "" && time.Since(t.presetAt) < time.Minute {
		return t.preset, nil
	}
	callCtx, cancel := context.WithTimeout(ctx, dshBridgeProbeTimeout)
	defer cancel()
	raw, err := t.callUnary(callCtx, "listAgentPresets", map[string]any{}, dshBridgeProbeTimeout)
	if err != nil {
		return "", &dshBridgeRPCError{Code: "unsupported_capability", Message: "DSH Agent modes are unavailable; create a session in DSH Desktop first"}
	}
	var payload struct {
		ConfigField struct {
			Default string `json:"default"`
		} `json:"configField"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return "", &dshBridgeRPCError{Code: "dsh_bridge_protocol_error", Message: "DSH returned an invalid Agent mode catalog"}
	}
	preset := strings.TrimSpace(payload.ConfigField.Default)
	if preset == "" || len(preset) > 256 {
		return "", &dshBridgeRPCError{Code: "unsupported_capability", Message: "DSH has no default Agent mode; choose one in DSH Desktop"}
	}
	t.preset, t.presetAt = preset, time.Now()
	return preset, nil
}

func (t *dshBridgeTransport) StageAttachments(ctx context.Context, commandID string, descriptors []attachmentDescriptor) ([]dshBridgeAttachment, func(), error) {
	if len(descriptors) == 0 {
		return nil, func() {}, nil
	}
	capabilities := t.Probe(ctx, true)
	if !capabilities.Attachments {
		return nil, func() {}, attachmentCommandError("unsupported_capability", "the DSH Desktop Bridge does not accept attachments")
	}
	target, err := t.resolveTarget(ctx)
	if err != nil {
		return nil, func() {}, attachmentCommandError("dsh_bridge_unavailable", "the DSH Desktop Bridge is unavailable")
	}
	return stageDSHBridgeAttachments(ctx, t.materializer, target.staging, commandID, descriptors, capabilities.AllowedMIMEs)
}

func (t *dshBridgeTransport) callBounded(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	// Queueing is itself bounded: four local calls may be in flight, and a
	// fifth waits only inside the same request budget instead of accumulating
	// an unbounded backlog.
	callCtx, cancel := context.WithTimeout(ctx, t.options.requestTimeout)
	defer cancel()
	select {
	case t.inflightCh <- struct{}{}:
		defer func() { <-t.inflightCh }()
	case <-callCtx.Done():
		return nil, &dshBridgeRPCError{Code: "dsh_bridge_timeout", Message: "the DSH Desktop Bridge request was cancelled"}
	}
	return t.callUnary(callCtx, method, params, t.options.requestTimeout)
}

func (t *dshBridgeTransport) callUnary(ctx context.Context, method string, params map[string]any, timeout time.Duration) (json.RawMessage, error) {
	client, err := t.ensureClient(ctx)
	if err != nil {
		return nil, &dshBridgeRPCError{Code: "dsh_bridge_unavailable", Message: "the DSH Desktop Bridge is unavailable", Retryable: true}
	}
	options := []meshcall.CallOption{
		meshcall.WithTimeout(timeout),
		meshcall.WithMetadata(map[string]string{"aa-session-namespace": t.options.namespace}),
	}
	raw, err := meshcall.Unary[map[string]any, json.RawMessage](ctx, client, dshBridgeService, method, params, options...)
	if err == nil {
		t.recordFailureCode("")
		return raw, nil
	}
	var meshErr *meshcall.Error
	if errors.As(err, &meshErr) {
		t.recordFailureCode(meshErr.Code)
		if meshErr.Code == meshcall.CodeUnavailable || meshErr.Code == meshcall.CodeUnauthenticated ||
			meshErr.Code == meshcall.CodePermissionDenied || meshErr.Code == meshcall.CodeProtocolError {
			t.invalidateClient(client)
		}
		if meshErr.Code == meshcall.CodeUnavailable {
			// The plugin reconnects on a rendezvous change, not on connection
			// loss, so an unavailable Bridge needs the nudge before the caller
			// retries; otherwise it stays unregistered.
			t.nudgeRouter()
		}
		t.logger.Warn("DSH Desktop Bridge call failed", "method", method, "code", meshErr.Code)
		switch meshErr.Code {
		case meshcall.CodeDeadlineExceeded:
			return nil, &dshBridgeRPCError{Code: "dsh_bridge_timeout", Message: "the DSH Desktop Bridge request timed out", Retryable: true}
		case meshcall.CodeUnavailable, meshcall.CodeUnauthenticated, meshcall.CodePermissionDenied:
			return nil, &dshBridgeRPCError{Code: "dsh_bridge_unavailable", Message: "the DSH Desktop Bridge is unavailable", Retryable: true}
		default:
			return nil, dshBridgeApplicationError(meshErr.Code, meshErr.Message)
		}
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, &dshBridgeRPCError{Code: "dsh_bridge_timeout", Message: "the DSH Desktop Bridge request timed out", Retryable: true}
	}
	t.logger.Warn("DSH Desktop Bridge transport failed", "method", method, "error", err)
	t.invalidateClient(client)
	return nil, &dshBridgeRPCError{Code: "dsh_bridge_unavailable", Message: "the DSH Desktop Bridge is unavailable", Retryable: true}
}

func (t *dshBridgeTransport) ensureClient(ctx context.Context) (*meshcall.Client, error) {
	target, err := t.resolveTarget(ctx)
	if err != nil {
		return nil, err
	}
	key := target.endpoint + "\x00" + shortHash(target.token)
	t.clientMu.Lock()
	defer t.clientMu.Unlock()
	if t.client != nil && t.clientKey == key {
		return t.client, nil
	}
	if t.client != nil {
		_ = t.client.Close()
		t.client, t.clientKey = nil, ""
	}
	authorization := ""
	if target.token != "" {
		authorization = meshcall.BearerToken(target.token)
	}
	client, err := meshcall.NewClient(meshcall.ClientOptions{
		Authorization:    authorization,
		HandshakeTimeout: dshBridgeHandshakeTimeout,
		Logger:           t.logger,
	}, target.endpoint)
	if err != nil {
		return nil, err
	}
	t.client, t.clientKey = client, key
	if target.ownerInfo {
		t.logger.Warn("DSH Desktop Bridge rendezvous belongs to another Connector; only Bridge unary calls are used",
			"ownerPid", target.ownerPID, "instance", target.instance)
	}
	return client, nil
}

// resolveTarget is the endpoint and role key to dial. In the default mode it
// reads the rendezvous another Connector published. When this Connector owns
// the Router, the Router is started on first use and the connector-role key is
// used, because the rendezvous file carries the plugin role instead.
func (t *dshBridgeTransport) resolveTarget(ctx context.Context) (dshBridgeTarget, error) {
	if !t.options.ownRouter {
		return t.options.load()
	}
	t.routerMu.Lock()
	defer t.routerMu.Unlock()
	if t.routerErr != nil {
		return dshBridgeTarget{}, t.routerErr
	}
	if t.router == nil {
		// Starting the Router is a subprocess handshake; bound it by the caller's
		// budget so a hung meshcall-router cannot stall every DSH probe forever.
		// The result is cached for the transport's lifetime, so a tight probe
		// deadline must not abort a one-time startup that the next probe would
		// simply repeat; the timeout is still hard-bounded.
		startCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dshBridgeRouterStartTimeout)
		defer cancel()
		router, err := startDSHBridgeRouter(startCtx, dshBridgeRouterOptions{
			rendezvousPath: t.options.rendezvousPath,
			stateDir:       t.options.stateDir,
			binaryPath:     t.options.routerBinary,
			logger:         t.logger,
		})
		if err != nil {
			// One failure is enough: a missing meshcall-router does not fix
			// itself, and retrying every probe would only log noise.
			t.routerErr = err
			return dshBridgeTarget{}, err
		}
		t.router = router
	}
	return dshBridgeTarget{
		endpoint: t.router.endpointURL(),
		token:    t.router.connectorToken(),
		staging:  t.options.stagingDirOrEmpty(),
		instance: t.router.instance(),
	}, nil
}

// recordFailureCode remembers why the last Bridge call failed. It is advisory:
// only the probe reads it, to turn a permission denial into an actionable hint.
func (t *dshBridgeTransport) recordFailureCode(code string) {
	t.failureMu.Lock()
	t.failureCode = code
	t.failureMu.Unlock()
}

func (t *dshBridgeTransport) lastFailureCode() string {
	t.failureMu.Lock()
	defer t.failureMu.Unlock()
	return t.failureCode
}

// nudgeRouter asks the plugin to re-register. Only an owned Router can do this:
// with someone else's rendezvous, rewriting the file would fight its owner.
func (t *dshBridgeTransport) nudgeRouter() {
	t.routerMu.Lock()
	router := t.router
	t.routerMu.Unlock()
	if router != nil {
		router.republish()
	}
}

// Close releases an owned Router: the previous rendezvous is restored, so this
// Connector stops being the DSH Bridge owner as soon as it goes away.
func (t *dshBridgeTransport) Close() {
	t.routerMu.Lock()
	router := t.router
	t.router, t.routerErr = nil, nil
	t.routerMu.Unlock()
	t.clientMu.Lock()
	client := t.client
	t.client, t.clientKey = nil, ""
	t.clientMu.Unlock()
	if client != nil {
		_ = client.Close()
	}
	if router != nil {
		if err := router.Close(); err != nil {
			t.logger.Warn("DSH Desktop Bridge Router did not shut down cleanly", "error", err)
		}
	}
}

func (t *dshBridgeTransport) invalidateClient(client *meshcall.Client) {
	t.clientMu.Lock()
	defer t.clientMu.Unlock()
	if t.client != client {
		return
	}
	_ = t.client.Close()
	t.client, t.clientKey = nil, ""
}

// stagingDirOrEmpty resolves the plugin staging directory without reading a
// rendezvous key. URL mode uses the explicit flag; rendezvous mode derives the
// plugin's fixed sibling directory.
func (o dshBridgeOptions) stagingDirOrEmpty() string {
	if o.rendezvousPath == "" {
		return o.stagingDir
	}
	return filepath.Join(filepath.Dir(o.rendezvousPath), "attachments", "staging")
}

func dshBridgeApplicationError(code, message string) error {
	normalized := strings.ToUpper(strings.TrimSpace(code))
	switch normalized {
	case "SESSION_NOT_FOUND", "SESSION_UNAVAILABLE":
		normalized = "session_not_found"
	case "INVALID_PARAMS", "INVALID_REQUEST":
		normalized = "invalid_payload"
	case "UNSUPPORTED_OPERATION", "METHOD_NOT_FOUND":
		normalized = "unsupported_capability"
	case "SESSION_ARCHIVED":
		normalized = "session_archived"
	case "REQUEST_TIMEOUT", "DEADLINE_EXCEEDED":
		normalized = "dsh_bridge_timeout"
	case "":
		normalized = "dsh_bridge_rejected"
	default:
		normalized = strings.ToLower(strings.TrimSpace(code))
	}
	message = strings.TrimSpace(message)
	if message == "" {
		message = "the DSH Desktop Bridge rejected the request"
	}
	return &dshBridgeRPCError{Code: normalized, Message: message}
}

func dshBridgeCommandError(err error) error {
	if err == nil {
		return nil
	}
	var rpcErr *dshBridgeRPCError
	if errors.As(err, &rpcErr) {
		return &commandError{Code: rpcErr.Code, Err: errors.New(rpcErr.Message)}
	}
	return commandErrorFromBridge(err)
}

func dshBridgePlatformSessionID(namespace, nativeSessionID string) string {
	prefix := "aa_" + shortHashHex(namespace)[:16] + "_"
	native := strings.TrimSpace(nativeSessionID)
	if strings.HasPrefix(native, prefix) && isDSHBridgeSessionIdentity(strings.TrimPrefix(native, prefix)) {
		return strings.TrimPrefix(native, prefix)
	}
	sum := sha256.Sum256([]byte(namespace + ":dsh:" + native))
	return "sess_dsh_" + hex.EncodeToString(sum[:])[:24]
}

func dshBridgeNativeSessionID(namespace, platformSessionID string) string {
	return "aa_" + shortHashHex(namespace)[:16] + "_" + strings.TrimSpace(platformSessionID)
}

func shortHashHex(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func isDSHBridgeSessionIdentity(value string) bool {
	if value == "" || len(value) > 128 {
		return false
	}
	for index := 0; index < len(value); index++ {
		character := value[index]
		if (character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') || character == '_' || character == '-' {
			continue
		}
		return false
	}
	return true
}

// dshBridgeNamespace scopes plugin-side session identities to this connector.
// It is not a secret; using the device id keeps two Waystation connectors that
// share one DSH desktop from colliding on created native session ids.
func dshBridgeNamespace(deviceID string) string {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		deviceID = "local"
	}
	if len(deviceID) > 200 {
		deviceID = deviceID[:200]
	}
	return "waystation:" + deviceID
}
