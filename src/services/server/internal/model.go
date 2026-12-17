package internal

import (
	"encoding/json"
	"time"
)

type User struct {
	ID              string
	Email           string
	PasswordHash    string
	DisplayName     string
	EmailVerifiedAt *time.Time
	CreatedAt       time.Time
}

type Device struct {
	ID         string
	UserID     string
	Name       string
	Hostname   string
	Platform   string
	Role       string
	HostKind   string
	LastSeenAt *time.Time
	RevokedAt  *time.Time
}

type OAuthLogin struct {
	User         User
	LinkRequired bool
}

type RefreshRotation struct {
	Token    string
	UserID   string
	DeviceID string
	FamilyID string
}

type Connector struct {
	ID        string
	DeviceID  string
	UserID    string
	Version   string
	Platform  string
	HostKind  string
	RevokedAt *time.Time
}

type Harness struct {
	ID           string
	HostID       string
	Kind         string
	DisplayName  string
	Version      string
	Enabled      bool
	SyncPolicy   string
	RootHint     string
	Capabilities []string
	ConfigRev    string
}

type Session struct {
	ID                string
	UserID            string
	HostID            string
	HarnessID         string
	HarnessKind       string
	NativeSessionID   string
	Origin            string
	Title             string
	Cwd               string
	NativeUpdatedAt   *time.Time
	LatestNativeMsgID string
	LatestSeq         int64
	LastReadSeq       int64
	ArchivedAt        *time.Time
	SourceState       string
	SourceError       string
	Model             string
	ReasoningEffort   string
	PermissionMode    string
}

type Command struct {
	ID              string
	UserID          string
	HostID          string
	SessionID       string
	Kind            string
	ClientMessageID string
	PayloadJSON     []byte
	IdempotencyKey  string
	State           string
	Attempts        int
	ExpiresAt       time.Time
	ResultJSON      []byte
	ErrorJSON       []byte
	CreatedAt       time.Time
}

// Attachment is the PostgreSQL metadata row for one uploaded asset. The bytes
// live in the configured AssetStore under StorageKey.
type Attachment struct {
	ID         string
	UserID     string
	SessionID  string
	SHA256     string
	Name       string
	Mime       string
	Size       int64
	StorageKey string
	ThumbKey   string
	CreatedAt  time.Time
}

type HostView struct {
	ID        string        `json:"id"`
	Name      string        `json:"name"`
	Hostname  string        `json:"hostname"`
	Platform  string        `json:"platform"`
	Role      string        `json:"role"`
	HostKind  string        `json:"hostKind"`
	Online    bool          `json:"online"`
	LastSeen  string        `json:"lastSeen,omitempty"`
	Harnesses []HarnessView `json:"harnesses"`
}

type HarnessView struct {
	ID             string          `json:"id"`
	Kind           string          `json:"kind"`
	Entry          string          `json:"entry"`
	DisplayName    string          `json:"displayName"`
	Version        string          `json:"version"`
	Enabled        bool            `json:"enabled"`
	SyncPolicy     string          `json:"syncPolicy"`
	Capabilities   []string        `json:"capabilities"`
	Catalog        json.RawMessage `json:"catalog"`
	ConfigRevision string          `json:"configRevision"`
}

type SessionView struct {
	ID                string             `json:"id"`
	HostID            string             `json:"hostId"`
	HarnessID         string             `json:"harnessId"`
	HarnessKind       string             `json:"harnessKind"`
	NativeSessionID   string             `json:"nativeSessionId"`
	Title             string             `json:"title"`
	Cwd               string             `json:"cwd"`
	LatestNativeMsgID string             `json:"latestNativeMsgId"`
	LatestSeq         int64              `json:"latestSeq"`
	LastReadSeq       int64              `json:"lastReadSeq"`
	Unread            bool               `json:"unread"`
	UpdatedAt         string             `json:"updatedAt"`
	Archived          bool               `json:"archived"`
	SourceState       string             `json:"sourceState"`
	Model             string             `json:"model,omitempty"`
	ReasoningEffort   string             `json:"reasoningEffort,omitempty"`
	PermissionMode    string             `json:"permissionMode,omitempty"`
	Runtime           *RuntimeStatusView `json:"runtime,omitempty"`
}

type RuntimeStatusView struct {
	State     string `json:"state"`
	Reason    string `json:"reason"`
	UpdatedAt string `json:"updatedAt"`
	Source    string `json:"source"`
}
