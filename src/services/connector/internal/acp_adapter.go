package internal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	acpDefaultInitializeTimeout = 10 * time.Second
	// ACP prompts have no default wall-clock limit; an explicit stop cancels
	// them. A positive PromptTimeout remains available for callers/tests that
	// deliberately want one.
	acpDefaultPromptTimeout     = 0
	acpDefaultPermissionTimeout = 0
	acpDefaultRetryInterval     = 30 * time.Second
	acpCancelGrace              = 2 * time.Second
)

type ACPAdapterOptions struct {
	DeviceID          string
	WorkspaceRoots    []string
	Logger            *slog.Logger
	Notices           *NoticeManager
	InitializeTimeout time.Duration
	PromptTimeout     time.Duration
	PermissionTimeout time.Duration
	RetryInterval     time.Duration
	CloseTimeout      time.Duration
	Now               func() time.Time
	OnSessionUpdated  func(*ParsedSession)
	// CanonicalSessionID folds an ACP session that belongs to a native Harness
	// family (for example Claude Code via ACP) onto the native canonical
	// session id. Empty means the ACP agent is standalone.
	CanonicalSessionID func(agentName, nativeSessionID string) string
}

// ACPAdapter owns one configured ACP agent. Multiple adapters are managed by
// ACPManager; keeping one process per agent means a malformed frame, crash or
// timeout in one agent cannot affect another.
type ACPAdapter struct {
	cfg                ACPAgentConfig
	deviceID           string
	roots              []string
	logger             *slog.Logger
	notices            *NoticeManager
	now                func() time.Time
	initTO             time.Duration
	promptTO           time.Duration
	permTO             time.Duration
	retry              time.Duration
	closeTO            time.Duration
	onUpdated          func(*ParsedSession)
	canonicalSessionID func(agentName, nativeSessionID string) string

	startMu sync.Mutex
	mu      sync.Mutex

	client    *acpClient
	started   bool
	startErr  error
	lastStart time.Time
	caps      acpAgentCapabilities
	info      acpAgentInfo

	sessions           map[string]*acpSessionState
	byWTP              map[string]*acpSessionState
	loading            map[string]*acpSessionState
	activePrompts      map[string]*acpActivePrompt
	pendingPermissions map[string]*acpPendingPermission
	metrics            map[string]int64
	promptResults      map[string]ACPRunResult

	closed bool
}

type acpAgentInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// acpCapabilityFlag accepts both shapes ACP revisions use for a capability:
// a boolean or a descriptor object. An object means "supported" (for example
// {"list":{}}); a missing field or null means unsupported.
type acpCapabilityFlag bool

func (f *acpCapabilityFlag) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	switch trimmed {
	case "true":
		*f = true
	case "false", "null", "":
		*f = false
	default:
		if strings.HasPrefix(trimmed, "{") {
			*f = true
			return nil
		}
		return fmt.Errorf("capability flag must be a boolean or an object, got %s", trimmed)
	}
	return nil
}

type acpAgentCapabilities struct {
	LoadSession bool `json:"loadSession"`
	// PromptCapabilities is the only authoritative signal that an agent accepts
	// image content blocks in session/prompt. The adapter never guesses it.
	PromptCapabilities struct {
		Image bool `json:"image"`
	} `json:"promptCapabilities"`
	SessionCapabilities struct {
		List   acpCapabilityFlag `json:"list"`
		Resume acpCapabilityFlag `json:"resume"`
	} `json:"sessionCapabilities"`
	// PermissionRequests is not part of every ACP revision. When an agent
	// explicitly disables it, approve is withheld; otherwise the adapter's
	// ability to answer session/request_permission is what matters.
	PermissionRequests *bool `json:"permissionRequests"`
}

type acpInitializeResult struct {
	ProtocolVersion   *int                 `json:"protocolVersion"`
	AgentCapabilities acpAgentCapabilities `json:"agentCapabilities"`
	AgentInfo         acpAgentInfo         `json:"agentInfo"`
}

type ACPRunResult struct {
	NativeSessionID   string `json:"nativeSessionId"`
	SessionID         string `json:"sessionId,omitempty"`
	Status            string `json:"status"`
	StopReason        string `json:"stopReason,omitempty"`
	LastMessage       string `json:"lastMessage,omitempty"`
	UserMessageItemID string `json:"userMessageItemId,omitempty"`
	Runtime           string `json:"runtime"`
}

type acpActivePrompt struct {
	text            string
	clientMessageID string
	userItemID      string
	echoText        string
	echoConsumed    bool
}

type acpPermissionChoice struct {
	optionID  string
	cancelled bool
}

type acpPendingPermission struct {
	noticeID       string
	nativeSession  string
	wtpSession     string
	options        map[string]struct{}
	choices        chan acpPermissionChoice
	resolved       bool
	resolvedOption string
}

func NewACPAdapter(cfg ACPAgentConfig, opts ACPAdapterOptions) (*ACPAdapter, error) {
	if strings.TrimSpace(cfg.Name) == "" {
		return nil, errors.New("ACP agent name is required")
	}
	if len(cfg.Command) == 0 {
		return nil, errors.New("ACP agent command is empty")
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	adapter := &ACPAdapter{
		cfg: cfg, deviceID: opts.DeviceID, roots: append([]string(nil), opts.WorkspaceRoots...),
		logger: logger, notices: opts.Notices, now: now,
		initTO:             defaultDuration(opts.InitializeTimeout, acpDefaultInitializeTimeout),
		promptTO:           defaultDuration(opts.PromptTimeout, acpDefaultPromptTimeout),
		permTO:             defaultDuration(opts.PermissionTimeout, acpDefaultPermissionTimeout),
		retry:              defaultDuration(opts.RetryInterval, acpDefaultRetryInterval),
		closeTO:            defaultDuration(opts.CloseTimeout, acpCloseWait),
		onUpdated:          opts.OnSessionUpdated,
		canonicalSessionID: opts.CanonicalSessionID,
		sessions:           map[string]*acpSessionState{}, byWTP: map[string]*acpSessionState{},
		loading: map[string]*acpSessionState{}, activePrompts: map[string]*acpActivePrompt{},
		pendingPermissions: map[string]*acpPendingPermission{},
		metrics:            map[string]int64{}, promptResults: map[string]ACPRunResult{},
	}
	if adapter.deviceID == "" {
		adapter.deviceID = "acp-local"
	}
	return adapter, nil
}

func defaultDuration(value, fallback time.Duration) time.Duration {
	if value <= 0 {
		return fallback
	}
	return value
}

func (a *ACPAdapter) Entry() string { return a.cfg.Entry() }

func (a *ACPAdapter) Name() string { return a.cfg.Name }

func (a *ACPAdapter) Cwd() string {
	if strings.TrimSpace(a.cfg.Cwd) != "" {
		return a.cfg.Cwd
	}
	if len(a.roots) > 0 {
		return a.roots[0]
	}
	return ""
}

func (a *ACPAdapter) harnessID() string { return HarnessID(a.deviceID, "acp", a.cfg.Name) }

func (a *ACPAdapter) RootHint() string { return "acp:" + a.cfg.Name }

func (a *ACPAdapter) SessionByWTP(sessionID string) *ParsedSession {
	a.mu.Lock()
	defer a.mu.Unlock()
	if session := a.byWTP[sessionID]; session != nil {
		return session.snapshot()
	}
	return nil
}

func (a *ACPAdapter) hasActivePrompt(nativeSessionID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, active := a.activePrompts[nativeSessionID]
	return active
}

// approvalAvailable mirrors the descriptor capability gate: a started agent
// with a notice sink can surface permission requests unless it explicitly
// disables them.
func (a *ACPAdapter) approvalAvailable() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.started || a.startErr != nil || a.client == nil || a.notices == nil {
		return false
	}
	if a.caps.PermissionRequests != nil {
		return *a.caps.PermissionRequests
	}
	return true
}

func (a *ACPAdapter) IsLive(nativeSessionID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	session := a.sessions[nativeSessionID]
	return session != nil && session.live && a.started && a.client != nil
}

func (a *ACPAdapter) nowMS() int64 { return a.now().UTC().UnixMilli() }

func (a *ACPAdapter) ensureStarted(ctx context.Context) error {
	a.startMu.Lock()
	defer a.startMu.Unlock()

	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return errors.New("ACP adapter is closed")
	}
	if a.started && a.client != nil {
		client := a.client
		a.mu.Unlock()
		select {
		case <-client.Done():
			a.markClientGone(client)
		default:
			return nil
		}
		a.mu.Lock()
	}
	if a.started {
		a.started = false
		a.client = nil
	}
	if a.startErr != nil && a.retry > 0 && time.Since(a.lastStart) < a.retry {
		err := a.startErr
		a.mu.Unlock()
		return err
	}
	a.mu.Unlock()

	binary, err := exec.LookPath(a.cfg.Command[0])
	if err != nil {
		return a.recordStartError(fmt.Errorf("ACP agent binary is not available: %w", err))
	}
	command := append([]string{binary}, a.cfg.Command[1:]...)
	env := acpEnvironment(a.cfg.Env)
	client, err := startACPClient(acpClientOptions{
		Command: command, Dir: a.Cwd(), Env: env, Logger: a.logger,
		RequestHandler: a.handleAgentRequest, NotificationHandler: a.handleNotification,
		CloseTimeout: a.closeTO,
	})
	if err != nil {
		return a.recordStartError(err)
	}
	a.mu.Lock()
	a.client = client
	a.mu.Unlock()

	initCtx, cancel := context.WithTimeout(ctx, a.initTO)
	var result acpInitializeResult
	err = client.Call(initCtx, "initialize", map[string]any{
		"protocolVersion": acpProtocolVersion,
		"clientCapabilities": map[string]any{
			"fs":       map[string]bool{"readTextFile": false, "writeTextFile": false},
			"terminal": false,
		},
		"clientInfo": map[string]any{"name": "waystation-connector", "version": ConnectorVersion},
	}, &result)
	cancel()
	if err != nil {
		_ = client.Close()
		a.mu.Lock()
		if a.client == client {
			a.client = nil
			a.started = false
		}
		a.mu.Unlock()
		return a.recordStartError(fmt.Errorf("ACP initialize failed: %w", err))
	}
	if result.ProtocolVersion == nil || *result.ProtocolVersion != acpProtocolVersion {
		_ = client.Close()
		a.mu.Lock()
		if a.client == client {
			a.client = nil
			a.started = false
		}
		a.mu.Unlock()
		return a.recordStartError(fmt.Errorf("ACP protocol version mismatch: agent supports %s, connector requires %d",
			acpProtocolVersionString(result.ProtocolVersion), acpProtocolVersion))
	}

	a.mu.Lock()
	a.caps = result.AgentCapabilities
	a.info = result.AgentInfo
	a.started = true
	a.startErr = nil
	a.lastStart = a.now()
	for _, session := range a.sessions {
		session.live = false
	}
	a.mu.Unlock()
	go func() {
		<-client.Done()
		a.markClientGone(client)
	}()
	return nil
}

func acpProtocolVersionString(version *int) string {
	if version == nil {
		return "missing"
	}
	return fmt.Sprintf("%d", *version)
}

func (a *ACPAdapter) recordStartError(err error) error {
	a.mu.Lock()
	a.startErr = err
	a.lastStart = a.now()
	a.mu.Unlock()
	return err
}

func (a *ACPAdapter) markClientGone(client *acpClient) {
	a.mu.Lock()
	if a.client != client {
		a.mu.Unlock()
		return
	}
	a.client = nil
	a.started = false
	for _, session := range a.sessions {
		session.live = false
	}
	a.mu.Unlock()
	a.cancelAllPending("agent connection closed")
}

// Probe returns one descriptor for the configured agent. A failed handshake is
// represented honestly as enabled=true with no capabilities and version
// unknown; it never advertises create/send/approve based on configuration
// alone.
func (a *ACPAdapter) Probe(ctx context.Context) *HarnessDescriptor {
	startErr := a.ensureStarted(ctx)
	a.mu.Lock()
	started := a.started && a.startErr == nil && startErr == nil
	caps := a.caps
	info := a.info
	hasLocalCache := false
	for _, session := range a.sessions {
		if session.hasLocalCache {
			hasLocalCache = true
			break
		}
	}
	approve := started && a.notices != nil && caps.PermissionRequests != nil && *caps.PermissionRequests
	if started && a.notices != nil && caps.PermissionRequests == nil {
		approve = true
	}
	version := strings.TrimSpace(info.Version)
	if !started || version == "" {
		version = "unknown"
	}
	displayName := strings.TrimSpace(a.cfg.DisplayName)
	if displayName == "" {
		displayName = a.cfg.Name
	}
	descriptor := &HarnessDescriptor{
		HarnessId: a.harnessID(), Kind: "acp", Entry: a.Entry(), DisplayName: displayName, Version: version,
		Enabled: true, SyncPolicy: "on_open", RootHint: a.RootHint(), CatalogJson: "{}",
	}
	if started {
		descriptor.Capabilities = acpCapabilityList(caps, hasLocalCache, approve)
		descriptor.ConfigRevision = acpConfigRevision(a.cfg.Name, version, caps, approve, hasLocalCache)
	} else {
		descriptor.Capabilities = nil
		descriptor.ConfigRevision = acpConfigRevision(a.cfg.Name, "unavailable", caps, false, hasLocalCache)
	}
	a.mu.Unlock()
	return descriptor
}

func acpCapabilityList(caps acpAgentCapabilities, hasLocalCache, approve bool) []string {
	capabilities := []string{"discover"}
	if caps.LoadSession || hasLocalCache {
		capabilities = append(capabilities, "read")
	}
	capabilities = append(capabilities, "tail", "create", "send", "interrupt")
	if approve {
		capabilities = append(capabilities, "approve")
	}
	if caps.PromptCapabilities.Image {
		capabilities = append(capabilities, "attachments")
	}
	if caps.LoadSession || bool(caps.SessionCapabilities.Resume) {
		capabilities = append(capabilities, "resume")
	}
	return capabilities
}

func acpConfigRevision(name, version string, caps acpAgentCapabilities, approve, hasLocalCache bool) string {
	input := strings.Join([]string{
		name, version,
		fmt.Sprintf("load=%t", caps.LoadSession),
		fmt.Sprintf("list=%t", bool(caps.SessionCapabilities.List)),
		fmt.Sprintf("resume=%t", bool(caps.SessionCapabilities.Resume)),
		fmt.Sprintf("approve=%t", approve),
		fmt.Sprintf("image=%t", caps.PromptCapabilities.Image),
		fmt.Sprintf("cache=%t", hasLocalCache),
	}, "\x00")
	sum := sha256.Sum256([]byte(input))
	return "acp-" + sanitizeRevisionPart(name) + "-" + hex.EncodeToString(sum[:6])
}

func (a *ACPAdapter) CreateSession(ctx context.Context, cwd, title string) (*ParsedSession, error) {
	if err := a.ensureStarted(ctx); err != nil {
		return nil, a.agentError("agent_not_available", err)
	}
	cwd = strings.TrimSpace(cwd)
	if cwd == "" {
		cwd = a.Cwd()
	}
	if len(a.roots) > 0 {
		if err := validateWorkspacePathInRoots(a.roots, cwd); err != nil {
			return nil, &commandError{Code: "invalid_workspace", Err: err}
		}
	}
	var result struct {
		SessionID string `json:"sessionId"`
		Modes     *struct {
			CurrentModeID  string `json:"currentModeId"`
			AvailableModes []struct {
				ID string `json:"id"`
			} `json:"availableModes"`
		} `json:"modes"`
	}
	if err := a.call(ctx, "session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}}, &result); err != nil {
		return nil, a.agentError("agent_protocol_error", err)
	}
	nativeID := strings.TrimSpace(result.SessionID)
	if nativeID == "" {
		return nil, &commandError{Code: "agent_protocol_error", Err: errors.New("ACP session/new returned no sessionId")}
	}
	// An agent that advertises permission requests may still start new sessions
	// in an auto-approving mode. The Connector advertises "approve" and must be
	// able to surface those requests, so prefer the interactive default mode
	// when the agent offers it; failure keeps the agent's own default.
	if result.Modes != nil && result.Modes.CurrentModeID != "" && result.Modes.CurrentModeID != "default" {
		for _, mode := range result.Modes.AvailableModes {
			if mode.ID == "default" {
				var ignored struct{}
				if err := a.call(ctx, "session/set_mode", map[string]any{"sessionId": nativeID, "modeId": "default"}, &ignored); err != nil {
					a.logger.Warn("ACP session keeps its auto-approving mode; permission requests may not surface", "agent", a.cfg.Name, "error", err)
				} else {
					a.logger.Info("ACP session moved to the interactive permission mode", "agent", a.cfg.Name)
				}
				break
			}
		}
	}
	wtpID := SessionID(a.deviceID, a.harnessID(), nativeID)
	a.mu.Lock()
	state, exists := a.sessions[nativeID]
	if !exists {
		state = newACPSessionState(nativeID, wtpID, a.harnessID(), cwd, title, a.nowMS())
		a.sessions[nativeID] = state
		a.byWTP[wtpID] = state
	} else if strings.TrimSpace(title) != "" {
		state.title = cleanTitle(title)
	}
	state.cwd = cwd
	state.live = true
	state.hasLocalCache = true
	state.sourceState = "available"
	snapshot := state.snapshot()
	a.mu.Unlock()
	a.notifyUpdated(snapshot)
	return snapshot, nil
}

// Send sends a text-only ACP prompt. It is the unchanged baseline path; image
// attachments go through SendWithAttachments.
func (a *ACPAdapter) Send(ctx context.Context, nativeSessionID, text, clientMessageID string) (ACPRunResult, error) {
	return a.SendWithAttachments(ctx, nativeSessionID, text, clientMessageID, nil)
}

// EnsureImagePromptSupport checks the capability the ACP spec requires for
// image blocks in session/prompt. An agent that does not explicitly advertise
// promptCapabilities.image must not receive image content.
func (a *ACPAdapter) EnsureImagePromptSupport(ctx context.Context) error {
	if err := a.ensureStarted(ctx); err != nil {
		return a.agentError("agent_not_available", err)
	}
	a.mu.Lock()
	supported := a.caps.PromptCapabilities.Image
	a.mu.Unlock()
	if !supported {
		return &commandError{Code: "unsupported_capability", Err: errors.New("ACP agent does not advertise image prompt support")}
	}
	return nil
}

// SendWithAttachments sends one ACP prompt with optional image content blocks.
// Attachments are already materialized by the Runtime's attachmentMaterializer;
// the adapter only reads those private temporary files, base64-encodes their
// exact bytes via encoding/json, and never accepts a user-supplied path.
func (a *ACPAdapter) SendWithAttachments(ctx context.Context, nativeSessionID, text, clientMessageID string, attachments []materializedAttachment) (ACPRunResult, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return ACPRunResult{}, &commandError{Code: "invalid_payload", Err: errors.New("message text is empty")}
	}
	if err := validateACPMaterializedAttachments(attachments); err != nil {
		return ACPRunResult{}, err
	}
	if err := a.ensureStarted(ctx); err != nil {
		return ACPRunResult{}, a.agentError("agent_not_available", err)
	}
	a.mu.Lock()
	if cached, ok := a.promptResults[clientMessageID]; ok && clientMessageID != "" {
		a.mu.Unlock()
		return cached, nil
	}
	session := a.sessions[nativeSessionID]
	if session == nil {
		// A driver can receive a canonical session that was discovered from the
		// native file store before this ACP agent's session/list caught up.
		// Load/resume it on demand when the agent supports either capability.
		loadSupported := a.caps.LoadSession
		resumeSupported := bool(a.caps.SessionCapabilities.Resume)
		a.mu.Unlock()
		var loadErr error
		switch {
		case loadSupported:
			loadErr = a.LoadSession(ctx, nativeSessionID)
		case resumeSupported:
			loadErr = a.ResumeSession(ctx, nativeSessionID)
		default:
			return ACPRunResult{}, &commandError{Code: "session_not_found", Err: errors.New("ACP session not found")}
		}
		if loadErr != nil {
			return ACPRunResult{}, loadErr
		}
		a.mu.Lock()
		session = a.sessions[nativeSessionID]
		if session == nil {
			a.mu.Unlock()
			return ACPRunResult{}, &commandError{Code: "session_not_found", Err: errors.New("ACP session not found")}
		}
	}
	if _, busy := a.activePrompts[nativeSessionID]; busy {
		a.mu.Unlock()
		return ACPRunResult{}, &commandError{Code: "session_busy", Err: errors.New("an ACP prompt is already running for this session")}
	}
	live := session.live && a.client != nil && a.started
	caps := a.caps
	a.mu.Unlock()
	if len(attachments) > 0 && !caps.PromptCapabilities.Image {
		return ACPRunResult{}, &commandError{Code: "unsupported_capability", Err: errors.New("ACP agent does not advertise image prompt support")}
	}
	if !live {
		var err error
		switch {
		case caps.LoadSession:
			err = a.LoadSession(ctx, nativeSessionID)
		case bool(caps.SessionCapabilities.Resume):
			err = a.ResumeSession(ctx, nativeSessionID)
		default:
			return ACPRunResult{}, &commandError{Code: "session_not_live", Err: errors.New("ACP session is not live and the agent cannot load or resume it")}
		}
		if err != nil {
			return ACPRunResult{}, err
		}
	}

	blocks, err := acpPromptContentBlocks(text, attachments)
	if err != nil {
		return ACPRunResult{}, err
	}

	a.mu.Lock()
	session = a.sessions[nativeSessionID]
	if session == nil {
		a.mu.Unlock()
		return ACPRunResult{}, &commandError{Code: "session_not_found", Err: errors.New("ACP session not found")}
	}
	if _, busy := a.activePrompts[nativeSessionID]; busy {
		a.mu.Unlock()
		return ACPRunResult{}, &commandError{Code: "session_busy", Err: errors.New("an ACP prompt is already running for this session")}
	}
	userItemID := session.addOptimisticUser(text, attachments, a.nowMS())
	prompt := &acpActivePrompt{text: text, clientMessageID: clientMessageID, userItemID: userItemID}
	a.activePrompts[nativeSessionID] = prompt
	a.mu.Unlock()

	params := map[string]any{
		"sessionId": nativeSessionID,
		"prompt":    blocks,
	}
	if clientMessageID != "" {
		params["_meta"] = map[string]any{"waystation.clientMessageId": clientMessageID}
	}
	promptCtx := ctx
	var cancel context.CancelFunc
	timedOut := false
	if a.promptTO > 0 {
		promptCtx, cancel = context.WithTimeout(ctx, a.promptTO)
		defer cancel()
	}
	var result struct {
		StopReason string `json:"stopReason"`
	}
	err = a.call(promptCtx, "session/prompt", params, &result)
	if cancel != nil {
		cancel()
	}
	if err != nil && errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		timedOut = true
	}
	a.mu.Lock()
	userItemID = prompt.userItemID
	delete(a.activePrompts, nativeSessionID)
	a.mu.Unlock()
	a.expirePendingForSession(nativeSessionID)
	if err != nil {
		if timedOut {
			a.sendCancel(nativeSessionID)
			select {
			case <-time.After(acpCancelGrace):
			case <-ctx.Done():
			}
			return ACPRunResult{}, &commandError{Code: "agent_timeout", Err: errors.New("ACP prompt timed out; session/cancel was sent")}
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			a.sendCancel(nativeSessionID)
			return ACPRunResult{}, err
		}
		return ACPRunResult{}, a.agentError("agent_protocol_error", err)
	}
	stopReason := strings.TrimSpace(result.StopReason)
	switch stopReason {
	case "refusal":
		return ACPRunResult{}, &commandError{Code: "agent_refused", Err: errors.New("ACP agent refused the prompt")}
	case "":
		stopReason = "end_turn"
	}
	runResult := ACPRunResult{
		NativeSessionID: nativeSessionID, Status: "completed", StopReason: stopReason,
		UserMessageItemID: userItemID, Runtime: "acp",
	}
	if stopReason == "cancelled" {
		runResult.Status = "cancelled"
	}
	a.mu.Lock()
	if session = a.sessions[nativeSessionID]; session != nil {
		runResult.SessionID = session.sessionID
		runResult.LastMessage = acpLastAssistantText(session, userItemID)
	}
	if clientMessageID != "" && runResult.Status != "cancelled" {
		a.promptResults[clientMessageID] = runResult
	}
	a.mu.Unlock()
	return runResult, nil
}

// acpMaxPromptImageBytes bounds raw image bytes per prompt. ACP images travel
// as base64 inside one NDJSON frame; after the 4/3 expansion this leaves about
// 160 KiB of the adapter's 1 MiB frame for text, JSON and the RPC envelope.
const acpMaxPromptImageBytes = 640 << 10

type acpPromptTextBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type acpPromptImageBlock struct {
	Type     string `json:"type"`
	MIMEType string `json:"mimeType"`
	// Data is marshaled by encoding/json as standard base64, exactly matching
	// ACP ImageContent.data.
	Data []byte `json:"data"`
}

func validateACPAttachmentDescriptors(descriptors []attachmentDescriptor) error {
	if len(descriptors) > maxCommandAttachments {
		return attachmentCommandError("invalid_payload", "too many attachments")
	}
	total := int64(0)
	for _, descriptor := range descriptors {
		if !strings.HasPrefix(normalizeAttachmentMIME(descriptor.MIME), "image/") {
			return attachmentCommandError("asset_type_not_allowed", "ACP only accepts image attachments")
		}
		if descriptor.Size < 0 {
			return attachmentCommandError("invalid_payload", "attachment size is invalid")
		}
		total += descriptor.Size
		if total > acpMaxPromptImageBytes {
			return attachmentCommandError("asset_too_large", fmt.Sprintf("ACP image attachments exceed the %d byte prompt limit", acpMaxPromptImageBytes))
		}
	}
	return nil
}

func validateACPMaterializedAttachments(attachments []materializedAttachment) error {
	if len(attachments) > maxCommandAttachments {
		return attachmentCommandError("invalid_payload", "too many attachments")
	}
	total := int64(0)
	for _, attachment := range attachments {
		if !attachment.Image || !strings.HasPrefix(normalizeAttachmentMIME(attachment.Descriptor.MIME), "image/") {
			return attachmentCommandError("asset_type_not_allowed", "ACP only accepts image attachments")
		}
		if attachment.Descriptor.Size < 0 {
			return attachmentCommandError("invalid_payload", "attachment size is invalid")
		}
		total += attachment.Descriptor.Size
		if total > acpMaxPromptImageBytes {
			return attachmentCommandError("asset_too_large", fmt.Sprintf("ACP image attachments exceed the %d byte prompt limit", acpMaxPromptImageBytes))
		}
	}
	return nil
}

// acpPromptContentBlocks builds the exact ACP PromptRequest.prompt array:
// one text block followed by one image block per attachment. Image bytes are
// read only from the materializer's private files.
func acpPromptContentBlocks(text string, attachments []materializedAttachment) ([]any, error) {
	blocks := make([]any, 0, 1+len(attachments))
	blocks = append(blocks, acpPromptTextBlock{Type: "text", Text: text})
	total := int64(0)
	for _, attachment := range attachments {
		mediaType := normalizeAttachmentMIME(attachment.Descriptor.MIME)
		if !attachment.Image || !strings.HasPrefix(mediaType, "image/") {
			return nil, attachmentCommandError("asset_type_not_allowed", "ACP only accepts image attachments")
		}
		data, err := os.ReadFile(attachment.Path)
		if err != nil {
			return nil, attachmentCommandError("asset_download_failed", "could not read the materialized image attachment")
		}
		if int64(len(data)) != attachment.Descriptor.Size {
			return nil, attachmentCommandError("asset_size_mismatch", "materialized attachment size does not match the descriptor")
		}
		total += int64(len(data))
		if total > acpMaxPromptImageBytes {
			return nil, attachmentCommandError("asset_too_large", fmt.Sprintf("ACP image attachments exceed the %d byte prompt limit", acpMaxPromptImageBytes))
		}
		blocks = append(blocks, acpPromptImageBlock{Type: "image", MIMEType: mediaType, Data: data})
	}
	return blocks, nil
}

func acpLastAssistantText(session *acpSessionState, afterItemID string) string {
	found := afterItemID == ""
	last := ""
	for _, item := range session.items {
		if !found {
			if item.ItemID == afterItemID {
				found = true
			}
			continue
		}
		if item.Kind != "message" {
			continue
		}
		var payload struct {
			Role   string `json:"role"`
			Blocks []struct {
				Text string `json:"text"`
			} `json:"blocks"`
		}
		if json.Unmarshal(item.PayloadJSON, &payload) != nil || payload.Role != "assistant" {
			continue
		}
		var parts []string
		for _, block := range payload.Blocks {
			if block.Text != "" {
				parts = append(parts, block.Text)
			}
		}
		if text := strings.Join(parts, "\n\n"); text != "" {
			last = text
		}
	}
	return last
}

func (a *ACPAdapter) Cancel(ctx context.Context, nativeSessionID string) (string, error) {
	a.mu.Lock()
	_, active := a.activePrompts[nativeSessionID]
	a.mu.Unlock()
	if !active {
		return "already_stopped", nil
	}
	if err := a.sendCancel(nativeSessionID); err != nil {
		return "", a.agentError("agent_exited", err)
	}
	a.cancelPendingForSession(nativeSessionID, "turn cancelled")
	return "interrupted", nil
}

func (a *ACPAdapter) sendCancel(nativeSessionID string) error {
	a.mu.Lock()
	client := a.client
	a.mu.Unlock()
	if client == nil {
		return errors.New("ACP agent is not running")
	}
	return client.Notify("session/cancel", map[string]any{"sessionId": nativeSessionID})
}

func (a *ACPAdapter) ListSessions(ctx context.Context, cursor string) ([]*ParsedSession, string, error) {
	if err := a.ensureStarted(ctx); err != nil {
		return nil, "", a.agentError("agent_not_available", err)
	}
	a.mu.Lock()
	listSupported := bool(a.caps.SessionCapabilities.List)
	a.mu.Unlock()
	if !listSupported {
		return a.localSessions(), "", nil
	}
	params := map[string]any{}
	if strings.TrimSpace(cursor) != "" {
		params["cursor"] = cursor
	}
	var result struct {
		Sessions []struct {
			SessionID string          `json:"sessionId"`
			ID        string          `json:"id"`
			Cwd       string          `json:"cwd"`
			Title     string          `json:"title"`
			UpdatedAt json.RawMessage `json:"updatedAt"`
		} `json:"sessions"`
		NextCursor string `json:"nextCursor"`
	}
	if err := a.call(ctx, "session/list", params, &result); err != nil {
		a.metric("session/list_error")
		a.logger.Warn("ACP session/list failed; falling back to local registry", "agent", a.cfg.Name, "error", err)
		return a.localSessions(), "", nil
	}
	snapshots := make([]*ParsedSession, 0, len(result.Sessions)+len(a.sessions))
	listedIDs := make(map[string]struct{}, len(result.Sessions))
	a.mu.Lock()
	for _, listed := range result.Sessions {
		nativeID := strings.TrimSpace(listed.SessionID)
		if nativeID == "" {
			nativeID = strings.TrimSpace(listed.ID)
		}
		if nativeID == "" {
			continue
		}
		wtpID := SessionID(a.deviceID, a.harnessID(), nativeID)
		state, exists := a.sessions[nativeID]
		if !exists {
			state = newACPSessionState(nativeID, wtpID, a.harnessID(), listed.Cwd, listed.Title, a.nowMS())
			state.live = false
			state.sourceState = "available"
			a.sessions[nativeID] = state
			a.byWTP[wtpID] = state
		} else {
			if strings.TrimSpace(listed.Cwd) != "" {
				state.cwd = listed.Cwd
			}
			if strings.TrimSpace(listed.Title) != "" {
				state.title = cleanTitle(listed.Title)
			}
		}
		listedIDs[nativeID] = struct{}{}
		snapshots = append(snapshots, state.snapshot())
	}
	// session/list covers agent-side history. Sessions this process created may
	// not appear there yet (or ever), so merge the local registry without
	// duplicating a listed native id.
	if strings.TrimSpace(cursor) == "" {
		for nativeID, state := range a.sessions {
			if _, ok := listedIDs[nativeID]; ok {
				continue
			}
			snapshots = append(snapshots, state.snapshot())
		}
	}
	a.mu.Unlock()
	return snapshots, result.NextCursor, nil
}

func (a *ACPAdapter) localSessions() []*ParsedSession {
	a.mu.Lock()
	out := make([]*ParsedSession, 0, len(a.sessions))
	for _, session := range a.sessions {
		out = append(out, session.snapshot())
	}
	a.mu.Unlock()
	sort.SliceStable(out, func(i, j int) bool { return out[i].UpdatedAtMS > out[j].UpdatedAtMS })
	return out
}

func (a *ACPAdapter) LoadSession(ctx context.Context, nativeSessionID string) error {
	if err := a.ensureStarted(ctx); err != nil {
		return a.agentError("agent_not_available", err)
	}
	a.mu.Lock()
	if a.activePrompts[nativeSessionID] != nil {
		a.mu.Unlock()
		return &commandError{Code: "session_busy", Err: errors.New("cannot load an ACP session while a prompt is running")}
	}
	caps := a.caps
	existing := a.sessions[nativeSessionID]
	a.mu.Unlock()
	if !caps.LoadSession {
		return &commandError{Code: "unsupported_capability", Err: errors.New("ACP agent does not support session/load")}
	}
	if existing == nil {
		wtpID := SessionID(a.deviceID, a.harnessID(), nativeSessionID)
		existing = newACPSessionState(nativeSessionID, wtpID, a.harnessID(), a.Cwd(), "", a.nowMS())
		existing.live = false
	}
	rebuilt := newACPSessionState(nativeSessionID, existing.sessionID, existing.harnessID, existing.cwd, existing.title, a.nowMS())
	a.mu.Lock()
	a.loading[nativeSessionID] = rebuilt
	a.mu.Unlock()
	err := a.call(ctx, "session/load", map[string]any{
		"sessionId": nativeSessionID, "cwd": existing.cwd, "mcpServers": []any{},
	}, nil)
	a.mu.Lock()
	delete(a.loading, nativeSessionID)
	if err == nil {
		if current := a.sessions[nativeSessionID]; current != nil {
			current.mergeLoaded(rebuilt)
			existing = current
		} else {
			a.sessions[nativeSessionID] = rebuilt
			a.byWTP[rebuilt.sessionID] = rebuilt
			existing = rebuilt
		}
	}
	snapshot := existing.snapshot()
	a.mu.Unlock()
	if err != nil {
		a.metric("session/load_error")
		return a.agentError("agent_protocol_error", err)
	}
	a.notifyUpdated(snapshot)
	return nil
}

func (a *ACPAdapter) ResumeSession(ctx context.Context, nativeSessionID string) error {
	if err := a.ensureStarted(ctx); err != nil {
		return a.agentError("agent_not_available", err)
	}
	a.mu.Lock()
	if a.activePrompts[nativeSessionID] != nil {
		a.mu.Unlock()
		return &commandError{Code: "session_busy", Err: errors.New("cannot resume an ACP session while a prompt is running")}
	}
	caps := a.caps
	existing := a.sessions[nativeSessionID]
	a.mu.Unlock()
	if !bool(caps.SessionCapabilities.Resume) && !caps.LoadSession {
		return &commandError{Code: "unsupported_capability", Err: errors.New("ACP agent does not support session/resume")}
	}
	if !bool(caps.SessionCapabilities.Resume) {
		return a.LoadSession(ctx, nativeSessionID)
	}
	if existing == nil {
		wtpID := SessionID(a.deviceID, a.harnessID(), nativeSessionID)
		existing = newACPSessionState(nativeSessionID, wtpID, a.harnessID(), a.Cwd(), "", a.nowMS())
		existing.live = false
		a.mu.Lock()
		a.sessions[nativeSessionID] = existing
		a.byWTP[wtpID] = existing
		a.mu.Unlock()
	}
	if err := a.call(ctx, "session/resume", map[string]any{
		"sessionId": nativeSessionID, "cwd": existing.cwd, "mcpServers": []any{},
	}, nil); err != nil {
		a.metric("session/resume_error")
		return a.agentError("agent_protocol_error", err)
	}
	a.mu.Lock()
	if current := a.sessions[nativeSessionID]; current != nil {
		current.live = true
		current.sourceState = "available"
		existing = current
	}
	snapshot := existing.snapshot()
	a.mu.Unlock()
	a.notifyUpdated(snapshot)
	return nil
}

func (a *ACPAdapter) Session(nativeSessionID string) *ParsedSession {
	a.mu.Lock()
	defer a.mu.Unlock()
	if session := a.sessions[nativeSessionID]; session != nil {
		return session.snapshot()
	}
	return nil
}

func (a *ACPAdapter) Sessions() []*ParsedSession { return a.localSessions() }

func (a *ACPAdapter) call(ctx context.Context, method string, params any, result any) error {
	a.mu.Lock()
	client := a.client
	a.mu.Unlock()
	if client == nil {
		return errors.New("ACP agent is not running")
	}
	return client.Call(ctx, method, params, result)
}

func (a *ACPAdapter) agentError(code string, err error) error {
	var commandErr *commandError
	if errors.As(err, &commandErr) {
		return err
	}
	if code == "" {
		code = "acp_error"
	}
	return &commandError{Code: code, Err: err}
}

func (a *ACPAdapter) handleNotification(method string, params json.RawMessage) {
	switch method {
	case "session/update":
		var payload struct {
			SessionID string          `json:"sessionId"`
			Update    json.RawMessage `json:"update"`
		}
		if err := json.Unmarshal(params, &payload); err != nil {
			a.metric("notification_invalid")
			return
		}
		a.applySessionUpdate(payload.SessionID, payload.Update)
	default:
		var payload struct {
			SessionID string `json:"sessionId"`
		}
		if err := json.Unmarshal(params, &payload); err == nil && payload.SessionID != "" {
			a.applyRawNotification(payload.SessionID, method, params)
			return
		}
		a.metric("notification_unknown:" + method)
	}
}

func (a *ACPAdapter) applySessionUpdate(nativeSessionID string, raw json.RawMessage) {
	a.mu.Lock()
	state := a.loading[nativeSessionID]
	if state == nil {
		state = a.sessions[nativeSessionID]
	}
	if state == nil {
		a.metrics["update_unknown_session"]++
		a.mu.Unlock()
		return
	}
	if acpUpdateType(raw) == "user_message_chunk" && a.consumeUserEchoLocked(state, raw) {
		a.mu.Unlock()
		return
	}
	nativeType, items := state.applyUpdate(raw, a.nowMS())
	if acpMetadataUpdate(nativeType) {
		a.metrics["metadata:"+nativeType]++
	}
	snapshot := state.snapshot()
	a.mu.Unlock()
	if len(items) > 0 || nativeType == "plan" {
		a.notifyUpdated(snapshot)
	}
}

// consumeUserEchoLocked suppresses the native echo of the optimistic user
// message created by Send. It only suppresses chunks that continue the exact
// prompt prefix; a mismatching echo becomes a normal native user item.
func (a *ACPAdapter) consumeUserEchoLocked(state *acpSessionState, raw json.RawMessage) bool {
	prompt := a.activePrompts[state.nativeID]
	if prompt == nil || prompt.userItemID == "" || prompt.echoConsumed {
		return false
	}
	messageID := acpRawUpdateMessageID(raw)
	adopt := func() {
		if messageID == "" {
			return
		}
		if state.adoptNativeUserIdentity(prompt.userItemID, messageID) {
			prompt.userItemID = fmt.Sprintf("acp:%s:user:msg:%s", state.sessionID, messageID)
		}
	}
	text := acpUserChunkText(raw)
	if text == "" {
		adopt()
		return true
	}
	next := prompt.echoText + text
	if !strings.HasPrefix(prompt.text, next) {
		prompt.echoConsumed = true
		return false
	}
	prompt.echoText = next
	if next == prompt.text {
		prompt.echoConsumed = true
	}
	adopt()
	return true
}

func acpUpdateType(raw json.RawMessage) string {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return ""
	}
	return acpStringValue(fields["sessionUpdate"])
}

func acpUserChunkText(raw json.RawMessage) string {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return ""
	}
	var parts []string
	for _, block := range acpContentBlocks(fields["content"]) {
		if acpStringValue(block["type"]) == "text" {
			if text := acpStringValue(block["text"]); text != "" {
				parts = append(parts, text)
			}
		}
	}
	return strings.Join(parts, "")
}

func acpMetadataUpdate(nativeType string) bool {
	switch nativeType {
	case "available_commands_update", "current_mode_update", "session_info_update", "config_option_update":
		return true
	default:
		return false
	}
}

func (a *ACPAdapter) applyRawNotification(nativeSessionID, method string, params json.RawMessage) {
	a.mu.Lock()
	state := a.loading[nativeSessionID]
	if state == nil {
		state = a.sessions[nativeSessionID]
	}
	if state == nil {
		a.metrics["notification_unknown_session"]++
		a.mu.Unlock()
		return
	}
	item, changed := state.emitRaw("notification:"+method, redactACPRaw(params, 64<<10), a.nowMS())
	snapshot := state.snapshot()
	a.mu.Unlock()
	if changed {
		_ = item
		a.notifyUpdated(snapshot)
	}
}

func (a *ACPAdapter) notifyUpdated(session *ParsedSession) {
	if a.onUpdated != nil && session != nil {
		a.onUpdated(session)
	}
}

func (a *ACPAdapter) metric(name string) {
	a.mu.Lock()
	a.metrics[name]++
	a.mu.Unlock()
}

func (a *ACPAdapter) Metrics() map[string]int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make(map[string]int64, len(a.metrics))
	for key, value := range a.metrics {
		out[key] = value
	}
	return out
}

func (a *ACPAdapter) Close() error {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil
	}
	a.closed = true
	client := a.client
	a.client = nil
	a.started = false
	a.mu.Unlock()
	a.cancelAllPending("adapter closed")
	if client != nil {
		return client.Close()
	}
	return nil
}

func acpEnvironment(overrides map[string]string) []string {
	env := childProcessEnv()
	if len(overrides) == 0 {
		return env
	}
	keys := make([]string, 0, len(overrides))
	for key := range overrides {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(env)+len(keys))
	for _, item := range env {
		key := item
		if index := strings.IndexByte(item, '='); index >= 0 {
			key = item[:index]
		}
		if _, overridden := overrides[key]; overridden {
			continue
		}
		out = append(out, item)
	}
	for _, key := range keys {
		out = append(out, key+"="+overrides[key])
	}
	// ACP agent env config is operator input, but WAYSTATION_* variables are
	// the connector's own control plane (token/pair code/secrets) and must
	// never reach any child process, even through an explicit env override.
	return filterControlPlaneEnv(out)
}
