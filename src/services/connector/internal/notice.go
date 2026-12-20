package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	NoticeStatusOpen      = "open"
	NoticeStatusResolved  = "resolved"
	NoticeStatusExpired   = "expired"
	NoticeStatusCancelled = "cancelled"

	NoticeKindCommandApproval    = "command_approval"
	NoticeKindFileChangeApproval = "file_change_approval"
	NoticeKindPermissions        = "permissions"
	NoticeKindQuestion           = "question"

	DefaultNoticeTTL = 5 * time.Minute

	// NoNoticeTTL keeps an approval/question open until the user answers (or
	// the harness withdraws/cancels it) instead of expiring on a wall clock.
	// Its snapshot leaves ExpiresAt empty, which clients treat as no countdown.
	NoNoticeTTL time.Duration = -1
)

// NoticeOption is one adapter-defined action. Clients only render option IDs,
// labels and styles; they never interpret provider-specific values.
type NoticeOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Style string `json:"style,omitempty"`
}

// NoticeSnapshot is the timeline payload for kind=notice. It also carries
// connector-local routing state that is excluded from JSON.
type NoticeSnapshot struct {
	NoticeID           string         `json:"noticeId"`
	Revision           int64          `json:"revision"`
	Status             string         `json:"status"`
	Kind               string         `json:"kind"`
	Title              string         `json:"title"`
	Body               string         `json:"body,omitempty"`
	Options            []NoticeOption `json:"options"`
	Details            map[string]any `json:"details,omitempty"`
	CreatedAt          string         `json:"createdAt"`
	ExpiresAt          string         `json:"expiresAt,omitempty"`
	ResolvedOptionID   string         `json:"resolvedOptionId"`
	ResolvedAt         string         `json:"resolvedAt"`
	ResolvedByDeviceID string         `json:"resolvedByDeviceId"`

	SessionID string `json:"-"`
	order     int64
}

// NoticeDecision is what the NoticeManager hands back to the adapter after
// validating an option, expiry or cancellation.
type NoticeDecision struct {
	OptionID     string
	ResponseJSON string
	TimedOut     bool
	Cancelled    bool
}

// NoticeResponder maps an already validated option to a harness-native
// response. It must be safe to call with a short-lived context after the turn
// has gone away; adapters should treat write failures as best effort.
type NoticeResponder func(context.Context, NoticeDecision) error

// NoticeOpen is an adapter request to publish a new Notice at revision 1.
type NoticeOpen struct {
	SessionID string
	Kind      string
	Title     string
	Body      string
	Options   []NoticeOption
	Details   map[string]any
	TTL       time.Duration
	DedupeKey string
	Respond   NoticeResponder
}

type noticeEntry struct {
	snapshot  NoticeSnapshot
	respond   NoticeResponder
	resolving bool
	timer     *time.Timer
	// expiryReason is appended to the Body when the notice expires on a
	// configured wall-clock wait so clients and responders see why.
	expiryReason string
	terminalAt   time.Time
}

// NoticeManager is the connector-side authority for live Notice state. It is
// deliberately in-memory: the server owns the timeline mirror, while this
// manager answers notice.respond and drives the harness callback.
// noticeRevisionStore persists the newest revision per stable notice id so a
// Connector restart cannot reuse revision 1 for the same notice (the server
// would de-duplicate the new event as an old one).
type noticeRevisionStore interface {
	NoticeRevision(noticeID string) (int64, bool, error)
	SaveNoticeRevision(noticeID string, revision int64) error
}

// defaultNoticeMaxEntries bounds the in-memory notice map. Open notices are
// never evicted; terminal (resolved/expired/cancelled) entries are pruned
// oldest-first once the map grows beyond this cap.
const defaultNoticeMaxEntries = 512

type NoticeManager struct {
	mu        sync.Mutex
	entries   map[string]*noticeEntry
	nextOrder int64
	now       func() time.Time
	emit      func(NoticeSnapshot)
	revisions noticeRevisionStore
	// maxWait, when > 0, caps how long a NoNoticeTTL approval/question stays
	// open. The default 0 preserves the historical "wait until answered" rule.
	maxWait    time.Duration
	maxEntries int
}

func NewNoticeManager() *NoticeManager {
	return &NoticeManager{entries: map[string]*noticeEntry{}, now: time.Now, maxEntries: defaultNoticeMaxEntries}
}

// SetMaxWait configures an optional upper bound for notices opened with
// NoNoticeTTL. When the bound elapses the notice expires with an explicit
// reason and the adapter responder is invoked with TimedOut so the native turn
// or approval can recover. Zero leaves the historical no-timeout behavior.
func (m *NoticeManager) SetMaxWait(wait time.Duration) {
	m.mu.Lock()
	m.maxWait = wait
	m.mu.Unlock()
}

// pruneTerminalLocked evicts the oldest terminal entries until the map is
// within maxEntries. Open notices are never evicted. Caller holds m.mu.
func (m *NoticeManager) pruneTerminalLocked() {
	limit := m.maxEntries
	if limit <= 0 {
		limit = defaultNoticeMaxEntries
	}
	if len(m.entries) <= limit {
		return
	}
	type candidate struct {
		id string
		at time.Time
	}
	candidates := make([]candidate, 0, len(m.entries)-limit)
	for id, entry := range m.entries {
		if entry == nil || entry.snapshot.Status == NoticeStatusOpen || entry.resolving {
			continue
		}
		candidates = append(candidates, candidate{id: id, at: entry.terminalAt})
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].at.Equal(candidates[j].at) {
			return candidates[i].id < candidates[j].id
		}
		return candidates[i].at.Before(candidates[j].at)
	})
	remove := len(m.entries) - limit
	for _, item := range candidates {
		if remove <= 0 {
			break
		}
		delete(m.entries, item.id)
		remove--
	}
}

// SetRevisionStore installs the durable revision store (the Connector index).
func (m *NoticeManager) SetRevisionStore(store noticeRevisionStore) {
	m.mu.Lock()
	m.revisions = store
	m.mu.Unlock()
}

// saveRevisionLocked persists one revision; failures are best effort because a
// missing row only risks a duplicate event, never losing notice state.
func (m *NoticeManager) saveRevisionLocked(noticeID string, revision int64) {
	if m.revisions == nil || noticeID == "" || revision <= 0 {
		return
	}
	_ = m.revisions.SaveNoticeRevision(noticeID, revision)
}

// bumpRevisionLocked increments and persists a terminal-state revision.
func (m *NoticeManager) bumpRevisionLocked(entry *noticeEntry) {
	if entry == nil {
		return
	}
	entry.snapshot.Revision++
	m.saveRevisionLocked(entry.snapshot.NoticeID, entry.snapshot.Revision)
}

// SetEmitter installs the timeline sink. It is called outside the manager lock
// so the sink may take its own locks.
func (m *NoticeManager) SetEmitter(emit func(NoticeSnapshot)) {
	m.mu.Lock()
	m.emit = emit
	m.mu.Unlock()
}

// Open publishes a new Notice. A repeated DedupeKey (for example an app-server
// request replay) returns the existing snapshot without bumping the revision.
func (m *NoticeManager) Open(open NoticeOpen) (NoticeSnapshot, error) {
	if strings.TrimSpace(open.SessionID) == "" {
		return NoticeSnapshot{}, errors.New("notice sessionId is required")
	}
	if strings.TrimSpace(open.Kind) == "" {
		return NoticeSnapshot{}, errors.New("notice kind is required")
	}
	if len(open.Options) == 0 {
		return NoticeSnapshot{}, errors.New("notice must expose at least one option")
	}
	noticeID := ""
	if strings.TrimSpace(open.DedupeKey) != "" {
		noticeID = stableUUID(open.SessionID, "notice", open.DedupeKey)
	} else {
		noticeID = uuid.Must(uuid.NewV7()).String()
	}
	ttl := open.TTL
	if ttl == 0 {
		ttl = DefaultNoticeTTL
	}
	m.mu.Lock()
	expiryReason := ""
	if ttl < 0 && m.maxWait > 0 {
		// An approval/question with no harness TTL expires after the
		// operator-configured maximum wait, with an explicit reason.
		ttl = m.maxWait
		expiryReason = fmt.Sprintf("expired after %s without a response (notice max wait)", m.maxWait)
	}
	if existing := m.entries[noticeID]; existing != nil {
		snapshot := existing.snapshot
		m.mu.Unlock()
		return snapshot, nil
	}
	now := m.now()
	expiresAt := ""
	if ttl > 0 {
		expiresAt = formatNoticeTime(now.Add(ttl))
	}
	m.nextOrder++
	revision := int64(1)
	if m.revisions != nil {
		if last, ok, err := m.revisions.NoticeRevision(noticeID); err == nil && ok && last >= revision {
			revision = last + 1
		}
	}
	snapshot := NoticeSnapshot{
		NoticeID: noticeID, Revision: revision, Status: NoticeStatusOpen, Kind: open.Kind,
		Title: open.Title, Body: open.Body, Options: append([]NoticeOption(nil), open.Options...),
		Details: cloneNoticeDetails(open.Details), CreatedAt: formatNoticeTime(now),
		ExpiresAt: expiresAt, SessionID: open.SessionID, order: m.nextOrder,
	}
	entry := &noticeEntry{snapshot: snapshot, respond: open.Respond, expiryReason: expiryReason}
	m.entries[noticeID] = entry
	m.pruneTerminalLocked()
	m.saveRevisionLocked(noticeID, revision)
	if ttl > 0 {
		entry.timer = time.AfterFunc(ttl, func() { m.expire(noticeID) })
	}
	emitter := m.emit
	m.mu.Unlock()

	if emitter != nil {
		emitter(snapshot)
	}
	return snapshot, nil
}

// Respond validates revision/option state and then delegates to the adapter.
// It returns idempotent=true when the same terminal answer is submitted again.
func (m *NoticeManager) Respond(ctx context.Context, sessionID, noticeID string, revision int64, optionID, responseJSON string) (NoticeSnapshot, bool, error) {
	noticeID = strings.TrimSpace(noticeID)
	m.mu.Lock()
	entry := m.entries[noticeID]
	if entry == nil || (sessionID != "" && entry.snapshot.SessionID != sessionID) {
		m.mu.Unlock()
		return NoticeSnapshot{}, false, noticeCommandError("notice_not_found", "notice does not exist or was already cleaned up")
	}
	snapshot := entry.snapshot
	switch snapshot.Status {
	case NoticeStatusResolved:
		if optionID != "" && optionID == snapshot.ResolvedOptionID {
			m.mu.Unlock()
			return snapshot, true, nil
		}
		m.mu.Unlock()
		return NoticeSnapshot{}, false, noticeCommandError("notice_not_open", "notice was already resolved with a different option")
	case NoticeStatusOpen:
	default:
		m.mu.Unlock()
		return NoticeSnapshot{}, false, noticeCommandError("notice_not_open", "notice is no longer open")
	}
	if entry.resolving {
		m.mu.Unlock()
		return NoticeSnapshot{}, false, noticeCommandError("notice_not_open", "notice response is already in progress")
	}
	if revision != snapshot.Revision {
		m.mu.Unlock()
		return NoticeSnapshot{}, false, noticeCommandError("notice_not_open", "notice revision is stale")
	}
	if optionID == "" {
		m.mu.Unlock()
		return NoticeSnapshot{}, false, noticeCommandError("invalid_option", "optionId is required")
	}
	if !noticeHasOption(snapshot.Options, optionID) {
		m.mu.Unlock()
		return NoticeSnapshot{}, false, noticeCommandError("invalid_option", "optionId is not offered by this notice")
	}
	if responseJSON != "" && !json.Valid([]byte(responseJSON)) {
		m.mu.Unlock()
		return NoticeSnapshot{}, false, noticeCommandError("invalid_payload", "responseJson is not valid JSON")
	}
	if snapshot.Kind == NoticeKindQuestion && optionID == "submit" && !jsonObject(responseJSON) {
		m.mu.Unlock()
		return NoticeSnapshot{}, false, noticeCommandError("invalid_payload", "a question submit requires a JSON object in responseJson")
	}
	entry.resolving = true
	responder := entry.respond
	m.mu.Unlock()

	if responder != nil {
		if err := responder(ctx, NoticeDecision{OptionID: optionID, ResponseJSON: responseJSON}); err != nil {
			m.mu.Lock()
			if current := m.entries[noticeID]; current != nil && current.snapshot.Status == NoticeStatusOpen {
				current.resolving = false
			}
			m.mu.Unlock()
			return NoticeSnapshot{}, false, noticeResponseError(err)
		}
	}

	m.mu.Lock()
	entry = m.entries[noticeID]
	if entry == nil || entry.snapshot.Status != NoticeStatusOpen || entry.snapshot.Revision != snapshot.Revision {
		m.mu.Unlock()
		return NoticeSnapshot{}, false, noticeCommandError("notice_not_open", "notice expired or was cancelled while the response was in flight")
	}
	entry.resolving = false
	if entry.timer != nil {
		entry.timer.Stop()
		entry.timer = nil
	}
	now := m.now()
	entry.snapshot.Status = NoticeStatusResolved
	entry.snapshot.Revision = snapshot.Revision + 1
	m.saveRevisionLocked(entry.snapshot.NoticeID, entry.snapshot.Revision)
	entry.snapshot.ResolvedOptionID = optionID
	entry.snapshot.ResolvedAt = formatNoticeTime(now)
	entry.terminalAt = now
	resolved := entry.snapshot
	m.pruneTerminalLocked()
	emitter := m.emit
	m.mu.Unlock()

	if emitter != nil {
		emitter(resolved)
	}
	return resolved, false, nil
}

// CancelSession marks every open Notice for a session as cancelled. It is used
// when the harness turn ends while a request is still pending.
func (m *NoticeManager) CancelSession(sessionID, reason string) {
	m.mu.Lock()
	ids := make([]string, 0, 4)
	for id, entry := range m.entries {
		if entry.snapshot.SessionID == sessionID && entry.snapshot.Status == NoticeStatusOpen {
			ids = append(ids, id)
		}
	}
	m.mu.Unlock()
	for _, id := range ids {
		m.cancel(id, reason)
	}
}

// Cancel marks one open Notice as cancelled.
func (m *NoticeManager) Cancel(noticeID, reason string) {
	m.cancel(noticeID, reason)
}

func (m *NoticeManager) cancel(noticeID, reason string) {
	m.mu.Lock()
	entry := m.entries[noticeID]
	if entry == nil || entry.snapshot.Status != NoticeStatusOpen {
		m.mu.Unlock()
		return
	}
	if entry.resolving {
		// A user response is being delivered to the harness. Do not overwrite it
		// with a cancellation before it can commit resolved; retry shortly.
		m.mu.Unlock()
		time.AfterFunc(time.Second, func() { m.cancel(noticeID, reason) })
		return
	}
	if entry.timer != nil {
		entry.timer.Stop()
		entry.timer = nil
	}
	entry.resolving = true
	entry.snapshot.Status = NoticeStatusCancelled
	entry.terminalAt = m.now()
	m.bumpRevisionLocked(entry)
	if strings.TrimSpace(reason) != "" {
		entry.snapshot.Body = strings.TrimSpace(entry.snapshot.Body + "\n\n" + reason)
	}
	snapshot := entry.snapshot
	responder := entry.respond
	m.pruneTerminalLocked()
	emitter := m.emit
	m.mu.Unlock()

	if emitter != nil {
		emitter(snapshot)
	}
	if responder != nil {
		go respondTerminalNotice(responder, NoticeDecision{Cancelled: true})
	}
}

func (m *NoticeManager) expire(noticeID string) {
	m.mu.Lock()
	entry := m.entries[noticeID]
	if entry == nil || entry.snapshot.Status != NoticeStatusOpen {
		m.mu.Unlock()
		return
	}
	if entry.resolving {
		// A user response is in flight. Give it a moment to commit instead of
		// expiring underneath it; re-checking is cheap and bounded.
		entry.timer = time.AfterFunc(time.Second, func() { m.expire(noticeID) })
		m.mu.Unlock()
		return
	}
	entry.resolving = true
	entry.timer = nil
	entry.snapshot.Status = NoticeStatusExpired
	entry.terminalAt = m.now()
	m.bumpRevisionLocked(entry)
	if strings.TrimSpace(entry.expiryReason) != "" {
		entry.snapshot.Body = strings.TrimSpace(entry.snapshot.Body + "\n\n" + entry.expiryReason)
		if entry.snapshot.Details == nil {
			entry.snapshot.Details = map[string]any{}
		}
		entry.snapshot.Details["expiryReason"] = entry.expiryReason
	}
	snapshot := entry.snapshot
	responder := entry.respond
	m.pruneTerminalLocked()
	emitter := m.emit
	m.mu.Unlock()

	if emitter != nil {
		emitter(snapshot)
	}
	if responder != nil {
		go respondTerminalNotice(responder, NoticeDecision{TimedOut: true})
	}
}

func respondTerminalNotice(responder NoticeResponder, decision NoticeDecision) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := responder(ctx, decision); err != nil {
		slog.Debug("notice terminal response was not delivered", "timedOut", decision.TimedOut, "cancelled", decision.Cancelled, "error", err)
	}
}

// SessionSnapshots returns a copy of every Notice (open or terminal) for one
// session in creation order. The caller owns the returned values.
func (m *NoticeManager) SessionSnapshots(sessionID string) []NoticeSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]NoticeSnapshot, 0, 4)
	for _, entry := range m.entries {
		if entry.snapshot.SessionID != sessionID {
			continue
		}
		snapshot := entry.snapshot
		snapshot.Options = append([]NoticeOption(nil), snapshot.Options...)
		snapshot.Details = cloneNoticeDetails(snapshot.Details)
		out = append(out, snapshot)
	}
	sortNoticeSnapshots(out)
	return out
}

// Snapshot returns one Notice by ID.
func (m *NoticeManager) Snapshot(noticeID string) (NoticeSnapshot, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	entry := m.entries[noticeID]
	if entry == nil {
		return NoticeSnapshot{}, false
	}
	snapshot := entry.snapshot
	snapshot.Options = append([]NoticeOption(nil), snapshot.Options...)
	snapshot.Details = cloneNoticeDetails(snapshot.Details)
	return snapshot, true
}

// Close stops expiry timers. It is only used by tests and process teardown.
func (m *NoticeManager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, entry := range m.entries {
		if entry.timer != nil {
			entry.timer.Stop()
			entry.timer = nil
		}
	}
}

func noticeHasOption(options []NoticeOption, optionID string) bool {
	for _, option := range options {
		if option.ID == optionID {
			return true
		}
	}
	return false
}

func jsonObject(raw string) bool {
	var value map[string]any
	return raw != "" && json.Unmarshal([]byte(raw), &value) == nil && value != nil
}

func cloneNoticeDetails(details map[string]any) map[string]any {
	if details == nil {
		return nil
	}
	out := make(map[string]any, len(details))
	for key, value := range details {
		out[key] = value
	}
	return out
}

func formatNoticeTime(value time.Time) string {
	return value.UTC().Format(time.RFC3339)
}

func noticeCommandError(code, message string) error {
	return &commandError{Code: code, Err: errors.New(message)}
}

func noticeResponseError(err error) error {
	var commandErr *commandError
	if errors.As(err, &commandErr) {
		return err
	}
	return &commandError{Code: "command_failed", Err: fmt.Errorf("harness did not accept the notice response: %w", err)}
}

func sortNoticeSnapshots(snapshots []NoticeSnapshot) {
	for i := 1; i < len(snapshots); i++ {
		for j := i; j > 0 && snapshots[j].order < snapshots[j-1].order; j-- {
			snapshots[j], snapshots[j-1] = snapshots[j-1], snapshots[j]
		}
	}
}
