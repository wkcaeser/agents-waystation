package internal

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	meshcall "github.com/t4wefan/meshcall/meshcall-go"
)

type fakeBridgeRequest struct {
	ProtocolVersion   string                `json:"protocolVersion,omitempty"`
	Runtime           string                `json:"runtime,omitempty"`
	ClientInfo        map[string]string     `json:"clientInfo,omitempty"`
	SessionID         string                `json:"sessionId,omitempty"`
	ExternalSessionID string                `json:"externalSessionId,omitempty"`
	Content           string                `json:"content,omitempty"`
	ClientMessageID   string                `json:"clientMessageId,omitempty"`
	Cwd               string                `json:"cwd,omitempty"`
	Selections        map[string]string     `json:"selections,omitempty"`
	Attachments       []dshBridgeAttachment `json:"attachments,omitempty"`
	PlanningIntent    bool                  `json:"planningIntent,omitempty"`
	AgentPreset       string                `json:"agentPreset,omitempty"`
}

type fakeBridgeCapability struct {
	CapabilityID string `json:"capabilityId"`
	Supported    bool   `json:"supported"`
	Available    bool   `json:"available"`
	Allowed      bool   `json:"allowed"`
	Metadata     struct {
		AllowedMimeTypes []string `json:"allowedMimeTypes,omitempty"`
	} `json:"metadata,omitempty"`
}

type fakeBridgeResponse struct {
	Identity struct {
		Runtime         string `json:"runtime,omitempty"`
		ProtocolVersion string `json:"protocolVersion,omitempty"`
		BridgeVersion   string `json:"bridgeVersion,omitempty"`
	} `json:"identity,omitempty"`
	Features struct {
		Attachments bool `json:"attachments"`
		ReadOnly    bool `json:"readOnly"`
	} `json:"features,omitempty"`
	Runtime      string                 `json:"runtime,omitempty"`
	Revision     int                    `json:"revision,omitempty"`
	Capabilities []fakeBridgeCapability `json:"capabilities,omitempty"`
	ConfigField  struct {
		Default string `json:"default,omitempty"`
	} `json:"configField,omitempty"`
	Accepted          bool   `json:"accepted,omitempty"`
	OK                *bool  `json:"ok,omitempty"`
	Code              string `json:"code,omitempty"`
	Message           string `json:"message,omitempty"`
	SessionID         string `json:"sessionId,omitempty"`
	ExternalSessionID string `json:"externalSessionId,omitempty"`
}

type fakeDSHBridge struct {
	mu                sync.Mutex
	methods           []string
	requests          map[string]fakeBridgeRequest
	attachments       bool
	reject            string
	interruptDisabled bool
	interruptResponse *fakeBridgeResponse
}

func (f *fakeDSHBridge) service() *meshcall.Service {
	svc := meshcall.NewService(dshBridgeService)
	meshcall.HandleUnary(svc, "initialize", func(ctx *meshcall.Context, request fakeBridgeRequest) (fakeBridgeResponse, error) {
		if ctx.Metadata["aa-session-namespace"] != "waystation:test" {
			return fakeBridgeResponse{}, &meshcall.Error{Code: "invalid_argument", Message: "missing namespace metadata"}
		}
		f.record("initialize", request)
		var response fakeBridgeResponse
		response.Identity.Runtime = "dsh"
		response.Identity.ProtocolVersion = "2.0"
		response.Identity.BridgeVersion = "fake"
		response.Features.Attachments = f.attachments
		return response, nil
	}, meshcall.ReadOnly())
	meshcall.HandleUnary(svc, "getRuntimeCapabilities", func(_ *meshcall.Context, request fakeBridgeRequest) (fakeBridgeResponse, error) {
		f.record("getRuntimeCapabilities", request)
		enabled := f.attachments
		var attachment fakeBridgeCapability
		attachment.CapabilityID = "runtime.attachment"
		attachment.Supported, attachment.Available, attachment.Allowed = enabled, enabled, enabled
		attachment.Metadata.AllowedMimeTypes = []string{"image/png", "image/jpeg", "image/gif", "image/webp"}
		return fakeBridgeResponse{
			Runtime: "dsh", Revision: 1,
			Capabilities: []fakeBridgeCapability{
				{CapabilityID: "session.send_message", Supported: true, Available: true, Allowed: true},
				attachment,
			},
		}, nil
	}, meshcall.ReadOnly())
	meshcall.HandleUnary(svc, "listAgentPresets", func(_ *meshcall.Context, request fakeBridgeRequest) (fakeBridgeResponse, error) {
		f.record("listAgentPresets", request)
		return fakeBridgeResponse{Runtime: "dsh", ConfigField: struct {
			Default string `json:"default,omitempty"`
		}{Default: "default"}}, nil
	}, meshcall.ReadOnly())
	meshcall.HandleUnary(svc, "startTurn", func(_ *meshcall.Context, request fakeBridgeRequest) (fakeBridgeResponse, error) {
		f.record("startTurn", request)
		if f.reject != "" {
			return fakeBridgeResponse{}, &meshcall.Error{Code: f.reject, Message: "fake rejection"}
		}
		return fakeBridgeResponse{Accepted: true, SessionID: request.SessionID, ExternalSessionID: request.ExternalSessionID}, nil
	}, meshcall.Doc("Start one fake turn."))
	meshcall.HandleUnary(svc, "createAndStartSession", func(_ *meshcall.Context, request fakeBridgeRequest) (fakeBridgeResponse, error) {
		f.record("createAndStartSession", request)
		if f.reject != "" {
			return fakeBridgeResponse{}, &meshcall.Error{Code: f.reject, Message: "fake rejection"}
		}
		native := dshBridgeNativeSessionID("waystation:test", request.SessionID)
		return fakeBridgeResponse{Accepted: true, SessionID: request.SessionID, ExternalSessionID: native}, nil
	}, meshcall.Doc("Create one fake session."))
	if !f.interruptDisabled {
		meshcall.HandleUnary(svc, "interruptSession", func(_ *meshcall.Context, request fakeBridgeRequest) (fakeBridgeResponse, error) {
			f.record("interruptSession", request)
			f.mu.Lock()
			response := f.interruptResponse
			reject := f.reject
			f.mu.Unlock()
			if response != nil {
				return *response, nil
			}
			if reject != "" {
				return fakeBridgeResponse{}, &meshcall.Error{Code: reject, Message: "fake rejection"}
			}
			return fakeBridgeResponse{Accepted: true, SessionID: request.SessionID, ExternalSessionID: request.ExternalSessionID}, nil
		}, meshcall.Doc("Interrupt one fake turn."))
	}
	return svc
}

func (f *fakeDSHBridge) record(method string, request fakeBridgeRequest) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.methods = append(f.methods, method)
	f.requests[method] = request
}

func (f *fakeDSHBridge) request(method string) fakeBridgeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[method]
}

func startFakeDSHBridge(t *testing.T) (*fakeDSHBridge, string) {
	t.Helper()
	fake := &fakeDSHBridge{requests: map[string]fakeBridgeRequest{}, attachments: true}
	return fake, serveFakeDSHBridge(t, fake)
}

func serveFakeDSHBridge(t *testing.T, fake *fakeDSHBridge) string {
	t.Helper()
	server, err := meshcall.NewServer(meshcall.ServerOptions{Services: []*meshcall.Service{fake.service()}})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Listen("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	return "ws://" + server.Addr().String()
}

func newBridgeIntegrationTransport(t *testing.T, endpoint, staging string) dshBridge {
	t.Helper()
	transport, err := newDSHBridgeTransport(Config{
		DSHBridgeURL: endpoint, DSHBridgeStagingDir: staging,
		DSHBridgeRequestTimeout: 5 * time.Second,
	}, "waystation:test", newBridgeTestMaterializer(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	if transport == nil {
		t.Fatal("bridge transport was not created")
	}
	return transport
}

func TestDSHBridgeFakeServerProbeAndStartTurn(t *testing.T) {
	fake, endpoint := startFakeDSHBridge(t)
	transport := newBridgeIntegrationTransport(t, endpoint, t.TempDir())

	capabilities := transport.Probe(t.Context(), true)
	if !capabilities.Available || !capabilities.Send || !capabilities.Interrupt || !capabilities.Attachments {
		t.Fatalf("capabilities = %+v", capabilities)
	}
	if len(capabilities.AllowedMIMEs) != 4 {
		t.Fatalf("allowed MIME types = %v", capabilities.AllowedMIMEs)
	}
	turn, err := transport.StartTurn(t.Context(), dshBridgeTurnRequest{
		PlatformSessionID: "sess_dsh_test", NativeSessionID: "native-1",
		Content: "hello", ClientMessageID: "cmd-1", Cwd: "/tmp/project",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !turn.Accepted || turn.NativeSessionID != "native-1" {
		t.Fatalf("turn = %+v", turn)
	}
	request := fake.request("startTurn")
	if request.ClientMessageID != "cmd-1" || request.ExternalSessionID != "native-1" || request.Content != "hello" {
		t.Fatalf("startTurn params = %+v", request)
	}
	if len(request.Attachments) != 0 {
		t.Fatal("text-only turn unexpectedly carried attachments")
	}
	// The transport must never open the event sync stream or ask for history.
	fake.mu.Lock()
	defer fake.mu.Unlock()
	for _, method := range fake.methods {
		if method == "sync" || method == "getSessionSnapshot" || method == "listSessions" {
			t.Fatalf("bridge transport called a read/sync method: %v", fake.methods)
		}
	}
}

func TestDSHBridgeFakeServerStagesAndSendsAttachmentMetadataOnly(t *testing.T) {
	fake, endpoint := startFakeDSHBridge(t)
	content := append([]byte{}, pngHeader...)
	content = append(content, []byte("fake-png-body")...)
	imageServer := bridgeImageServer(t, content, nil)
	descriptor := bridgeImageDescriptor(imageServer, content, "image/png")
	staging := filepath.Join(t.TempDir(), "attachments", "staging")
	transport := newBridgeIntegrationTransport(t, endpoint, staging)

	staged, cleanup, err := transport.StageAttachments(t.Context(), "cmd-image", []attachmentDescriptor{descriptor})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if len(staged) != 1 {
		t.Fatalf("staged = %+v", staged)
	}
	_, err = transport.StartTurn(t.Context(), dshBridgeTurnRequest{
		PlatformSessionID: "sess_dsh_test", NativeSessionID: "native-1",
		Content: "see image", ClientMessageID: "cmd-image", Cwd: "/tmp/project", Attachments: staged,
	})
	if err != nil {
		t.Fatal(err)
	}
	request := fake.request("startTurn")
	raw, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), staging) || strings.Contains(string(raw), filepath.Dir(staging)) || strings.Contains(string(raw), imageServer.URL) {
		t.Fatalf("bridge payload leaked a local path or signed URL: %s", raw)
	}
	if len(request.Attachments) != 1 {
		t.Fatalf("attachments = %#v", request.Attachments)
	}
	attachment := request.Attachments[0]
	if attachment.UploadID == "" || attachment.FileID == "" || attachment.SHA256 == "" {
		t.Fatalf("attachment metadata = %#v", attachment)
	}
	if attachment.MediaType != "image/png" || attachment.Name != "photo.png" {
		t.Fatalf("attachment metadata = %#v", attachment)
	}
	if _, err := os.Stat(filepath.Join(staging, staged[0].UploadID)); err != nil {
		t.Fatalf("staged file missing during the turn: %v", err)
	}
	cleanup()
	if _, err := os.Stat(filepath.Join(staging, staged[0].UploadID)); !os.IsNotExist(err) {
		t.Fatalf("staged file not cleaned after the turn: %v", err)
	}
}

func TestDSHBridgeFakeServerCreateAndCapabilityGating(t *testing.T) {
	fake, endpoint := startFakeDSHBridge(t)
	transport := newBridgeIntegrationTransport(t, endpoint, t.TempDir())
	created, err := transport.CreateAndStart(t.Context(), dshBridgeCreateRequest{
		PlatformSessionID: "11111111-1111-4111-8111-111111111111",
		Content:           "new session", ClientMessageID: "cmd-create", Cwd: "/tmp/project",
	})
	if err != nil {
		t.Fatal(err)
	}
	wantNative := dshBridgeNativeSessionID("waystation:test", "11111111-1111-4111-8111-111111111111")
	if created.NativeSessionID != wantNative {
		t.Fatalf("native = %q, want %q", created.NativeSessionID, wantNative)
	}
	createRequest := fake.request("createAndStartSession")
	if createRequest.PlanningIntent {
		t.Fatal("create sent planningIntent=true")
	}
	if createRequest.AgentPreset != "default" {
		t.Fatalf("create agentPreset = %q, want default", createRequest.AgentPreset)
	}

	fake.mu.Lock()
	fake.attachments = false
	fake.mu.Unlock()
	if capabilities := transport.Probe(t.Context(), true); capabilities.Attachments {
		t.Fatal("transport advertised attachments after the plugin disabled them")
	}
	if _, cleanup, err := transport.StageAttachments(t.Context(), "cmd-gated", []attachmentDescriptor{{ID: "id"}}); err == nil {
		cleanup()
		t.Fatal("transport staged attachments after the plugin disabled them")
	}
	fake.reject = "SESSION_NOT_FOUND"
	if _, err := transport.StartTurn(t.Context(), dshBridgeTurnRequest{
		PlatformSessionID: "sess", NativeSessionID: "native", Content: "x", ClientMessageID: "cmd-2",
	}); err == nil || dshBridgeCommandError(err).(*commandError).Code != "session_not_found" {
		t.Fatalf("rejected turn error = %v", err)
	}
}

func TestDSHBridgeFakeServerInterruptSession(t *testing.T) {
	fake, endpoint := startFakeDSHBridge(t)
	transport := newBridgeIntegrationTransport(t, endpoint, t.TempDir())
	commandCode := func(err error) string {
		if err == nil {
			return ""
		}
		var commandErr *commandError
		if errors.As(dshBridgeCommandError(err), &commandErr) {
			return commandErr.Code
		}
		return ""
	}
	request := dshBridgeInterruptRequest{PlatformSessionID: "sess_1", NativeSessionID: "native-1"}
	if err := transport.Interrupt(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	sent := fake.request("interruptSession")
	if sent.SessionID != "sess_1" || sent.ExternalSessionID != "native-1" {
		t.Fatalf("interruptSession params = %+v", sent)
	}
	// Both identities are required; a malformed request never reaches the RPC.
	if got := commandCode(transport.Interrupt(t.Context(), dshBridgeInterruptRequest{})); got != "invalid_payload" {
		t.Fatalf("empty interrupt identity code = %q, want invalid_payload", got)
	}
	if got := commandCode(transport.Interrupt(t.Context(), dshBridgeInterruptRequest{PlatformSessionID: "sess_1"})); got != "invalid_payload" {
		t.Fatalf("missing native interrupt identity code = %q, want invalid_payload", got)
	}
	// Omitting returned identities is allowed; a matching pair succeeds too.
	falseValue := false
	for _, tc := range []struct {
		name     string
		response *fakeBridgeResponse
		wantCode string
	}{
		{name: "accepted without identities", response: &fakeBridgeResponse{Accepted: true}},
		{name: "accepted false", response: &fakeBridgeResponse{Accepted: false}, wantCode: "dsh_bridge_rejected"},
		{
			name:     "application session not found",
			response: &fakeBridgeResponse{OK: &falseValue, Code: "SESSION_NOT_FOUND", Message: "gone"},
			wantCode: "session_not_found",
		},
		{
			name:     "application unsupported operation",
			response: &fakeBridgeResponse{OK: &falseValue, Code: "UNSUPPORTED_OPERATION", Message: "not supported"},
			wantCode: "unsupported_capability",
		},
		{
			name:     "application lowercase method not found",
			response: &fakeBridgeResponse{OK: &falseValue, Code: "method_not_found", Message: "missing"},
			wantCode: "unsupported_capability",
		},
		{
			name:     "returned platform identity mismatch",
			response: &fakeBridgeResponse{Accepted: true, SessionID: "other", ExternalSessionID: "native-1"},
			wantCode: "dsh_bridge_protocol_error",
		},
		{
			name:     "returned native identity mismatch",
			response: &fakeBridgeResponse{Accepted: true, SessionID: "sess_1", ExternalSessionID: "other"},
			wantCode: "dsh_bridge_protocol_error",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake.mu.Lock()
			fake.interruptResponse = tc.response
			fake.mu.Unlock()
			defer func() {
				fake.mu.Lock()
				fake.interruptResponse = nil
				fake.mu.Unlock()
			}()
			err := transport.Interrupt(t.Context(), request)
			if got := commandCode(err); got != tc.wantCode {
				t.Fatalf("Interrupt error = %v (code %q), want %q", err, got, tc.wantCode)
			}
		})
	}
}

func TestDSHBridgeFakeServerMissingInterruptMapsUnsupported(t *testing.T) {
	fake := &fakeDSHBridge{requests: map[string]fakeBridgeRequest{}, attachments: true, interruptDisabled: true}
	endpoint := serveFakeDSHBridge(t, fake)
	transport := newBridgeIntegrationTransport(t, endpoint, t.TempDir())
	err := transport.Interrupt(t.Context(), dshBridgeInterruptRequest{PlatformSessionID: "sess_1", NativeSessionID: "native-1"})
	if err == nil {
		t.Fatal("transport without interruptSession accepted an interrupt")
	}
	var commandErr *commandError
	if !errors.As(dshBridgeCommandError(err), &commandErr) || commandErr.Code != "unsupported_capability" {
		t.Fatalf("missing method error = %v, want unsupported_capability", err)
	}
}

func TestDSHScannerAdvertisesInterruptOnlyWhenBridgeCanInterrupt(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := Config{DSHHome: home, WorkspaceRoots: []string{home}}
	probe := func(context.Context, Config) dshProbe {
		return dshProbe{Available: true, Version: "headless", Control: true, SupportsSessionID: true}
	}
	for _, tc := range []struct {
		name          string
		bridge        dshBridgeCapabilities
		wantInterrupt bool
		wantSteer     bool
	}{
		{"no bridge", dshBridgeCapabilities{}, true, true},
		{"configured unavailable", dshBridgeCapabilities{Configured: true, Reason: "unavailable"}, false, false},
		{"configured cannot interrupt", dshBridgeCapabilities{Configured: true, Available: true, Send: true}, false, false},
		{"configured can interrupt", dshBridgeCapabilities{Configured: true, Available: true, Send: true, Interrupt: true}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scanner, err := NewDSHScanner(cfg, State{DeviceID: "dev-1"}, nil, probe, func(context.Context) dshBridgeCapabilities {
				return tc.bridge
			})
			if err != nil {
				t.Fatal(err)
			}
			result, err := scanner.Scan(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			harness := harnessByKind(result, "dsh")
			if harness == nil {
				t.Fatal("dsh harness missing")
			}
			requireCapability(t, harness, "interrupt", tc.wantInterrupt)
			requireCapability(t, harness, "steer", tc.wantSteer)
			catalog := harnessCatalogForTest(t, harness)
			requireCatalogCapability(t, catalog, "interrupt", tc.wantInterrupt)
			requireCatalogCapability(t, catalog, "steer", tc.wantSteer)
			assertCatalogOnlyConfirmsDescriptor(t, harness)
		})
	}
}

func TestDSHScannerAdvertisesAttachmentsOnlyFromBridgeCapability(t *testing.T) {
	home := t.TempDir()
	cfg := Config{DSHHome: home, WorkspaceRoots: []string{home}}
	probe := func(context.Context, Config) dshProbe {
		return dshProbe{Available: true, Version: "headless", Control: true, SupportsSessionID: true}
	}
	for _, tc := range []struct {
		name        string
		bridge      dshBridgeCapabilities
		attachments bool
	}{
		{"no bridge", dshBridgeCapabilities{}, false},
		{"text only", dshBridgeCapabilities{Configured: true, Available: true, Send: true}, false},
		{"attachments", dshBridgeCapabilities{Configured: true, Available: true, Send: true, Attachments: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scanner, err := NewDSHScanner(cfg, State{DeviceID: "dev-1"}, nil, probe, func(context.Context) dshBridgeCapabilities {
				return tc.bridge
			})
			if err != nil {
				t.Fatal(err)
			}
			result, err := scanner.Scan(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			harness := harnessByKind(result, "dsh")
			if harness == nil {
				t.Fatal("dsh harness missing")
			}
			requireCapability(t, harness, "attachments", tc.attachments)
			requireCapability(t, harness, "send", true)
			catalog := harnessCatalogForTest(t, harness)
			requireCatalogCapability(t, catalog, "attachments", tc.attachments)
			if got := catalog.Capabilities["send"]; !got {
				t.Fatal("catalog did not follow bridge send capability")
			}
		})
	}
}

func TestDSHBridgeDisabledByDefaultDoesNotProbe(t *testing.T) {
	transport, err := newDSHBridgeTransport(Config{}, "waystation:test", nil, nil)
	if err != nil || transport != nil {
		t.Fatalf("default transport = %v, %v", transport, err)
	}
}
