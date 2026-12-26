package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// harnessAdapter is the Connector's adapter SPI. A new harness registers one of
// these; runtime.go dispatches by Kind instead of switching on harness names.
// Hooks are optional: a discovery-only adapter needs Scan, a control adapter
// adds Send/Create/Interrupt, and an approval adapter declares it through its
// descriptor capabilities.
type harnessAdapter struct {
	Kind string
	// Probe powers `harness list` and `doctor`. Only CLI-backed harnesses set
	// it; ACP and the E1 mock are not probed as installed binaries.
	Probe func(context.Context, Config) harnessInfo
	// Scan discovers the harness descriptor and its sessions. An adapter that
	// is not configured returns an empty result, not an error.
	Scan func(context.Context, *Runtime) (ScanResult, error)
	// FailClosed makes a scan error count toward the "all harnesses failed"
	// decision. Optional adapters (ACP, mock) leave it false.
	FailClosed bool
	// DefaultCreate marks the harness older commands fall back to when they
	// omit harnessId.
	DefaultCreate bool
	Send          func(context.Context, *Runtime, *Command, *ParsedSession, sessionSendPayload, []attachmentDescriptor) (string, []byte, error)
	Create        func(context.Context, *Runtime, *Command, sessionCreatePayload, []attachmentDescriptor) (string, []byte, error)
	// Interrupt handles a harness-specific graceful stop. handled=false falls
	// back to canceling the active run.
	Interrupt func(context.Context, *Runtime, *Command, *ParsedSession) (handled bool, state string, result []byte, err error)
	// ProbeAccess optionally provides authoritative native activity and a
	// verified external owner. Local activeRun tracking applies to all adapters.
	ProbeAccess func(context.Context, *Runtime, *ParsedSession) (sessionAccessResult, externalSessionOwner)
	// PrepareSendAttachments runs before the generic attachment download so an
	// adapter can reject unsupported attachments with its own capability error.
	PrepareSendAttachments func(context.Context, *Runtime, *Command, *ParsedSession, sessionSendPayload) error
	// PrepareCreateAttachments is the create-path equivalent.
	PrepareCreateAttachments func(context.Context, *Runtime, sessionCreatePayload) error
	// Materialize projects a session timeline through an adapter-owned path
	// (ACP streams live items instead of only file-backed snapshots).
	Materialize func(context.Context, *Runtime, *wsPeer, string)
	// ApproveAvailable is the legacy fallback for sessions whose descriptor is
	// not in the scan yet (old single-Codex commands).
	ApproveAvailable func(*Runtime) bool
}

var (
	adapterMu             sync.RWMutex
	adapterByKind         = map[string]*harnessAdapter{}
	registeredAdapterList []*harnessAdapter
)

// registerHarnessAdapter is the single registration point. Registration is
// process-global and idempotent per kind (tests may register overrides).
func registerHarnessAdapter(adapter harnessAdapter) {
	if strings.TrimSpace(adapter.Kind) == "" {
		panic("harness adapter kind is required")
	}
	adapterMu.Lock()
	defer adapterMu.Unlock()
	if _, exists := adapterByKind[adapter.Kind]; exists {
		panic("duplicate harness adapter kind " + adapter.Kind)
	}
	copy := adapter
	adapterByKind[adapter.Kind] = &copy
	registeredAdapterList = append(registeredAdapterList, &copy)
}

// unregisterHarnessAdapter exists for tests that register a temporary
// adapter; production code never removes a built-in.
func unregisterHarnessAdapter(kind string) {
	adapterMu.Lock()
	defer adapterMu.Unlock()
	delete(adapterByKind, kind)
	for index, adapter := range registeredAdapterList {
		if adapter.Kind == kind {
			registeredAdapterList = append(registeredAdapterList[:index], registeredAdapterList[index+1:]...)
			break
		}
	}
}

func adapterForKind(kind string) *harnessAdapter {
	adapterMu.RLock()
	defer adapterMu.RUnlock()
	return adapterByKind[strings.TrimSpace(kind)]
}

func registeredAdapters() []*harnessAdapter {
	adapterMu.RLock()
	defer adapterMu.RUnlock()
	return append([]*harnessAdapter(nil), registeredAdapterList...)
}

// probeHarnessKinds is the CLI's canonical order: only adapters that expose a
// binary probe appear in `harness list`.
func probeHarnessKinds() []string {
	kinds := make([]string, 0, 4)
	for _, adapter := range registeredAdapters() {
		if adapter.Probe != nil {
			kinds = append(kinds, adapter.Kind)
		}
	}
	return kinds
}

// defaultCreateAdapter returns the adapter older harnessId-less commands use.
func defaultCreateAdapter() *harnessAdapter {
	for _, adapter := range registeredAdapters() {
		if adapter.DefaultCreate {
			return adapter
		}
	}
	return nil
}

// sessionSendPayload is the decoded session.send payload. It is shared by every
// adapter so the wire contract lives in one place.
type sessionSendPayload struct {
	Text          string                 `json:"text"`
	AttachmentIDs []string               `json:"attachmentIds"`
	Attachments   []attachmentDescriptor `json:"attachments"`
	// Mode is "queue" (default) or "steer".
	Mode string `json:"mode"`
}

// sessionCreatePayload is the decoded session.create payload.
type sessionCreatePayload struct {
	Cwd             string                 `json:"cwd"`
	InitialText     string                 `json:"initialText"`
	Model           string                 `json:"model"`
	ReasoningEffort string                 `json:"reasoningEffort"`
	PermissionMode  string                 `json:"permissionMode"`
	HarnessID       string                 `json:"harnessId"`
	AttachmentIDs   []string               `json:"attachmentIds"`
	Attachments     []attachmentDescriptor `json:"attachments"`
}

// scanHarnesses runs every registered adapter. Individual failures are
// isolated; only a total failure of fail-closed adapters aborts the scan.
func (r *Runtime) scanHarnesses(ctx context.Context) (ScanResult, error) {
	adapters := registeredAdapters()
	results := make([]ScanResult, 0, len(adapters))
	attempted := 0
	failures := 0
	var firstErr error
	for _, adapter := range adapters {
		if adapter.Scan == nil {
			continue
		}
		if adapter.FailClosed {
			attempted++
		}
		result, err := adapter.Scan(ctx, r)
		if err != nil {
			if ctx.Err() != nil {
				return ScanResult{}, ctx.Err()
			}
			if adapter.FailClosed {
				failures++
			}
			if firstErr == nil {
				firstErr = err
			}
			r.logger.Warn("harness scan failed; continuing with other harnesses", "kind", adapter.Kind, "error", err)
			continue
		}
		results = append(results, result)
	}
	if ctx.Err() != nil {
		return ScanResult{}, ctx.Err()
	}
	if attempted > 0 && failures == attempted {
		if firstErr == nil {
			firstErr = errors.New("all harness scans failed")
		}
		return ScanResult{}, firstErr
	}
	merged := mergeScanResults(results...)
	fileSessions := make(map[string]*ParsedSession)
	for _, session := range merged.Sessions {
		if session != nil && session.HarnessKind == "claude" && session.NativeSessionID != "" &&
			session.Path != "" && firstNonEmpty(session.EventDialect, session.HarnessKind) == "claude" {
			fileSessions[session.NativeSessionID] = session
		}
	}
	r.mu.Lock()
	r.claudeFileSessions = fileSessions
	r.mu.Unlock()
	resolveHarnessDrivers(&merged, r.state.DeviceID)
	r.applySelectionOverrides(&merged)
	return merged, nil
}

// adapterState returns a per-runtime state bag for an adapter. Adapters own the
// value's type; the Runtime only provides the lifetime.
func (r *Runtime) adapterState(key string, create func() any) any {
	if value, ok := r.adapterStates.Load(key); ok {
		return value
	}
	value, _ := r.adapterStates.LoadOrStore(key, create())
	return value
}

// harnessKindForCreate resolves the kind of a create command. An explicit
// harnessId wins; otherwise the registered default adapter is used when it is
// present, then a single available harness.
func (r *Runtime) harnessKindForCreate(harnessID string) (string, error) {
	harnessID = strings.TrimSpace(harnessID)
	r.mu.Lock()
	harnesses := append([]*HarnessDescriptor(nil), r.scan.Harnesses...)
	r.mu.Unlock()
	if harnessID != "" {
		for _, harness := range harnesses {
			if harness.GetHarnessId() == harnessID || harness.GetKind() == harnessID {
				return harness.GetKind(), nil
			}
		}
		// A stale client may still address the old ACP Claude Harness id that
		// was folded into the native Claude Harness. Route it to the canonical
		// family while the native store exists.
		if manager := r.activeACPManager(); manager != nil {
			for _, adapter := range manager.Adapters() {
				if adapter != nil && adapter.harnessID() == harnessID {
					if native := r.nativeHarnessForKind(acpFamilyKind(adapter.Name())); native != nil {
						return native.Kind, nil
					}
				}
			}
		}
		return "", &commandError{Code: "harness_not_found", Err: errors.New("harnessId does not belong to this connector")}
	}
	if adapter := defaultCreateAdapter(); adapter != nil && harnessByKind(ScanResult{Harnesses: harnesses}, adapter.Kind) != nil {
		return adapter.Kind, nil
	}
	if len(harnesses) == 1 {
		return harnesses[0].GetKind(), nil
	}
	return "", &commandError{Code: "harness_not_found", Err: errors.New("harnessId is required when multiple harnesses are available")}
}

// unsupportedHarnessError is the one error every missing adapter path returns.
func unsupportedHarnessError(kind string) error {
	return &commandError{Code: "unsupported_capability", Err: fmt.Errorf("unsupported harness kind %q", kind)}
}

// registerBuiltInAdapters is the process-wide adapter list. Adding an Agent is
// one adapter file plus one entry here; runtime.go has no per-harness branch.
func init() {
	registerBuiltInAdapters()
}

func registerBuiltInAdapters() {
	registerHarnessAdapter(harnessAdapter{
		Kind: "codex", FailClosed: true, DefaultCreate: true,
		ProbeAccess: func(_ context.Context, r *Runtime, session *ParsedSession) (sessionAccessResult, externalSessionOwner) {
			return r.probeCodexSessionAccess(session)
		},
		Probe: func(ctx context.Context, cfg Config) harnessInfo {
			return probeBinaryHarness(ctx, cfg, "codex", "codex", cfg.CodexHome, codexEnv(cfg.CodexHome))
		},
		Scan: func(ctx context.Context, r *Runtime) (ScanResult, error) { return r.scanCodexAdapter(ctx) },
		Send: func(ctx context.Context, r *Runtime, cmd *Command, session *ParsedSession, payload sessionSendPayload, attachments []attachmentDescriptor) (string, []byte, error) {
			acp := r.boundACPAdapterForSession("codex", session)
			if acp != nil && r.shouldUseACPDriverForSession(session, acp) {
				return r.runACPSendWithAdapter(ctx, cmd, acp, session, payload.Text, attachments)
			}
			result, err := r.runCodexResume(ctx, cmd.GetCommandId(), session, payload.Text, attachments)
			if shouldFallbackSendToACP(acp, err) {
				return r.runACPSendWithAdapter(ctx, cmd, acp, session, payload.Text, attachments)
			}
			return adapterRunResult(result, err)
		},
		Create: func(ctx context.Context, r *Runtime, cmd *Command, payload sessionCreatePayload, attachments []attachmentDescriptor) (string, []byte, error) {
			acp := r.boundACPAdapterForKind("codex")
			result, err := r.runCodexCreate(ctx, cmd.GetCommandId(), payload.Cwd, payload.InitialText, payload.Model, payload.ReasoningEffort, payload.PermissionMode, attachments)
			if shouldFallbackCreateToACP(r.nativeHarnessForKind("codex"), payload, err, acp) {
				return r.runACPCreateWithAdapter(ctx, cmd, acp, "codex", payload.Cwd, payload.InitialText, payload.Model, payload.ReasoningEffort, payload.PermissionMode, attachments)
			}
			return adapterRunResult(result, err)
		},
		Interrupt: func(ctx context.Context, r *Runtime, cmd *Command, session *ParsedSession) (bool, string, []byte, error) {
			return r.interruptBoundACPSession(ctx, cmd, session)
		},
		ApproveAvailable: func(r *Runtime) bool {
			return r.driverApprovalAvailable("codex", r.approvalsAvailable())
		},
	})
	registerHarnessAdapter(harnessAdapter{
		Kind: "claude", FailClosed: true,
		Probe: func(ctx context.Context, cfg Config) harnessInfo {
			return probeBinaryHarness(ctx, cfg, "claude", "claude", cfg.ClaudeHome, claudeEnv(cfg.ClaudeHome))
		},
		Scan: func(ctx context.Context, r *Runtime) (ScanResult, error) { return r.scanClaudeAdapter(ctx) },
		Send: func(ctx context.Context, r *Runtime, cmd *Command, session *ParsedSession, payload sessionSendPayload, attachments []attachmentDescriptor) (string, []byte, error) {
			acp := r.boundACPAdapterForSession("claude", session)
			if acp != nil && r.shouldUseACPDriverForSession(session, acp) {
				return r.runACPSendWithAdapter(ctx, cmd, acp, session, payload.Text, attachments)
			}
			result, err := r.runClaudeResume(ctx, cmd.GetCommandId(), session, payload.Text, attachments)
			if err != nil && acp != nil && isDriverFallbackError(err) {
				return r.runACPSendWithAdapter(ctx, cmd, acp, session, payload.Text, attachments)
			}
			return adapterRunResult(result, err)
		},
		Create: func(ctx context.Context, r *Runtime, cmd *Command, payload sessionCreatePayload, attachments []attachmentDescriptor) (string, []byte, error) {
			acp := r.boundACPAdapterForKind("claude")
			if acp != nil && !r.claudeControlAvailable() {
				return r.runACPCreateWithAdapter(ctx, cmd, acp, "claude", payload.Cwd, payload.InitialText, payload.Model, payload.ReasoningEffort, payload.PermissionMode, attachments)
			}
			result, err := r.runClaudeCreate(ctx, cmd.GetCommandId(), payload.Cwd, payload.InitialText, payload.Model, payload.ReasoningEffort, payload.PermissionMode, attachments)
			if err != nil && acp != nil && isDriverFallbackError(err) {
				if native := r.nativeHarnessForKind("claude"); native != nil && harnessHasCapability(native, "selection") &&
					(strings.TrimSpace(payload.Model) != "" || strings.TrimSpace(payload.ReasoningEffort) != "" || strings.TrimSpace(payload.PermissionMode) != "") {
					// ACP has no model/effort/permission selection channel. Do
					// not silently drop a selection the native Harness advertised
					// and the caller requested.
					return adapterRunResult(result, err)
				}
				return r.runACPCreateWithAdapter(ctx, cmd, acp, "claude", payload.Cwd, payload.InitialText, payload.Model, payload.ReasoningEffort, payload.PermissionMode, attachments)
			}
			return adapterRunResult(result, err)
		},
		Interrupt: func(ctx context.Context, r *Runtime, cmd *Command, session *ParsedSession) (bool, string, []byte, error) {
			return r.interruptBoundACPSession(ctx, cmd, session)
		},
		ApproveAvailable: func(r *Runtime) bool {
			return r.driverApprovalAvailable("claude", r.claudeApprovalAvailable())
		},
	})
	registerHarnessAdapter(harnessAdapter{
		Kind: "dsh", FailClosed: true,
		Probe: func(ctx context.Context, cfg Config) harnessInfo {
			return probeBinaryHarness(ctx, cfg, "dsh", "dsh", cfg.DSHHome, dshEnv(cfg.DSHHome))
		},
		Scan: func(ctx context.Context, r *Runtime) (ScanResult, error) { return r.scanDSHAdapter(ctx) },
		Send: func(ctx context.Context, r *Runtime, cmd *Command, session *ParsedSession, payload sessionSendPayload, attachments []attachmentDescriptor) (string, []byte, error) {
			acp := r.boundACPAdapterForSession("dsh", session)
			if acp != nil && r.shouldUseACPDriverForSession(session, acp) {
				return r.runACPSendWithAdapter(ctx, cmd, acp, session, payload.Text, attachments)
			}
			// Queue retries use a fresh command id for the same client message;
			// the client message id is the stable DSH prompt requestId so a
			// redelivered prompt is deduplicated instead of queued twice.
			requestID := strings.TrimSpace(cmd.GetClientMessageId())
			if requestID == "" {
				requestID = cmd.GetCommandId()
			}
			result, err := r.runDSHResume(ctx, cmd.GetCommandId(), requestID, session, payload.Text, attachments)
			if shouldFallbackSendToACP(acp, err) {
				return r.runACPSendWithAdapter(ctx, cmd, acp, session, payload.Text, attachments)
			}
			return adapterRunResult(result, err)
		},
		Create: func(ctx context.Context, r *Runtime, cmd *Command, payload sessionCreatePayload, attachments []attachmentDescriptor) (string, []byte, error) {
			acp := r.boundACPAdapterForKind("dsh")
			requestID := strings.TrimSpace(cmd.GetClientMessageId())
			if requestID == "" {
				requestID = cmd.GetCommandId()
			}
			result, err := r.runDSHCreate(ctx, cmd.GetCommandId(), requestID, payload.Cwd, payload.InitialText, payload.Model, payload.ReasoningEffort, payload.PermissionMode, attachments)
			if shouldFallbackCreateToACP(r.nativeHarnessForKind("dsh"), payload, err, acp) {
				return r.runACPCreateWithAdapter(ctx, cmd, acp, "dsh", payload.Cwd, payload.InitialText, payload.Model, payload.ReasoningEffort, payload.PermissionMode, attachments)
			}
			return adapterRunResult(result, err)
		},
		// DSH question/approval notices are answered through the gateway
		// remote-event bridge rather than a CLI approval channel, so the
		// descriptor capabilities stay unchanged while the bridge can answer.
		Interrupt: func(ctx context.Context, r *Runtime, cmd *Command, session *ParsedSession) (bool, string, []byte, error) {
			return r.interruptBoundACPSession(ctx, cmd, session)
		},
		ProbeAccess: func(ctx context.Context, r *Runtime, session *ParsedSession) (sessionAccessResult, externalSessionOwner) {
			return r.probeDSHWebSessionAccess(ctx, session), nil
		},
		ApproveAvailable: func(r *Runtime) bool {
			return r.driverApprovalAvailable("dsh", r.dshEventApprovalsAvailable())
		},
	})
	registerHarnessAdapter(harnessAdapter{
		Kind: "mock",
		Scan: func(ctx context.Context, r *Runtime) (ScanResult, error) { return r.scanMockAdapter(ctx) },
		Send: func(ctx context.Context, r *Runtime, cmd *Command, session *ParsedSession, payload sessionSendPayload, attachments []attachmentDescriptor) (string, []byte, error) {
			result, err := r.runMockSend(ctx, cmd, session, payload, attachments)
			return adapterRunResult(result, err)
		},
		Create: func(ctx context.Context, r *Runtime, cmd *Command, payload sessionCreatePayload, attachments []attachmentDescriptor) (string, []byte, error) {
			result, err := r.runMockCreate(ctx, cmd, payload, attachments)
			return adapterRunResult(result, err)
		},
	})
	registerHarnessAdapter(harnessAdapter{
		Kind: "acp",
		Scan: func(ctx context.Context, r *Runtime) (ScanResult, error) { return r.scanACP(ctx), nil },
		Send: func(ctx context.Context, r *Runtime, cmd *Command, session *ParsedSession, payload sessionSendPayload, attachments []attachmentDescriptor) (string, []byte, error) {
			return r.runACPSendWithPreflight(ctx, cmd, session, payload.Text, attachments)
		},
		Create: func(ctx context.Context, r *Runtime, cmd *Command, payload sessionCreatePayload, attachments []attachmentDescriptor) (string, []byte, error) {
			return r.runACPCreateWithPreflight(ctx, cmd, payload, attachments)
		},
		Interrupt: func(ctx context.Context, r *Runtime, cmd *Command, session *ParsedSession) (bool, string, []byte, error) {
			return r.interruptACPSession(ctx, cmd, session)
		},
		PrepareSendAttachments: func(ctx context.Context, r *Runtime, cmd *Command, session *ParsedSession, payload sessionSendPayload) error {
			if len(payload.AttachmentIDs) == 0 && len(payload.Attachments) == 0 {
				return nil
			}
			adapter := r.acpAdapterForSession(session)
			if adapter == nil {
				return &commandError{Code: "harness_not_found", Err: errors.New("ACP adapter is not available")}
			}
			return adapter.EnsureImagePromptSupport(ctx)
		},
		PrepareCreateAttachments: func(ctx context.Context, r *Runtime, payload sessionCreatePayload) error {
			if len(payload.AttachmentIDs) == 0 && len(payload.Attachments) == 0 {
				return nil
			}
			adapter, err := r.acpAdapterForCreate(payload.HarnessID)
			if err != nil {
				return err
			}
			return adapter.EnsureImagePromptSupport(ctx)
		},
		Materialize: func(ctx context.Context, r *Runtime, peer *wsPeer, sessionID string) {
			r.materializeACPSession(ctx, peer, sessionID)
		},
	})

}

func (r *Runtime) runACPSendWithPreflight(ctx context.Context, cmd *Command, session *ParsedSession, text string, attachments []attachmentDescriptor) (string, []byte, error) {
	return r.runACPSend(ctx, cmd, session, text, attachments)
}

func (r *Runtime) runACPCreateWithPreflight(ctx context.Context, cmd *Command, payload sessionCreatePayload, attachments []attachmentDescriptor) (string, []byte, error) {
	return r.runACPCreate(ctx, cmd, payload.HarnessID, payload.Cwd, payload.InitialText, payload.Model, payload.ReasoningEffort, payload.PermissionMode, attachments)
}

func (r *Runtime) interruptACPSession(ctx context.Context, cmd *Command, session *ParsedSession) (bool, string, []byte, error) {
	adapter := r.acpAdapterForSession(session)
	if adapter == nil {
		return true, "failed", nil, &commandError{Code: "harness_not_found", Err: errors.New("ACP adapter is not available")}
	}
	return r.interruptACPSessionOnAdapter(ctx, cmd, adapter, session)
}

// interruptBoundACPSession lets a native Harness interrupt an ACP driver turn
// folded into that family. Returning handled=false lets the Runtime use the
// native cancel path instead.
func (r *Runtime) interruptBoundACPSession(ctx context.Context, cmd *Command, session *ParsedSession) (bool, string, []byte, error) {
	if session == nil {
		return false, "", nil, nil
	}
	adapter := r.boundACPAdapterForSession(session.HarnessKind, session)
	if adapter == nil || !adapter.hasActivePrompt(session.NativeSessionID) {
		return false, "", nil, nil
	}
	return r.interruptACPSessionOnAdapter(ctx, cmd, adapter, session)
}

func (r *Runtime) interruptACPSessionOnAdapter(ctx context.Context, cmd *Command, adapter *ACPAdapter, session *ParsedSession) (bool, string, []byte, error) {
	status, err := adapter.Cancel(ctx, session.NativeSessionID)
	if err != nil {
		return true, "failed", nil, err
	}
	// The cancel closes the trailing turn; mark it aborted so the next publish
	// renders Stopped instead of a completed answer.
	r.mu.Lock()
	r.interrupted[session.SessionID] = true
	r.mu.Unlock()
	result, _ := json.Marshal(map[string]string{"status": status})
	return true, "succeeded", result, nil
}

// adapterRunResult adapts a typed adapter result to the command executor's
// (state, resultJSON, error) contract.
func adapterRunResult(result codexRunResult, err error) (string, []byte, error) {
	if err != nil {
		return "failed", nil, err
	}
	data, marshalErr := json.Marshal(result)
	if marshalErr != nil {
		return "failed", nil, marshalErr
	}
	return "succeeded", data, nil
}
