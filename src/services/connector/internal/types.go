package internal

// Connector-internal neutral types.
//
// These replace the v1-generated wire DTOs the live v2 path used to reuse. They
// are connector-internal values (never serialized as a second wire protocol):
// the v2 ConversationEvent / ConnectorFrame protos remain the only wire DTOs.
// The Get* helpers keep adapter code nil-safe and stable while call sites move
// to these types.

// Command is the normalized command handed to the adapter SPI and executor.
type Command struct {
	CommandId       string
	SessionId       string
	NativeSessionId string
	Kind            string
	PayloadJson     string
	ClientMessageId string
	TurnId          string
}

func (c *Command) GetCommandId() string {
	if c == nil {
		return ""
	}
	return c.CommandId
}

func (c *Command) GetSessionId() string {
	if c == nil {
		return ""
	}
	return c.SessionId
}

func (c *Command) GetNativeSessionId() string {
	if c == nil {
		return ""
	}
	return c.NativeSessionId
}

func (c *Command) GetKind() string {
	if c == nil {
		return ""
	}
	return c.Kind
}

func (c *Command) GetPayloadJson() string {
	if c == nil {
		return ""
	}
	return c.PayloadJson
}

func (c *Command) GetClientMessageId() string {
	if c == nil {
		return ""
	}
	return c.ClientMessageId
}

func (c *Command) GetTurnId() string {
	if c == nil {
		return ""
	}
	return c.TurnId
}

// CommandResult is one command's terminal or progress state before it is
// converted to the v2 CommandResultFrame.
type CommandResult struct {
	CommandId       string
	State           string
	ErrorCode       string
	ErrorMessage    string
	ResultJson      string
	ClientMessageId string
}

func (c *CommandResult) GetCommandId() string {
	if c == nil {
		return ""
	}
	return c.CommandId
}

func (c *CommandResult) GetState() string {
	if c == nil {
		return ""
	}
	return c.State
}

func (c *CommandResult) GetErrorCode() string {
	if c == nil {
		return ""
	}
	return c.ErrorCode
}

func (c *CommandResult) GetErrorMessage() string {
	if c == nil {
		return ""
	}
	return c.ErrorMessage
}

func (c *CommandResult) GetResultJson() string {
	if c == nil {
		return ""
	}
	return c.ResultJson
}

func (c *CommandResult) GetClientMessageId() string {
	if c == nil {
		return ""
	}
	return c.ClientMessageId
}

// HarnessDescriptor is one discovered harness, before the v2 wire conversion.
type HarnessDescriptor struct {
	HarnessId      string
	Kind           string
	DisplayName    string
	Version        string
	Enabled        bool
	SyncPolicy     string
	Capabilities   []string
	RootHint       string
	CatalogJson    string
	ConfigRevision string
	Entry          string
	// NativeCapabilities preserves the native driver's own capability set
	// before resolveHarnessDrivers merges a bound ACP driver's capabilities
	// into Capabilities. Runtime routing that executes through the native
	// driver must consult NativeCapabilities, not the merged union.
	NativeCapabilities []string
}

// nativeHasCapability checks the capability advertised by this Harness's own
// native driver, excluding capabilities contributed by a merged ACP driver.
func (h *HarnessDescriptor) nativeHasCapability(capability string) bool {
	if h == nil {
		return false
	}
	capabilities := h.NativeCapabilities
	if capabilities == nil {
		capabilities = h.Capabilities
	}
	for _, value := range capabilities {
		if value == capability {
			return true
		}
	}
	return false
}

func (h *HarnessDescriptor) GetHarnessId() string {
	if h == nil {
		return ""
	}
	return h.HarnessId
}

func (h *HarnessDescriptor) GetKind() string {
	if h == nil {
		return ""
	}
	return h.Kind
}

func (h *HarnessDescriptor) GetDisplayName() string {
	if h == nil {
		return ""
	}
	return h.DisplayName
}

func (h *HarnessDescriptor) GetVersion() string {
	if h == nil {
		return ""
	}
	return h.Version
}

func (h *HarnessDescriptor) GetEnabled() bool {
	if h == nil {
		return false
	}
	return h.Enabled
}

func (h *HarnessDescriptor) GetSyncPolicy() string {
	if h == nil {
		return ""
	}
	return h.SyncPolicy
}

func (h *HarnessDescriptor) GetCapabilities() []string {
	if h == nil {
		return nil
	}
	return h.Capabilities
}

func (h *HarnessDescriptor) GetRootHint() string {
	if h == nil {
		return ""
	}
	return h.RootHint
}

func (h *HarnessDescriptor) GetCatalogJson() string {
	if h == nil {
		return ""
	}
	return h.CatalogJson
}

func (h *HarnessDescriptor) GetConfigRevision() string {
	if h == nil {
		return ""
	}
	return h.ConfigRevision
}

func (h *HarnessDescriptor) GetEntry() string {
	if h == nil {
		return ""
	}
	return h.Entry
}

// SessionSummary is one session catalog entry, before the v2 wire conversion.
type SessionSummary struct {
	SessionId         string
	HarnessId         string
	NativeSessionId   string
	Title             string
	Cwd               string
	LatestNativeMsgId string
	UpdatedAtUnixMs   int64
	SourceState       string
	Origin            string
	Model             string
	ReasoningEffort   string
	PermissionMode    string
}

func (s *SessionSummary) GetSessionId() string {
	if s == nil {
		return ""
	}
	return s.SessionId
}

func (s *SessionSummary) GetHarnessId() string {
	if s == nil {
		return ""
	}
	return s.HarnessId
}

func (s *SessionSummary) GetNativeSessionId() string {
	if s == nil {
		return ""
	}
	return s.NativeSessionId
}

func (s *SessionSummary) GetTitle() string {
	if s == nil {
		return ""
	}
	return s.Title
}

func (s *SessionSummary) GetCwd() string {
	if s == nil {
		return ""
	}
	return s.Cwd
}

func (s *SessionSummary) GetLatestNativeMsgId() string {
	if s == nil {
		return ""
	}
	return s.LatestNativeMsgId
}

func (s *SessionSummary) GetUpdatedAtUnixMs() int64 {
	if s == nil {
		return 0
	}
	return s.UpdatedAtUnixMs
}

func (s *SessionSummary) GetSourceState() string {
	if s == nil {
		return ""
	}
	return s.SourceState
}

func (s *SessionSummary) GetOrigin() string {
	if s == nil {
		return ""
	}
	return s.Origin
}

func (s *SessionSummary) GetModel() string {
	if s == nil {
		return ""
	}
	return s.Model
}

func (s *SessionSummary) GetReasoningEffort() string {
	if s == nil {
		return ""
	}
	return s.ReasoningEffort
}

func (s *SessionSummary) GetPermissionMode() string {
	if s == nil {
		return ""
	}
	return s.PermissionMode
}
