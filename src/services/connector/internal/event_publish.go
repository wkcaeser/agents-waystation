package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// eventBatchBytes bounds one EventBatch frame. The server read limit is
// 256 KiB; keeping batches below 200 KiB leaves room for the envelope.
const eventBatchBytes = 200 * 1024

// Session event converters. Each adapter owns the translation from its parsed
// native session into canonical events; the runtime only picks the converter by
// harness kind and never inspects payload semantics itself.
var sessionEventConverters = map[string]sessionEventConverter{
	"dsh":    dshSessionEvents,
	"codex":  codexSessionEvents,
	"claude": claudeSessionEvents,
	"acp":    acpSessionEvents,
	"mock":   mockSessionEvents,
}

// converterContext carries runtime state an adapter needs to shape the event
// stream (notably whether the trailing turn is still running).
type converterContext struct {
	Running     bool
	Interrupted bool
	// SuppressRunningAssistant defers a growing trailing assistant message while
	// a live run is in progress (see SynthOptions.SuppressRunningAssistant).
	SuppressRunningAssistant bool
	FallbackTS               int64
}

// sessionEventConverter translates one parsed native session into canonical
// events, ordered by native source order (the publisher sorts defensively).
type sessionEventConverter func(session *ParsedSession, ctx converterContext) ([]*EventDraft, error)

// sessionEventConverterFor returns the converter for one harness kind.
func sessionEventConverterFor(harnessKind string) sessionEventConverter {
	return sessionEventConverters[strings.ToLower(strings.TrimSpace(harnessKind))]
}

// buildSessionEventDrafts converts a parsed session into drafts and validates
// every event before anything reaches the wire.
func (r *Runtime) buildSessionEventDrafts(session *ParsedSession, forceInterrupted bool, holdRecent bool) ([]*EventDraft, error) {
	if session == nil {
		return nil, nil
	}
	// Codex can move a thread's history into SQLite and remove the rollout; fall
	// back to the projected items so the session is not materialized as empty.
	if len(session.Items) == 0 && strings.EqualFold(session.HarnessKind, "codex") {
		session = r.codexHistorySession(session)
	}
	dialect := firstNonEmpty(session.EventDialect, session.HarnessKind)
	converter := sessionEventConverterFor(dialect)
	if converter == nil {
		return nil, fmt.Errorf("no conversation event converter for dialect %q", dialect)
	}
	r.mu.Lock()
	running := r.running[session.SessionID] != nil
	transportRunning := running
	interrupted := r.interrupted[session.SessionID]
	targetUsers, pinnedInterrupt := r.interruptTarget[session.SessionID]
	r.mu.Unlock()
	// A Codex rollout whose last turn marker is task_started is still running.
	// The in-memory run is absent for a connector restart, for a session created
	// by another Codex client, and for a brand-new app-server session before its
	// id was registered; without the native marker any scan pass in that window
	// published turn/end before the rest of the turn arrived.
	if !interrupted && codexNativeTurnActive(session) {
		running = true
	}
	if !interrupted && r.claudeNativeTurnActive(session) {
		running = true
	}
	if forceInterrupted {
		interrupted = true
	}
	if interrupted {
		// A user stop must close the trailing turn even while the native marker
		// is still task_started; Codex appends turn_aborted shortly after.
		running = false
	}
	// The pending-stop marker must only close the turn the user actually stopped.
	// A stale scan can predate that turn's user item (then the marker must wait),
	// and a newer prompt can arrive after the stop (then the marker is stale).
	// Count user messages in a neutral first pass and compare with the count
	// captured when Stop arrived; only that exact trailing turn may be aborted.
	if interrupted && !forceInterrupted && pinnedInterrupt {
		neutral, err := converter(session, converterContext{Running: running, Interrupted: false, FallbackTS: session.UpdatedAtMS})
		if err != nil {
			return nil, err
		}
		users := countDraftsOfType(neutral, EventUserMessage)
		switch {
		case users == targetUsers:
			// same trailing user turn: apply the stop below
		case users < targetUsers:
			interrupted = false
		default:
			r.mu.Lock()
			delete(r.interrupted, session.SessionID)
			delete(r.interruptTarget, session.SessionID)
			r.mu.Unlock()
			interrupted = false
		}
	}
	r.mu.Lock()
	waitingSince, waiting := r.pendingReply[session.SessionID]
	if waiting && time.Since(waitingSince) > 3*time.Minute {
		delete(r.pendingReply, session.SessionID)
		waiting = false
	}
	r.mu.Unlock()
	// A streaming harness (DSH Web/ACP and other async adapters) returns from
	// the command before the assistant settlement exists; keep the trailing turn
	// open so an empty turn is not published as completed ahead of the answer.
	if waiting && !interrupted {
		running = true
	}
	suppressRunningAssistant := strings.EqualFold(dialect, "acp") && transportRunning
	drafts, err := converter(session, converterContext{
		Running: running, Interrupted: interrupted,
		SuppressRunningAssistant: suppressRunningAssistant,
		FallbackTS:               session.UpdatedAtMS,
	})
	if err != nil {
		return nil, err
	}
	// First-answer grace: a just-discovered session can be published by a
	// reconcile/backfill pass while the native harness is still generating its
	// first answer (Claude CLI writes the user item before the assistant one, and
	// the create command has no session id to arm pendingReply against yet).
	// Closing that empty turn as completed made the later settlement arrive after
	// turn/end. If the conversion closed a turn that has user input
	// but no assistant settlement yet and the native session changed within the
	// grace window, republish with the trailing turn held open; the next pass
	// with the settlement closes it normally.
	if !running && !interrupted && draftsClosedWithoutSettlement(drafts) && sessionRecentlyActive(session, 30*time.Second) {
		r.logger.Debug("holding first turn open until the assistant settlement arrives", "session", session.SessionID)
		drafts, err = converter(session, converterContext{Running: true, Interrupted: false, SuppressRunningAssistant: suppressRunningAssistant, FallbackTS: session.UpdatedAtMS})
		if err != nil {
			return nil, err
		}
	}
	// Stale-snapshot settle guard: publishes triggered by materialization/open
	// can use a scan snapshot that predates items the native harness is still
	// appending. Closing the trailing turn from such a snapshot would put later
	// assistant items after turn/end; hold the turn open for a short window and
	// let the next (fresh) publish settle it.
	if !running && !interrupted && holdRecent && draftsContainTurnEnd(drafts) && sessionRecentlyActive(session, 3*time.Second) {
		r.logger.Debug("holding recently active turn open for a fresh settle publish", "session", session.SessionID)
		drafts, err = converter(session, converterContext{Running: true, Interrupted: false, SuppressRunningAssistant: suppressRunningAssistant, FallbackTS: session.UpdatedAtMS})
		if err != nil {
			return nil, err
		}
	}
	if suppressRunningAssistant {
		// The trailing ACP assistant message is not durable yet, so neither are
		// step boundaries that would otherwise publish a step key that can still
		// be re-keyed when the native messageId arrives mid-stream.
		drafts = dropUnstableAssistantStepBoundaries(drafts, session)
		drafts = dropBoundaryOnlySteps(drafts)
	}
	SortEventDrafts(drafts)
	for _, draft := range drafts {
		if draft == nil || draft.Event == nil {
			return nil, errors.New("converter produced a nil event")
		}
		if err := ValidateEvent(draft.Event); err != nil {
			return nil, err
		}
	}
	return drafts, nil
}

func ordinalBase(raw string) string {
	raw = strings.TrimSpace(raw)
	if colon := strings.IndexByte(raw, ':'); colon > 0 {
		return strings.TrimSpace(raw[:colon])
	}
	return ""
}

// dropUnstableAssistantStepBoundaries suppresses step boundaries opened by an
// ACP assistant message whose native messageId/identity is not locked yet. The
// step can still be re-keyed mid-stream, so publishing its old positional step
// id would make the later native step/start conflict on the server.
func dropUnstableAssistantStepBoundaries(drafts []*EventDraft, session *ParsedSession) []*EventDraft {
	if session == nil || len(drafts) == 0 {
		return drafts
	}
	start := 0
	for index, item := range session.Items {
		if item.Kind != "message" {
			continue
		}
		var payload struct {
			Role string `json:"role"`
		}
		if json.Unmarshal(item.PayloadJSON, &payload) == nil && strings.EqualFold(strings.TrimSpace(payload.Role), "user") {
			start = index + 1
		}
	}
	unlocked := map[string]struct{}{}
	for _, item := range session.Items[start:] {
		if item.Kind != "message" {
			continue
		}
		var payload struct {
			Role           string `json:"role"`
			IdentityLocked bool   `json:"identityLocked"`
		}
		if json.Unmarshal(item.PayloadJSON, &payload) == nil &&
			strings.EqualFold(strings.TrimSpace(payload.Role), "assistant") && !payload.IdentityLocked {
			unlocked[stableOrdinal(int64(item.Ordinal))] = struct{}{}
		}
	}
	if len(unlocked) == 0 {
		return drafts
	}
	unstableSteps := map[string]bool{}
	for _, draft := range drafts {
		if draft == nil || draft.Event == nil || draft.Event.GetType() != EventStepStart {
			continue
		}
		if _, ok := unlocked[ordinalBase(draft.Event.GetSourceOrdinal())]; ok {
			if stepID := strings.TrimSpace(draft.Event.GetStepId()); stepID != "" {
				unstableSteps[stepID] = true
			}
		}
	}
	if len(unstableSteps) == 0 {
		return drafts
	}
	filtered := drafts[:0]
	for _, draft := range drafts {
		if draft != nil && draft.Event != nil {
			if typ := draft.Event.GetType(); typ == EventStepStart || typ == EventStepEnd {
				if unstableSteps[strings.TrimSpace(draft.Event.GetStepId())] {
					continue
				}
			}
		}
		filtered = append(filtered, draft)
	}
	return filtered
}

// dropBoundaryOnlySteps removes step/start and step/end events that have no
// durable member event in the same draft batch. It is used for an active ACP
// assistant message whose trailing step is intentionally held back until its
// final settlement; steps containing tool or other member events keep their
// boundaries.
func dropBoundaryOnlySteps(drafts []*EventDraft) []*EventDraft {
	if len(drafts) == 0 {
		return drafts
	}
	members := map[string]int{}
	for _, draft := range drafts {
		if draft == nil || draft.Event == nil {
			continue
		}
		switch draft.Event.GetType() {
		case EventStepStart, EventStepEnd, EventTurnStart, EventTurnEnd:
			continue
		}
		if stepID := strings.TrimSpace(draft.Event.GetStepId()); stepID != "" {
			members[stepID]++
		}
	}
	filtered := drafts[:0]
	for _, draft := range drafts {
		if draft == nil || draft.Event == nil {
			filtered = append(filtered, draft)
			continue
		}
		if typ := draft.Event.GetType(); typ == EventStepStart || typ == EventStepEnd {
			if members[strings.TrimSpace(draft.Event.GetStepId())] == 0 {
				continue
			}
		}
		filtered = append(filtered, draft)
	}
	return filtered
}

// clampDraftTimestamps keeps a publish batch monotonic in time: a draft whose ts
// is older than the previously published event is raised to the last timestamp.
// Event identity does not include ts, so raising it cannot change deduplication.
func clampDraftTimestamps(drafts []*EventDraft, lastTS int64) int64 {
	for _, draft := range drafts {
		if draft == nil || draft.Event == nil {
			continue
		}
		ts := draft.Event.GetTsUnixMs()
		if ts < lastTS {
			draft.Event.TsUnixMs = lastTS
			continue
		}
		if ts > lastTS {
			lastTS = ts
		}
	}
	return lastTS
}

// draftsContainTurnEnd reports whether this batch would close a turn.
func draftsContainTurnEnd(drafts []*EventDraft) bool {
	for _, draft := range drafts {
		if draft != nil && draft.Event != nil && draft.Event.GetType() == EventTurnEnd {
			return true
		}
	}
	return false
}

// publishAfterSettleFollowUp closes the turn opened for an async settlement.
// It refreshes the scan first so a batch built from a just-finished run sees
// every native item that was appended after the previous scan snapshot.
func (r *Runtime) publishAfterSettleFollowUp(sessionID string) {
	if scan, err := r.scanAll(context.Background()); err == nil {
		r.mu.Lock()
		r.scan = scan
		r.mu.Unlock()
	}
	// Persist the closing batch in the durable outbox even when no Server
	// connection is currently up (a reconnect may still be in progress after
	// the prompt settled); the next flush delivers it.
	r.publishSessionEvents(context.Background(), r.currentPeer(), sessionID, publishOptions{Final: true, SettledFollowUp: true, Source: "settle-followup"})
}

// countDraftsOfType counts drafts of one event type.
func countDraftsOfType(drafts []*EventDraft, eventType string) int {
	count := 0
	for _, draft := range drafts {
		if draft != nil && draft.Event != nil && draft.Event.GetType() == eventType {
			count++
		}
	}
	return count
}

// draftsClosedWithoutSettlement reports whether a conversion batch contains a
// user message but no assistant settlement at all (a first answer still pending).
func draftsClosedWithoutSettlement(drafts []*EventDraft) bool {
	hasUser, hasAssistant := false, false
	for _, draft := range drafts {
		if draft == nil || draft.Event == nil {
			continue
		}
		switch draft.Event.GetType() {
		case EventUserMessage:
			hasUser = true
		case EventAssistantMessage:
			hasAssistant = true
		}
	}
	return hasUser && !hasAssistant
}

// sessionRecentlyActive reports whether the native session changed within window.
func sessionRecentlyActive(session *ParsedSession, window time.Duration) bool {
	if session == nil || session.UpdatedAtMS <= 0 {
		return false
	}
	updated := time.UnixMilli(session.UpdatedAtMS)
	return time.Since(updated) <= window
}

// maxNativeOpenTurnAge bounds how long a Codex rollout with an unmatched
// task_started may pin a session in the running state when this Connector does
// not own an in-memory run. Codex writes task_complete or turn_aborted for
// every normal end, so an older marker belongs to a crashed/killed process
// (including this Connector's own app-server child, which dies with it) and
// must not keep the UI in Running forever. Turns owned by this Connector are
// protected by r.running for their whole lifetime, however long that is.
const maxNativeOpenTurnAge = 10 * time.Minute

// maxDSHNativeOpenTurnAge bounds the DSH Web fallback used when a command
// result is lost while the native DSH turn keeps running. DSH turns can run
// longer than a Codex rollout, and the scanner refreshes UpdatedAtMS on every
// appended event, so allow a wider window before treating the open marker as
// stale.
const maxDSHNativeOpenTurnAge = 30 * time.Minute

// codexNativeTurnActive reports whether the native Codex rollout itself says a
// turn is still open and that marker is recent enough to trust.
func codexNativeTurnActive(session *ParsedSession) bool {
	if session == nil || !session.NativeTurnOpen || !strings.EqualFold(session.HarnessKind, "codex") {
		return false
	}
	if session.UpdatedAtMS <= 0 {
		return false
	}
	return time.Since(time.UnixMilli(session.UpdatedAtMS)) <= maxNativeOpenTurnAge
}

// dshNativeTurnActive reports whether a DSH transcript still ends inside an
// open turn. A lost/uncertain session.send result must not publish the session
// as idle/error while that native turn is still running, otherwise the Server
// dispatches the next queued prompt into the already-busy Host.
func dshNativeTurnActive(session *ParsedSession) bool {
	if session == nil || !session.NativeTurnOpen || !strings.EqualFold(session.HarnessKind, "dsh") {
		return false
	}
	if session.UpdatedAtMS <= 0 {
		return false
	}
	return time.Since(time.UnixMilli(session.UpdatedAtMS)) <= maxDSHNativeOpenTurnAge
}

// publishOptions controls one event publication pass.
type publishOptions struct {
	// Backfill sends a requested older range regardless of the local published
	// set; the server de-duplicates by event_id.
	Backfill bool
	// BeforeOrdinal is the exclusive native ordering bound for a backfill.
	BeforeOrdinal string
	// TargetTurns limits a backfill to the last N complete turns under the
	// bound (0 means the whole range).
	TargetTurns int
	// MaxEvents bounds the number of events in one pass (0 means no bound).
	MaxEvents int
	// ClaimNativeStart marks the batch as reaching the native session start so
	// the server can mark backfill complete.
	ClaimNativeStart bool
	// Materialization marks the tail materialization of an empty server window.
	// The server persists it as the window and does not broadcast it as live
	// events.
	Materialization bool
	// Final marks the batch as reaching the current native tail.
	Final bool
	// SettledFollowUp is set on the second publish that closes the turn after an
	// asynchronously streamed assistant settlement was observed; it prevents a
	// recursion loop.
	SettledFollowUp bool
	// Source labels which path called publish for debug/observability.
	Source string
	// ForceInterrupted closes the trailing turn as aborted even when the
	// pending-stop marker was already consumed by a concurrent settle publish.
	// The send command sets it from the adapter's own "interrupted" result so a
	// stop can never be published as a completed turn.
	ForceInterrupted bool
}

// noteInterruptSettled clears the pending user-stop marker only when this
// publish actually closed the trailing turn with reason=aborted. Clearing it on
// every publish lost the stop when a concurrent live publish (which keeps the
// turn open) observed the flag first; the later settle publish then closed the
// turn as completed and the UI showed "Completed" instead of "Stopped".
func (r *Runtime) noteInterruptSettled(sessionID string, events []*waystationv2.ConversationEvent) {
	closedAborted := false
	for _, event := range events {
		if event == nil || event.GetType() != EventTurnEnd {
			continue
		}
		if event.GetBody().GetTurnEnd().GetReason() == TurnReasonAborted {
			closedAborted = true
			break
		}
	}
	if !closedAborted {
		return
	}
	r.mu.Lock()
	delete(r.interrupted, sessionID)
	delete(r.interruptTarget, sessionID)
	// A stopped turn will never receive the awaited settlement; drop the pending
	// reply marker with it so a later publish cannot force it back open.
	delete(r.pendingReply, sessionID)
	r.mu.Unlock()
}

// publishSessionEvents converts one parsed session into canonical events,
// uploads image assets, and enqueues them into the durable v2 outbox.
func (r *Runtime) publishSessionEvents(ctx context.Context, peer *wsPeer, sessionID string, opts publishOptions) bool {
	published, _ := r.publishSessionEventsResult(ctx, peer, sessionID, opts)
	return published
}

// publishSessionEventsResult also reports how many EventBatch frames were
// successfully persisted/enqueued; materialization fallbacks use zero chunks to
// decide whether a Final marker is still required.
func (r *Runtime) publishSessionEventsResult(ctx context.Context, peer *wsPeer, sessionID string, opts publishOptions) (bool, int) {
	// Serialize per session: the pending client-message correlation is a
	// read-modify-write across the build/filter/enqueue steps, including asset
	// uploads. Different sessions publish independently.
	unlock := r.lockSessionPublish(sessionID)
	defer unlock()
	r.mu.Lock()
	session := r.scan.ByID[sessionID]
	r.mu.Unlock()
	if session == nil {
		return false, 0
	}
	holdRecent := opts.Backfill || opts.Source == "event-runtime" || opts.Source == "backfill"
	drafts, err := r.buildSessionEventDrafts(session, opts.ForceInterrupted, holdRecent)
	if err != nil {
		r.logger.Warn("build conversation events", "session", sessionID, "harness", session.HarnessKind, "error", err)
		return false, 0
	}
	if len(drafts) == 0 {
		return false, 0
	}
	selected, atNativeStart := selectEventDrafts(drafts, opts)
	if len(selected) == 0 {
		r.logger.Debug("v2 publish skipped: no selected drafts", "session", sessionID)
		return false, 0
	}
	// A normal (non-backfill) publish can claim native start only when this
	// batch actually carries the whole native snapshot from item one. Once the
	// published filter has dropped old already-sent events, a normal batch is a
	// tail delta: claiming native start there would clear the Server's
	// "older history exists" state after retention evicted old turns.
	claimNativeStart := opts.ClaimNativeStart
	completeDrafts := atNativeStart && len(selected) == len(drafts)
	if opts.Backfill {
		// A backfill republishes history for server-side gap recovery, so it
		// must not filter already-published events; it may still bind the rpc id
		// of a live send whose user event is included in this snapshot.
		r.applyPendingClientMessages(sessionID, selected)
		if len(selected) == 0 {
			r.logger.Debug("v2 publish skipped: no selected drafts", "session", sessionID)
			return false, 0
		}
	} else {
		selected = r.correlateAndFilter(sessionID, selected)
		if len(selected) == 0 {
			r.logger.Debug("v2 publish skipped: all drafts already published", "session", sessionID)
			return false, 0
		}
	}
	if !opts.Backfill && !opts.Materialization && completeDrafts && len(selected) == len(drafts) {
		switch strings.ToLower(strings.TrimSpace(firstNonEmpty(session.EventDialect, session.HarnessKind))) {
		case "claude", "codex", "dsh", "mock":
			claimNativeStart = true
		}
	}
	if !opts.Backfill {
		// Native/synthesized timestamp order normally matches item order, but a
		// multi-part mock/approval run can append items out of timestamp order; the
		// durable surface must never step backwards in time with seq.
		r.mu.Lock()
		lastTS := r.lastPublishedTS[sessionID]
		r.mu.Unlock()
		lastTS = clampDraftTimestamps(selected, lastTS)
		r.mu.Lock()
		if lastTS > r.lastPublishedTS[sessionID] {
			r.lastPublishedTS[sessionID] = lastTS
		}
		r.mu.Unlock()
	}
	r.mu.Lock()
	waitingForReply := !r.pendingReply[sessionID].IsZero()
	runningNow := r.running[sessionID] != nil
	interruptedNow := r.interrupted[sessionID]
	r.mu.Unlock()
	resolved, err := r.resolveEventAssets(ctx, sessionID, selected)
	if err != nil {
		r.logger.Warn("resolve event assets", "session", sessionID, "error", err)
		return false, 0
	}
	if len(resolved) == 0 {
		return false, 0
	}
	chunks := chunkConversationEvents(resolved, eventBatchBytes)
	if len(chunks) == 0 {
		return false, 0
	}
	r.logger.Debug("v2 publish", "session", sessionID, "drafts", len(drafts), "events", len(resolved), "chunks", len(chunks))
	highest := ""
	for _, event := range resolved {
		ordinal := strings.TrimSpace(event.GetSourceOrdinal())
		if ordinal > highest {
			highest = ordinal
		}
	}
	published := make([]PublishedEvent, 0, len(resolved))
	enqueued := 0
	finalBatch := opts.Final || opts.Materialization
	for index, chunk := range chunks {
		batchID := uuid.Must(uuid.NewV7()).String()
		frame := &waystationv2.ConnectorFrame{
			BatchId: batchID,
			Body: &waystationv2.ConnectorFrame_Events{Events: &waystationv2.EventBatch{
				SessionId:           sessionID,
				Events:              chunk,
				Final:               index == len(chunks)-1 && finalBatch,
				LatestSourceOrdinal: chunk[len(chunk)-1].GetSourceOrdinal(),
				AtNativeStart:       index == 0 && claimNativeStart && atNativeStart,
				Materialization:     opts.Materialization,
			}},
		}
		if err := r.enqueueDurable(peer, "event_batch", sessionID, frame); err != nil {
			r.logger.Error("persist conversation event batch", "session", sessionID, "error", err)
			return false, enqueued
		}
		enqueued++
		for _, event := range chunk {
			published = append(published, PublishedEvent{EventID: event.GetEventId(), SourceOrdinal: event.GetSourceOrdinal()})
		}
	}
	if r.logger != nil {
		types := make([]string, 0, len(resolved))
		for _, event := range resolved {
			types = append(types, event.GetType()+":"+event.GetEventId())
		}
		r.logger.Debug("publish pass", "source", opts.Source, "session", sessionID,
			"running", runningNow, "pending", waitingForReply, "interrupted", interruptedNow,
			"backfill", opts.Backfill, "followup", opts.SettledFollowUp, "types", types)
	}
	settled := false
	for _, event := range resolved {
		if event.GetType() == EventAssistantMessage {
			settled = true
			break
		}
	}
	if settled && waitingForReply && !opts.SettledFollowUp {
		r.mu.Lock()
		delete(r.pendingReply, sessionID)
		r.mu.Unlock()
		// The turn was published open so the settlement is visible; publish once
		// more with the marker cleared to add step/end + turn/end. Re-scan first:
		// the run can finish right after the settlement item is appended, and
		// closing from the previous scan snapshot would put the remaining items
		// (for example the last multi-part approval message) after turn/end.
		r.goBackground(func() { r.publishAfterSettleFollowUp(sessionID) })
	}
	r.noteInterruptSettled(sessionID, resolved)
	if err := r.index.MarkPublishedEvents(sessionID, published); err != nil {
		r.logger.Warn("mark published conversation events", "session", sessionID, "error", err)
	}
	earliest := strings.TrimSpace(resolved[0].GetSourceOrdinal())
	coverage := EventCoverage{SessionID: sessionID, EarliestOrdinal: earliest, HighestOrdinal: highest}
	if claimNativeStart && atNativeStart {
		coverage.BackfillComplete = true
	}
	if err := r.index.SaveEventCoverage(coverage); err != nil {
		r.logger.Warn("save event coverage", "session", sessionID, "error", err)
	}
	r.mu.Lock()
	if r.publishedIDs[sessionID] == nil {
		r.publishedIDs[sessionID] = map[string]struct{}{}
	}
	for _, event := range published {
		r.publishedIDs[sessionID][event.EventID] = struct{}{}
	}
	if opts.Backfill {
		r.activeEventSessions[sessionID] = true
	}
	r.mu.Unlock()
	return true, enqueued
}

// selectEventDrafts picks the wired events for one pass. Backfill limits to the
// requested ordinal/turn range; normal passes send every event and let
// filterNewEventDrafts drop already published ids.
func selectEventDrafts(drafts []*EventDraft, opts publishOptions) ([]*EventDraft, bool) {
	if len(drafts) == 0 {
		return nil, false
	}
	atNativeStart := true
	selected := drafts
	if opts.Backfill {
		before := strings.TrimSpace(opts.BeforeOrdinal)
		if before != "" {
			cut := len(drafts)
			for index, draft := range drafts {
				if strings.TrimSpace(draft.Event.GetSourceOrdinal()) >= before {
					cut = index
					break
				}
			}
			selected = drafts[:cut]
			atNativeStart = false
		}
		if opts.TargetTurns > 0 {
			selected, atNativeStart = limitDraftsToCompleteTurns(selected, opts.TargetTurns, atNativeStart)
		}
	}
	if opts.MaxEvents > 0 && len(selected) > opts.MaxEvents {
		selected = selected[len(selected)-opts.MaxEvents:]
		atNativeStart = false
	}
	if len(selected) == 0 {
		return nil, atNativeStart
	}
	return selected, atNativeStart
}

// limitDraftsToCompleteTurns trims a draft slice to the last complete turns.
// A complete turn starts at a turn/start event; the trailing partial turn is
// kept only when it already starts inside the slice (it is the live turn).
func limitDraftsToCompleteTurns(drafts []*EventDraft, turns int, atNativeStart bool) ([]*EventDraft, bool) {
	if turns <= 0 {
		return drafts, atNativeStart
	}
	starts := make([]int, 0, turns+1)
	for index, draft := range drafts {
		if draft.Event.GetType() == EventTurnStart {
			starts = append(starts, index)
		}
	}
	if len(starts) == 0 {
		return drafts, atNativeStart
	}
	last := len(starts) - 1
	trailingOpen := true
	for index := starts[last]; index < len(drafts); index++ {
		if drafts[index].Event.GetType() == EventTurnEnd {
			trailingOpen = false
			break
		}
	}
	keepFrom := starts[last]
	keptComplete := 0
	for index := last - 1; index >= 0; index-- {
		keepFrom = starts[index]
		keptComplete++
		if keptComplete == turns {
			break
		}
	}
	// A trailing open turn is not one of the complete turns: keep it plus the
	// requested newest complete turns (for example two complete turns + the
	// live turn). When the final turn is already complete, it counts normally.
	if !trailingOpen {
		keepFrom = starts[last]
		keptComplete = 0
		for index := last; index >= 0; index-- {
			keepFrom = starts[index]
			keptComplete++
			if keptComplete == turns {
				break
			}
		}
	}
	if keepFrom <= starts[0] {
		return drafts, atNativeStart
	}
	return drafts[keepFrom:], false
}

// filterNewEventDrafts drops events already recorded in the local published
// index. The cache is loaded from SQLite on first use per session.
func (r *Runtime) filterNewEventDrafts(sessionID string, drafts []*EventDraft) []*EventDraft {
	published := r.publishedEventIDs(sessionID)
	filtered := make([]*EventDraft, 0, len(drafts))
	for _, draft := range drafts {
		if _, ok := published[draft.Event.GetEventId()]; ok {
			continue
		}
		filtered = append(filtered, draft)
	}
	return filtered
}

// publishedEventIDs returns the cached set of event ids the connector already
// enqueued for this session, loading it from the durable index on first use.
func (r *Runtime) publishedEventIDs(sessionID string) map[string]struct{} {
	r.mu.Lock()
	published := r.publishedIDs[sessionID]
	r.mu.Unlock()
	if published != nil {
		return published
	}
	loaded, err := r.index.PublishedEventIDs(sessionID)
	if err != nil {
		r.logger.Warn("load published conversation events", "session", sessionID, "error", err)
		return nil
	}
	r.mu.Lock()
	if r.publishedIDs[sessionID] == nil {
		r.publishedIDs[sessionID] = loaded
	}
	published = r.publishedIDs[sessionID]
	r.mu.Unlock()
	return published
}

// correlateAndFilter drops already-published drafts FIRST and only then binds
// pending client-message ids to the remaining user messages. Correlating before
// de-duplication let an already-published older user message consume the id of a
// new send (drafts are built from the whole native session); the new event then
// fell back to its own event id as rpcId and the client's optimistic bubble was
// never retired, leaving a duplicate user bubble after a reconnect.
func (r *Runtime) correlateAndFilter(sessionID string, drafts []*EventDraft) []*EventDraft {
	filtered := r.filterNewEventDrafts(sessionID, drafts)
	if len(filtered) == 0 {
		return filtered
	}
	r.applyPendingClientMessages(sessionID, filtered)
	return filtered
}

// resolveEventAssets uploads image bytes for drafts that carry local paths and
// returns wire-ready events. An upload failure keeps the event but degrades the
// block to a placeholder reference so a broken native image can never block a
// whole session.
func (r *Runtime) resolveEventAssets(ctx context.Context, sessionID string, drafts []*EventDraft) ([]*waystationv2.ConversationEvent, error) {
	events := make([]*waystationv2.ConversationEvent, 0, len(drafts))
	for _, draft := range drafts {
		if len(draft.LocalAssets) > 0 {
			if err := r.applyLocalAssets(ctx, sessionID, draft); err != nil {
				r.logger.Warn("upload conversation event asset", "session", sessionID, "event", draft.Event.GetEventId(), "error", err)
			}
		}
		events = append(events, draft.Event)
	}
	return events, nil
}

// applyLocalAssets uploads the image blocks of one draft and fills their asset
// ids. Blocks whose upload fails are degraded, never dropped.
func (r *Runtime) applyLocalAssets(ctx context.Context, sessionID string, draft *EventDraft) error {
	blocks := eventContentBlocks(draft.Event)
	for index, path := range draft.LocalAssets {
		if index < 0 || index >= len(blocks) {
			continue
		}
		block := blocks[index]
		image := block.GetImage()
		if image == nil || image.GetAsset() == nil {
			continue
		}
		if image.GetAsset().GetAssetId() != "" {
			continue
		}
		if r.index != nil {
			if descriptor, ok := r.index.AttachmentProvenance(path); ok {
				asset := image.Asset
				asset.AssetId = descriptor.ID
				if strings.TrimSpace(asset.Name) == "" {
					asset.Name = descriptor.Name
				}
				if strings.TrimSpace(asset.Mime) == "" {
					asset.Mime = descriptor.MIME
				}
				if asset.Size == 0 {
					asset.Size = descriptor.Size
				}
				if strings.TrimSpace(asset.Sha256) == "" {
					asset.Sha256 = descriptor.SHA256
				}
				if asset.Width == 0 && descriptor.Width > 0 {
					asset.Width = uint32(descriptor.Width)
				}
				if asset.Height == 0 && descriptor.Height > 0 {
					asset.Height = uint32(descriptor.Height)
				}
				continue
			}
		}
		if !r.assetUploader.enabled() {
			image.Asset.Name = fallbackAssetName(image.Asset)
			continue
		}
		uploaded, err := r.assetUploader.uploadPath(ctx, sessionID, path)
		if err != nil {
			image.Asset.Name = fallbackAssetName(image.Asset)
			if image.GetAlt() == "" {
				image.Alt = "图片暂时不可用"
			}
			continue
		}
		if r.index != nil {
			if err := r.index.SaveAttachmentProvenance(path, uploaded.Asset.descriptor(), uploaded.FileSize, uploaded.FileMTimeNS); err != nil {
				r.logger.Warn("persist image attachment provenance", "session", sessionID, "error", err)
			}
		}
		asset := image.Asset
		asset.AssetId = uploaded.Asset.ID
		asset.Name = uploaded.Asset.Name
		asset.Mime = uploaded.Asset.MIME
		asset.Size = uploaded.Asset.Size
		asset.Sha256 = uploaded.Asset.SHA256
		if uploaded.Asset.Width > 0 {
			asset.Width = uint32(uploaded.Asset.Width)
		}
		if uploaded.Asset.Height > 0 {
			asset.Height = uint32(uploaded.Asset.Height)
		}
	}
	return nil
}

func fallbackAssetName(asset *waystationv2.AssetRef) string {
	if asset == nil {
		return "image"
	}
	if strings.TrimSpace(asset.Name) != "" {
		return asset.Name
	}
	return "image"
}

// eventContentBlocks exposes the content blocks of the message-like events so
// the asset resolver can address them by index.
func eventContentBlocks(event *waystationv2.ConversationEvent) []*waystationv2.ContentBlock {
	switch body := event.GetBody().GetEvent().(type) {
	case *waystationv2.EventBody_UserMessage:
		return body.UserMessage.GetContent()
	case *waystationv2.EventBody_AssistantMessage:
		return body.AssistantMessage.GetContent()
	case *waystationv2.EventBody_ToolResult:
		return body.ToolResult.GetContent()
	case *waystationv2.EventBody_ToolCall:
		return nil
	default:
		return nil
	}
}

// chunkConversationEvents splits events into frames below maxBytes. A single
// oversized event is rejected by ValidateEvent earlier, so a chunk always makes
// progress.
func chunkConversationEvents(events []*waystationv2.ConversationEvent, maxBytes int) [][]*waystationv2.ConversationEvent {
	if len(events) == 0 {
		return nil
	}
	chunks := make([][]*waystationv2.ConversationEvent, 0, 1)
	current := make([]*waystationv2.ConversationEvent, 0, len(events))
	size := 0
	for _, event := range events {
		encoded, err := proto.Marshal(event)
		eventSize := len(encoded)
		if err != nil {
			continue
		}
		if len(current) > 0 && size+eventSize > maxBytes {
			chunks = append(chunks, current)
			current = make([]*waystationv2.ConversationEvent, 0, len(events))
			size = 0
		}
		current = append(current, event)
		size += eventSize
	}
	if len(current) > 0 {
		chunks = append(chunks, current)
	}
	return chunks
}

// enqueueDurable persists a v2 frame in the SQLite outbox before handing it to
// the writer, so a crash or disconnect cannot lose events.
func isTransientDeltaFrame(frame *waystationv2.ConnectorFrame) bool {
	if frame == nil {
		return false
	}
	if frame.GetTransientDelta() != nil {
		return true
	}
	batch := frame.GetEvents()
	if batch == nil || len(batch.GetEvents()) == 0 {
		return false
	}
	for _, event := range batch.GetEvents() {
		if event.GetType() != EventAssistantDelta {
			return false
		}
	}
	return true
}

func (r *Runtime) enqueueDurable(peer *wsPeer, kind, sessionID string, frame *waystationv2.ConnectorFrame) error {
	if frame.GetBatchId() == "" {
		frame.BatchId = uuid.Must(uuid.NewV7()).String()
	}
	payload, err := proto.Marshal(frame)
	if err != nil {
		return err
	}
	if err := r.index.EnqueueOutbox(OutboxRecord{
		ID: frame.GetBatchId(), Kind: kind, SessionID: sessionID,
		Payload: payload, CreatedAtMS: nowMS(),
	}); err != nil {
		return err
	}
	// EnqueueOutbox may trim old rows under the outbox limits. Drop retry
	// entries whose durable row disappeared so a dead retry cannot keep
	// blocking the session.
	r.pruneStaleOutboxRetries()
	r.pruneOutboxResyncState()
	isEventFrame := frame.GetEvents() != nil || frame.GetTransientDelta() != nil
	isEvent := kind == "event_batch" && !isTransientDeltaFrame(frame)
	materialization := frame.GetEvents() != nil && frame.GetEvents().GetMaterialization()
	r.mu.Lock()
	if sessionID != "" && isEvent && materialization && r.outboxResyncPending[sessionID] && r.outboxResyncPublishing[sessionID] {
		if r.outboxResyncBatches == nil {
			r.outboxResyncBatches = map[string]string{}
		}
		r.outboxResyncBatches[frame.GetBatchId()] = sessionID
	}
	currentPeer := r.peer
	if peer == nil || peer != currentPeer {
		// Offline or a completed command from a previous connection: leave the
		// row for the current connection's flush instead of marking it in-flight
		// against a dead peer that can never produce an ack. Mark the session as
		// backlogged so a newer live frame cannot overtake this durable row.
		if sessionID != "" {
			if r.outboxBacklog == nil {
				r.outboxBacklog = map[string]bool{}
			}
			r.outboxBacklog[sessionID] = true
		}
		r.mu.Unlock()
		r.signalOutboxFlush()
		return nil
	}
	// While a batch of this session is waiting for a retry backoff, a newer
	// live frame must not overtake it. Event batches are also serialized to at
	// most one unacked head per session so a later chunk cannot be accepted
	// ahead of a server_busy-rejected chunk.
	blocked := false
	metadataKind := sessionID == "" && outboxMetadataKind(kind)
	if metadataKind {
		inflight := r.outboxInflightMetadata[kind]
		if (inflight != "" && inflight != frame.GetBatchId()) || r.outboxMetadataBlockedLocked(kind) {
			blocked = true
		}
	}
	if sessionID != "" {
		resyncPending := r.outboxResyncPending[sessionID]
		switch {
		case resyncPending && isEvent && materialization:
			// A full-window resync may be sent while the session is held, but
			// still honors the one-unacked-event-head ordering barrier.
			if r.outboxResyncAborted[sessionID] {
				blocked = true
			} else {
				side := r.outboxInflightEvents[sessionID]
				blocked = side != "" && side != frame.GetBatchId()
			}
		case resyncPending && isEventFrame:
			// Hold later live event/delta frames until the resync replay has
			// been durably enqueued and accepted.
			blocked = true
		default:
			blocked = r.outboxSessionBlockedLocked(sessionID) || r.outboxBacklog[sessionID]
			if !blocked && isEvent {
				side := r.outboxInflightEvents[sessionID]
				blocked = side != "" && side != frame.GetBatchId()
			}
		}
	}
	if !blocked {
		r.outboxPending[frame.GetBatchId()] = struct{}{}
		if metadataKind {
			if r.outboxInflightMetadata == nil {
				r.outboxInflightMetadata = map[string]string{}
			}
			r.outboxInflightMetadata[kind] = frame.GetBatchId()
		}
		if isEvent && sessionID != "" {
			if r.outboxInflightEvents == nil {
				r.outboxInflightEvents = map[string]string{}
			}
			r.outboxInflightEvents[sessionID] = frame.GetBatchId()
		}
	} else if sessionID != "" {
		r.outboxBacklog[sessionID] = true
	}
	hook := r.outboxOnEnqueued
	r.mu.Unlock()
	if !blocked {
		peer.enqueue(frame)
		if hook != nil {
			hook(frame.GetBatchId())
		}
	}
	return nil
}

func (r *Runtime) clearOutboxInflightLocked(batchID string) {
	for sessionID, inflight := range r.outboxInflightEvents {
		if inflight == batchID {
			delete(r.outboxInflightEvents, sessionID)
		}
	}
}

// signalOutboxFlush wakes the per-connection outbox loop after an ack resolves
// the current session head; the next durable batch can then be sent promptly.
func (r *Runtime) signalOutboxFlush() {
	if r == nil || r.outboxWake == nil {
		return
	}
	select {
	case r.outboxWake <- struct{}{}:
	default:
	}
}

// outboxRetryEntry tracks one durable outbox record rejected with a retryable
// code. Attempts drives the exponential backoff.
type outboxRetryEntry struct {
	SessionID string
	Kind      string
	Attempts  int
	NextAt    time.Time
}

func outboxMetadataKind(kind string) bool {
	return kind == "harnesses" || kind == "sessions"
}

func (r *Runtime) outboxMetadataBlockedLocked(kind string) bool {
	for _, entry := range r.outboxRetries {
		if entry.Kind == kind {
			return true
		}
	}
	return false
}

func (r *Runtime) clearOutboxInflightMetadataLocked(batchID string) {
	for kind, pending := range r.outboxInflightMetadata {
		if pending == batchID {
			delete(r.outboxInflightMetadata, kind)
		}
	}
}

var (
	outboxRetryBaseDelay = 500 * time.Millisecond
	outboxRetryMaxDelay  = 30 * time.Second
)

func outboxRetryDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	delay := outboxRetryBaseDelay
	for i := 1; i < attempt; i++ {
		delay *= 2
		if delay >= outboxRetryMaxDelay {
			return outboxRetryMaxDelay
		}
	}
	if delay > outboxRetryMaxDelay {
		delay = outboxRetryMaxDelay
	}
	return delay
}

// outboxRetryableAckCode reports whether a rejected ack is transient. The
// server's ingest worker rejects with server_busy when its per-session queue is
// full; that batch stays durable and must be retried, not parked until the next
// reconnect. Other rejections (for example event_too_large) are permanent and
// keep the record out of rotation.
func outboxRetryableAckCode(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "server_busy", "retryable", "internal", "unavailable", "overloaded", "timeout", "deadline_exceeded", "upsert_failed":
		return true
	default:
		return false
	}
}

func (r *Runtime) outboxHasResyncBatchLocked(sessionID string) bool {
	for _, pendingSession := range r.outboxResyncBatches {
		if pendingSession == sessionID {
			return true
		}
	}
	return false
}

// outboxSessionBlockedLocked reports whether any batch of the session is in
// retry backoff. Caller holds r.mu.
func (r *Runtime) outboxSessionBlockedLocked(sessionID string) bool {
	for _, entry := range r.outboxRetries {
		if entry.SessionID == sessionID {
			return true
		}
	}
	return false
}

// pruneStaleOutboxRetries removes retry bookkeeping for rows that no longer
// exist in the durable outbox (for example after trimOutbox eviction).
func (r *Runtime) pruneStaleOutboxRetries() {
	if r == nil || r.index == nil {
		return
	}
	r.mu.Lock()
	if len(r.outboxRetries) == 0 {
		r.mu.Unlock()
		return
	}
	ids := make([]string, 0, len(r.outboxRetries))
	for id := range r.outboxRetries {
		ids = append(ids, id)
	}
	r.mu.Unlock()
	for _, id := range ids {
		_, exists, err := r.index.OutboxSession(id)
		if err != nil || exists {
			continue
		}
		r.mu.Lock()
		delete(r.outboxRetries, id)
		delete(r.outboxPending, id)
		r.clearOutboxInflightLocked(id)
		r.mu.Unlock()
	}
}

// pruneOrphanOutboxInflight drops in-flight markers whose durable row no
// longer exists (for example after outbox trim evicted an unacked row). Without
// this an orphan marker would wedge every later event batch for the session.
func (r *Runtime) pruneOrphanOutboxInflight() {
	if r == nil || r.index == nil {
		return
	}
	r.mu.Lock()
	if len(r.outboxInflightEvents) == 0 {
		r.mu.Unlock()
		return
	}
	ids := make([]string, 0, len(r.outboxInflightEvents))
	for _, id := range r.outboxInflightEvents {
		ids = append(ids, id)
	}
	r.mu.Unlock()
	for _, id := range ids {
		_, exists, err := r.index.OutboxSession(id)
		if err != nil || exists {
			continue
		}
		r.mu.Lock()
		r.clearOutboxInflightLocked(id)
		delete(r.outboxPending, id)
		r.mu.Unlock()
	}
}

// acknowledgeOutbox applies one server ack to the durable v2 outbox. WTP v2
// defines exactly two ack states: accepted is terminal and removes the record;
// rejected has no retry semantics, so the record is kept and logged instead of
// being deleted, and the next connection replays the same batch_id (the server
// de-duplicates by batch_id). The in-flight marker stays set so the periodic
// outbox loop does not hammer a permanently rejected batch. Unknown or empty
// states are treated the same way: deleting data on an unexpected ack would be
// the unsafe direction.
func (r *Runtime) acknowledgeOutbox(ack *waystationv2.ConnectorAckFrame) {
	batchID := strings.TrimSpace(ack.GetBatchId())
	if batchID == "" {
		return
	}
	state := strings.ToLower(strings.TrimSpace(ack.GetState()))
	switch state {
	case "accepted":
		var completedResyncSessions []string
		r.mu.Lock()
		delete(r.outboxPending, batchID)
		delete(r.outboxRetries, batchID)
		r.clearOutboxInflightLocked(batchID)
		r.clearOutboxInflightMetadataLocked(batchID)
		if resyncSession, wasResync := r.outboxResyncBatches[batchID]; wasResync {
			delete(r.outboxResyncBatches, batchID)
			if !r.outboxResyncPublishing[resyncSession] &&
				!r.outboxResyncAborted[resyncSession] &&
				r.outboxResyncReplayed[resyncSession] &&
				!r.outboxHasResyncBatchLocked(resyncSession) {
				delete(r.outboxResyncReplayed, resyncSession)
				delete(r.outboxResyncPending, resyncSession)
				completedResyncSessions = append(completedResyncSessions, resyncSession)
			}
		}
		r.mu.Unlock()
		if err := r.index.DeleteOutbox(batchID); err != nil {
			r.logger.Warn("delete acked v2 outbox record", "batchId", batchID, "error", err)
		}
		if len(completedResyncSessions) > 0 {
			if err := r.index.ClearResyncSessions(completedResyncSessions); err != nil {
				r.logger.Warn("clear completed v2 resync sessions", "sessions", completedResyncSessions, "error", err)
			}
		}
		r.signalOutboxFlush()
	case "rejected":
		errorCode := strings.TrimSpace(ack.GetErrorCode())
		if outboxRetryableAckCode(errorCode) {
			r.scheduleOutboxRetry(batchID, ack)
			return
		}
		r.logger.Warn("v2 outbox batch rejected permanently; quarantining it so later session frames can proceed",
			"batchId", batchID, "errorCode", errorCode,
			"error", ack.GetErrorMessage(), "highestSeq", ack.GetHighestSeq())
		sessionID, kind, exists, infoErr := r.index.OutboxRecordInfo(batchID)
		var resyncRowDeletes []string
		r.mu.Lock()
		delete(r.outboxPending, batchID)
		delete(r.outboxRetries, batchID)
		r.clearOutboxInflightLocked(batchID)
		r.clearOutboxInflightMetadataLocked(batchID)
		if infoErr == nil && exists && sessionID != "" && (kind == "event_batch" || kind == "timeline") {
			_, wasResync := r.outboxResyncBatches[batchID]
			delete(r.outboxResyncBatches, batchID)
			resyncActive := wasResync || r.outboxResyncPending[sessionID] ||
				r.outboxResyncReplayed[sessionID] || r.outboxResyncPublishing[sessionID]
			if resyncActive {
				for id, trackedSession := range r.outboxResyncBatches {
					if trackedSession != sessionID {
						continue
					}
					delete(r.outboxResyncBatches, id)
					delete(r.outboxPending, id)
					r.clearOutboxInflightLocked(id)
					if id != batchID {
						resyncRowDeletes = append(resyncRowDeletes, id)
					}
				}
				if r.outboxResyncPublishing[sessionID] {
					r.outboxResyncAborted[sessionID] = true
				}
			}
			r.outboxResyncPending[sessionID] = true
			delete(r.outboxResyncReplayed, sessionID)
			r.outboxBacklog[sessionID] = true
		}
		r.mu.Unlock()
		if err := r.index.QuarantineOutbox(batchID); err != nil {
			r.logger.Warn("quarantine permanently rejected v2 outbox record", "batchId", batchID, "error", err)
		}
		for _, id := range resyncRowDeletes {
			if err := r.index.DeleteOutbox(id); err != nil && r.logger != nil {
				r.logger.Warn("discard aborted resync outbox row", "batchId", id, "error", err)
			}
		}
		if infoErr == nil && exists && (kind == "event_batch" || kind == "timeline") && sessionID != "" {
			if err := r.index.MarkOutboxResync(sessionID); err != nil {
				r.logger.Warn("mark resync after quarantined event batch", "session", sessionID, "error", err)
			}
		}
		r.signalOutboxFlush()
	case "":
		// An ack without a state is not proof of delivery. Keep the durable
		// record and the in-flight marker so it replays on the next connection.
		r.logger.Warn("v2 outbox batch acked with an empty state; keeping it for replay after reconnect",
			"batchId", batchID, "errorCode", ack.GetErrorCode(), "error", ack.GetErrorMessage())
	default:
		r.logger.Warn("v2 outbox batch acked with an unknown state; keeping it for replay after reconnect",
			"batchId", batchID, "state", ack.GetState(),
			"errorCode", ack.GetErrorCode(), "error", ack.GetErrorMessage())
	}
}

// scheduleOutboxRetry moves a retryably rejected batch out of the in-flight set
// and back into rotation after an exponential backoff. The durable row is never
// deleted and the original batch_id is reused, so the server can deduplicate.
func (r *Runtime) scheduleOutboxRetry(batchID string, ack *waystationv2.ConnectorAckFrame) {
	sessionID, kind, exists, lookupErr := r.index.OutboxRecordInfo(batchID)
	if lookupErr == nil && !exists {
		// The record was already accepted/removed under a concurrent ack; do
		// not leave a retry entry that can never be delivered.
		r.mu.Lock()
		delete(r.outboxPending, batchID)
		delete(r.outboxRetries, batchID)
		r.clearOutboxInflightLocked(batchID)
		r.clearOutboxInflightMetadataLocked(batchID)
		r.mu.Unlock()
		return
	}
	r.mu.Lock()
	delete(r.outboxPending, batchID)
	r.clearOutboxInflightLocked(batchID)
	r.clearOutboxInflightMetadataLocked(batchID)
	if r.outboxRetries == nil {
		r.outboxRetries = map[string]outboxRetryEntry{}
	}
	entry := r.outboxRetries[batchID]
	if entry.SessionID == "" {
		entry.SessionID = sessionID
	}
	if entry.Kind == "" {
		entry.Kind = kind
	}
	if entry.SessionID != "" {
		r.outboxBacklog[entry.SessionID] = true
	}
	entry.Attempts++
	entry.NextAt = time.Now().Add(outboxRetryDelay(entry.Attempts))
	r.outboxRetries[batchID] = entry
	r.mu.Unlock()
	r.logger.Warn("v2 outbox batch rejected with a retryable code; scheduling retry",
		"batchId", batchID, "errorCode", ack.GetErrorCode(), "attempt", entry.Attempts,
		"retryIn", time.Until(entry.NextAt).Round(time.Millisecond))
}

// flushOutbox replays every durable v2 outbox record in insertion order after
// a reconnect. Each record stores the complete ConnectorFrame, so metadata
// snapshots (harnesses/sessions), event batches and command results all replay
// through the same path; batch_id remains the server-side idempotency key and
// enqueueWait preserves the per-session order.
func (r *Runtime) flushOutbox(ctx context.Context, peer *wsPeer) {
	r.pruneStaleOutboxRetries()
	r.pruneOutboxResyncState()
	r.pruneOrphanOutboxInflight()
	records, err := r.index.PendingOutbox(1000)
	if err != nil {
		r.logger.Error("load connector v2 outbox", "error", err)
		return
	}
	// A session whose head batch is waiting for retry backoff must not have a
	// later batch delivered first. This map is recomputed for every pass in
	// outbox sequence order.
	blockedSessions := map[string]bool{}
	blockedEventSessions := map[string]bool{}
	blockedMetadataKinds := map[string]bool{}
	skippedSessions := map[string]bool{}
	loadedBySession := map[string]int{}
	now := time.Now()
	for _, record := range records {
		sessionID := record.SessionID
		if sessionID != "" {
			loadedBySession[sessionID]++
		}
		if sessionID != "" && blockedSessions[sessionID] {
			skippedSessions[sessionID] = true
			continue
		}
		metadataKind := outboxMetadataKind(record.Kind)
		if metadataKind && blockedMetadataKinds[record.Kind] {
			continue
		}
		isEvent := record.Kind == "event_batch"
		if isEvent && sessionID != "" && blockedEventSessions[sessionID] {
			skippedSessions[sessionID] = true
			continue
		}
		r.mu.Lock()
		_, queued := r.outboxPending[record.ID]
		retry, hasRetry := r.outboxRetries[record.ID]
		inflightEvent := ""
		inflightMetadata := ""
		resyncPending := false
		resyncReplayed := false
		if sessionID != "" {
			inflightEvent = r.outboxInflightEvents[sessionID]
			resyncPending = r.outboxResyncPending[sessionID]
			resyncReplayed = r.outboxResyncReplayed[sessionID]
		}
		if metadataKind {
			inflightMetadata = r.outboxInflightMetadata[record.Kind]
		}
		r.mu.Unlock()
		if metadataKind {
			// Metadata snapshots of one kind are globally ordered: a newer
			// snapshot stays behind an unacked or retrying older snapshot.
			blockedMetadataKinds[record.Kind] = true
			if hasRetry && (now.Before(retry.NextAt) || queued) {
				continue
			}
			if queued || (inflightMetadata != "" && inflightMetadata != record.ID) {
				continue
			}
		}
		if isEvent && sessionID != "" && inflightEvent != "" && inflightEvent != record.ID {
			blockedEventSessions[sessionID] = true
			skippedSessions[sessionID] = true
			continue
		}
		if hasRetry && sessionID != "" {
			// A retried head is not resolved yet (whether waiting for its
			// backoff, already sent, or just rescheduled); no later batch of
			// this session may overtake it.
			blockedSessions[sessionID] = true
			if isEvent {
				blockedEventSessions[sessionID] = true
			}
		}
		if hasRetry && now.Before(retry.NextAt) {
			continue
		}
		if queued {
			if sessionID != "" {
				blockedSessions[sessionID] = true
			}
			continue
		}
		var frame waystationv2.ConnectorFrame
		if err := proto.Unmarshal(record.Payload, &frame); err != nil {
			r.logger.Error("discard corrupt v2 outbox frame", "batchId", record.ID, "kind", record.Kind, "error", err)
			_ = r.index.DeleteOutbox(record.ID)
			continue
		}
		if frame.GetBody() == nil {
			r.logger.Error("discard v2 outbox frame without a body", "batchId", record.ID, "kind", record.Kind)
			_ = r.index.DeleteOutbox(record.ID)
			continue
		}
		if resyncPending && sessionID != "" && record.Kind == "event_batch" {
			materialization := frame.GetEvents() != nil && frame.GetEvents().GetMaterialization()
			if !resyncReplayed || !materialization {
				// Hold later event frames for this session behind the full-window
				// resync replay (and while it awaits acks).
				skippedSessions[sessionID] = true
				continue
			}
		}
		if frameKind := frameKind(&frame); record.Kind != "" && frameKind != record.Kind {
			// The decoded body is authoritative for the wire, but a mismatch
			// means the row was written by a different build; surface it.
			r.logger.Warn("v2 outbox kind mismatch; replaying the decoded body",
				"batchId", record.ID, "recordKind", record.Kind, "frameKind", frameKind)
		}
		if frame.GetBatchId() == "" {
			frame.BatchId = record.ID
		}
		// Mark pending/in-flight BEFORE handing the frame to the writer. A fast
		// accepted ack can otherwise clear the maps and delete the row while
		// enqueueWait is returning; a later write would resurrect a stale head
		// marker that no ack can ever clear.
		r.mu.Lock()
		r.outboxPending[record.ID] = struct{}{}
		if metadataKind {
			if r.outboxInflightMetadata == nil {
				r.outboxInflightMetadata = map[string]string{}
			}
			r.outboxInflightMetadata[record.Kind] = record.ID
		}
		if isEvent && sessionID != "" {
			if r.outboxInflightEvents == nil {
				r.outboxInflightEvents = map[string]string{}
			}
			r.outboxInflightEvents[sessionID] = record.ID
		}
		hook := r.outboxOnEnqueued
		r.mu.Unlock()
		if err := peer.enqueueWait(ctx, &frame); err != nil {
			r.mu.Lock()
			delete(r.outboxPending, record.ID)
			if metadataKind {
				r.clearOutboxInflightMetadataLocked(record.ID)
			}
			if isEvent && sessionID != "" && r.outboxInflightEvents[sessionID] == record.ID {
				delete(r.outboxInflightEvents, sessionID)
			}
			r.mu.Unlock()
			return
		}
		if isEvent && sessionID != "" {
			blockedEventSessions[sessionID] = true
		}
		if hook != nil {
			hook(record.ID)
		}
	}
	// A session's backlog barrier is only released when the pass saw every
	// durable row of that session and nothing was skipped behind a blocked
	// head. Until then a new live frame must stay durable behind older rows.
	r.mu.Lock()
	var backlogSessions []string
	for sessionID := range r.outboxBacklog {
		if !skippedSessions[sessionID] {
			backlogSessions = append(backlogSessions, sessionID)
		}
	}
	r.mu.Unlock()
	for _, sessionID := range backlogSessions {
		r.mu.Lock()
		stillInflight := r.outboxInflightEvents[sessionID] != "" || r.outboxSessionBlockedLocked(sessionID)
		r.mu.Unlock()
		if stillInflight {
			continue
		}
		total, err := r.index.CountOutboxForSession(sessionID)
		if err != nil || total > loadedBySession[sessionID] {
			continue
		}
		r.mu.Lock()
		if !skippedSessions[sessionID] {
			delete(r.outboxBacklog, sessionID)
		}
		r.mu.Unlock()
	}
}

// frameKind names the durable outbox kind carried by one v2 frame body. It is
// used to check an outbox row against the payload it stores.
func frameKind(frame *waystationv2.ConnectorFrame) string {
	switch frame.GetBody().(type) {
	case *waystationv2.ConnectorFrame_Events:
		return "event_batch"
	case *waystationv2.ConnectorFrame_Harnesses:
		return "harnesses"
	case *waystationv2.ConnectorFrame_Sessions:
		return "sessions"
	case *waystationv2.ConnectorFrame_CommandResult:
		return "command_result"
	default:
		return ""
	}
}

// drainOutbox runs one coalesced recovery pass: repair any pending resync
// markers first, then replay durable frames in sequence, then refresh status.
func (r *Runtime) drainOutbox(ctx context.Context, peer *wsPeer) {
	r.replayResyncSessions(ctx, peer)
	r.flushOutbox(ctx, peer)
	r.refreshOutboxStatus()
}

// pruneOutboxResyncState reconciles the in-memory resync hold with durable
// state after trim/quarantine/ack races. A resync row whose durable batch
// vanished must invalidate Replayed so a fresh full-window replay can run;
// durable resync markers are kept until the replay batch is actually accepted.
func (r *Runtime) pruneOutboxResyncState() {
	if r == nil || r.index == nil {
		return
	}
	r.mu.Lock()
	if len(r.outboxResyncPending) == 0 && len(r.outboxResyncReplayed) == 0 &&
		len(r.outboxResyncBatches) == 0 && len(r.outboxResyncPublishing) == 0 && len(r.outboxResyncAborted) == 0 {
		r.mu.Unlock()
		return
	}
	batchIDs := make([]string, 0, len(r.outboxResyncBatches))
	for id := range r.outboxResyncBatches {
		batchIDs = append(batchIDs, id)
	}
	r.mu.Unlock()

	var vanished []string
	for _, id := range batchIDs {
		_, exists, err := r.index.OutboxSession(id)
		if err == nil && !exists {
			vanished = append(vanished, id)
		}
	}
	changed := false
	resetSessions := map[string]bool{}
	var rowDeletes []string
	r.mu.Lock()
	if len(vanished) > 0 {
		vanishedSet := map[string]bool{}
		for _, id := range vanished {
			vanishedSet[id] = true
		}
		missingSessions := map[string]bool{}
		for id, sessionID := range r.outboxResyncBatches {
			if vanishedSet[id] {
				missingSessions[sessionID] = true
			}
		}
		if len(missingSessions) > 0 {
			for id, sessionID := range r.outboxResyncBatches {
				if !missingSessions[sessionID] {
					continue
				}
				delete(r.outboxResyncBatches, id)
				delete(r.outboxPending, id)
				r.clearOutboxInflightLocked(id)
				rowDeletes = append(rowDeletes, id)
			}
			for sessionID := range missingSessions {
				// If any chunk of the full-window replay vanished, discard all
				// remaining tracked chunks of that replay and replay a fresh
				// complete snapshot; durable marker must exist.
				r.outboxResyncPending[sessionID] = true
				delete(r.outboxResyncReplayed, sessionID)
				if r.outboxResyncPublishing[sessionID] {
					r.outboxResyncAborted[sessionID] = true
				}
				resetSessions[sessionID] = true
				changed = true
			}
		}
	}
	r.mu.Unlock()
	for _, id := range rowDeletes {
		if err := r.index.DeleteOutbox(id); err != nil && r.logger != nil {
			r.logger.Warn("discard stale resync outbox row", "batchId", id, "error", err)
		}
	}
	for sessionID := range resetSessions {
		if err := r.index.MarkOutboxResync(sessionID); err != nil && r.logger != nil {
			r.logger.Warn("ensure resync marker after vanished resync row", "session", sessionID, "error", err)
		}
	}

	markers, err := r.index.ResyncSessions(1000)
	if err != nil {
		if changed {
			r.signalOutboxFlush()
		}
		return
	}
	markerSet := make(map[string]bool, len(markers))
	for _, sessionID := range markers {
		markerSet[sessionID] = true
	}
	var ensureMarkers []string
	r.mu.Lock()
	trackingSessions := map[string]bool{}
	for _, sessionID := range r.outboxResyncBatches {
		trackingSessions[sessionID] = true
	}
	union := map[string]bool{}
	for sessionID := range r.outboxResyncPending {
		union[sessionID] = true
	}
	for sessionID := range r.outboxResyncReplayed {
		union[sessionID] = true
	}
	for sessionID := range markerSet {
		union[sessionID] = true
	}
	for sessionID := range union {
		if trackingSessions[sessionID] {
			if !r.outboxResyncPending[sessionID] {
				r.outboxResyncPending[sessionID] = true
				changed = true
			}
			if !markerSet[sessionID] {
				ensureMarkers = append(ensureMarkers, sessionID)
			}
			continue
		}
		if markerSet[sessionID] {
			if r.outboxResyncPublishing[sessionID] {
				// A replay is currently enqueueing chunks; absence of tracked
				// batches now is not proof of acceptance.
				continue
			}
			if !r.outboxResyncPending[sessionID] || r.outboxResyncReplayed[sessionID] {
				r.outboxResyncPending[sessionID] = true
				delete(r.outboxResyncReplayed, sessionID)
				changed = true
			}
		} else if r.outboxResyncPending[sessionID] || r.outboxResyncReplayed[sessionID] {
			if !r.outboxResyncPublishing[sessionID] && !r.outboxResyncAborted[sessionID] {
				delete(r.outboxResyncPending, sessionID)
				delete(r.outboxResyncReplayed, sessionID)
				changed = true
			}
		}
	}
	r.mu.Unlock()
	for _, sessionID := range ensureMarkers {
		if err := r.index.MarkOutboxResync(sessionID); err != nil && r.logger != nil {
			r.logger.Warn("ensure resync marker for tracked batch", "session", sessionID, "error", err)
		}
	}
	if changed {
		r.signalOutboxFlush()
	}
}

// rebuildOutboxResyncState resets the per-connection resync hold from durable
// markers and durable event rows. It is called before replaying the outbox on a
// new connection, so stale in-memory Replayed state from a trimmed replay row
// can never wedge a session across reconnects.
func (r *Runtime) rebuildOutboxResyncState() {
	if r == nil || r.index == nil {
		return
	}
	markers, err := r.index.ResyncSessions(1000)
	if err != nil {
		return
	}
	markerSet := make(map[string]bool, len(markers))
	pending := make(map[string]bool, len(markers))
	for _, sessionID := range markers {
		markerSet[sessionID] = true
		pending[sessionID] = true
	}
	replayed := map[string]bool{}
	batches := map[string]string{}
	if records, loadErr := r.index.PendingOutbox(defaultOutboxMaxRows); loadErr == nil {
		for _, record := range records {
			if record.Kind != "event_batch" || record.SessionID == "" || !markerSet[record.SessionID] {
				continue
			}
			var frame waystationv2.ConnectorFrame
			if proto.Unmarshal(record.Payload, &frame) != nil {
				continue
			}
			batch := frame.GetEvents()
			if batch == nil || !batch.GetMaterialization() {
				continue
			}
			batches[record.ID] = record.SessionID
			replayed[record.SessionID] = true
		}
	}
	r.mu.Lock()
	r.outboxResyncPending = pending
	r.outboxResyncReplayed = replayed
	r.outboxResyncBatches = batches
	r.outboxResyncPublishing = map[string]bool{}
	r.outboxResyncAborted = map[string]bool{}
	r.mu.Unlock()
}

// replayResyncSessions republishes a full-window materialization snapshot for
// sessions whose durable event batches were quarantined or evicted. The durable
// marker is retained until all replay materialization batches are accepted, so
// trim/reconnect cannot lose the requirement; the marker is cleared only when
// the replay (or its empty final marker) was durably enqueued and acknowledged.
func (r *Runtime) replayResyncSessions(ctx context.Context, peer *wsPeer) {
	if r == nil || r.index == nil {
		return
	}
	r.resyncMu.Lock()
	defer r.resyncMu.Unlock()
	r.pruneOutboxResyncState()
	ids, err := r.index.ResyncSessions(1000)
	if err != nil {
		r.logger.Error("load v2 outbox resync sessions", "error", err)
		return
	}
	var clearMarkers []string
	var ensureMarkers []string
	replayedAny := false
	for _, sessionID := range ids {
		r.mu.Lock()
		_, known := r.scan.ByID[sessionID]
		publishing := r.outboxResyncPublishing[sessionID]
		aborted := r.outboxResyncAborted[sessionID]
		alreadyReplayed := r.outboxResyncPending[sessionID] && r.outboxResyncReplayed[sessionID] && !publishing && !aborted
		if known && !alreadyReplayed {
			if r.outboxResyncPending == nil {
				r.outboxResyncPending = map[string]bool{}
			}
			r.outboxResyncPending[sessionID] = true
			// Mark replay complete before handoff; the post-publish check below
			// requires the pass to finish without a rejection/trim abort, and only
			// accepted acks for all tracked batches may clear the durable marker.
			r.outboxResyncReplayed[sessionID] = true
			r.outboxResyncPublishing[sessionID] = true
			delete(r.outboxResyncAborted, sessionID)
		}
		r.mu.Unlock()
		if !known || alreadyReplayed {
			continue
		}
		published, batches := r.publishSessionEventsResult(ctx, peer, sessionID, publishOptions{
			Backfill: true, ClaimNativeStart: true, Materialization: true, Final: true, Source: "resync",
		})
		replayComplete := false
		if batches > 0 {
			replayComplete = published
		} else if !published {
			if markerErr := r.emitMaterializationMarker(peer, sessionID); markerErr == nil {
				replayComplete = true
			}
		}
		var rowDeletes []string
		abortedPass := false
		r.mu.Lock()
		if r.outboxResyncPublishing[sessionID] {
			delete(r.outboxResyncPublishing, sessionID)
		}
		if r.outboxResyncAborted[sessionID] {
			// A fast permanent rejection or trim invalidated this replay epoch.
			// Do not infer acceptance from the vanished tracking entry: discard
			// stale chunks and keep the durable marker for a fresh replay.
			abortedPass = true
			delete(r.outboxResyncAborted, sessionID)
			delete(r.outboxResyncReplayed, sessionID)
			r.outboxResyncPending[sessionID] = true
			for id, trackedSession := range r.outboxResyncBatches {
				if trackedSession != sessionID {
					continue
				}
				delete(r.outboxResyncBatches, id)
				delete(r.outboxPending, id)
				r.clearOutboxInflightLocked(id)
				rowDeletes = append(rowDeletes, id)
			}
			ensureMarkers = append(ensureMarkers, sessionID)
		} else if replayComplete {
			if r.outboxResyncReplayed[sessionID] {
				if !r.outboxHasResyncBatchLocked(sessionID) {
					// The pass completed with no rejection/trim abort and every
					// tracked replay batch was accepted (possibly via fast acks).
					delete(r.outboxResyncPending, sessionID)
					delete(r.outboxResyncReplayed, sessionID)
					clearMarkers = append(clearMarkers, sessionID)
				} else {
					replayedAny = true
				}
			} else {
				r.outboxResyncPending[sessionID] = true
				delete(r.outboxResyncReplayed, sessionID)
				ensureMarkers = append(ensureMarkers, sessionID)
			}
		} else {
			// Publish failed or was partial; invalidate its partial tracking
			// rows and retain the durable marker for a fresh replay.
			delete(r.outboxResyncReplayed, sessionID)
			r.outboxResyncPending[sessionID] = true
			for id, trackedSession := range r.outboxResyncBatches {
				if trackedSession != sessionID {
					continue
				}
				delete(r.outboxResyncBatches, id)
				delete(r.outboxPending, id)
				r.clearOutboxInflightLocked(id)
				rowDeletes = append(rowDeletes, id)
			}
			ensureMarkers = append(ensureMarkers, sessionID)
			abortedPass = true
		}
		r.mu.Unlock()
		for _, id := range rowDeletes {
			if err := r.index.DeleteOutbox(id); err != nil && r.logger != nil {
				r.logger.Warn("discard aborted resync outbox row", "batchId", id, "error", err)
			}
		}
		if abortedPass {
			replayedAny = true
		}
	}
	for _, sessionID := range ensureMarkers {
		if err := r.index.MarkOutboxResync(sessionID); err != nil && r.logger != nil {
			r.logger.Warn("ensure resync marker after aborted replay", "session", sessionID, "error", err)
		}
	}
	if len(clearMarkers) > 0 {
		if err := r.index.ClearResyncSessions(clearMarkers); err != nil {
			r.logger.Error("clear accepted v2 outbox resync sessions", "sessions", clearMarkers, "error", err)
		}
	}
	if replayedAny {
		r.signalOutboxFlush()
	}
}

// pendingClientMessage maps a send command's client_message_id to the next
// native user message.
type pendingClientMessage struct {
	ID string
	// SinceMS is the lower bound for the native user event timestamp; it is the
	// note time minus pendingClientMessageSinceMarginMS.
	SinceMS int64
	// NotedMS is when the send command was accepted. An unconsumed entry older
	// than pendingClientMessageTTL is dropped instead of binding to a later,
	// unrelated native user message.
	NotedMS int64
}

const (
	// pendingClientMessageTTL bounds how long an unconsumed client_message_id may
	// wait for its native user message. A redelivered send command used to leave
	// its id queued indefinitely, so the next unrelated send bound it and the
	// client folded that real message away as an optimistic-echo duplicate.
	pendingClientMessageTTL = 60 * time.Second
	// pendingClientMessageSinceMarginMS covers native event timestamps that are
	// stamped slightly before the command handler runs.
	pendingClientMessageSinceMarginMS int64 = 2000
)

// freshPendingClientMessages drops queue entries whose send command was accepted
// longer ago than pendingClientMessageTTL. Time is passed in for testability.
func freshPendingClientMessages(pending []pendingClientMessage, now int64) []pendingClientMessage {
	ttlMS := pendingClientMessageTTL.Milliseconds()
	fresh := pending[:0]
	for _, entry := range pending {
		if now-entry.NotedMS > ttlMS {
			continue
		}
		fresh = append(fresh, entry)
	}
	return fresh
}

// publishEventDrafts is the generic path used by session conversion and by
// runtime-only events (notices). It de-duplicates, validates, chunks and
// enqueues the frames.
func (r *Runtime) publishEventDrafts(ctx context.Context, peer *wsPeer, sessionID string, drafts []*EventDraft, opts publishOptions) {
	if len(drafts) == 0 {
		return
	}
	// Notice/runtime events for a session share the published-event filter and
	// pending-client-message state with the session converter, so they take the
	// same per-session publish lock.
	unlock := r.lockSessionPublish(sessionID)
	defer unlock()
	r.applyPendingClientMessages(sessionID, drafts)
	SortEventDrafts(drafts)
	events := make([]*waystationv2.ConversationEvent, 0, len(drafts))
	for _, draft := range drafts {
		if err := ValidateEvent(draft.Event); err != nil {
			continue
		}
		events = append(events, draft.Event)
	}
	if len(events) == 0 {
		return
	}
	resolved, err := r.resolveEventAssets(ctx, sessionID, drafts)
	if err != nil {
		r.logger.Warn("resolve event assets", "session", sessionID, "error", err)
		return
	}
	if !opts.Backfill {
		resolved = r.filterNewEvents(sessionID, resolved)
		if len(resolved) == 0 {
			return
		}
	}
	chunks := chunkConversationEvents(resolved, eventBatchBytes)
	if len(chunks) == 0 {
		return
	}
	r.logger.Debug("v2 publish", "session", sessionID, "drafts", len(drafts), "events", len(resolved), "chunks", len(chunks))
	for index, chunk := range chunks {
		frame := &waystationv2.ConnectorFrame{
			BatchId: uuid.Must(uuid.NewV7()).String(),
			Body: &waystationv2.ConnectorFrame_Events{Events: &waystationv2.EventBatch{
				SessionId:           sessionID,
				Events:              chunk,
				Final:               index == len(chunks)-1 && opts.Final,
				LatestSourceOrdinal: chunk[len(chunk)-1].GetSourceOrdinal(),
				AtNativeStart:       index == 0 && opts.ClaimNativeStart,
			}},
		}
		if err := r.enqueueDurable(peer, "event_batch", sessionID, frame); err != nil {
			r.logger.Error("persist conversation event batch", "session", sessionID, "error", err)
			return
		}
	}
	published := make([]PublishedEvent, 0, len(resolved))
	for _, event := range resolved {
		published = append(published, PublishedEvent{EventID: event.GetEventId(), SourceOrdinal: event.GetSourceOrdinal()})
	}
	r.noteInterruptSettled(sessionID, resolved)
	if err := r.index.MarkPublishedEvents(sessionID, published); err != nil {
		r.logger.Warn("mark published conversation events", "session", sessionID, "error", err)
	}
	r.mu.Lock()
	if r.publishedIDs[sessionID] == nil {
		r.publishedIDs[sessionID] = map[string]struct{}{}
	}
	for _, event := range published {
		r.publishedIDs[sessionID][event.EventID] = struct{}{}
	}
	for _, event := range resolved {
		if event.GetType() == EventTurnStart && event.GetTurnId() != "" {
			r.lastTurnID[sessionID] = event.GetTurnId()
		}
	}
	r.mu.Unlock()
}

// filterNewEvents drops already published events from a wire-ready slice.
func (r *Runtime) filterNewEvents(sessionID string, events []*waystationv2.ConversationEvent) []*waystationv2.ConversationEvent {
	r.mu.Lock()
	published := r.publishedIDs[sessionID]
	r.mu.Unlock()
	if published == nil {
		loaded, err := r.index.PublishedEventIDs(sessionID)
		if err != nil {
			r.logger.Warn("load published conversation events", "session", sessionID, "error", err)
			return events
		}
		r.mu.Lock()
		r.publishedIDs[sessionID] = loaded
		published = loaded
		r.mu.Unlock()
	}
	out := make([]*waystationv2.ConversationEvent, 0, len(events))
	for _, event := range events {
		if _, ok := published[event.GetEventId()]; ok {
			continue
		}
		out = append(out, event)
	}
	return out
}

// applyPendingClientMessages binds queued client_message_ids to the next native
// user messages so the durable event can resolve the optimistic bubble by id.
// Entries older than pendingClientMessageTTL are dropped first: a redelivered
// command's id must never bind to a much later, unrelated send.
func (r *Runtime) applyPendingClientMessages(sessionID string, drafts []*EventDraft) {
	r.mu.Lock()
	pending := r.pendingClientMessages[sessionID]
	if len(pending) == 0 {
		r.mu.Unlock()
		return
	}
	r.pendingClientMessages[sessionID] = nil
	r.mu.Unlock()
	pending = freshPendingClientMessages(pending, nowMS())
	published := r.publishedEventIDs(sessionID)
	for _, draft := range drafts {
		event := draft.Event
		if event.GetType() != EventUserMessage {
			continue
		}
		if published != nil {
			if _, ok := published[event.GetEventId()]; ok {
				// A backfill replay of history must not consume the live send's id.
				continue
			}
		}
		if draft.NativeClientMessageID {
			// The Harness already echoed the client message id (for example
			// DSH's native user message rpcId). Keep it and consume a matching
			// pending entry; a stale pending id must not overwrite a native id
			// or bind to a later, unrelated message.
			id := strings.TrimSpace(event.GetClientMessageId())
			if id != "" {
				for index := range pending {
					if pending[index].ID == id {
						pending = append(pending[:index], pending[index+1:]...)
						break
					}
				}
			}
			continue
		}
		if len(pending) == 0 {
			break
		}
		if event.GetTsUnixMs() < pending[0].SinceMS {
			continue
		}
		event.ClientMessageId = pending[0].ID
		if body := event.GetBody().GetUserMessage(); body != nil {
			body.RpcId = pending[0].ID
		}
		pending = pending[1:]
	}
	r.mu.Lock()
	if len(pending) > 0 {
		r.pendingClientMessages[sessionID] = append(pending, r.pendingClientMessages[sessionID]...)
	}
	r.mu.Unlock()
}

// PublishedEventCountForTests exposes the durable published count for a session.
func (r *Runtime) PublishedEventCountForTests(sessionID string) int {
	count, err := r.index.CountPublishedEvents(sessionID)
	if err != nil {
		return 0
	}
	return count
}

// sortEventsByOrdinal is used by tests that build event slices by hand.
func sortEventsByOrdinal(events []*waystationv2.ConversationEvent) {
	sort.SliceStable(events, func(i, j int) bool {
		return events[i].GetSourceOrdinal() < events[j].GetSourceOrdinal()
	})
}
