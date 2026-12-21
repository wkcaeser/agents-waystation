package internal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// Conversation Event Protocol v2 storage: append-only session_events plus
// coverage, turn index and runtime. The server is the only writer: seq is
// assigned inside one transaction per session and never changes afterwards.
// Duplicate event ids are no-ops, so connector retries are always safe.

// sourceOrdinalPrefix extracts the numeric native item ordinal from history
// source ordinals (`<ordinal>:<suffix>`). Live streaming deltas use a bare
// counter without a suffix and are not history-addressable, so they report
// false here.
func sourceOrdinalPrefix(raw string) (int64, bool) {
	raw = strings.TrimSpace(raw)
	colon := strings.IndexByte(raw, ':')
	if colon <= 0 {
		return 0, false
	}
	value, err := strconv.ParseInt(raw[:colon], 10, 64)
	if err != nil {
		return 0, false
	}
	return value, true
}

// eventHasNativeIdentity reports whether one event type is derived from a
// native conversation position (a turn/step boundary, message, tool or
// unknown record). Those events carry a source ordinal that identifies their
// native position, so two ids at the same position in one session are the
// same event under different connector identity schemes. Streaming deltas
// and server-authored state events are deliberately excluded.
func eventHasNativeIdentity(eventType string) bool {
	switch eventType {
	case eventTurnStart, eventTurnEnd, eventStepStart, eventStepEnd,
		eventUserMessage, eventAssistantMessage, eventToolCall, eventToolResult,
		eventUnknownNative:
		return true
	default:
		return false
	}
}

// sourceOrdinalBase returns the native item prefix before the event rank
// (`<ordinal>:<rank>`). Split parts of one native item share this prefix.
func sourceOrdinalBase(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	colon := strings.IndexByte(raw, ':')
	if colon <= 0 {
		return "", false
	}
	base := strings.TrimSpace(raw[:colon])
	if base == "" {
		return "", false
	}
	return base, true
}

// splitPartIdentity groups split message parts that belong to one native item.
// A pre-fix unsplit assistant/message occupies rank 030; its replacement
// :part0 keeps rank 030 and :part1 uses 031, so the prefix is the stable family
// key even when the connector's event ids/message ids changed.
func splitPartIdentity(event *waystationv2.ConversationEvent) (eventType, base string, ok bool) {
	if event == nil {
		return "", "", false
	}
	eventType = event.GetType()
	switch eventType {
	case eventAssistantMessage, eventUserMessage:
	default:
		return "", "", false
	}
	base, ok = sourceOrdinalBase(event.GetSourceOrdinal())
	if !ok {
		return "", "", false
	}
	return eventType, base, true
}

// stableIdentity returns the event's durable native identity column/value for
// replay detection. Only event types whose stable id is unique per native
// object are included; deltas, attempts and server-authored state are not.
func stableIdentity(event *waystationv2.ConversationEvent) (column, value string, ok bool) {
	if event == nil {
		return "", "", false
	}
	switch event.GetType() {
	case eventTurnStart, eventTurnEnd:
		value = strings.TrimSpace(event.GetTurnId())
		column = "turn_id"
	case eventStepStart, eventStepEnd:
		value = strings.TrimSpace(event.GetStepId())
		column = "step_id"
	case eventUserMessage, eventAssistantMessage:
		value = strings.TrimSpace(event.GetMessageId())
		column = "message_id"
	case eventToolCall, eventToolResult:
		value = strings.TrimSpace(event.GetCallId())
		column = "call_id"
	default:
		return "", "", false
	}
	if value == "" {
		return "", "", false
	}
	return column, value, true
}

const (
	// stateRunning is one of the documented RuntimeStatusFrame states.
	stateRunning         = "running"
	stateWaitingApproval = "waiting_approval"
	stateWaitingInput    = "waiting_input"
	stateIdle            = "idle"
	stateError           = "error"
	stateInterrupted     = "interrupted"
	stateUnknown         = "unknown"

	// sessionEventChunk bounds one read page so a snapshot/replay never builds
	// an unbounded slice in memory.
	sessionEventChunk = 200
	// sessionWindowDefaultTurns is the number of latest complete turns a first
	// paint must contain.
	sessionWindowDefaultTurns = 2
	// sessionWindowDefaultEvents bounds one snapshot window. Window boundaries
	// still land on complete turns; the cap only drops older turns.
	sessionWindowDefaultEvents = 400
	// sessionFetchDefaultLimit is the default page size for fetch(before_seq).
	sessionFetchDefaultLimit = 100
	// sessionFetchMaxLimit bounds one fetch page.
	sessionFetchMaxLimit = 500
	// sessionWindowMaxBytes bounds one snapshot/replay frame so a window can
	// never approach the 256 KiB WTP frame limit (invariant 13). The transport
	// trims further to its own configured budget.
	sessionWindowMaxBytes = 200 * 1024
	// sessionSeqBase is the first seq of a session log. A large base leaves room
	// below the live window for history pages that are numbered backwards from
	// the window start (client seq must stay positive and contiguous).
	sessionSeqBase int64 = 1_000_000_000_000
)

// runtimeStateTTL is how long a "busy" runtime state stays authoritative
// without an update from the connector. Once it expires readers see "unknown"
// instead of a session that is Deep diving forever. A variable so tests can
// shorten it.
var runtimeStateTTL = 30 * time.Minute

// sessionWriteLockEntry is one keyed per-session ordering mutex. refs counts
// every goroutine that currently holds or is waiting for the lock, so the
// registry can delete an entry as soon as the last waiter releases it and stay
// bounded by concurrent writers instead of by every session ever seen.
type sessionWriteLockEntry struct {
	mu   sync.Mutex
	refs int
}

type sessionWriteLockRegistry struct {
	mu      sync.Mutex
	entries map[string]*sessionWriteLockEntry
}

// lock acquires the ordering lock for sessionID and returns its release func.
// The lock is keyed per session: unrelated sessions never contend, and the map
// entry is removed when the last waiter unlocks.
func (r *sessionWriteLockRegistry) lock(sessionID string) func() {
	r.mu.Lock()
	if r.entries == nil {
		r.entries = map[string]*sessionWriteLockEntry{}
	}
	entry := r.entries[sessionID]
	if entry == nil {
		entry = &sessionWriteLockEntry{}
		r.entries[sessionID] = entry
	}
	entry.refs++
	r.mu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		r.mu.Lock()
		entry.refs--
		if entry.refs == 0 && r.entries[sessionID] == entry {
			delete(r.entries, sessionID)
		}
		r.mu.Unlock()
	}
}

func (r *sessionWriteLockRegistry) size() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.entries)
}

// LockSessionWrite acquires the in-process ordering lock for one session and
// returns its release function. The database row lock alone cannot order
// broadcasts across goroutines, so every session-log writer (connector ingest,
// server state events, window reset/repair, GC drop) holds this lock across
// commit and broadcast. Unrelated sessions never share a lock.
func (s *Store) LockSessionWrite(sessionID string) func() {
	if s == nil {
		return func() {}
	}
	return s.sessionLocks.lock(sessionID)
}

// SessionCoverage is the explicit coverage state of one session log.
type SessionCoverage struct {
	SessionID           string
	EarliestSeq         int64
	LatestSeq           int64
	HotFromSeq          int64
	BackfillComplete    bool
	NativeFirstOrder    string
	NativeLastOrder     string
	BackfillPending     bool
	BackfillRequestedAt time.Time
	HistoryKnownToStart bool
	HistoryFloorTurnID  string
	HistoryLostTurnID   string
}

// IngestResult reports the outcome of one connector batch.
type IngestResult struct {
	// Written holds the accepted events in seq order with Seq assigned.
	Written []*waystationv2.ConversationEvent
	// HighestSeq is the highest seq now persisted for the session.
	HighestSeq int64
	// Duplicates counts events skipped because their event_id was known.
	Duplicates int
	// IdentityConflicts counts events skipped because an existing row already
	// owns the same native source ordinal and event type under a different
	// event_id. A connector that migrates its stable-id scheme replays the
	// same native positions with new ids; the retained row is authoritative,
	// so the replay must not append a second boundary/message at that ordinal.
	IdentityConflicts int
	// HistoryFiltered counts events dropped by the older-turn/source-ordinal
	// prefilter before seq assignment. This is observability only; the batch is
	// still acknowledged because those positions are older than the retained
	// window and are served by the history relay.
	HistoryFiltered int
	// NeedsRepair reports that ingest detected an identity/replay conflict that
	// requires the retained window to be reset and re-materialized from the
	// native session. Callers schedule repair even for already-active sessions.
	NeedsRepair bool
	// RuntimeEvent is the latest runtime_state event in this batch, if any.
	RuntimeEvent *waystationv2.ConversationEvent
	// BackfillComplete reports that this batch proved the native start.
	BackfillComplete bool
	// EvictedEvents counts events dropped by the turn-retention gate.
	EvictedEvents int64
}

// ingestedEvent is one accepted event with its stored protojson encoding, kept
// so derived indexes (session files) can reuse the exact persisted payload.
type ingestedEvent struct {
	event   *waystationv2.ConversationEvent
	encoded []byte
}

// SessionWindow is a contiguous log window aligned to complete turns.
type SessionWindow struct {
	SessionID string
	FromSeq   int64
	ToSeq     int64
	Events    []*waystationv2.ConversationEvent
	HasOlder  bool
	Coverage  SessionCoverage
}

// sessionEventScanColumns is the read projection. The canonical payload is the
// protojson data column; seq always comes from the primary key.
const sessionEventScanColumns = `seq, data`

// queryer is the read subset shared by *pgxpool.Pool and pgx.Tx so related
// session-log reads can run inside one repeatable-read transaction.
type queryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// decodeStoredSessionEvent decodes one session_events row.
func decodeStoredSessionEvent(seq int64, data []byte) (*waystationv2.ConversationEvent, error) {
	event := &waystationv2.ConversationEvent{}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(data, event); err != nil {
		return nil, fmt.Errorf("decode session event seq %d: %w", seq, err)
	}
	event.Seq = seq
	return event, nil
}

// IngestSessionEvents appends one connector batch inside a single transaction.
// It returns only accepted events; repeated event ids are counted and skipped.
// Callers must hold Store.LockSessionWrite(sessionID) around this call and the
// subsequent broadcast so subscribers observe strictly increasing seq.
func (s *Store) IngestSessionEvents(ctx context.Context, hostID, sessionID string, events []*waystationv2.ConversationEvent, latestSourceOrdinal string, atNativeStart bool) (IngestResult, error) {
	return s.ingestSessionEvents(ctx, hostID, sessionID, events, latestSourceOrdinal, atNativeStart, false)
}

// IngestSessionEventsWithStart is the windowed-materialization entry point.
// Materialization can prove an empty native window with an empty start marker.
// A non-empty batch must prove the native start is retained, and a continuation
// chunk lacking the marker says nothing about an already-retained start.
func (s *Store) IngestSessionEventsWithStart(ctx context.Context, hostID, sessionID string, events []*waystationv2.ConversationEvent, latestSourceOrdinal string, atNativeStart, materialization bool) (IngestResult, error) {
	return s.ingestSessionEvents(ctx, hostID, sessionID, events, latestSourceOrdinal, atNativeStart, materialization)
}

// Exclude session state that can be appended without any native transcript.
const nativeHistoryEventPredicate = `type NOT IN ('queue_state','session_meta','runtime_state','notice_created','notice_resolved')`

func (s *Store) ingestSessionEvents(ctx context.Context, hostID, sessionID string, events []*waystationv2.ConversationEvent, latestSourceOrdinal string, atNativeStart, materialization bool) (IngestResult, error) {
	result := IngestResult{}
	if strings.TrimSpace(sessionID) == "" {
		return result, eventInvalid("", "session_id is required")
	}
	if len(events) > 0 {
		for _, event := range events {
			if err := validateConversationEvent(event); err != nil {
				return result, err
			}
		}
	}
	// Capture input provenance before filtering mutates the batch. Prefer the
	// first turn boundary over bookkeeping that can precede it. A large native
	// prelude can occupy the whole first chunk, so retain its own anchor then.
	var nativeStartAnchor *waystationv2.ConversationEvent
	emptyStartMarker := atNativeStart && materialization && len(events) == 0
	if atNativeStart {
		for _, event := range events {
			if event.GetType() == eventTurnStart {
				nativeStartAnchor = event
				break
			}
			if nativeStartAnchor == nil && eventHasNativeIdentity(event.GetType()) {
				nativeStartAnchor = event
			}
		}
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return result, err
	}
	defer tx.Rollback(ctx)

	var latestSeq, seqBase int64
	var sessionCwd string
	err = tx.QueryRow(ctx, `SELECT latest_seq, seq_base, COALESCE(cwd,'') FROM agent_sessions WHERE id=$1 AND host_id=$2 FOR UPDATE`, sessionID, hostID).Scan(&latestSeq, &seqBase, &sessionCwd)
	if errors.Is(err, pgx.ErrNoRows) {
		return result, ErrNotFound
	}
	if err != nil {
		return result, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO session_event_coverage(session_id) VALUES($1) ON CONFLICT (session_id) DO NOTHING`, sessionID); err != nil {
		return result, err
	}
	// A session log starts at seq_base so historical pages can be numbered
	// below the live window. The column is authoritative: the server writes it
	// when a session row is created.
	if latestSeq == 0 && seqBase > 0 {
		latestSeq = seqBase
	}

	// A connector reconnect/outbox resync can republish the whole native
	// history. With the windowed log, older turns have already been evicted and
	// are served by the history relay; appending them at the tail would give
	// them the highest seqs, so retention would evict the actually newest turns
	// and the client window would lose recent user messages. Ignore events from
	// native history older than the retained window, both by turn index and by
	// the native source-ordinal floor of the retained turn starts (a resync
	// batch chunked mid-turn may contain only assistant/tool events without its
	// turn/start). An empty window is the materialization case and accepts the
	// batch's native order.
	hadRetainedEvents := false
	// An empty marker proves only that empty window; the first durable native
	// events must prove the start again. A retained native prelude is not empty.
	hadEmptyStart := false
	turnIDsByIndex := map[int64]map[string]struct{}{}
	if len(events) > 0 {
		var hasEvents bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM session_events WHERE session_id=$1),
			CASE WHEN history_floor_turn_id='' AND (history_known_to_start OR backfill_complete)
			     THEN NOT EXISTS (SELECT 1 FROM session_events WHERE session_id=$1 AND `+nativeHistoryEventPredicate+`)
			     ELSE false END
			FROM session_event_coverage WHERE session_id=$1`, sessionID).Scan(&hasEvents, &hadEmptyStart); err != nil {
			return result, err
		}
		if hasEvents {
			hadRetainedEvents = true
			turnRows, err := tx.Query(ctx, `SELECT turn_id, turn_index FROM session_turn_index WHERE session_id=$1`, sessionID)
			if err != nil {
				return result, err
			}
			turnIndexes := make(map[string]int64)
			var newestTurn int64
			hasTurnIndex := false
			for turnRows.Next() {
				var turnID string
				var turnIndex int64
				if err := turnRows.Scan(&turnID, &turnIndex); err != nil {
					turnRows.Close()
					return result, err
				}
				turnIndexes[turnID] = turnIndex
				if ids := turnIDsByIndex[turnIndex]; ids != nil {
					ids[turnID] = struct{}{}
				} else {
					turnIDsByIndex[turnIndex] = map[string]struct{}{turnID: {}}
				}
				if !hasTurnIndex || turnIndex > newestTurn {
					newestTurn = turnIndex
					hasTurnIndex = true
				}
			}
			if err := turnRows.Err(); err != nil {
				turnRows.Close()
				return result, err
			}
			turnRows.Close()
			// The retained turn starts also provide the native item-ordinal
			// floor for history-shaped events. Numeric live delta ordinals have
			// no separator and are not compared against this floor.
			var ordinalFloor int64
			hasOrdinalFloor := false
			ordinalRows, err := tx.Query(ctx, `SELECT e.source_ordinal
				FROM session_events e
				JOIN session_turn_index t ON t.session_id=e.session_id AND t.turn_id=e.turn_id
				WHERE e.session_id=$1 AND e.type=$2 AND e.source_ordinal<>'' AND t.start_seq>0`,
				sessionID, eventTurnStart)
			if err != nil {
				return result, err
			}
			for ordinalRows.Next() {
				var raw string
				if err := ordinalRows.Scan(&raw); err != nil {
					ordinalRows.Close()
					return result, err
				}
				if prefix, ok := sourceOrdinalPrefix(raw); ok && (!hasOrdinalFloor || prefix < ordinalFloor) {
					ordinalFloor = prefix
					hasOrdinalFloor = true
				}
			}
			if err := ordinalRows.Err(); err != nil {
				ordinalRows.Close()
				return result, err
			}
			ordinalRows.Close()
			if hasTurnIndex || hasOrdinalFloor {
				filtered := make([]*waystationv2.ConversationEvent, 0, len(events))
				var currentTurn int64
				hasCurrentTurn := false
				filteredOut := 0
				for _, event := range events {
					index, known := int64(0), false
					switch event.GetType() {
					case eventTurnStart:
						index = int64(event.GetBody().GetTurnStart().GetTurnIndex())
						known = true
						currentTurn = index
						hasCurrentTurn = true
						if turnID := strings.TrimSpace(event.GetTurnId()); turnID != "" {
							turnIndexes[turnID] = index
						}
					default:
						if turnID := strings.TrimSpace(event.GetTurnId()); turnID != "" {
							if value, ok := turnIndexes[turnID]; ok {
								index = value
								known = true
							}
						}
						if !known && hasCurrentTurn {
							index = currentTurn
							known = true
						}
					}
					if known && hasTurnIndex && index < newestTurn {
						filteredOut++
						continue
					}
					if hasOrdinalFloor {
						if prefix, ok := sourceOrdinalPrefix(event.GetSourceOrdinal()); ok && prefix < ordinalFloor {
							filteredOut++
							continue
						}
					}
					filtered = append(filtered, event)
				}
				events = filtered
				result.HistoryFiltered = filteredOut
			}
		}
	}

	// De-duplicate the batch and drop ids already persisted for this session.
	// The filtering must happen before seq assignment: skipping a row after
	// assigning seqs would leave a hole in the log.
	seen := make(map[string]struct{}, len(events))
	unique := make([]*waystationv2.ConversationEvent, 0, len(events))
	duplicates := 0
	for _, event := range events {
		id := event.GetEventId()
		if _, ok := seen[id]; ok {
			duplicates++
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, event)
	}
	if len(unique) > 0 && hadRetainedEvents {
		ids := make([]string, 0, len(unique))
		for _, event := range unique {
			ids = append(ids, event.GetEventId())
		}
		rows, err := tx.Query(ctx, `SELECT event_id FROM session_events
			WHERE session_id=$1 AND event_id = ANY($2)`, sessionID, ids)
		if err != nil {
			return result, err
		}
		existing := make(map[string]struct{}, len(unique))
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return result, err
			}
			existing[id] = struct{}{}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return result, err
		}
		for _, event := range unique {
			if _, ok := existing[event.GetEventId()]; ok {
				duplicates++
			}
		}
		filtered := unique[:0]
		for _, event := range unique {
			if _, ok := existing[event.GetEventId()]; !ok {
				filtered = append(filtered, event)
			}
		}
		unique = filtered
	}
	result.Duplicates = duplicates

	// A connector upgrade may move an event's stable id from a positional key
	// to a native identity while keeping the same source ordinal. Treat an
	// incoming native-identity event as a replay conflict when the session
	// already has a row with the same (type, source_ordinal) under another
	// event_id; never append a duplicate boundary or message at that position.
	needsRepair := false
	if len(unique) > 0 {
		splitFamilies := map[string]struct{}{}
		hasSplitFamily := false
		for _, event := range unique {
			if _, _, ok := splitPartIdentity(event); ok {
				hasSplitFamily = true
				break
			}
		}
		if hasSplitFamily {
			var repairRequested bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(
				SELECT 1 FROM session_event_coverage WHERE session_id=$1 AND needs_repair
			)`, sessionID).Scan(&repairRequested); err != nil {
				return result, err
			}
			if repairRequested {
				// A split-message replay is already pending repair. Any later
				// part whose native item prefix matches a retained row belongs to
				// the same conflicted message and must not be appended alone.
				seen := map[string]struct{}{}
				for _, event := range unique {
					typ, base, ok := splitPartIdentity(event)
					if !ok {
						continue
					}
					key := typ + "\x00" + base
					if _, ok := seen[key]; ok {
						continue
					}
					seen[key] = struct{}{}
					var exists bool
					if err := tx.QueryRow(ctx, `SELECT EXISTS(
						SELECT 1 FROM session_events
						WHERE session_id=$1 AND type=$2 AND source_ordinal LIKE $3 ESCAPE E'\\'
					)`, sessionID, typ, escapeLikePattern(base)+":%").Scan(&exists); err != nil {
						return result, err
					}
					if exists {
						splitFamilies[key] = struct{}{}
					}
				}
			}
		}

		ordinalsByType := map[string]map[string]struct{}{}
		types := make([]string, 0, 4)
		for _, event := range unique {
			typ := event.GetType()
			ordinal := strings.TrimSpace(event.GetSourceOrdinal())
			if ordinal == "" || !eventHasNativeIdentity(typ) {
				continue
			}
			set := ordinalsByType[typ]
			if set == nil {
				set = map[string]struct{}{}
				ordinalsByType[typ] = set
				types = append(types, typ)
			}
			set[ordinal] = struct{}{}
		}
		existingIdentities := map[string]string{}
		for _, typ := range types {
			ordinals := make([]string, 0, len(ordinalsByType[typ]))
			for ordinal := range ordinalsByType[typ] {
				ordinals = append(ordinals, ordinal)
			}
			rows, err := tx.Query(ctx, `SELECT source_ordinal, event_id FROM session_events
				WHERE session_id=$1 AND type=$2 AND source_ordinal = ANY($3)`, sessionID, typ, ordinals)
			if err != nil {
				return result, err
			}
			for rows.Next() {
				var ordinal, id string
				if err := rows.Scan(&ordinal, &id); err != nil {
					rows.Close()
					return result, err
				}
				existingIdentities[typ+"\x00"+ordinal] = id
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return result, err
			}
		}
		if len(existingIdentities) > 0 || len(splitFamilies) > 0 {
			accepted := make(map[string]string, len(existingIdentities))
			rejectedTurns := map[string]struct{}{}
			rejectedSteps := map[string]struct{}{}
			filtered := unique[:0]
			for _, event := range unique {
				typ := event.GetType()
				ordinal := strings.TrimSpace(event.GetSourceOrdinal())
				splitType, splitBase, isSplit := splitPartIdentity(event)
				splitKey := splitType + "\x00" + splitBase
				conflict := false
				if isSplit {
					if _, ok := splitFamilies[splitKey]; ok {
						conflict = true
					}
				}
				if ordinal != "" && eventHasNativeIdentity(typ) {
					key := typ + "\x00" + ordinal
					if existingID, ok := existingIdentities[key]; ok && existingID != event.GetEventId() {
						conflict = true
					} else if firstID, ok := accepted[key]; ok && firstID != event.GetEventId() {
						conflict = true
					}
					if !conflict {
						accepted[key] = event.GetEventId()
					}
				}
				if conflict {
					result.IdentityConflicts++
					if isSplit {
						splitFamilies[splitKey] = struct{}{}
					}
					if typ == eventTurnStart {
						if id := strings.TrimSpace(event.GetTurnId()); id != "" {
							rejectedTurns[id] = struct{}{}
						}
					}
					if typ == eventStepStart {
						if id := strings.TrimSpace(event.GetStepId()); id != "" {
							rejectedSteps[id] = struct{}{}
						}
						// A step/start at the same native position under a new
						// secret id (positional -> turn-scoped upgrade) leaves
						// the old retained step open if we merely reject the new
						// boundary and its later events. Request a window repair
						// so the native session is re-materialized immediately.
						needsRepair = true
					}
					continue
				}
				filtered = append(filtered, event)
			}
			unique = filtered
			// A rejected start boundary means the new-id form of that turn/step
			// is not being introduced. A split conflict means none of the
			// conflicting message's parts may be appended without its siblings.
			if len(rejectedTurns) > 0 || len(rejectedSteps) > 0 || len(splitFamilies) > 0 {
				filtered = unique[:0]
				for _, event := range unique {
					turnID := strings.TrimSpace(event.GetTurnId())
					stepID := strings.TrimSpace(event.GetStepId())
					drop := false
					if splitType, splitBase, ok := splitPartIdentity(event); ok {
						if _, conflict := splitFamilies[splitType+"\x00"+splitBase]; conflict {
							drop = true
						}
					}
					if !drop {
						_, turnRejected := rejectedTurns[turnID]
						_, stepRejected := rejectedSteps[stepID]
						if (turnID != "" && turnRejected) || (stepID != "" && stepRejected) {
							drop = true
						}
					}
					if drop {
						result.IdentityConflicts++
						continue
					}
					filtered = append(filtered, event)
				}
				unique = filtered
			}
			if len(splitFamilies) > 0 {
				needsRepair = true
			}
		}
	}

	// A replay can keep stable turn/step/message/call ids while shifting source
	// ordinals (for example after an inserted native item). Detect the known
	// stable identity at a different ordinal and request a window reset instead
	// of appending a duplicate newest turn. The same-index turn/start check
	// catches a re-numbered turn that reuses the retained newest turn index.
	if len(unique) > 0 && hadRetainedEvents {
		type stableBatch struct {
			column    string
			eventType string
			byValue   map[string][]*waystationv2.ConversationEvent
		}
		batches := map[string]*stableBatch{}
		order := make([]string, 0, 4)
		for _, event := range unique {
			column, value, ok := stableIdentity(event)
			if !ok {
				continue
			}
			key := column + "\x00" + event.GetType()
			batch := batches[key]
			if batch == nil {
				batch = &stableBatch{column: column, eventType: event.GetType(), byValue: map[string][]*waystationv2.ConversationEvent{}}
				batches[key] = batch
				order = append(order, key)
			}
			batch.byValue[value] = append(batch.byValue[value], event)
		}
		replayTurns := map[string]struct{}{}
		replaySteps := map[string]struct{}{}
		replayEventIDs := map[string]struct{}{}
		for _, key := range order {
			batch := batches[key]
			values := make([]string, 0, len(batch.byValue))
			for value := range batch.byValue {
				values = append(values, value)
			}
			query := fmt.Sprintf(`SELECT %s, source_ordinal, event_id FROM session_events
				WHERE session_id=$1 AND type=$2 AND %s = ANY($3)`, batch.column, batch.column)
			rows, err := tx.Query(ctx, query, sessionID, batch.eventType, values)
			if err != nil {
				return result, err
			}
			for rows.Next() {
				var identity, existingOrdinal, existingID string
				if err := rows.Scan(&identity, &existingOrdinal, &existingID); err != nil {
					rows.Close()
					return result, err
				}
				for _, incoming := range batch.byValue[identity] {
					if existingID == incoming.GetEventId() {
						continue
					}
					// Same-ordinal conflicts were already dropped above. Anything
					// left is a stable identity replayed at a shifted/empty ordinal.
					replayEventIDs[incoming.GetEventId()] = struct{}{}
					if turnID := strings.TrimSpace(incoming.GetTurnId()); turnID != "" {
						replayTurns[turnID] = struct{}{}
					}
					if stepID := strings.TrimSpace(incoming.GetStepId()); stepID != "" {
						replaySteps[stepID] = struct{}{}
					}
				}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return result, err
			}
		}
		for _, event := range unique {
			if event.GetType() != eventTurnStart {
				continue
			}
			turnID := strings.TrimSpace(event.GetTurnId())
			if turnID == "" {
				continue
			}
			index := int64(event.GetBody().GetTurnStart().GetTurnIndex())
			for existingTurnID := range turnIDsByIndex[index] {
				if existingTurnID == turnID {
					continue
				}
				replayEventIDs[event.GetEventId()] = struct{}{}
				replayTurns[turnID] = struct{}{}
				break
			}
		}
		if len(replayEventIDs) > 0 || len(replayTurns) > 0 || len(replaySteps) > 0 {
			filtered := unique[:0]
			for _, event := range unique {
				drop := false
				if _, ok := replayEventIDs[event.GetEventId()]; ok {
					drop = true
				}
				if turnID := strings.TrimSpace(event.GetTurnId()); turnID != "" {
					if _, ok := replayTurns[turnID]; ok {
						drop = true
					}
				}
				if stepID := strings.TrimSpace(event.GetStepId()); stepID != "" {
					if _, ok := replaySteps[stepID]; ok {
						drop = true
					}
				}
				if drop {
					result.IdentityConflicts++
					continue
				}
				filtered = append(filtered, event)
			}
			unique = filtered
			needsRepair = true
		}
	}
	if needsRepair {
		if _, err := tx.Exec(ctx, `UPDATE session_event_coverage
			SET needs_repair=true, updated_at=now() WHERE session_id=$1`, sessionID); err != nil {
			return result, err
		}
		result.NeedsRepair = true
	}

	// Terminal boundaries must reference a turn/step started in the retained
	// log or earlier in this same batch. A stray step/end or turn/end without
	// its start (for example a migrated boundary whose start was rejected
	// above) would otherwise materialize as an empty completed turn in the
	// client.
	if len(unique) > 0 {
		existingTurnStarts := map[string]struct{}{}
		existingStepStarts := map[string]struct{}{}
		wantedTurns := map[string]struct{}{}
		wantedSteps := map[string]struct{}{}
		for _, event := range unique {
			switch event.GetType() {
			case eventTurnEnd:
				if id := strings.TrimSpace(event.GetTurnId()); id != "" {
					wantedTurns[id] = struct{}{}
				}
			case eventStepEnd:
				if id := strings.TrimSpace(event.GetStepId()); id != "" {
					wantedSteps[id] = struct{}{}
				}
			}
		}
		if len(wantedTurns) > 0 {
			ids := make([]string, 0, len(wantedTurns))
			for id := range wantedTurns {
				ids = append(ids, id)
			}
			rows, err := tx.Query(ctx, `SELECT turn_id FROM session_events
				WHERE session_id=$1 AND type=$2 AND turn_id = ANY($3)`, sessionID, eventTurnStart, ids)
			if err != nil {
				return result, err
			}
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					rows.Close()
					return result, err
				}
				existingTurnStarts[id] = struct{}{}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return result, err
			}
		}
		if len(wantedSteps) > 0 {
			ids := make([]string, 0, len(wantedSteps))
			for id := range wantedSteps {
				ids = append(ids, id)
			}
			rows, err := tx.Query(ctx, `SELECT step_id FROM session_events
				WHERE session_id=$1 AND type=$2 AND step_id = ANY($3)`, sessionID, eventStepStart, ids)
			if err != nil {
				return result, err
			}
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					rows.Close()
					return result, err
				}
				existingStepStarts[id] = struct{}{}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return result, err
			}
		}
		filtered := unique[:0]
		for _, event := range unique {
			switch event.GetType() {
			case eventTurnStart:
				if id := strings.TrimSpace(event.GetTurnId()); id != "" {
					existingTurnStarts[id] = struct{}{}
				}
			case eventStepStart:
				if id := strings.TrimSpace(event.GetStepId()); id != "" {
					existingStepStarts[id] = struct{}{}
				}
			case eventTurnEnd:
				id := strings.TrimSpace(event.GetTurnId())
				if _, ok := existingTurnStarts[id]; id == "" || !ok {
					result.IdentityConflicts++
					continue
				}
			case eventStepEnd:
				id := strings.TrimSpace(event.GetStepId())
				if _, ok := existingStepStarts[id]; id == "" || !ok {
					result.IdentityConflicts++
					continue
				}
			}
			filtered = append(filtered, event)
		}
		unique = filtered
	}

	pending := make([]ingestedEvent, 0, len(unique))
	for _, event := range unique {
		candidate := latestSeq + 1
		stored := proto.Clone(event).(*waystationv2.ConversationEvent)
		stored.Seq = candidate
		encoded, err := protojson.MarshalOptions{}.Marshal(stored)
		if err != nil {
			return result, eventInvalid(event.GetEventId(), "could not encode event: %v", err)
		}
		encoded = sanitizeEventJSON(encoded)
		if len(encoded) > maxEventBytes {
			return result, fmt.Errorf("%w: event %q is %d bytes (limit %d)", ErrEventTooLarge, event.GetEventId(), len(encoded), maxEventBytes)
		}
		latestSeq = candidate
		pending = append(pending, ingestedEvent{event: stored, encoded: encoded})
	}

	// One multi-row INSERT keeps a 400-event batch to a handful of round trips.
	// The per-session row lock and the pre-filter above make a conflict
	// impossible; a mismatch aborts the transaction instead of leaving a hole.
	const insertColumns = 13
	for start := 0; start < len(pending); start += 500 {
		end := start + 500
		if end > len(pending) {
			end = len(pending)
		}
		chunk := pending[start:end]
		var builder strings.Builder
		builder.WriteString(`INSERT INTO session_events
			(session_id,seq,event_id,type,ts,turn_id,step_id,message_id,attempt_id,call_id,data,ignorable,source_ordinal) VALUES `)
		args := make([]any, 0, len(chunk)*insertColumns)
		for index, item := range chunk {
			if index > 0 {
				builder.WriteString(",")
			}
			base := index * insertColumns
			builder.WriteString("(")
			for column := 0; column < insertColumns; column++ {
				if column > 0 {
					builder.WriteString(",")
				}
				builder.WriteString("$")
				builder.WriteString(strconv.Itoa(base + column + 1))
			}
			builder.WriteString(")")
			event := item.event
			args = append(args, sessionID, event.GetSeq(), event.GetEventId(), event.GetType(),
				time.UnixMilli(event.GetTsUnixMs()).UTC(), event.GetTurnId(), event.GetStepId(),
				event.GetMessageId(), event.GetAttemptId(), event.GetCallId(), item.encoded,
				event.GetIgnorable(), event.GetSourceOrdinal())
		}
		builder.WriteString(` ON CONFLICT (session_id,event_id) DO NOTHING RETURNING seq`)
		rows, err := tx.Query(ctx, builder.String(), args...)
		if err != nil {
			return result, err
		}
		accepted := 0
		for rows.Next() {
			accepted++
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return result, err
		}
		if accepted != len(chunk) {
			return result, fmt.Errorf("ingest conflict after pre-filter: %d of %d events accepted", accepted, len(chunk))
		}
	}

	firstWrittenSeq := int64(0)
	firstOrdinal := ""
	firstTurnID := ""
	sawTurnEnd := false
	sawNativeHistory := false
	for _, item := range pending {
		stored := item.event
		if firstWrittenSeq == 0 {
			firstWrittenSeq = stored.GetSeq()
			firstOrdinal = stored.GetSourceOrdinal()
			if stored.GetTurnId() != "" {
				firstTurnID = stored.GetTurnId()
			}
		} else if firstTurnID == "" && stored.GetTurnId() != "" {
			firstTurnID = stored.GetTurnId()
		}
		if stored.GetType() == eventTurnEnd {
			sawTurnEnd = true
		}
		if eventHasNativeIdentity(stored.GetType()) {
			sawNativeHistory = true
		}
		result.Written = append(result.Written, stored)
		if err := applySessionEventIndexTx(ctx, tx, sessionID, stored); err != nil {
			return result, err
		}
		if stored.GetType() == eventRuntimeState {
			result.RuntimeEvent = stored
		}
	}
	if err := s.upsertSessionFilesTx(ctx, tx, sessionID, sessionCwd, pending); err != nil {
		return result, err
	}

	result.HighestSeq = latestSeq
	if len(result.Written) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE agent_sessions
			SET latest_seq=$2,
			    earliest_seq=CASE WHEN earliest_seq=0 THEN $3 ELSE LEAST(earliest_seq,$3) END,
			    last_event_at=now(),
			    updated_at=now()
			WHERE id=$1`, sessionID, latestSeq, firstWrittenSeq); err != nil {
			return result, err
		}
		ordinalLast := strings.TrimSpace(latestSourceOrdinal)
		if _, err := tx.Exec(ctx, `UPDATE session_event_coverage
			SET earliest_seq=CASE WHEN earliest_seq=0 THEN $2 ELSE LEAST(earliest_seq,$2) END,
			    hot_from_seq=CASE WHEN hot_from_seq=0 THEN $2 ELSE LEAST(hot_from_seq,$2) END,
			    latest_seq=GREATEST(latest_seq,$3),
			    history_floor_turn_id=CASE WHEN history_floor_turn_id='' THEN $7 ELSE history_floor_turn_id END,
			    native_first_ordinal=CASE WHEN native_first_ordinal='' AND $4<>'' THEN $4 ELSE native_first_ordinal END,
			    native_last_ordinal=CASE WHEN $5<>'' THEN $5 ELSE native_last_ordinal END,
			    backfill_complete=backfill_complete AND NOT $6,
			    history_known_to_start=history_known_to_start AND NOT $6,
			    updated_at=now()
			WHERE session_id=$1`, sessionID, firstWrittenSeq, latestSeq, firstOrdinal, ordinalLast, hadEmptyStart && sawNativeHistory, firstTurnID); err != nil {
			return result, err
		}
	}
	// Turn retention is enforced in the same transaction as the turn/end that
	// made an older turn eligible (gate A).
	if sawTurnEnd && len(result.Written) > 0 {
		evicted, err := s.evictRetainedTurnsTx(ctx, tx, sessionID)
		if err != nil {
			return result, err
		}
		result.EvictedEvents = evicted
	}
	// A Connector can reach the native beginning without the Server retaining
	// it: resync batches replay discarded turns, and retention may evict the
	// beginning even on this very ingest. Verify the anchor after both steps;
	// an exact duplicate still counts if it is actually there at the floor.
	if nativeStartAnchor != nil {
		if err := tx.QueryRow(ctx, `SELECT EXISTS(
			SELECT 1 FROM session_events e WHERE e.session_id=$1 AND e.event_id=$2
			AND NOT EXISTS (SELECT 1 FROM session_turn_index t
			                WHERE t.session_id=e.session_id AND t.start_seq>0 AND t.start_seq<e.seq)
		)`, sessionID, nativeStartAnchor.GetEventId()).Scan(&result.BackfillComplete); err != nil {
			return result, err
		}
	} else if emptyStartMarker {
		if err := tx.QueryRow(ctx, `SELECT NOT EXISTS (
			SELECT 1 FROM session_events WHERE session_id=$1 AND `+nativeHistoryEventPredicate+`
		)`, sessionID).Scan(&result.BackfillComplete); err != nil {
			return result, err
		}
	}
	if result.BackfillComplete {
		if _, err := tx.Exec(ctx, `UPDATE session_event_coverage
			SET backfill_complete=true, history_known_to_start=true, backfill_requested_at=NULL, updated_at=now()
			WHERE session_id=$1`, sessionID); err != nil {
			return result, err
		}
	} else if nativeStartAnchor.GetType() == eventTurnStart {
		// An explicit earlier native turn that is absent from the floor also
		// restores paging for windows incorrectly marked complete by old resyncs.
		if _, err := tx.Exec(ctx, `UPDATE session_event_coverage
			SET backfill_complete=false, history_known_to_start=false, updated_at=now()
			WHERE session_id=$1 AND (backfill_complete OR history_known_to_start)`, sessionID); err != nil {
			return result, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return result, err
	}
	return result, nil
}

// applySessionEventIndexTx maintains the derived tables for one persisted
// event: turn boundaries, runtime state and queue/session metadata.
func applySessionEventIndexTx(ctx context.Context, tx pgx.Tx, sessionID string, event *waystationv2.ConversationEvent) error {
	switch event.GetType() {
	case eventTurnStart:
		turn := event.GetBody().GetTurnStart()
		if _, err := tx.Exec(ctx, `INSERT INTO session_turn_index(session_id,turn_id,turn_index,start_seq,status)
			VALUES($1,$2,$3,$4,'open')
			ON CONFLICT (session_id,turn_id) DO UPDATE
			SET turn_index=EXCLUDED.turn_index,
			    start_seq=CASE WHEN session_turn_index.start_seq=0 THEN EXCLUDED.start_seq ELSE LEAST(session_turn_index.start_seq,EXCLUDED.start_seq) END,
			    updated_at=now()`,
			sessionID, event.GetTurnId(), int64(turn.GetTurnIndex()), event.GetSeq()); err != nil {
			return err
		}
	case eventTurnEnd:
		turn := event.GetBody().GetTurnEnd()
		if _, err := tx.Exec(ctx, `INSERT INTO session_turn_index(session_id,turn_id,turn_index,start_seq,end_seq,status)
			VALUES($1,$2,$3,0,$4,$5)
			ON CONFLICT (session_id,turn_id) DO UPDATE
			SET turn_index=EXCLUDED.turn_index,
			    end_seq=EXCLUDED.end_seq,
			    status=EXCLUDED.status,
			    updated_at=now()`,
			sessionID, event.GetTurnId(), int64(turn.GetTurnIndex()), event.GetSeq(), turn.GetReason()); err != nil {
			return err
		}
		// A durable turn end is the authoritative "not running" fact; the
		// connector's runtime frame may lag or be lost on disconnect.
		if _, err := tx.Exec(ctx, `INSERT INTO session_runtime(session_id,turn_id,state,reason,updated_at)
			VALUES($1,$2,$3,$4,$5)
			ON CONFLICT (session_id) DO UPDATE
			SET turn_id=EXCLUDED.turn_id, state=EXCLUDED.state, reason=EXCLUDED.reason, updated_at=EXCLUDED.updated_at, source='connector'
			WHERE session_runtime.updated_at <= EXCLUDED.updated_at
			   OR session_runtime.source='server'
			   OR (session_runtime.state='interrupted' AND session_runtime.reason='connector_disconnected')`,
			sessionID, event.GetTurnId(), runtimeStateForTurnEnd(turn.GetReason()), turn.GetReason(),
			time.UnixMilli(event.GetTsUnixMs()).UTC()); err != nil {
			return err
		}
	case eventRuntimeState:
		runtime := event.GetBody().GetRuntimeState()
		state := strings.TrimSpace(runtime.GetState())
		if state == "" {
			state = stateUnknown
		}
		if _, err := tx.Exec(ctx, `INSERT INTO session_runtime(session_id,turn_id,state,reason,updated_at)
			VALUES($1,$2,$3,$4,$5)
			ON CONFLICT (session_id) DO UPDATE
			SET turn_id=EXCLUDED.turn_id, state=EXCLUDED.state, reason=EXCLUDED.reason, updated_at=EXCLUDED.updated_at, source='connector'
			WHERE session_runtime.updated_at <= EXCLUDED.updated_at
			   OR session_runtime.source='server'
			   OR (session_runtime.state='interrupted' AND session_runtime.reason='connector_disconnected')`,
			sessionID, event.GetTurnId(), state, runtime.GetReason(), time.UnixMilli(event.GetTsUnixMs()).UTC()); err != nil {
			return err
		}
	}
	return nil
}

// runtimeStateForTurnEnd maps a durable turn end reason onto the runtime state
// the client should render. An aborted/interrupted/error turn must not keep
// showing "running", but it also must not be reported as a clean idle turn.
func runtimeStateForTurnEnd(reason string) string {
	switch reason {
	case turnReasonCompleted:
		return stateIdle
	case turnReasonAborted, turnReasonInterrupted:
		return stateInterrupted
	case turnReasonError, turnReasonMaxTokens:
		return stateError
	default:
		return stateIdle
	}
}

// IngestEvents is the Task/FR-B2 name for IngestSessionEvents; the WTP v2
// connector handler calls this path.
func (s *Store) IngestEvents(ctx context.Context, hostID, sessionID string, events []*waystationv2.ConversationEvent, latestSourceOrdinal string, atNativeStart bool) (IngestResult, error) {
	return s.IngestSessionEvents(ctx, hostID, sessionID, events, latestSourceOrdinal, atNativeStart)
}

// TimelineEventsBefore is the Task/FR-B4 name for the WTP v2 fetch(before_seq)
// read path.
func (s *Store) TimelineEventsBefore(ctx context.Context, sessionID string, beforeSeq int64, limit int) ([]*waystationv2.ConversationEvent, bool, error) {
	return s.SessionEventsBefore(ctx, sessionID, beforeSeq, limit)
}

// SessionCoverageFor reads the explicit coverage row, falling back to the
// session summary when the row does not exist yet.
func (s *Store) SessionCoverageFor(ctx context.Context, sessionID string) (SessionCoverage, error) {
	if s != nil && s.coverageForHook != nil {
		if err := s.coverageForHook(sessionID); err != nil {
			return SessionCoverage{}, err
		}
	}
	return sessionCoverageFor(ctx, s.pool, sessionID)
}

func sessionCoverageFor(ctx context.Context, q queryer, sessionID string) (SessionCoverage, error) {
	coverage := SessionCoverage{SessionID: sessionID}
	var requested *time.Time
	err := q.QueryRow(ctx, `SELECT c.earliest_seq,c.latest_seq,c.backfill_complete,
			COALESCE(c.native_first_ordinal,''),COALESCE(c.native_last_ordinal,''),c.backfill_requested_at,
			c.hot_from_seq,c.history_known_to_start,COALESCE(c.history_floor_turn_id,''),COALESCE(c.history_lost_before_turn_id,'')
		FROM session_event_coverage c WHERE c.session_id=$1`, sessionID).
		Scan(&coverage.EarliestSeq, &coverage.LatestSeq, &coverage.BackfillComplete,
			&coverage.NativeFirstOrder, &coverage.NativeLastOrder, &requested,
			&coverage.HotFromSeq, &coverage.HistoryKnownToStart, &coverage.HistoryFloorTurnID, &coverage.HistoryLostTurnID)
	if errors.Is(err, pgx.ErrNoRows) {
		// The v2 coverage row is authoritative. Do not fall back to
		// agent_sessions.latest_seq: that column still carries the legacy v1
		// timeline sequence during the coexistence window, and treating it as a
		// v2 head would fabricate a non-zero empty window (client rejects
		// "empty snapshot must have to_seq 0").
		return coverage, nil
	}
	if err != nil {
		return coverage, err
	}
	coverage.BackfillPending = requested != nil
	if requested != nil {
		coverage.BackfillRequestedAt = requested.UTC()
	}
	return coverage, nil
}

// MarkBackfillRequested records that the server asked the connector for older
// history, so a subsequent batch can be announced as a window refresh.
func (s *Store) MarkBackfillRequested(ctx context.Context, sessionID string) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO session_event_coverage(session_id,backfill_requested_at,updated_at)
		VALUES($1,now(),now())
		ON CONFLICT (session_id) DO UPDATE SET backfill_requested_at=now(), updated_at=now()`, sessionID)
	return err
}

// SessionEventsAfter returns up to limit events with seq > afterSeq and
// seq <= upTo. The caller loops until fewer than limit rows come back.
func (s *Store) SessionEventsAfter(ctx context.Context, sessionID string, afterSeq, upTo int64, limit int) ([]*waystationv2.ConversationEvent, error) {
	return sessionEventsAfterQ(ctx, s.pool, sessionID, afterSeq, upTo, limit)
}

func sessionEventsAfterQ(ctx context.Context, q queryer, sessionID string, afterSeq, upTo int64, limit int) ([]*waystationv2.ConversationEvent, error) {
	if limit <= 0 || limit > sessionFetchMaxLimit {
		limit = sessionEventChunk
	}
	if upTo <= 0 || upTo < afterSeq {
		return nil, nil
	}
	rows, err := q.Query(ctx, `SELECT `+sessionEventScanColumns+` FROM session_events
		WHERE session_id=$1 AND seq>$2 AND seq<=$3 ORDER BY seq ASC LIMIT $4`, sessionID, afterSeq, upTo, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	events := make([]*waystationv2.ConversationEvent, 0, limit)
	for rows.Next() {
		var seq int64
		var data []byte
		if err := rows.Scan(&seq, &data); err != nil {
			return nil, err
		}
		event, err := decodeStoredSessionEvent(seq, data)
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return events, nil
}

// SessionEventsBefore returns the newest page of events with seq < beforeSeq,
// ordered ascending, plus an explicit has_more flag. beforeSeq <= 0 means "from
// the current head".
func (s *Store) SessionEventsBefore(ctx context.Context, sessionID string, beforeSeq int64, limit int) ([]*waystationv2.ConversationEvent, bool, error) {
	if limit <= 0 {
		limit = sessionFetchDefaultLimit
	}
	if limit > sessionFetchMaxLimit {
		limit = sessionFetchMaxLimit
	}
	if beforeSeq <= 0 {
		var latest int64
		if err := s.pool.QueryRow(ctx, `SELECT latest_seq FROM agent_sessions WHERE id=$1`, sessionID).Scan(&latest); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, false, ErrNotFound
			}
			return nil, false, err
		}
		beforeSeq = latest + 1
	}
	rows, err := s.pool.Query(ctx, `SELECT `+sessionEventScanColumns+` FROM session_events
		WHERE session_id=$1 AND seq<$2 ORDER BY seq DESC LIMIT $3`, sessionID, beforeSeq, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	descending := make([]*waystationv2.ConversationEvent, 0, limit+1)
	for rows.Next() {
		var seq int64
		var data []byte
		if err := rows.Scan(&seq, &data); err != nil {
			return nil, false, err
		}
		event, err := decodeStoredSessionEvent(seq, data)
		if err != nil {
			return nil, false, err
		}
		descending = append(descending, event)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	hasMore := len(descending) > limit
	if hasMore {
		descending = descending[:limit]
	}
	for i, j := 0, len(descending)-1; i < j; i, j = i+1, j-1 {
		descending[i], descending[j] = descending[j], descending[i]
	}
	return descending, hasMore, nil
}

// turnWindowRow is one complete turn used to compute a client window.
type turnWindowRow struct {
	StartSeq int64
	EndSeq   int64
}

// WindowForClient returns the contiguous log window a first paint should show:
// the latest maxTurns complete turns (bounded by maxEvents) ending at head.
// Boundaries always fall on a turn/start seq, never on a message count.
//
// The session row, coverage, turn index and events are read inside one
// repeatable-read transaction so a concurrent ingest cannot make the snapshot's
// coverage/range disagree with the events it carries.
func (s *Store) WindowForClient(ctx context.Context, userID, sessionID string, maxTurns, maxEvents int) (SessionWindow, error) {
	window := SessionWindow{SessionID: sessionID}
	if resolved, err := s.ResolveSessionID(ctx, userID, sessionID); err != nil {
		return window, err
	} else {
		sessionID = resolved
	}
	if maxTurns <= 0 {
		maxTurns = sessionWindowDefaultTurns
	}
	if maxEvents <= 0 {
		maxEvents = sessionWindowDefaultEvents
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return window, err
	}
	defer tx.Rollback(ctx)

	session, err := s.getSessionQ(ctx, tx, userID, sessionID)
	if err != nil {
		return window, err
	}
	sessionID = session.ID
	window.SessionID = sessionID
	coverage, err := sessionCoverageFor(ctx, tx, sessionID)
	if err != nil {
		return window, err
	}
	latest := coverage.LatestSeq
	if latest == 0 && session.LatestSeq > 0 {
		// Coexistence safety: a session with ingested v2 events always has a
		// coverage row; this fallback only covers a transient row-before-ingest
		// read where the legacy counter must not be trusted as a v2 head.
		latest = 0
	}
	window.ToSeq = latest
	window.Coverage = coverage
	window.Coverage.LatestSeq = latest
	earliest := coverage.EarliestSeq
	if earliest == 0 && latest > 0 {
		if err := tx.QueryRow(ctx, `SELECT COALESCE(MIN(seq),0) FROM session_events WHERE session_id=$1`, sessionID).Scan(&earliest); err != nil {
			return window, err
		}
	}
	window.Coverage.EarliestSeq = earliest
	if latest <= 0 {
		if err := tx.Commit(ctx); err != nil {
			return window, err
		}
		return window, nil
	}

	turns, err := completeTurnsDescendingQ(ctx, tx, sessionID, maxTurns, maxEvents)
	if err != nil {
		return window, err
	}
	from := selectWindowStart(turns, latest, maxTurns, maxEvents)
	if earliest > 0 && from < earliest {
		from = earliest
	}
	window.FromSeq = from
	events, err := sessionEventsBetweenQ(ctx, tx, sessionID, from, latest)
	if err != nil {
		return window, err
	}
	if trimmedFrom, kept, _ := trimWindowEventsToBudget(turns, events, earliest, sessionWindowMaxBytes); len(kept) > 0 {
		window.FromSeq, window.Events = trimmedFrom, kept
	}
	// Native transcripts often carry non-timeline bookkeeping events (api
	// requests, queue operations, titles) before the first turn/start. Those
	// events can sit at coverage.earliest_seq while the rendered window starts
	// at the first turn, and comparing raw seqs alone advertised an older
	// history page even when this was the only turn. Only an earlier turn or
	// user message is real conversation history.
	if window.FromSeq > earliest && earliest > 0 {
		earlier, err := hasConversationBeforeQ(ctx, tx, sessionID, window.FromSeq)
		if err != nil {
			return window, err
		}
		window.HasOlder = earlier
	} else {
		window.HasOlder = false
	}
	if err := tx.Commit(ctx); err != nil {
		return window, err
	}
	return window, nil
}

// hasConversationBefore reports whether stored events before seq begin an older
// conversation turn (as opposed to only hidden native bookkeeping rows).
func (s *Store) hasConversationBefore(ctx context.Context, sessionID string, seq int64) (bool, error) {
	return hasConversationBeforeQ(ctx, s.pool, sessionID, seq)
}

func hasConversationBeforeQ(ctx context.Context, q queryer, sessionID string, seq int64) (bool, error) {
	if seq <= 0 {
		return false, nil
	}
	var exists bool
	err := q.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM session_events
		WHERE session_id=$1 AND seq < $2 AND type IN ('turn/start','user/message')
	)`, sessionID, seq).Scan(&exists)
	return exists, err
}

// trimWindowEventsToBudget keeps the newest whole turns that fit in maxBytes.
// Turn boundaries are preserved when a turn bound is available; the newest turn
// is always kept even when it alone exceeds the budget (the transport layer then
// still trims the frame).
func trimWindowEventsToBudget(turns []turnWindowRow, events []*waystationv2.ConversationEvent, earliest int64, maxBytes int) (int64, []*waystationv2.ConversationEvent, bool) {
	if len(events) == 0 {
		return 0, events, false
	}
	if maxBytes <= 0 || len(turns) == 0 {
		from := events[0].GetSeq()
		return from, events, windowHasOlder(from, earliest)
	}
	sizes := make(map[int64]int, len(events))
	for _, event := range events {
		sizes[event.GetSeq()] = proto.Size(event) + 64
	}
	// Attribute each event to its turn once (events and turns are both in
	// ascending seq order), then walk turns newest -> oldest keeping whole turns
	// while the accumulated bytes fit and always keeping the newest turn.
	turnBytes := make([]int, len(turns))
	eventIndex := 0
	for turnIndex, turn := range turns {
		upper := int64(1<<63 - 1)
		if turnIndex+1 < len(turns) {
			upper = turns[turnIndex+1].StartSeq
		}
		for eventIndex < len(events) && events[eventIndex].GetSeq() < turn.StartSeq {
			eventIndex++
		}
		for eventIndex < len(events) && events[eventIndex].GetSeq() < upper {
			turnBytes[turnIndex] += sizes[events[eventIndex].GetSeq()]
			eventIndex++
		}
	}
	keepFrom := turns[len(turns)-1].StartSeq
	total := 0
	for index := len(turns) - 1; index >= 0; index-- {
		if index < len(turns)-1 && total+turnBytes[index] > maxBytes {
			break
		}
		total += turnBytes[index]
		keepFrom = turns[index].StartSeq
	}
	if keepFrom <= events[0].GetSeq() {
		return events[0].GetSeq(), events, windowHasOlder(events[0].GetSeq(), earliest)
	}
	kept := make([]*waystationv2.ConversationEvent, 0, len(events))
	for _, event := range events {
		if event.GetSeq() >= keepFrom {
			kept = append(kept, event)
		}
	}
	return keepFrom, kept, windowHasOlder(keepFrom, earliest)
}

// completeTurnsDescending returns at most maxTurns complete turn rows ordered
// by start seq descending, bounded so the newest turn is never dropped for the
// event cap. The returned slice is ordered oldest -> newest.
func (s *Store) completeTurnsDescending(ctx context.Context, sessionID string, maxTurns, maxEvents int) ([]turnWindowRow, error) {
	return completeTurnsDescendingQ(ctx, s.pool, sessionID, maxTurns, maxEvents)
}

func completeTurnsDescendingQ(ctx context.Context, q queryer, sessionID string, maxTurns, maxEvents int) ([]turnWindowRow, error) {
	rows, err := q.Query(ctx, `SELECT start_seq,end_seq FROM session_turn_index
		WHERE session_id=$1 AND start_seq>0 AND end_seq>=start_seq
		ORDER BY start_seq DESC LIMIT $2`, sessionID, maxTurns*4+8)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	selected := make([]turnWindowRow, 0, maxTurns)
	events := int64(0)
	for rows.Next() {
		var turn turnWindowRow
		if err := rows.Scan(&turn.StartSeq, &turn.EndSeq); err != nil {
			return nil, err
		}
		if len(selected) >= maxTurns {
			break
		}
		count := turn.EndSeq - turn.StartSeq + 1
		if count < 1 {
			count = 1
		}
		if len(selected) > 0 && events+count > int64(maxEvents) {
			break
		}
		selected = append(selected, turn)
		events += count
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(selected, func(i, j int) bool { return selected[i].StartSeq < selected[j].StartSeq })
	return selected, nil
}

// selectWindowStart returns the seq a client window begins at. When complete
// turns are known the boundary is the start of the oldest selected turn; when
// none are known (a brand new or turn-less harness) it falls back to the tail
// bounded by maxEvents. The boundary always lands on an event that exists.
func selectWindowStart(turns []turnWindowRow, latest int64, maxTurns, maxEvents int) int64 {
	if len(turns) > 0 {
		return turns[0].StartSeq
	}
	if maxEvents <= 0 {
		maxEvents = sessionWindowDefaultEvents
	}
	from := latest - int64(maxEvents) + 1
	if from < 1 {
		from = 1
	}
	return from
}

// windowHasOlder reports whether older events exist before the returned window.
func windowHasOlder(fromSeq, earliestSeq int64) bool {
	return earliestSeq > 0 && fromSeq > earliestSeq
}

// sessionEventsBetween loads a contiguous seq range ascending. It chunks the
// query so a pathological window cannot allocate an unbounded slice.
func (s *Store) sessionEventsBetween(ctx context.Context, sessionID string, fromSeq, toSeq int64) ([]*waystationv2.ConversationEvent, error) {
	return sessionEventsBetweenQ(ctx, s.pool, sessionID, fromSeq, toSeq)
}

func sessionEventsBetweenQ(ctx context.Context, q queryer, sessionID string, fromSeq, toSeq int64) ([]*waystationv2.ConversationEvent, error) {
	if toSeq < fromSeq {
		return nil, nil
	}
	events := make([]*waystationv2.ConversationEvent, 0, sessionEventChunk)
	cursor := fromSeq - 1
	for cursor < toSeq {
		page, err := sessionEventsAfterQ(ctx, q, sessionID, cursor, toSeq, sessionEventChunk)
		if err != nil {
			return nil, err
		}
		if len(page) == 0 {
			break
		}
		events = append(events, page...)
		cursor = page[len(page)-1].GetSeq()
		if len(page) < sessionEventChunk {
			break
		}
	}
	return events, nil
}

// SessionEventsBeforeAligned returns one older page whose first event is a
// complete-turn boundary (turn/start). A raw seq page can start mid-turn, which
// would render a prompt-less answer after "Load earlier"; this expands the page
// backwards to the containing turn when that stays within the fetch cap, and
// otherwise advances the boundary to the next turn start (dropping the partial
// turn from this page while has_more stays true, so the next fetch sees it).
func (s *Store) SessionEventsBeforeAligned(ctx context.Context, sessionID string, beforeSeq int64, limit int) ([]*waystationv2.ConversationEvent, bool, error) {
	events, hasMore, err := s.SessionEventsBefore(ctx, sessionID, beforeSeq, limit)
	if err != nil || len(events) == 0 {
		return events, hasMore, err
	}
	if events[0].GetType() == eventTurnStart {
		return events, hasMore, nil
	}
	turnStart, err := s.sessionTurnStartAt(ctx, sessionID, events[0].GetSeq())
	if err != nil || turnStart <= 0 || turnStart >= events[0].GetSeq() {
		return events, hasMore, nil
	}
	prefix, err := s.sessionEventsBetween(ctx, sessionID, turnStart, events[0].GetSeq()-1)
	if err != nil {
		return events, hasMore, nil
	}
	if len(prefix)+len(events) <= sessionFetchMaxLimit {
		merged := make([]*waystationv2.ConversationEvent, 0, len(prefix)+len(events))
		merged = append(merged, prefix...)
		merged = append(merged, events...)
		return merged, hasMore, nil
	}
	// The complete turn does not fit: start at the next turn boundary instead
	// and leave the partial turn for the following (older) fetch.
	for index := 1; index < len(events); index++ {
		if events[index].GetType() == eventTurnStart {
			return events[index:], true, nil
		}
	}
	// A single pathological turn larger than the page cap: keep the raw page
	// rather than silently returning nothing.
	return events, hasMore, nil
}

// sessionTurnStartAt finds the start seq of the complete turn containing seq.
func (s *Store) sessionTurnStartAt(ctx context.Context, sessionID string, seq int64) (int64, error) {
	var start int64
	err := s.pool.QueryRow(ctx, `SELECT start_seq FROM session_turn_index
		WHERE session_id=$1 AND start_seq>0 AND start_seq<=$2 AND end_seq>=$2
		ORDER BY start_seq DESC LIMIT 1`, sessionID, seq).Scan(&start)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return start, err
}

// SessionRuntimeState reads the persisted runtime state and applies the TTL: a
// busy state whose owner stopped updating it degrades to "unknown" for readers
// instead of keeping a session running forever.
func (s *Store) SessionRuntimeState(ctx context.Context, sessionID string) (*waystationv2.RuntimeStatusFrame, error) {
	return s.sessionRuntimeStateAt(ctx, sessionID, time.Now().UTC(), runtimeStateTTL)
}

// SessionHasOpenTurn reports whether the durable event log still contains an
// open turn. The runtime frame is best-effort (it can lag or be lost when a
// command result is uncertain), so queue dispatch and steering use this durable
// fact to avoid treating a busy session as idle.
func (s *Store) SessionHasOpenTurn(ctx context.Context, sessionID string) (bool, error) {
	var open bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM session_turn_index WHERE session_id=$1 AND status='open'
	)`, sessionID).Scan(&open)
	return open, err
}

// sessionRuntimeStateAt is SessionRuntimeState with an injectable clock for
// tests.
func (s *Store) sessionRuntimeStateAt(ctx context.Context, sessionID string, now time.Time, ttl time.Duration) (*waystationv2.RuntimeStatusFrame, error) {
	var turnID, state, reason, source string
	var updated time.Time
	err := s.pool.QueryRow(ctx, `SELECT turn_id,state,reason,COALESCE(source,'connector'),updated_at FROM session_runtime WHERE session_id=$1`, sessionID).
		Scan(&turnID, &state, &reason, &source, &updated)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	frame := &waystationv2.RuntimeStatusFrame{
		SessionId:       sessionID,
		TurnId:          turnID,
		State:           state,
		Reason:          reason,
		UpdatedAtUnixMs: updated.UnixMilli(),
		Source:          source,
	}
	if strings.TrimSpace(frame.Source) == "" {
		frame.Source = "connector"
	}
	if ttl > 0 && eventExpiredRuntimeState(state) && now.Sub(updated) > ttl {
		frame.State = stateUnknown
		frame.Reason = "runtime_expired"
		frame.Source = "server"
	}
	return frame, nil
}

// UpsertSessionRuntime persists an authoritative runtime frame. Older frames
// are ignored so an out-of-order connector retry cannot roll the state back.
func (s *Store) UpsertSessionRuntime(ctx context.Context, frame *waystationv2.RuntimeStatusFrame) error {
	if frame == nil || strings.TrimSpace(frame.GetSessionId()) == "" {
		return errors.New("runtime frame session_id is required")
	}
	state := strings.TrimSpace(frame.GetState())
	if state == "" {
		state = stateUnknown
	}
	updated := frame.GetUpdatedAtUnixMs()
	if updated <= 0 {
		updated = time.Now().UnixMilli()
	}
	source := strings.TrimSpace(frame.GetSource())
	if source == "" {
		source = "connector"
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO session_runtime(session_id,turn_id,state,reason,updated_at,source)
		VALUES($1,$2,$3,$4,$5,$6)
		ON CONFLICT (session_id) DO UPDATE
		SET turn_id=EXCLUDED.turn_id, state=EXCLUDED.state, reason=EXCLUDED.reason, updated_at=EXCLUDED.updated_at, source=EXCLUDED.source
		WHERE session_runtime.updated_at <= EXCLUDED.updated_at
		   OR (EXCLUDED.source='connector' AND (
		        session_runtime.source='server'
		        OR (session_runtime.state='interrupted' AND session_runtime.reason='connector_disconnected')
		   ))`,
		frame.GetSessionId(), frame.GetTurnId(), state, frame.GetReason(), time.UnixMilli(updated).UTC(), source)
	return err
}

// DowngradeHostSessionsRuntime marks every busy session of one host as
// interrupted. It runs when a connector disconnects so a crashed host cannot
// leave sessions Deep diving forever.
func (s *Store) DowngradeHostSessionsRuntime(ctx context.Context, hostID, reason string) ([]string, error) {
	if strings.TrimSpace(hostID) == "" {
		return nil, nil
	}
	if strings.TrimSpace(reason) == "" {
		reason = "connector_disconnected"
	}
	rows, err := s.pool.Query(ctx, `UPDATE session_runtime r
		SET state=$2, reason=$3, updated_at=now(), source='server'
		FROM agent_sessions s
		WHERE r.session_id=s.id AND s.host_id=$1
		  AND r.state IN ('running','working','active','busy','streaming','in_progress','pending','waiting_approval','waiting_input')
		RETURNING r.session_id`, hostID, stateInterrupted, reason)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	sessions := []string{}
	for rows.Next() {
		var sessionID string
		if err := rows.Scan(&sessionID); err != nil {
			return nil, err
		}
		sessions = append(sessions, sessionID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return sessions, nil
}

// BusyHostRuntimeSessions lists the sessions of one host whose runtime state
// currently claims active work. The disconnect downgrade re-checks each session
// under its write lock before changing it.
func (s *Store) BusyHostRuntimeSessions(ctx context.Context, hostID string) ([]string, error) {
	if strings.TrimSpace(hostID) == "" {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT r.session_id
		FROM session_runtime r
		JOIN agent_sessions s ON s.id=r.session_id
		WHERE s.host_id=$1
		  AND r.state IN ('running','working','active','busy','streaming','in_progress','pending','waiting_approval','waiting_input')
		ORDER BY r.session_id`, hostID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	sessions := []string{}
	for rows.Next() {
		var sessionID string
		if err := rows.Scan(&sessionID); err != nil {
			return nil, err
		}
		sessions = append(sessions, sessionID)
	}
	return sessions, rows.Err()
}

// DowngradeSessionRuntime marks one busy session interrupted unconditionally
// using the server's clock. Connector-supplied timestamps cannot be trusted for
// disconnect comparisons (clock skew can leave sessions running); callers hold
// the session write lock and re-check that the host is still offline, so a
// reconnect that publishes a newer runtime is serialized after this update.
func (s *Store) DowngradeSessionRuntime(ctx context.Context, hostID, sessionID, reason string) (time.Time, bool, error) {
	if strings.TrimSpace(hostID) == "" || strings.TrimSpace(sessionID) == "" {
		return time.Time{}, false, nil
	}
	if strings.TrimSpace(reason) == "" {
		reason = "connector_disconnected"
	}
	updatedAt := time.Now().UTC()
	tag, err := s.pool.Exec(ctx, `UPDATE session_runtime r
		SET state=$3, reason=$4, updated_at=$5, source='server'
		FROM agent_sessions s
		WHERE r.session_id=s.id AND r.session_id=$1 AND s.host_id=$2
		  AND r.state IN ('running','working','active','busy','streaming','in_progress','pending','waiting_approval','waiting_input')`,
		sessionID, hostID, stateInterrupted, reason, updatedAt)
	if err != nil {
		return time.Time{}, false, err
	}
	return updatedAt, tag.RowsAffected() > 0, nil
}

// SessionEventsCount reports how many events the session log holds; used by
// tests and diagnostics.
func (s *Store) SessionEventsCount(ctx context.Context, sessionID string) (int64, error) {
	var count int64
	err := s.pool.QueryRow(ctx, `SELECT count(*) FROM session_events WHERE session_id=$1`, sessionID).Scan(&count)
	return count, err
}

// SessionEventSeqs returns the ordered seq list for tests that assert
// contiguity without relying on the payloads.
func (s *Store) SessionEventSeqs(ctx context.Context, sessionID string) ([]int64, error) {
	rows, err := s.pool.Query(ctx, `SELECT seq FROM session_events WHERE session_id=$1 ORDER BY seq ASC`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seqs := []int64{}
	for rows.Next() {
		var seq int64
		if err := rows.Scan(&seq); err != nil {
			return nil, err
		}
		seqs = append(seqs, seq)
	}
	return seqs, rows.Err()
}

// Compile-time guard that the generated v2 frame type stays proto.Message.
var _ proto.Message = (*waystationv2.ServerFrame)(nil)

// AppendServerSessionEvent appends one server-authored state event (queue_state,
// session_meta, ...) to a session log. The server owns seq assignment and the
// caller supplies a stable event_id (idempotent on retries); the returned event
// is the stored copy with its assigned seq. Callers broadcast it to session
// subscribers through the hub.
func (s *Store) AppendServerSessionEvent(ctx context.Context, sessionID string, event *waystationv2.ConversationEvent) (*waystationv2.ConversationEvent, bool, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, false, eventInvalid("", "session_id is required")
	}
	if event == nil || strings.TrimSpace(event.GetEventId()) == "" {
		return nil, false, eventInvalid("", "server event_id is required")
	}
	if err := validateConversationEvent(event); err != nil {
		return nil, false, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback(ctx)
	var latestSeq int64
	err = tx.QueryRow(ctx, `SELECT latest_seq FROM agent_sessions WHERE id=$1 FOR UPDATE`, sessionID).Scan(&latestSeq)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, ErrNotFound
	}
	if err != nil {
		return nil, false, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO session_event_coverage(session_id) VALUES($1) ON CONFLICT (session_id) DO NOTHING`, sessionID); err != nil {
		return nil, false, err
	}
	candidate := latestSeq + 1
	stored := proto.Clone(event).(*waystationv2.ConversationEvent)
	stored.Seq = candidate
	encoded, err := protojson.MarshalOptions{}.Marshal(stored)
	if err != nil {
		return nil, false, eventInvalid(event.GetEventId(), "could not encode event: %v", err)
	}
	if len(encoded) > maxEventBytes {
		return nil, false, fmt.Errorf("%w: event %q is %d bytes (limit %d)", ErrEventTooLarge, event.GetEventId(), len(encoded), maxEventBytes)
	}
	var assigned int64
	err = tx.QueryRow(ctx, `INSERT INTO session_events
		(session_id,seq,event_id,type,ts,turn_id,step_id,message_id,attempt_id,call_id,data,ignorable,source_ordinal)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
		ON CONFLICT (session_id,event_id) DO NOTHING
		RETURNING seq`,
		sessionID, candidate, stored.GetEventId(), stored.GetType(), time.UnixMilli(stored.GetTsUnixMs()).UTC(),
		stored.GetTurnId(), stored.GetStepId(), stored.GetMessageId(), stored.GetAttemptId(), stored.GetCallId(),
		encoded, stored.GetIgnorable(), stored.GetSourceOrdinal()).Scan(&assigned)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	stored.Seq = assigned
	if err := applySessionEventIndexTx(ctx, tx, sessionID, stored); err != nil {
		return nil, false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE agent_sessions
		SET latest_seq=$2,
		    earliest_seq=CASE WHEN earliest_seq=0 THEN $2 ELSE LEAST(earliest_seq,$2) END,
		    updated_at=now()
		WHERE id=$1`, sessionID, assigned); err != nil {
		return nil, false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE session_event_coverage
		SET earliest_seq=CASE WHEN earliest_seq=0 THEN $2 ELSE LEAST(earliest_seq,$2) END,
		    latest_seq=GREATEST(latest_seq,$2),
		    updated_at=now()
		WHERE session_id=$1`, sessionID, assigned); err != nil {
		return nil, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, false, err
	}
	return stored, false, nil
}

// SessionHasUnread reports whether the session log contains a non-state event
// newer than the shared read cursor. Queue/meta/runtime events update the
// replay cursor but must not make a session look unread.
func (s *Store) SessionHasUnread(ctx context.Context, sessionID string, lastReadSeq int64) (bool, error) {
	var unread bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM session_events e
		WHERE e.session_id=$1 AND e.seq>$2
		  AND e.type NOT IN ('queue_state','session_meta','runtime_state'))`, sessionID, lastReadSeq).Scan(&unread)
	return unread, err
}

// sanitizeEventJSON replaces escaped NUL code points. PostgreSQL JSONB rejects
// the JSON NUL escape ("unsupported Unicode escape sequence"), and native
// session payloads occasionally contain it. The replacement character preserves
// the event instead of rejecting the whole connector batch forever.
func sanitizeEventJSON(encoded []byte) []byte {
	if !bytes.Contains(encoded, []byte(`\u0000`)) {
		return encoded
	}
	return bytes.ReplaceAll(encoded, []byte(`\u0000`), []byte(`\uFFFD`))
}

// SessionTurnIDForSeq returns the id of the turn containing seq. It lets the
// server page history for clients that do not send an opaque cursor (older
// bundles): the boundary is the turn at the requested seq, not the current
// coverage floor, so the page ends exactly at earliest-1.
func (s *Store) SessionTurnIDForSeq(ctx context.Context, sessionID string, seq int64) (string, error) {
	if seq <= 0 {
		return "", nil
	}
	var turnID string
	err := s.pool.QueryRow(ctx, `SELECT turn_id FROM session_turn_index
		WHERE session_id=$1 AND start_seq>0 AND start_seq <= $2 AND (end_seq >= $2 OR end_seq = 0)
		ORDER BY start_seq DESC LIMIT 1`, sessionID, seq).Scan(&turnID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return turnID, err
}
