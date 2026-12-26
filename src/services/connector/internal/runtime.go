package internal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// wsPeer multiplexes one connector WebSocket. The connector speaks only the v2
// Conversation Event protocol; frames are protobuf binary.
type wsPeer struct {
	ws   *websocket.Conn
	send chan *waystationv2.ConnectorFrame
	done chan struct{}
	once sync.Once
}

func newPeer(ws *websocket.Conn) *wsPeer {
	return &wsPeer{ws: ws, send: make(chan *waystationv2.ConnectorFrame, 64), done: make(chan struct{})}
}

// enqueueWait queues one v2 frame with backpressure, used by outbox replay.
func (p *wsPeer) enqueueWait(ctx context.Context, frame *waystationv2.ConnectorFrame) error {
	if p == nil || p.send == nil || frame == nil {
		return errors.New("v2 peer is not available")
	}
	if _, err := proto.Marshal(frame); err != nil {
		return err
	}
	select {
	case p.send <- frame:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-p.done:
		return errors.New("connector peer is closed")
	}
}

// enqueue queues one v2 frame.
func (p *wsPeer) enqueue(frame *waystationv2.ConnectorFrame) {
	if p == nil || p.send == nil || frame == nil {
		return
	}
	if _, err := proto.Marshal(frame); err != nil {
		slog.Error("could not marshal connector v2 frame", "error", err)
		return
	}
	select {
	case p.send <- frame:
	case <-p.done:
	default:
		p.close("slow connector")
	}
}

func (p *wsPeer) writer(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-p.done:
			return
		case frame := <-p.send:
			if frame == nil {
				continue
			}
			data, err := proto.Marshal(frame)
			if err != nil {
				slog.Error("connector writer marshal v2", "error", err)
				continue
			}
			writeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			err = p.ws.Write(writeCtx, websocket.MessageBinary, data)
			cancel()
			if err != nil {
				slog.Warn("connector writer failed v2", "error", err)
				p.close("write failed")
				return
			}
			slog.Debug("connector v2 frame written", "bytes", len(data))
		}
	}
}

func (p *wsPeer) close(_ string) {
	p.once.Do(func() {
		close(p.done)
		// CloseNow does not wait for a peer that has stopped reading. A slow
		// peer must never block the scan/outbox goroutine for the close
		// handshake timeout.
		_ = p.ws.CloseNow()
	})
}

type commandExecution func(context.Context, *Command) (string, []byte, error)

// sessionPublishLock is a reference-counted per-session publish mutex.
type sessionPublishLock struct {
	mu   sync.Mutex
	refs int
}

// lockSessionPublish serializes publication work for one session and returns
// the unlock function. Different sessions proceed independently.
func (r *Runtime) lockSessionPublish(sessionID string) func() {
	r.publishMu.Lock()
	if r.publishLocks == nil {
		r.publishLocks = map[string]*sessionPublishLock{}
	}
	entry := r.publishLocks[sessionID]
	if entry == nil {
		entry = &sessionPublishLock{}
		r.publishLocks[sessionID] = entry
	}
	entry.refs++
	r.publishMu.Unlock()
	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		r.publishMu.Lock()
		entry.refs--
		if entry.refs == 0 && r.publishLocks[sessionID] == entry {
			delete(r.publishLocks, sessionID)
		}
		r.publishMu.Unlock()
	}
}

type activeRun struct {
	cancel      context.CancelFunc
	interrupted bool
	// interrupt performs a graceful harness-specific stop (for example
	// turn/interrupt on an app-server turn). When nil, cancel is used.
	interrupt func(context.Context) error
	// accessInterrupt stops a remote turn while its local waiter stays attached.
	// Unlike cancel, it requires native settlement before release is reported.
	accessInterrupt func(context.Context) error
	// Remote transports can require an accepted prompt before offering Stop.
	accessNeedsInterrupt bool
	// steer injects content into the active turn when the harness supports it.
	// The client message id lets adapters stamp the steer's native user message
	// so the durable event correlates with the queue row. Attachments are
	// resolved by the generic command path; text-only harnesses reject them.
	steer func(context.Context, string, string, string, []attachmentDescriptor) error
	// interruptFailClosed marks a run whose transport honors Stop only through
	// its interrupt hook (the DSH Desktop Bridge's interruptSession RPC). When
	// that RPC fails, Stop must fail truthfully and leave the pending run
	// intact instead of reporting "interrupted" or "already_stopped".
	interruptFailClosed bool
	// bridgePlatformID and bridgeNativeID are the identities stored when the
	// Bridge accepted a turn, so Stop works even before the session is in the
	// native scan (for example immediately after bridge create).
	bridgePlatformID string
	bridgeNativeID   string
	// bridgePending marks a DSH Desktop Bridge turn accepted by the plugin.
	// Because the Bridge exposes no turn-status/completion RPC, the run stays
	// active (keeping the session busy and reported running) until Stop calls
	// interruptSession, the native scan observes the turn settle, or the
	// scoped timeout expires.
	bridgePending    bool
	bridgeBaselineMS int64
	// bridgeBaselineMsgID is the native session's latest message id at the time
	// the bridge accepted the turn. A metadata-only UpdatedAtMS change (title,
	// rewrite, file mtime) must not look like turn completion.
	bridgeBaselineMsgID string
	bridgeOpenSeen      bool
	bridgeStartedAtMS   int64
	bridgeTimer         *time.Timer
	// bridgeStartDone closes once StartTurn has either been accepted (and the
	// pending run persisted) or failed. A Stop arriving during StartTurn waits
	// on it before calling interruptSession, so it cannot report success while
	// an accepted bridge turn keeps running.
	bridgeStartDone chan struct{}
	bridgeAccepted  bool
	// bridgeStartTurnCalled is true once StartTurn has actually been invoked.
	// A Stop before that cancels the pending send immediately instead of waiting
	// for staging/baseline refresh.
	bridgeStartTurnCalled bool
	bridgePreStartStop    bool
}

// stopRequest records a Stop command's receive ordering so it can cancel only
// the session.send command that was already in flight when the Stop arrived,
// never a later independent send.
type stopRequest struct {
	At       time.Time
	Sequence int64
}

type commandSequenceKey struct{}

func commandSequenceFromContext(ctx context.Context) int64 {
	if ctx == nil {
		return 0
	}
	if sequence, ok := ctx.Value(commandSequenceKey{}).(int64); ok {
		return sequence
	}
	return 0
}

type Runtime struct {
	cfg     Config
	state   State
	index   *Index
	logger  *slog.Logger
	execute commandExecution

	mu     sync.Mutex
	scanMu sync.Mutex
	// resyncMu serializes resync publication from outboxLoop/connection setup.
	resyncMu sync.Mutex
	// baseCtx is cancelled by Close so detached command work (send/create
	// survives a reconnect, not process shutdown) and background tasks exit.
	baseCtx    context.Context
	baseCancel context.CancelFunc
	// bgWG tracks background work started by the runtime; Close waits for it
	// (bounded) before the caller closes the index.
	bgWG      sync.WaitGroup
	closeOnce sync.Once
	closed    bool
	// statusMu guards the runtime-owned status.json cache/writer.
	statusMu     sync.Mutex
	statusLoaded bool
	statusLast   string
	statusCache  statusFile
	// publishMu guards publishLocks. Publication is serialized per session so
	// two concurrent publishes of the same session cannot race on the pending
	// client-message correlation (one clearing the queue while the other sees
	// it empty and publishes a user event with a fabricated rpcId), while a
	// slow asset upload for one session does not block every other session.
	publishMu    sync.Mutex
	publishLocks map[string]*sessionPublishLock
	// historyMu guards historyBusy, the per-session single-flight for relayed
	// native history pages (never persisted, never in the outbox).
	historyMu     sync.Mutex
	historyBusy   map[string]bool
	scanner       *CodexScanner
	claudeScanner *ClaudeScanner
	claudeProbeFn claudeProbeFunc
	dshScanner    *DSHScanner
	// bridgeBaselineRefresh overrides the production DSH file refresh used to
	// capture a bridge baseline before StartTurn (tests inject it).
	bridgeBaselineRefresh func(context.Context, *ParsedSession) *ParsedSession
	dshProbeFn            dshProbeFunc
	scan                  ScanResult
	// claudeFileSessions maps a native session id to the Claude Code file parser
	// projection. ACP sessions are Claude wrappers; their event history comes from
	// this map (ordered, complete) while the ACP adapter remains the control plane.
	claudeFileSessions map[string]*ParsedSession
	// codexHistory caches Codex SQLite history used when a rollout is missing.
	codexHistoryMu    sync.Mutex
	codexHistory      map[string]codexHistoryEntry
	materialized      map[string]bool
	running           map[string]*activeRun
	sessionTakeovers  map[string]sessionTakeoverOffer // Guarded by mu.
	sessionReleasing  map[string]bool                 // Guarded by mu.
	inflight          map[string]bool
	lastRuntime       map[string]string
	approvalAvailable bool
	// networkChanged records that the network watcher fired while a connection
	// was open, so Run reconnects immediately instead of honoring the backoff.
	networkChanged bool
	claudeControl  bool
	// claudeSupportsApproval is the sticky probe result. The advertised
	// descriptor can lag or be replaced between scans; the probe cannot.
	claudeSupportsApproval bool
	// claudeSupportsAttachments is the sticky attachment probe result, kept
	// separate from the Harness descriptor because the descriptor may merge
	// an ACP driver's attachments capability into the native Claude Harness.
	claudeSupportsAttachments bool
	// claudeProbeObserved records that a real scan ran the probe. It lets a
	// test fixture that fabricates a descriptor avoid a product-level WARN.
	claudeProbeObserved       bool
	claudeSupportsSessionID   bool
	claudeSupportsPartial     bool
	claudeControls            map[string]claudeControlSelection
	selectionOverrides        map[string]SessionSelection
	dshWeb                    *dshWebClient
	dshEvents                 *dshRemoteEvents
	dshWebMu                  sync.Mutex
	dshWebCatalogCache        *dshWebModelCatalog
	dshWebCatalogAt           time.Time
	dshWebCatalogErr          error
	dshControl                bool
	dshHeadlessControl        bool
	dshSupportsApprovalPolicy bool
	notices                   *NoticeManager
	hostMetrics               *HostMetricsCollector
	attachments               *attachmentMaterializer
	dshBridge                 dshBridge
	assetUploader             *assetUploader
	startAppServer            appServerStarter
	peer                      *wsPeer
	reconnect                 reconnectPolicy
	networkWatcher            func(context.Context) <-chan struct{}
	reconnectObserver         func(time.Duration)
	codexWatcherFactory       func(string, *slog.Logger) (*CodexWatcher, error)
	claudeWatcherFactory      func(string, *slog.Logger) (*CodexWatcher, error)
	dshWatcherFactory         func(string, *slog.Logger) (*CodexWatcher, error)
	acpLoadMu                 sync.Mutex
	acpLoaded                 bool
	acpManager                *ACPManager
	adapterStates             sync.Map

	// v2 Conversation Event pipeline state. Guarded by mu.
	outboxPending map[string]struct{}
	// lastPruneAt throttles local SQLite retention maintenance.
	lastPruneAt time.Time
	// outboxRetries tracks batches the server rejected with a retryable code
	// (for example server_busy). The durable row stays in SQLite and the
	// in-flight marker is dropped so flushOutbox replays it after NextAt.
	outboxRetries map[string]outboxRetryEntry
	// outboxBacklog marks sessions with durable frames that were deliberately
	// not handed to the live peer queue (retry backoff or an older queued head).
	// New live frames for such a session stay durable until flushOutbox drains
	// the backlog in order.
	outboxBacklog map[string]bool
	// outboxInflightEvents tracks the one unacked event batch per session. Later
	// event batches (including chunks from the same publish) stay durable until
	// this head is accepted, preventing a server_busy rejection from letting an
	// already-sent later chunk overtake it.
	outboxInflightEvents map[string]string
	// outboxInflightMetadata serializes metadata snapshots per kind
	// (harnesses/sessions) so an older rejected snapshot cannot retry after a
	// newer one was already accepted.
	outboxInflightMetadata map[string]string
	// outboxResyncPending holds later event frames for a session while a
	// quarantined/evicted gap is being repaired. outboxResyncReplayed becomes
	// true once the full materialization replay has been durably enqueued; the
	// session stays held until those replay batches are accepted.
	outboxResyncPending  map[string]bool
	outboxResyncReplayed map[string]bool
	outboxResyncBatches  map[string]string
	// outboxResyncPublishing marks a replay materialization pass currently
	// running for a session; accepted acks cannot clear the durable marker until
	// the pass completes. outboxResyncAborted records a rejection/trim race
	// during that pass so post-publish cleanup cannot treat the missing batch as
	// accepted.
	outboxResyncPublishing map[string]bool
	outboxResyncAborted    map[string]bool
	// outboxWake wakes outboxLoop immediately after an ack opens a session.
	outboxWake chan struct{}
	// outboxOnEnqueued is an optional test hook invoked immediately after a
	// durable frame is handed to the peer writer.
	outboxOnEnqueued func(batchID string)
	// publishedIDs caches the connector-local de-duplication index per session.
	publishedIDs map[string]map[string]struct{}
	// activeEventSessions are sessions the server asked to keep streaming
	// events for (they received a backfill request).
	activeEventSessions map[string]bool
	// lastTurnID caches the most recent turn id per session for runtime frames.
	lastTurnID map[string]string
	// interrupted marks sessions whose trailing turn was stopped by the user,
	// so the next conversion can close that turn with reason=interrupted
	// instead of the default completed.
	interrupted map[string]bool
	// claudeTurnClosedAt records the transcript UpdatedAtMS at which a
	// connector-owned native Claude run ended without writing a closing row.
	// While the transcript has not advanced past that point, the stale open
	// tool_use turn must not keep reporting the session as running.
	claudeTurnClosedAt map[string]int64
	// lastPublishedTS tracks the newest published event timestamp per session so
	// a live publish can clamp a reversed native/synthesized item timestamp instead
	// of storing a surface event whose ts goes backwards with seq.
	lastPublishedTS map[string]int64
	// interruptTarget pins a user stop to the native user item that was trailing
	// when Stop arrived. A scan/publish can see an older snapshot that does not
	// contain that item yet; without the pin an unrelated earlier aborted turn
	// could consume the marker and the stopped turn later closes as completed.
	interruptTarget map[string]int
	// pendingReply marks sessions whose current turn is waiting for an
	// asynchronously streamed assistant settlement (DSH Web/ACP and streaming
	// harnesses). While set, the conversion keeps the trailing turn open instead
	// of closing an empty turn as completed before the answer arrives.
	pendingReply map[string]time.Time
	// pendingCommandCancel cancels a create/send command whose adapter run has
	// not registered yet. A stop that overtakes its send used to become
	// "already_stopped" and the run then completed normally (UI: Completed
	// after Stop); cancelling the pending command lets the adapter observe the
	// stop instead.
	pendingCommandCancel map[string]context.CancelFunc
	// stopRequested records a user stop that arrived while no adapter run was
	// registered yet; the next create/send for that session is cancelled as soon
	// as its cancel handle exists.
	stopRequested map[string]stopRequest
	// commandSeq orders server frames synchronously as they are received. It
	// lets Stop distinguish an earlier in-flight send from a later send even
	// though both handlers run in separate goroutines.
	commandSeq int64
	// pendingClientMessages associates a send command's client_message_id with
	// the next native user message of the session, so the durable user/message
	// event can resolve the client's optimistic bubble by id.
	pendingClientMessages map[string][]pendingClientMessage
	// streamedSentText is the text already published as assistant deltas for
	// one streamed message, keyed by session+item. Deltas carry only the suffix.
	streamedSentText map[string]string
	// streamedPublishedAt throttles delta frames per streamed message.
	streamedPublishedAt map[string]time.Time
}

func NewRuntime(cfg Config, state State, index *Index, logger *slog.Logger) *Runtime {
	baseCtx, baseCancel := context.WithCancel(context.Background())
	runtime := &Runtime{
		cfg: cfg, state: state, index: index, logger: logger,
		baseCtx: baseCtx, baseCancel: baseCancel,
		materialized: map[string]bool{},
		running:      map[string]*activeRun{}, inflight: map[string]bool{},
		lastRuntime:            map[string]string{},
		outboxPending:          map[string]struct{}{},
		outboxRetries:          map[string]outboxRetryEntry{},
		outboxBacklog:          map[string]bool{},
		outboxInflightEvents:   map[string]string{},
		outboxInflightMetadata: map[string]string{},
		outboxResyncPending:    map[string]bool{},
		outboxResyncReplayed:   map[string]bool{},
		outboxResyncBatches:    map[string]string{},
		outboxResyncPublishing: map[string]bool{},
		outboxResyncAborted:    map[string]bool{},
		outboxWake:             make(chan struct{}, 1),
		publishedIDs:           map[string]map[string]struct{}{},
		pendingReply:           map[string]time.Time{},
		pendingCommandCancel:   map[string]context.CancelFunc{},
		stopRequested:          map[string]stopRequest{},
		claudeFileSessions:     map[string]*ParsedSession{},
		codexHistory:           map[string]codexHistoryEntry{},
		activeEventSessions:    map[string]bool{},
		lastTurnID:             map[string]string{},
		interrupted:            map[string]bool{},
		claudeTurnClosedAt:     map[string]int64{},
		interruptTarget:        map[string]int{},
		lastPublishedTS:        map[string]int64{},
		pendingClientMessages:  map[string][]pendingClientMessage{},
		streamedSentText:       map[string]string{},
		streamedPublishedAt:    map[string]time.Time{},
		notices:                NewNoticeManager(),
		lastPruneAt:            time.Now(),
		hostMetrics:            newRuntimeHostMetricsCollector(cfg),
		claudeControls:         map[string]claudeControlSelection{},
		selectionOverrides:     map[string]SessionSelection{},
		dshWeb:                 newDSHWebClient(cfg),
		claudeProbeFn:          probeClaudeCLI,
		attachments:            newAttachmentMaterializer(cfg),
		assetUploader:          newAssetUploader(cfg, state),
		reconnect:              defaultReconnectPolicy(),
		networkWatcher: func(ctx context.Context) <-chan struct{} {
			return watchNetworkChanges(ctx, 3*time.Second, localNetworkSignature)
		},
		codexWatcherFactory:  NewCodexWatcher,
		claudeWatcherFactory: NewClaudeWatcher,
		dshWatcherFactory:    NewDSHWatcher,
		startAppServer: func(ctx context.Context) (*appServerClient, error) {
			return startCodexAppServer(ctx, cfg, logger)
		},
	}
	runtime.loadSelectionOverrides()
	if runtime.dshWeb != nil {
		// The remote-event stream bridges DSH ask_user_question and approval
		// waterfalls into Notices; it is started by Run so it dies with the
		// Connector run.
		runtime.dshEvents = newDSHRemoteEvents(runtime)
	}
	runtime.index.SetOutboxLimits(cfg.OutboxMaxRows, cfg.OutboxMaxBytes)
	runtime.notices.SetEmitter(runtime.emitNotice)
	if cfg.NoticeMaxWait > 0 {
		runtime.notices.SetMaxWait(cfg.NoticeMaxWait)
	}
	runtime.execute = runtime.executeCommand
	if bridge, err := newDSHBridgeTransport(cfg, dshBridgeNamespace(state.DeviceID), runtime.attachments, logger); err != nil {
		logger.Warn("DSH Desktop Bridge configuration is invalid; the transport stays disabled", "error", err)
	} else {
		runtime.dshBridge = bridge
	}
	if index != nil {
		runtime.notices.SetRevisionStore(index)
	}
	runtime.restoreBridgePendingRuns()
	return runtime
}

// cloneParsedSession returns a copy that can be mutated or published without
// touching a snapshot another goroutine may still be reading.
func cloneParsedSession(session *ParsedSession) *ParsedSession {
	if session == nil {
		return nil
	}
	cloned := *session
	cloned.Items = append([]ParsedItem(nil), session.Items...)
	cloned.NativeTurns = append([]ParsedTurn(nil), session.NativeTurns...)
	return &cloned
}

// replaceSessionLocked installs a fresh session snapshot in the runtime scan,
// copy-on-write over both the ByID map and the Sessions slice so readers that
// captured the previous ScanResult never observe a mutation. Caller holds r.mu.
func replaceSessionLocked(scan *ScanResult, session *ParsedSession) {
	if scan == nil || session == nil {
		return
	}
	byID := make(map[string]*ParsedSession, len(scan.ByID)+1)
	for id, existing := range scan.ByID {
		byID[id] = existing
	}
	byID[session.SessionID] = session
	scan.ByID = byID

	sessions := make([]*ParsedSession, 0, len(scan.Sessions)+1)
	replaced := false
	for _, existing := range scan.Sessions {
		if existing != nil && existing.SessionID == session.SessionID {
			sessions = append(sessions, session)
			replaced = true
			continue
		}
		sessions = append(sessions, existing)
	}
	if !replaced {
		sessions = append(sessions, session)
	}
	scan.Sessions = sessions
}

// runtimeCloseWait bounds how long Close waits for background work. Agent
// children are cancelled and the ACP manager is closed first, so this is a
// safety net for a misbehaving adapter, not the normal shutdown path.
var runtimeCloseWait = 10 * time.Second

// detachedContext returns a context that survives connection cancellation (a
// reconnect must not kill an in-flight prompt) but is cancelled by Runtime.Close.
func (r *Runtime) detachedContext(ctx context.Context) (context.Context, context.CancelFunc) {
	detached, cancel := context.WithCancel(context.WithoutCancel(ctx))
	r.mu.Lock()
	base := r.baseCtx
	closed := r.closed
	r.mu.Unlock()
	if closed {
		cancel()
		return detached, cancel
	}
	if base != nil {
		stop := context.AfterFunc(base, cancel)
		return detached, func() {
			stop()
			cancel()
		}
	}
	return detached, cancel
}

// goBackground starts a tracked background task. Tasks are skipped once Close
// began; Close waits for the started ones so they cannot write through an index
// the caller closes after Runtime.Close returns.
func (r *Runtime) goBackground(fn func()) {
	if fn == nil {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.bgWG.Add(1)
	r.mu.Unlock()
	go func() {
		defer r.bgWG.Done()
		fn()
	}()
}

// Close releases resources that must not outlive the connector process. An
// owned DSH Bridge Router restores the previous rendezvous here, so stopping the
// Connector hands DSH Bridge ownership back to whoever held it before. Active
// agent runs are cancelled, ACP child processes are closed, and detached
// command/background work is awaited (bounded) before returning.
func (r *Runtime) Close() {
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		baseCancel := r.baseCancel
		runs := make([]*activeRun, 0, len(r.running))
		for _, run := range r.running {
			if run != nil {
				runs = append(runs, run)
			}
		}
		r.mu.Unlock()

		if baseCancel != nil {
			baseCancel()
		}
		r.stopDSHRemoteEvents()
		if closer, ok := r.dshBridge.(interface{ Close() }); ok {
			closer.Close()
		}
		for _, run := range runs {
			if run.bridgeTimer != nil {
				run.bridgeTimer.Stop()
			}
			if run.cancel != nil {
				run.cancel()
			}
		}
		if manager := r.activeACPManager(); manager != nil {
			if err := manager.Close(); err != nil && r.logger != nil {
				r.logger.Warn("close ACP manager during shutdown", "error", err)
			}
		}
		if r.notices != nil {
			r.notices.Close()
		}
		done := make(chan struct{})
		go func() {
			r.bgWG.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(runtimeCloseWait):
			if r.logger != nil {
				r.logger.Warn("connector shutdown timed out waiting for background work", "timeout", runtimeCloseWait)
			}
		}
	})
}

func (r *Runtime) Run(ctx context.Context) error {
	r.statusSetRunning(true)
	defer r.statusSetRunning(false)
	// The DSH event stream is independent of the AW Server connection: DSH Web
	// answers are only possible while it runs, so it starts with the run and
	// stops when Run returns.
	r.startDSHRemoteEvents(ctx)
	defer r.stopDSHRemoteEvents()
	var networkChanges <-chan struct{}
	if r.networkWatcher != nil {
		networkChanges = r.networkWatcher(ctx)
	}
	attempt := 0
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		startedAt := time.Now()
		err := r.runConnection(ctx, networkChanges)
		if err != nil && ctx.Err() == nil {
			r.statusConnectionError(err)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r.mu.Lock()
		networkChanged := r.networkChanged
		r.networkChanged = false
		r.mu.Unlock()
		if networkChanged {
			attempt = 0
			continue
		}
		if err != nil && time.Since(startedAt) > 30*time.Second {
			attempt = 0
		}
		attempt++
		delay := r.reconnect.delay(attempt)
		if r.reconnectObserver != nil {
			r.reconnectObserver(delay)
		}
		if err != nil {
			r.logger.Warn("connector connection closed; retrying", "error", err, "attempt", attempt, "backoff", delay)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-networkChanges:
			timer.Stop()
			attempt = 0
			continue
		case <-timer.C:
		}
	}
}

func (r *Runtime) outboxLoop(ctx context.Context, peer *wsPeer) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.outboxWake:
			r.drainOutbox(ctx, peer)
		case <-ticker.C:
			r.drainOutbox(ctx, peer)
		}
	}
}

func (r *Runtime) scanLoop(ctx context.Context, peer *wsPeer) {
	interval := time.Duration(r.cfg.IntervalSec) * time.Second
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	reconcile := make(chan struct{}, 1)
	watchers := map[string]string{}
	codexWatcherFactory := r.codexWatcherFactory
	if codexWatcherFactory == nil {
		codexWatcherFactory = NewCodexWatcher
	}
	if watcher, err := codexWatcherFactory(r.cfg.CodexHome, r.logger); err != nil {
		r.logger.Warn("codex file watcher unavailable; periodic reconcile remains active", "error", err)
		watchers["codex"] = "unavailable: " + err.Error()
	} else {
		watchers["codex"] = "active"
		go watcher.Run(ctx, reconcile)
	}
	claudeWatcherFactory := r.claudeWatcherFactory
	if claudeWatcherFactory == nil {
		claudeWatcherFactory = NewClaudeWatcher
	}
	if watcher, err := claudeWatcherFactory(r.cfg.ClaudeHome, r.logger); err != nil {
		r.logger.Warn("claude file watcher unavailable; periodic reconcile remains active", "error", err)
		watchers["claude"] = "unavailable: " + err.Error()
	} else {
		watchers["claude"] = "active"
		go watcher.Run(ctx, reconcile)
	}
	dshWatcherFactory := r.dshWatcherFactory
	if dshWatcherFactory == nil {
		dshWatcherFactory = NewDSHWatcher
	}
	if watcher, err := dshWatcherFactory(r.cfg.DSHHome, r.logger); err != nil {
		r.logger.Warn("dsh file watcher unavailable; periodic reconcile remains active", "error", err)
		watchers["dsh"] = "unavailable: " + err.Error()
	} else {
		watchers["dsh"] = "active"
		go watcher.Run(ctx, reconcile)
	}
	r.statusSetWatchers(watchers)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.reconcileHarnesses(ctx, peer)
		case <-reconcile:
			r.reconcileHarnesses(ctx, peer)
		}
	}
}

func (r *Runtime) reconcileHarnesses(ctx context.Context, peer *wsPeer) {
	scan, err := r.scanAll(ctx)
	if err != nil {
		r.logger.Warn("scan failed", "error", err)
		return
	}
	r.mu.Lock()
	old := r.scan
	r.scan = scan
	changedSessions := changedSessionIDs(old, scan)
	r.mu.Unlock()
	// A DSH Desktop Bridge turn has no status/cancel RPC; its completion is
	// inferred from the native session snapshot reaching a terminal state.
	r.reconcileBridgeRuns(scan)
	r.maybePruneIndex()
	r.statusScanCompleted()
	if len(changedSessions) > 0 || harnessDescriptorsChanged(old.Harnesses, scan.Harnesses) {
		r.sendMetadata(ctx, peer)
	}
	for _, id := range changedSessions {
		r.mu.Lock()
		isMaterialized := r.materialized[id]
		r.mu.Unlock()
		if isMaterialized {
			r.publishSessionEvents(ctx, peer, id, publishOptions{Final: true, Source: "reconcile"})
		}
	}
}

// indexPruneInterval throttles retention maintenance; bounded tables grow
// slowly and a scan pass is frequent enough to keep them bounded promptly.
const indexPruneInterval = time.Hour

// maybePruneIndex applies local retention at most once per interval.
func (r *Runtime) maybePruneIndex() {
	if r == nil || r.index == nil {
		return
	}
	now := time.Now()
	r.mu.Lock()
	if !r.lastPruneAt.IsZero() && now.Sub(r.lastPruneAt) < indexPruneInterval {
		r.mu.Unlock()
		return
	}
	r.lastPruneAt = now
	r.mu.Unlock()
	stats, err := r.index.Prune(DefaultRetentionPolicy(nowMS()))
	if err != nil {
		if r.logger != nil {
			r.logger.Warn("prune local index retention", "error", err)
		}
		return
	}
	if !stats.Empty() && r.logger != nil {
		r.logger.Debug("pruned local index retention",
			"commandResults", stats.CommandResults, "noticeRevisions", stats.NoticeRevisions,
			"publishedEvents", stats.PublishedEvents, "attachments", stats.Attachments,
			"sessions", stats.Sessions, "sessionItems", stats.SessionItems)
	}
}

func (r *Runtime) scanAll(ctx context.Context) (ScanResult, error) {
	r.scanMu.Lock()
	defer r.scanMu.Unlock()
	return r.scanHarnesses(ctx)
}

// acpManagerFor loads the optional ACP config once per Connector process. A
// broken config or a missing agent must not affect the existing Harnesses, so
// failures are logged and ACP is simply not reported.
func (r *Runtime) acpManagerFor() *ACPManager {
	if strings.TrimSpace(r.cfg.ACPConfig) == "" {
		return nil
	}
	r.acpLoadMu.Lock()
	defer r.acpLoadMu.Unlock()
	if r.acpLoaded {
		return r.acpManager
	}
	r.acpLoaded = true
	manager, err := LoadACPManager(r.cfg, ACPAdapterOptions{
		DeviceID: r.state.DeviceID, WorkspaceRoots: r.cfg.WorkspaceRoots,
		Logger: r.logger, Notices: r.notices, OnSessionUpdated: r.acpSessionUpdated,
		CanonicalSessionID: r.acpCanonicalSessionID,
	})
	if err != nil {
		r.logger.Warn("ACP config unavailable; ACP harnesses will not be reported", "error", err)
		return nil
	}
	r.acpManager = manager
	return manager
}

func (r *Runtime) activeACPManager() *ACPManager {
	r.acpLoadMu.Lock()
	defer r.acpLoadMu.Unlock()
	return r.acpManager
}

func (r *Runtime) scanACP(ctx context.Context) ScanResult {
	manager := r.acpManagerFor()
	if manager == nil {
		return ScanResult{ByID: map[string]*ParsedSession{}}
	}
	scan, err := manager.Scan(ctx)
	if err != nil {
		r.logger.Warn("ACP scan failed; continuing with other harnesses", "error", err)
		return ScanResult{ByID: map[string]*ParsedSession{}}
	}
	return scan
}

// acpSessionUpdated merges a streaming ACP snapshot into the in-memory scan so
// an already materialized session can receive live items between reconcile
// passes. The server remains the timeline owner; this only feeds the event publisher.
func (r *Runtime) acpSessionUpdated(session *ParsedSession) {
	if session == nil {
		return
	}
	adapter := r.acpAdapterForACPState(session)
	session = r.canonicalizeACPSnapshot(adapter, session)
	r.mu.Lock()
	if r.scan.ByID == nil {
		r.scan.ByID = map[string]*ParsedSession{}
	}
	if existing := r.scan.ByID[session.SessionID]; existing != nil {
		if existing.EventDialect == "claude" ||
			(strings.TrimSpace(existing.EventDialect) == "" && strings.EqualFold(existing.HarnessKind, "claude") && existing.Path != "") {
			// The Claude-file parser is the authoritative, chronologically ordered
			// projection for this ACP session. The ACP adapter's in-memory snapshot
			// can lag behind the file it wrote (and a metadata update triggered by
			// prompt teardown can arrive with items from before the last answer),
			// so publishing it here used to close turns ahead of their final text
			// and leave late assistant rows after turn/end. The scanner copies the
			// file's UpdatedAtMS/LatestNativeMsgID into the ACP projection on the
			// next reconcile, which publishes fresh ordered items itself.
			r.mu.Unlock()
			return
		}
	}
	// Replace the snapshot copy-on-write: the previous *ParsedSession may still
	// be referenced by an in-flight publish or host-file request.
	updated := cloneParsedSession(session)
	replaceSessionLocked(&r.scan, updated)
	peer := r.peer
	materialized := r.materialized[session.SessionID]
	r.mu.Unlock()
	if peer != nil && materialized {
		r.mu.Lock()
		active := r.running[session.SessionID] != nil
		r.mu.Unlock()
		durablePublished := r.publishSessionEvents(context.Background(), peer, session.SessionID, publishOptions{Final: true, Source: "acp-update"})
		if active {
			// Stream only after the durable turn/user batch for this update has
			// been enqueued, otherwise a delta could anchor to a previous or
			// phantom turn before turn/start exists.
			if itemID, text, revision, ok := acpStreamingAssistant(updated); ok &&
				(durablePublished || len(r.publishedEventIDs(session.SessionID)) > 0) {
				r.publishStreamingAssistantRevision(session.SessionID, itemID, text, revision)
			}
		}
	}
}

func (r *Runtime) acpAdapterForACPState(session *ParsedSession) *ACPAdapter {
	manager := r.activeACPManager()
	if manager == nil || session == nil {
		return nil
	}
	if adapter := manager.AdapterForHarness(session.HarnessID); adapter != nil {
		return adapter
	}
	if adapter := manager.AdapterForSession(session.SessionID); adapter != nil {
		return adapter
	}
	return nil
}

func (r *Runtime) acpAdapterForSession(session *ParsedSession) *ACPAdapter {
	manager := r.activeACPManager()
	if manager == nil || session == nil {
		return nil
	}
	if adapter := manager.AdapterForSession(session.SessionID); adapter != nil {
		return adapter
	}
	if adapter := manager.AdapterForHarness(session.HarnessID); adapter != nil {
		return adapter
	}
	return r.boundACPAdapterForSession(session.HarnessKind, session)
}

func (r *Runtime) acpAdapterForCreate(harnessID string) (*ACPAdapter, error) {
	manager := r.activeACPManager()
	if manager == nil {
		return nil, &commandError{Code: "harness_not_found", Err: errors.New("ACP is not configured on this connector")}
	}
	harnessID = strings.TrimSpace(harnessID)
	if harnessID != "" {
		if adapter := manager.AdapterForHarness(harnessID); adapter != nil {
			return adapter, nil
		}
		if harnessID == "acp" && len(manager.Adapters()) == 1 {
			return manager.Adapters()[0], nil
		}
		return nil, &commandError{Code: "harness_not_found", Err: errors.New("ACP harnessId does not belong to this connector")}
	}
	adapters := manager.Adapters()
	if len(adapters) == 1 {
		return adapters[0], nil
	}
	if len(adapters) == 0 {
		return nil, &commandError{Code: "harness_not_found", Err: errors.New("ACP is not configured on this connector")}
	}
	return nil, &commandError{Code: "harness_not_found", Err: errors.New("harnessId is required when multiple ACP agents are configured")}
}

func (r *Runtime) harnessForSession(session *ParsedSession) *HarnessDescriptor {
	if session == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, harness := range r.scan.Harnesses {
		if harness.GetHarnessId() == session.HarnessID {
			return harness
		}
	}
	return nil
}

func harnessDescriptorsChanged(before, after []*HarnessDescriptor) bool {
	if len(before) != len(after) {
		return true
	}
	index := make(map[string]*HarnessDescriptor, len(before))
	for _, harness := range before {
		index[harness.GetHarnessId()] = harness
	}
	for _, harness := range after {
		previous, ok := index[harness.GetHarnessId()]
		if !ok || previous.GetVersion() != harness.GetVersion() ||
			previous.GetConfigRevision() != harness.GetConfigRevision() ||
			previous.GetEnabled() != harness.GetEnabled() ||
			strings.Join(previous.GetCapabilities(), "\x00") != strings.Join(harness.GetCapabilities(), "\x00") {
			return true
		}
	}
	return false
}

func (r *Runtime) pingLoop(ctx context.Context, peer *wsPeer) {
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	ticks := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			ticks++
			peer.enqueue(&waystationv2.ConnectorFrame{Body: &waystationv2.ConnectorFrame_Ping{Ping: &waystationv2.PingFrame{ClientTimeUnixMs: time.Now().UnixMilli()}}})
			// The Server expires a busy runtime state after 30 minutes without
			// an update; refresh active runs every 5 minutes so a long turn or
			// approval wait never degrades to idle.
			if ticks%15 == 0 {
				r.refreshActiveRuntimeStatuses(peer)
			}
		}
	}
}

func changedSessionIDs(before, after ScanResult) []string {
	changed := []string{}
	for id, session := range after.ByID {
		previous, ok := before.ByID[id]
		if !ok || previous.UpdatedAtMS != session.UpdatedAtMS || previous.LatestNativeMsgID != session.LatestNativeMsgID ||
			previous.Title != session.Title || previous.Cwd != session.Cwd || previous.SourceState != session.SourceState || previous.Path != session.Path ||
			previous.NativeTurnOpen != session.NativeTurnOpen {
			changed = append(changed, id)
		}
	}
	return changed
}

func (r *Runtime) claudePartialMessages() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.claudeSupportsPartial
}

// publishStreamingAssistant emits the unsent suffix of a streamed assistant
// answer as v2 assistant/delta events while a turn is still running.
func (r *Runtime) publishStreamingAssistant(sessionID, itemID, text string) {
	r.publishStreamingAssistantRevision(sessionID, itemID, text, 0)
}

func (r *Runtime) publishStreamingAssistantRevision(sessionID, itemID, text string, revision int64) {
	if sessionID == "" || itemID == "" {
		return
	}
	r.mu.Lock()
	materialized := r.materialized[sessionID]
	peer := r.peer
	r.mu.Unlock()
	if !materialized {
		// Nobody is mirroring this session yet; the final scan will deliver it.
		return
	}
	r.publishStreamingDelta(peer, sessionID, itemID, text, revision)
}

func (r *Runtime) materializeACPSession(ctx context.Context, peer *wsPeer, sessionID string) {
	r.mu.Lock()
	session := r.scan.ByID[sessionID]
	var fileSession *ParsedSession
	if session != nil {
		fileSession = r.claudeFileSessions[session.NativeSessionID]
	}
	r.mu.Unlock()
	materialization := materializationRequestedFromContext(ctx)
	if session == nil {
		if materialization {
			r.emitMaterializationMarker(peer, sessionID)
		}
		return
	}
	adapter := r.acpAdapterForSession(session)
	if adapter != nil && !adapter.IsLive(session.NativeSessionID) {
		loadCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := adapter.LoadSession(loadCtx, session.NativeSessionID)
		cancel()
		if err != nil {
			r.logger.Warn("ACP history load failed during materialization", "session", sessionID, "error", err)
		}
	}
	var updatedSnapshot *ParsedSession
	if adapter != nil {
		updatedSnapshot = adapter.Session(session.NativeSessionID)
		if updatedSnapshot != nil {
			updatedSnapshot = r.canonicalizeACPSnapshot(adapter, updatedSnapshot)
		}
	}
	r.mu.Lock()
	if adapter != nil && updatedSnapshot != nil {
		updated := cloneParsedSession(updatedSnapshot)
		if existing := r.scan.ByID[sessionID]; existing != nil {
			updated.Items = append([]ParsedItem(nil), existing.Items...)
			updated.Path = existing.Path
			updated.EventDialect = existing.EventDialect
			if fileSession != nil {
				updated.Items = append([]ParsedItem(nil), fileSession.Items...)
				updated.Path = fileSession.Path
				updated.EventDialect = "claude"
			}
		}
		replaceSessionLocked(&r.scan, updated)
	} else if fileSession != nil && session != nil {
		if existing := r.scan.ByID[sessionID]; existing != nil {
			updated := cloneParsedSession(existing)
			updated.Items = append([]ParsedItem(nil), fileSession.Items...)
			updated.Path = fileSession.Path
			updated.EventDialect = "claude"
			replaceSessionLocked(&r.scan, updated)
		}
	}
	r.materialized[sessionID] = true
	r.mu.Unlock()
	// A full materialization replays the native history from its start; the
	// server de-duplicates by event_id and can complete the backfill.
	opts := publishOptions{Final: true, Backfill: true, ClaimNativeStart: true, Source: "backfill"}
	if materialization {
		opts.Materialization = true
		opts.Source = "materialization"
	}
	_, batches := r.publishSessionEventsResult(ctx, peer, sessionID, opts)
	if materialization && batches == 0 {
		// An empty ACP session still has to release the server's priming gate.
		r.emitMaterializationMarker(peer, sessionID)
	}
}

// emitMaterializationMarker queues the terminal empty materialization frame
// through the durable outbox (preserving reconnect ordering and ack tracking).
func (r *Runtime) emitMaterializationMarker(peer *wsPeer, sessionID string) error {
	if r == nil || strings.TrimSpace(sessionID) == "" {
		return errors.New("invalid materialization marker target")
	}
	frame := &waystationv2.ConnectorFrame{
		BatchId: uuid.Must(uuid.NewV7()).String(),
		Body: &waystationv2.ConnectorFrame_Events{Events: &waystationv2.EventBatch{
			SessionId: sessionID, Materialization: true, AtNativeStart: true, Final: true,
		}},
	}
	if err := r.enqueueDurable(peer, "event_batch", sessionID, frame); err != nil {
		if r.logger != nil {
			r.logger.Warn("enqueue materialization final marker", "session", sessionID, "error", err)
		}
		return err
	}
	return nil
}

// emitNotice is the NoticeManager sink. Open/resolve/expire/cancel transitions
// go through the durable v2 outbox immediately; a reconnect replays them like
// any other event batch. The server remains the only timeline writer.
func (r *Runtime) emitNotice(snapshot NoticeSnapshot) {
	r.sendNotice(context.Background(), r.currentPeer(), &snapshot)
	r.noticeRuntimeStatus(snapshot)
}

func (r *Runtime) noticeRuntimeStatus(snapshot NoticeSnapshot) {
	state, reason := "idle", "notice_"+snapshot.Status
	if snapshot.Status == NoticeStatusOpen {
		state = "waiting_approval"
		reason = "notice_open_approval"
		if snapshot.Kind == NoticeKindQuestion {
			state = "waiting_input"
			reason = "notice_open_input"
		}
	} else {
		// Answering one of many approvals must not report the whole session as
		// idle: the turn is still running until the native turn ends. The next
		// approval flips the state to waiting_approval again.
		r.mu.Lock()
		_, active := r.running[snapshot.SessionID]
		session := r.scan.ByID[snapshot.SessionID]
		r.mu.Unlock()
		if active || codexNativeTurnActive(session) || r.claudeNativeTurnActive(session) || dshNativeTurnActive(session) {
			state, reason = "running", "session_active"
		}
	}
	r.reportRuntimeForSession(r.peer, snapshot.SessionID, state, reason)
}

// runtimeWithOpenNativeTurn keeps the runtime state running when a command's
// result is uncertain/error but the native transcript still has an open turn.
// Reporting idle/error there lets the Server dispatch the next queued prompt
// into a Host that is already busy with that turn.
func (r *Runtime) runtimeWithOpenNativeTurn(sessionID, state, reason string) (string, string) {
	if state != "idle" && state != "error" {
		return state, reason
	}
	r.mu.Lock()
	_, active := r.running[sessionID]
	session := r.scan.ByID[sessionID]
	r.mu.Unlock()
	if active || codexNativeTurnActive(session) || r.claudeNativeTurnActive(session) || dshNativeTurnActive(session) {
		return "running", "session_active"
	}
	return state, reason
}

// closeFailedClaudeNativeTurn closes the trailing open turn after a
// connector-owned native Claude run ended without writing a settlement row
// (for example the CLI exited with a model or process error). The closed-at
// marker keeps subsequent scans from treating the same stale open turn as
// running again until the transcript advances with a new turn.
func (r *Runtime) closeFailedClaudeNativeTurn(sessionID string) {
	if strings.TrimSpace(sessionID) == "" {
		return
	}
	// Check the current snapshot before scanning: a failed command for another
	// harness must not trigger extra network/harness probes just to close a
	// Claude turn that cannot exist.
	r.mu.Lock()
	session := r.scan.ByID[sessionID]
	nativeClaude := session != nil && strings.EqualFold(session.HarnessKind, "claude") &&
		!strings.EqualFold(session.EventDialect, "acp")
	r.mu.Unlock()
	if !nativeClaude {
		return
	}
	scan, err := r.scanAll(context.Background())
	if err != nil {
		return
	}
	r.mu.Lock()
	r.scan = scan
	session = scan.ByID[sessionID]
	if session == nil || !strings.EqualFold(session.HarnessKind, "claude") ||
		strings.EqualFold(session.EventDialect, "acp") || !claudeNativeTurnOpen(session.Items) {
		r.mu.Unlock()
		return
	}
	if session.UpdatedAtMS > 0 {
		r.claudeTurnClosedAt[sessionID] = session.UpdatedAtMS
	}
	r.interrupted[sessionID] = true
	delete(r.pendingReply, sessionID)
	r.mu.Unlock()
	if peer := r.currentPeer(); peer != nil {
		r.publishSessionEvents(context.Background(), peer, sessionID, publishOptions{
			Final: true, ForceInterrupted: true, Source: "command-failure",
		})
	}
}

// countSessionUserDrafts returns how many user/message events the current
// native snapshot would publish, so an interrupt can be pinned to the trailing
// turn even when later publishes see stale or newer snapshots.
func (r *Runtime) countSessionUserDrafts(session *ParsedSession) (int, bool) {
	if session == nil {
		return 0, false
	}
	converter := sessionEventConverterFor(session.HarnessKind)
	if converter == nil {
		return 0, false
	}
	drafts, err := converter(session, converterContext{Running: false, Interrupted: false, FallbackTS: session.UpdatedAtMS})
	if err != nil {
		return 0, false
	}
	return countDraftsOfType(drafts, EventUserMessage), true
}

// reportRuntimeForSession is the fire-and-forget path used by command/notice
// events.
func (r *Runtime) reportRuntimeForSession(peer *wsPeer, sessionID, fallbackState, fallbackReason string) {
	if peer == nil {
		return
	}
	if frame := r.runtimeStatusFrameForSession(sessionID, fallbackState, fallbackReason); frame != nil {
		peer.enqueue(frame)
	}
}

// reportRuntimeForSessionWait is used while publishing the baseline for a
// freshly connected scan. Applying backpressure here matters: a metadata batch
// can describe many sessions, and dropping the peer would make the Connector
// flap immediately after reconnect.
func (r *Runtime) reportRuntimeForSessionWait(ctx context.Context, peer *wsPeer, sessionID, fallbackState, fallbackReason string) {
	if peer == nil {
		return
	}
	frame := r.runtimeStatusFrameForSession(sessionID, fallbackState, fallbackReason)
	if frame == nil {
		return
	}
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := peer.enqueueWait(waitCtx, frame); err != nil {
		r.logger.Warn("enqueue baseline runtime status", "session", sessionID, "error", err)
	}
}

func (r *Runtime) approvalsAvailable() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.approvalAvailable
}

func harnessHasCapability(harness *HarnessDescriptor, capability string) bool {
	for _, value := range harness.GetCapabilities() {
		if value == capability {
			return true
		}
	}
	return false
}

// nativeHarnessHasCapability reports whether the named native Harness's own
// driver advertises a capability. It deliberately ignores capabilities that
// resolveHarnessDrivers merged from a bound ACP driver, so execution routing
// never decides a native path is supported because a different driver is.
func (r *Runtime) nativeHarnessHasCapability(kind, capability string) bool {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, harness := range r.scan.Harnesses {
		if harness != nil && harness.Kind != "acp" && strings.EqualFold(strings.TrimSpace(harness.Kind), kind) {
			return harness.nativeHasCapability(capability)
		}
	}
	return false
}

// waitForRunEnd makes session.interrupt observable-safe: the Web client often
// sends a follow-up immediately after Stop, and the run's defer cleanup races
// that send. Wait briefly so the next command does not spuriously see
// session_busy.
// publishAfterInterrupt republishes a stopped session after a short delay (0
// means immediately). The stop is not a native file change, so the periodic
// scan would not close the trailing turn on its own.
func (r *Runtime) publishAfterInterrupt(sessionID string, delay time.Duration) {
	if sessionID == "" {
		return
	}
	publish := func() {
		// Re-scan first: the in-memory snapshot does not include items the run
		// appended after the last scan, so publishing from it would miss the
		// stopped turn entirely.
		if scan, err := r.scanAll(context.Background()); err == nil {
			r.mu.Lock()
			r.scan = scan
			r.mu.Unlock()
		}
		if peer := r.currentPeer(); peer != nil {
			r.publishSessionEvents(context.Background(), peer, sessionID, publishOptions{Final: true, Source: "interrupt"})
		}
	}
	if delay <= 0 {
		r.goBackground(publish)
		return
	}
	r.goBackground(func() {
		base := r.backgroundContext()
		if base != nil {
			timer := time.NewTimer(delay)
			defer timer.Stop()
			select {
			case <-base.Done():
				return
			case <-timer.C:
			}
		} else {
			time.Sleep(delay)
		}
		publish()
	})
}

// backgroundContext returns the lifecycle context used to cut short delayed
// background work on Close, or nil for bare test runtimes.
func (r *Runtime) backgroundContext() context.Context {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.baseCtx
}

// currentPeer returns the active connector peer, if any.
func (r *Runtime) currentPeer() *wsPeer {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.peer
}

func (r *Runtime) waitForRunEnd(sessionID string, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for {
		r.mu.Lock()
		_, active := r.running[sessionID]
		r.mu.Unlock()
		if !active || time.Now().After(deadline) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func (r *Runtime) nextCommandSequence() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.commandSeq++
	return r.commandSeq
}

func (r *Runtime) handleCommand(ctx context.Context, peer *wsPeer, cmd *Command) {
	r.handleCommandSeq(ctx, peer, cmd, r.nextCommandSequence())
}

func (r *Runtime) handleCommandSeq(ctx context.Context, peer *wsPeer, cmd *Command, sequence int64) {
	ctx = context.WithValue(ctx, commandSequenceKey{}, sequence)
	commandID := cmd.GetCommandId()
	if commandID == "" {
		r.sendCommandResult(peer, cmd, &CommandResult{
			State: "failed", ErrorCode: "invalid_command", ErrorMessage: "commandId is required",
		})
		return
	}
	if previous, ok := r.index.CommandResult(commandID); ok {
		switch {
		case commandResultTerminal(previous.State):
			r.sendCommandResult(peer, cmd, &CommandResult{
				CommandId: commandID, State: previous.State, ErrorCode: previous.ErrorCode, ErrorMessage: previous.ErrorMessage, ResultJson: previous.ResultJSON,
			})
			return
		case previous.State == "running":
			r.mu.Lock()
			running := r.inflight[commandID]
			r.mu.Unlock()
			if running {
				r.sendCommandResult(peer, cmd, &CommandResult{CommandId: commandID, State: "running"})
				return
			}
			unknown, err := r.index.MarkCommandInterrupted(commandID, "command execution was interrupted before a terminal result was persisted")
			if err != nil || unknown.State == "" {
				if err != nil {
					r.logger.Error("mark interrupted command", "commandId", commandID, "error", err)
				}
				unknown = CommandResultRecord{State: "result_unknown", ErrorCode: "result_unknown", ErrorMessage: "command execution was interrupted before a terminal result was persisted"}
			}
			r.sendCommandResult(peer, cmd, &CommandResult{
				CommandId: commandID, State: unknown.State, ErrorCode: unknown.ErrorCode, ErrorMessage: unknown.ErrorMessage, ResultJson: unknown.ResultJSON,
			})
			return
		default:
			// A prior state is authoritative. Never execute the command again.
			r.sendCommandResult(peer, cmd, &CommandResult{
				CommandId: commandID, State: previous.State, ErrorCode: previous.ErrorCode, ErrorMessage: previous.ErrorMessage, ResultJson: previous.ResultJSON,
			})
			return
		}
	}

	r.mu.Lock()
	if r.inflight[commandID] {
		r.mu.Unlock()
		r.sendCommandResult(peer, cmd, &CommandResult{CommandId: commandID, State: "running"})
		return
	}
	r.inflight[commandID] = true
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.inflight, commandID)
		r.mu.Unlock()
	}()

	running := CommandResultRecord{State: "running"}
	if err := r.index.SaveCommandResult(commandID, running); err != nil {
		r.logger.Error("persist command running state", "commandId", commandID, "error", err)
		r.sendCommandResult(peer, cmd, &CommandResult{
			CommandId: commandID, State: "failed", ErrorCode: "command_dedupe_failed", ErrorMessage: "could not persist command dedupe state; command was not executed",
		})
		return
	}
	r.sendCommandResult(peer, cmd, &CommandResult{CommandId: commandID, State: "running"})
	accessOnly := cmd.GetKind() == sessionAccessCommand || cmd.GetKind() == sessionTakeoverCommand
	if !accessOnly {
		r.reportRuntimeForSession(peer, cmd.GetSessionId(), "running", "command_running")
	}

	execCtx := ctx
	if cmd.GetKind() == "session.create" || cmd.GetKind() == "session.send" {
		var cancel context.CancelFunc
		// A transient Server/WebSocket reconnect cancels the connection context,
		// but must not kill a long-running agent turn. Keep explicit Stop and
		// shutdown paths working through pendingCommandCancel / activeRun.cancel.
		execCtx, cancel = r.detachedContext(ctx)
		r.mu.Lock()
		if cmd.GetKind() == "session.send" {
			r.pendingReply[cmd.GetSessionId()] = time.Now()
		}
		r.pendingCommandCancel[cmd.GetSessionId()] = cancel
		// A stop that arrived before this command started executing must apply to
		// it, not be lost as "already_stopped". A stop is scoped by receive order:
		// only sends received before the Stop are cancelled; a later independent
		// send must run normally.
		if stop, stopped := r.stopRequested[cmd.GetSessionId()]; stopped {
			switch {
			case time.Since(stop.At) >= 10*time.Second:
				delete(r.stopRequested, cmd.GetSessionId())
			case stop.Sequence > 0 && sequence > stop.Sequence:
				delete(r.stopRequested, cmd.GetSessionId())
			case stop.Sequence == 0 || sequence < stop.Sequence:
				cancel()
			}
		}
		r.mu.Unlock()
		defer func() {
			r.mu.Lock()
			delete(r.pendingCommandCancel, cmd.GetSessionId())
			delete(r.stopRequested, cmd.GetSessionId())
			r.mu.Unlock()
			cancel()
		}()
	}
	// Queue the client's optimistic-bubble id only now that this delivery is the
	// one that actually executes: the Server redelivers a send command after a
	// reconnect, and every redelivery used to queue the same client_message_id
	// again although the command was not executed again. The stale duplicate then
	// bound to a later, unrelated native user message, so the client folded that
	// real message away as an optimistic-echo duplicate (answer shown without its
	// question). It must still happen before execute so a concurrent scan cannot
	// publish the native user event without the id.
	if peer != nil && cmd.GetClientMessageId() != "" && shouldNotePendingClientMessage(cmd.GetKind(), cmd.GetPayloadJson()) {
		r.notePendingClientMessage(cmd.GetSessionId(), cmd.GetClientMessageId())
	}
	state, result, err := r.execute(execCtx, cmd)
	errorCode, errorMessage := "", ""
	if err != nil {
		if commandExecutionUncertain(ctx, err) {
			state = "result_unknown"
			errorCode = "result_unknown"
			errorMessage = "command result is unknown after execution was interrupted"
		} else {
			state = "failed"
			errorCode = commandFailureCode(err)
			errorMessage = err.Error()
		}
	} else {
		switch state {
		case "succeeded", "failed", "result_unknown":
		default:
			state = "failed"
			errorCode = "command_failed"
			errorMessage = "command executor returned an invalid state"
		}
	}
	resultJSON := ""
	if state == "succeeded" && len(result) > 0 {
		resultJSON = string(result)
	}
	if state != "succeeded" && !accessOnly {
		r.mu.Lock()
		// A failed Stop must not arm the turn to settle as completed: the
		// pending reply stays until the run actually ends.
		if cmd.GetKind() != "session.interrupt" {
			delete(r.pendingReply, cmd.GetSessionId())
		}
		r.mu.Unlock()
	}
	if err := r.index.SaveCommandResult(commandID, CommandResultRecord{
		State: state, ResultJSON: resultJSON, ErrorCode: errorCode, ErrorMessage: errorMessage,
	}); err != nil {
		r.logger.Error("persist command result", "commandId", commandID, "error", err)
	}
	r.sendCommandResult(peer, cmd, &CommandResult{
		CommandId: commandID, State: state, ErrorCode: errorCode, ErrorMessage: errorMessage, ResultJson: resultJSON,
	})
	if accessOnly {
		return // Writer checks do not start or settle a conversation turn.
	}
	// A native Claude run can fail after a tool_use/model row without writing
	// a closing row to the transcript. Close that turn now instead of letting
	// the stale open marker pin the session in Running until the age fallback.
	if state != "succeeded" && cmd.GetKind() == "session.send" &&
		(state == "result_unknown" || errorCode == "command_failed") {
		r.closeFailedClaudeNativeTurn(cmd.GetSessionId())
	}
	terminalRuntime := "idle"
	terminalReason := "command_succeeded"
	if state != "succeeded" {
		terminalRuntime = "error"
		terminalReason = "command_" + state
	}
	terminalRuntime, terminalReason = r.runtimeWithOpenNativeTurn(cmd.GetSessionId(), terminalRuntime, terminalReason)
	r.reportRuntimeForSession(peer, cmd.GetSessionId(), terminalRuntime, terminalReason)
	if state == "succeeded" && (cmd.GetKind() == "session.create" || cmd.GetKind() == "session.send") {
		// A run that ended because of a user stop must close its trailing turn as
		// aborted. The interrupt handler's settle publish may already have cleared
		// the marker while the session snapshot did not yet contain this turn, so
		// re-arm it from the adapter's own "interrupted" result before the final
		// scan/publish; otherwise the turn closes as completed and the UI shows
		// "Completed" for a stopped run.
		if commandResultStatus(result) == "interrupted" {
			r.mu.Lock()
			r.interrupted[cmd.GetSessionId()] = true
			r.mu.Unlock()
		}
		// session.create commands are sent without a server session id; the real
		// id comes back in the adapter result. Materialization, the pending-reply
		// marker and the tail publish must target that session, not the empty
		// requested id (otherwise the first answer is published later by a
		// reconcile/backfill pass that closes the still-empty turn as completed).
		targetSessionID := cmd.GetSessionId()
		if cmd.GetKind() == "session.create" {
			if createdSessionID := commandResultSessionID(result); createdSessionID != "" {
				targetSessionID = createdSessionID
				r.mu.Lock()
				r.pendingReply[createdSessionID] = time.Now()
				r.mu.Unlock()
			}
		}
		if scan, scanErr := r.scanAll(ctx); scanErr == nil {
			r.mu.Lock()
			r.scan = scan
			// Newly created sessions must keep streaming events too; otherwise the
			// first answer of a fresh session is never published (the create tail
			// used to close an empty turn and the scan loop skipped the session).
			r.materialized[targetSessionID] = true
			r.mu.Unlock()
			r.sendMetadata(ctx, peer)
			r.publishSessionEvents(ctx, peer, targetSessionID, publishOptions{
				Final:            true,
				ForceInterrupted: commandResultStatus(result) == "interrupted",
				Source:           "command-tail",
			})
		}
	}
}

// commandResultSessionID extracts the created native session id from a
// session.create result. The command's SessionId is empty for creates, so the
// connector must use this value for the session it materializes and publishes.
func commandResultSessionID(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var payload struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	return strings.TrimSpace(payload.SessionID)
}

// commandResultStatus extracts the adapter result's status field ("succeeded",
// "interrupted", "created", ...) from the JSON command result.
// shouldNotePendingClientMessage decides whether a command's client_message_id
// may claim the next native user message. Steer sends are excluded: they carry
// no optimistic transcript bubble to retire, and harnesses materialize the
// steered user message only when the running step settles — FIFO binding could
// otherwise attach the steer id to an unrelated prompt of the active turn.
func shouldNotePendingClientMessage(kind, payloadJSON string) bool {
	switch kind {
	case "session.create":
		return true
	case "session.send":
		var payload struct {
			Mode string `json:"mode"`
		}
		if json.Unmarshal([]byte(payloadJSON), &payload) == nil && strings.TrimSpace(payload.Mode) == "steer" {
			return false
		}
		return true
	default:
		return false
	}
}

func commandResultStatus(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var payload struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(payload.Status))
}

func commandResultTerminal(state string) bool {
	switch state {
	case "succeeded", "failed", "expired":
		return true
	default:
		return false
	}
}

func commandExecutionUncertain(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	return ctx != nil && ctx.Err() != nil
}

func commandFailureCode(err error) string {
	var commandErr *commandError
	if errors.As(err, &commandErr) && commandErr.Code != "" {
		return commandErr.Code
	}
	return "command_failed"
}

func (r *Runtime) sendCommandResult(peer *wsPeer, cmd *Command, result *CommandResult) {
	if result.ClientMessageId == "" {
		result.ClientMessageId = cmd.GetClientMessageId()
	}
	r.sendCommandResultFrame(peer, cmd.GetSessionId(), result)
}

func (r *Runtime) executeCommand(ctx context.Context, cmd *Command) (string, []byte, error) {
	switch cmd.GetKind() {
	case sessionAccessCommand, sessionTakeoverCommand:
		return r.sessionAccess(ctx, cmd)
	case "session.send":
		var payload sessionSendPayload
		if err := json.Unmarshal([]byte(cmd.GetPayloadJson()), &payload); err != nil {
			return "failed", nil, &commandError{Code: "invalid_payload", Err: err}
		}
		r.mu.Lock()
		session := r.scan.ByID[cmd.GetSessionId()]
		releasing := r.sessionReleasing[cmd.GetSessionId()]
		r.mu.Unlock()
		if releasing {
			return "failed", nil, &commandError{Code: "session_busy", Err: errors.New("the session is being released; try again shortly")}
		}
		if session == nil {
			// A restart or a scan that raced the command can leave r.scan
			// stale while the Server still routes an existing session. Re-scan
			// once before declaring the session missing.
			if scan, scanErr := r.scanAll(ctx); scanErr == nil {
				r.mu.Lock()
				r.scan = scan
				session = scan.ByID[cmd.GetSessionId()]
				r.mu.Unlock()
			}
		}
		if session == nil {
			r.mu.Lock()
			known := make([]string, 0, len(r.scan.ByID))
			for id, knownSession := range r.scan.ByID {
				known = append(known, id+":"+knownSession.HarnessKind)
			}
			r.mu.Unlock()
			r.logger.Warn("command session is not in the connector scan", "sessionId", cmd.GetSessionId(), "known", known)
			return "failed", nil, &commandError{Code: "session_not_found", Err: errors.New("session not found")}
		}
		adapter := adapterForKind(session.HarnessKind)
		if adapter == nil || adapter.Send == nil {
			return "failed", nil, unsupportedHarnessError(session.HarnessKind)
		}
		switch payload.Mode {
		case "", "queue":
		case "steer":
			r.mu.Lock()
			run := r.running[cmd.GetSessionId()]
			r.mu.Unlock()
			if run == nil {
				// No active turn: the client should use a normal send/queue
				// instead of a steer.
				return "failed", nil, &commandError{Code: "session/not-running", Err: errors.New("the session has no active turn to steer")}
			}
			if run.steer == nil {
				return "failed", nil, &commandError{Code: "session/steer-unavailable", Err: errors.New("this harness cannot steer an active turn")}
			}
			attachments, err := resolveCommandAttachments(payload.AttachmentIDs, payload.Attachments)
			if err != nil {
				return "failed", nil, err
			}
			steerCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			err = run.steer(steerCtx, payload.Text, cmd.GetClientMessageId(), cmd.GetCommandId(), attachments)
			cancel()
			if err != nil {
				code := "session/steer-unavailable"
				var steerErr *steerCommandError
				if errors.As(err, &steerErr) && steerErr.Code != "" {
					code = steerErr.Code
				} else {
					var commandErr *commandError
					if errors.As(err, &commandErr) && commandErr.Code != "" {
						code = commandErr.Code
					}
				}
				return "failed", nil, &commandError{Code: code, Err: err}
			}
			return "succeeded", []byte(`{"status":"steered"}`), nil
		default:
			return "failed", nil, &commandError{Code: "invalid_payload", Err: errors.New("mode must be queue or steer")}
		}
		if adapter.PrepareSendAttachments != nil {
			if err := adapter.PrepareSendAttachments(ctx, r, cmd, session, payload); err != nil {
				return "failed", nil, err
			}
		}
		attachments, err := resolveCommandAttachments(payload.AttachmentIDs, payload.Attachments)
		if err != nil {
			return "failed", nil, err
		}
		return adapter.Send(ctx, r, cmd, session, payload, attachments)
	case "session.create":
		var payload sessionCreatePayload
		if err := json.Unmarshal([]byte(cmd.GetPayloadJson()), &payload); err != nil {
			return "failed", nil, &commandError{Code: "invalid_payload", Err: err}
		}
		harnessKind, err := r.harnessKindForCreate(payload.HarnessID)
		if err != nil {
			return "failed", nil, err
		}
		adapter := adapterForKind(harnessKind)
		if adapter == nil || adapter.Create == nil {
			return "failed", nil, unsupportedHarnessError(harnessKind)
		}
		if adapter.PrepareCreateAttachments != nil {
			if err := adapter.PrepareCreateAttachments(ctx, r, payload); err != nil {
				return "failed", nil, err
			}
		}
		if err := r.ensureWorkspaceForCreate(payload.Cwd); err != nil {
			return "failed", nil, &commandError{Code: "invalid_workspace", Err: err}
		}
		attachments, err := resolveCommandAttachments(payload.AttachmentIDs, payload.Attachments)
		if err != nil {
			return "failed", nil, err
		}
		return adapter.Create(ctx, r, cmd, payload, attachments)
	case "session.interrupt":
		stopSequence := commandSequenceFromContext(ctx)
		if stopSequence == 0 {
			stopSequence = r.nextCommandSequence()
		}
		r.mu.Lock()
		session := r.scan.ByID[cmd.GetSessionId()]
		releasing := r.sessionReleasing[cmd.GetSessionId()]
		r.mu.Unlock()
		if releasing {
			return "failed", nil, &commandError{Code: "session_busy", Err: errors.New("the session is already being released")}
		}
		if session != nil {
			if adapter := adapterForKind(session.HarnessKind); adapter != nil && adapter.Interrupt != nil {
				handled, state, result, err := adapter.Interrupt(ctx, r, cmd, session)
				if handled {
					return state, result, err
				}
			}
		}
		r.mu.Lock()
		run := r.running[cmd.GetSessionId()]
		if run != nil && run.interruptFailClosed {
			interrupt := run.interrupt
			r.mu.Unlock()
			return r.interruptBridgeRun(cmd.GetSessionId(), run, interrupt, stopSequence)
		}
		var interrupt func(context.Context) error
		if run != nil {
			run.interrupted = true
			interrupt = run.interrupt
		}
		r.mu.Unlock()
		// Pin the stop to the trailing native turn using a FRESH scan. A stale
		// snapshot would record a lower user count and a later settle publish
		// would mistake the stopped prompt for a newer prompt and close it
		// completed.
		if scan, scanErr := r.scanAll(ctx); scanErr == nil {
			r.mu.Lock()
			r.scan = scan
			r.mu.Unlock()
		}
		r.mu.Lock()
		r.interrupted[cmd.GetSessionId()] = true
		if targetUsers, ok := r.countSessionUserDrafts(r.scan.ByID[cmd.GetSessionId()]); ok {
			r.interruptTarget[cmd.GetSessionId()] = targetUsers
		}
		r.stopRequested[cmd.GetSessionId()] = stopRequest{At: time.Now(), Sequence: stopSequence}
		delete(r.pendingReply, cmd.GetSessionId())
		pendingCancel := r.pendingCommandCancel[cmd.GetSessionId()]
		if pendingCancel != nil {
			pendingCancel()
		}
		r.mu.Unlock()
		if run == nil {
			// The run may be registering concurrently; publish after a short
			// delay so the trailing turn still closes as stopped.
			r.publishAfterInterrupt(cmd.GetSessionId(), 400*time.Millisecond)
			return "succeeded", []byte(`{"status":"already_stopped"}`), nil
		}
		if interrupt != nil {
			// Prefer a graceful harness stop (Codex turn/interrupt). Killing the
			// process remains the fallback if the harness does not acknowledge.
			interruptCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			err := interrupt(interruptCtx)
			cancel()
			if err != nil {
				r.logger.Warn("graceful interrupt failed; canceling the active run", "session", cmd.GetSessionId(), "error", err)
				run.cancel()
			}
		} else {
			run.cancel()
		}
		r.waitForRunEnd(cmd.GetSessionId(), 5*time.Second)
		r.publishAfterInterrupt(cmd.GetSessionId(), 0)
		return "succeeded", []byte(`{"status":"interrupted"}`), nil
	case "notice.respond":
		var payload struct {
			NoticeID       string `json:"noticeId"`
			NoticeRevision int64  `json:"noticeRevision"`
			OptionID       string `json:"optionId"`
			ResponseJSON   string `json:"responseJson"`
		}
		if err := json.Unmarshal([]byte(cmd.GetPayloadJson()), &payload); err != nil {
			return "failed", nil, &commandError{Code: "invalid_payload", Err: err}
		}
		r.mu.Lock()
		session := r.scan.ByID[cmd.GetSessionId()]
		r.mu.Unlock()
		// Approval is a per-harness capability, not a global switch. A known
		// session must belong to an adapter that advertised approve after a real
		// end-to-end probe. A session not in the scan yet (session.create
		// publishes its Notice before the new session is indexed) falls through
		// to NoticeManager, which still enforces the notice id, revision and
		// live state.
		if harness := r.harnessForSession(session); harness != nil {
			if !harnessHasCapability(harness, "approve") {
				// A scan snapshot can lag the probe. Adapters may supply a
				// sticky, probe-derived fallback; without one the answer is
				// rejected.
				adapter := adapterForKind(session.HarnessKind)
				if adapter == nil || adapter.ApproveAvailable == nil || !adapter.ApproveAvailable(r) {
					return "failed", nil, &commandError{Code: "unsupported_capability", Err: errors.New("this harness adapter does not support interactive approvals")}
				}
			}
		} else if session != nil && session.HarnessKind != "" {
			adapter := adapterForKind(session.HarnessKind)
			if adapter == nil || adapter.ApproveAvailable == nil || !adapter.ApproveAvailable(r) {
				return "failed", nil, &commandError{Code: "unsupported_capability", Err: errors.New("this harness adapter does not support interactive approvals")}
			}
		}
		snapshot, idempotent, err := r.notices.Respond(ctx, cmd.GetSessionId(), payload.NoticeID, payload.NoticeRevision, payload.OptionID, payload.ResponseJSON)
		if err != nil {
			return "failed", nil, err
		}
		result, err := json.Marshal(map[string]any{
			"noticeId": snapshot.NoticeID, "revision": snapshot.Revision, "status": snapshot.Status,
			"optionId": snapshot.ResolvedOptionID, "idempotent": idempotent,
		})
		if err != nil {
			return "failed", nil, &commandError{Code: "internal", Err: err}
		}
		return "succeeded", result, nil
	case "selection.update":
		return r.updateSelection(ctx, cmd)
	default:
		return "failed", nil, &commandError{Code: "unsupported_command", Err: errors.New("unsupported command")}
	}
}

func (r *Runtime) runACPSend(ctx context.Context, cmd *Command, session *ParsedSession, text string, descriptors []attachmentDescriptor) (string, []byte, error) {
	adapter := r.acpAdapterForSession(session)
	if adapter == nil {
		return "failed", nil, &commandError{Code: "harness_not_found", Err: errors.New("ACP adapter is not available")}
	}
	return r.runACPSendOnAdapter(ctx, cmd, adapter, session, text, descriptors)
}

func (r *Runtime) runACPSendOnAdapter(ctx context.Context, cmd *Command, adapter *ACPAdapter, session *ParsedSession, text string, descriptors []attachmentDescriptor) (string, []byte, error) {
	if strings.TrimSpace(session.NativeSessionID) == "" {
		return "failed", nil, &commandError{Code: "session_not_found", Err: errors.New("ACP session has no native session id")}
	}
	materialized, cleanup, err := r.materializeACPAttachments(ctx, cmd.GetCommandId(), descriptors)
	if err != nil {
		return "failed", nil, err
	}
	defer cleanup()
	// Mark the turn running for the whole prompt: ACP streams session updates
	// through acpSessionUpdated while session/prompt is in flight, and publishing
	// those with Running=false closed the trailing turn after its first assistant
	// message; every later tool call/answer then landed after turn/end.
	promptCtx, cancelPrompt := r.detachedContext(ctx)
	run := &activeRun{cancel: cancelPrompt, accessInterrupt: func(stopCtx context.Context) error {
		_, err := adapter.Cancel(stopCtx, session.NativeSessionID)
		return err
	}}
	defer cancelPrompt()
	r.mu.Lock()
	if existing := r.running[session.SessionID]; existing != nil {
		r.mu.Unlock()
		return "failed", nil, &commandError{Code: "session_busy", Err: errors.New("this session already has an active ACP turn")}
	}
	r.running[session.SessionID] = run
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		if r.running[session.SessionID] == run {
			delete(r.running, session.SessionID)
		}
		r.mu.Unlock()
	}()
	// An ACP prompt is a long-lived native turn owned by the ACP agent. A
	// transient Server/WebSocket reconnect cancels ctx, but must not cancel the
	// native turn (which would lose its final answer and make the agent emit a
	// user-requested interrupt). Explicit stops still reach the agent through
	// interruptACPSession -> adapter.Cancel; an explicit stop still cancels.
	result, err := adapter.SendWithAttachments(promptCtx, session.NativeSessionID, text, cmd.GetClientMessageId(), materialized)
	if ctx.Err() != nil {
		// The command context died while the native prompt kept running. When the
		// prompt finally settles, close/publish the turn from a fresh scan using
		// the original runtime's current peer (the command-tail path uses the
		// canceled context and cannot scan). The run entry is removed by the
		// defer below before this delayed publish runs.
		sessionID := session.SessionID
		r.goBackground(func() {
			base := r.backgroundContext()
			if base != nil {
				timer := time.NewTimer(250 * time.Millisecond)
				defer timer.Stop()
				select {
				case <-base.Done():
					return
				case <-timer.C:
				}
			} else {
				time.Sleep(250 * time.Millisecond)
			}
			if current := r.currentPeer(); current != nil {
				r.reportRuntimeForSession(current, sessionID, "idle", "acp-turn-complete")
			}
			r.publishAfterSettleFollowUp(sessionID)
		})
	}
	if err != nil {
		return "failed", nil, err
	}
	if result.Status == "cancelled" {
		r.mu.Lock()
		if run.interrupted {
			r.interrupted[session.SessionID] = true
		}
		r.mu.Unlock()
	}
	data, _ := json.Marshal(result)
	return "succeeded", data, nil
}

func (r *Runtime) materializeACPAttachments(ctx context.Context, commandID string, descriptors []attachmentDescriptor) ([]materializedAttachment, func(), error) {
	cleanup := func() {}
	if len(descriptors) == 0 {
		return nil, cleanup, nil
	}
	if r.attachments == nil {
		return nil, nil, &commandError{Code: "unsupported_capability", Err: errors.New("ACP image attachments are not available on this host")}
	}
	if err := validateACPAttachmentDescriptors(descriptors); err != nil {
		return nil, nil, err
	}
	materialized, cleanup, err := r.attachments.Materialize(ctx, commandID, descriptors)
	if err != nil {
		return nil, nil, err
	}
	if len(materialized) != len(descriptors) {
		cleanup()
		return nil, nil, &commandError{Code: "asset_download_failed", Err: errors.New("not every ACP image attachment was materialized")}
	}
	return materialized, cleanup, nil
}

func (r *Runtime) runACPCreate(ctx context.Context, cmd *Command, harnessID, cwd, initialText, model, reasoningEffort, permissionMode string, descriptors []attachmentDescriptor) (string, []byte, error) {
	adapter, err := r.acpAdapterForCreate(harnessID)
	if err != nil {
		return "failed", nil, err
	}
	return r.runACPCreateOnAdapter(ctx, cmd, adapter, cwd, initialText, model, reasoningEffort, permissionMode, descriptors)
}

func (r *Runtime) runACPCreateOnAdapter(ctx context.Context, cmd *Command, adapter *ACPAdapter, cwd, initialText, model, reasoningEffort, permissionMode string, descriptors []attachmentDescriptor) (string, []byte, error) {
	if strings.TrimSpace(initialText) == "" && len(descriptors) > 0 {
		return "failed", nil, &commandError{Code: "invalid_payload", Err: errors.New("initial message is required when attaching images to a new ACP session")}
	}
	if strings.TrimSpace(model) != "" || strings.TrimSpace(reasoningEffort) != "" || strings.TrimSpace(permissionMode) != "" {
		// ACP does not advertise catalog/selection. Ignore stale UI
		// selections instead of silently claiming they took effect.
		r.logger.Debug("ignoring selection fields for ACP session.create", "agent", adapter.Name())
	}
	materialized, cleanup, err := r.materializeACPAttachments(ctx, cmd.GetCommandId(), descriptors)
	if err != nil {
		return "failed", nil, err
	}
	defer cleanup()
	session, err := adapter.CreateSession(ctx, cwd, cleanTitle(initialText))
	if err != nil {
		return "failed", nil, err
	}
	result := ACPRunResult{
		NativeSessionID: session.NativeSessionID, SessionID: session.SessionID,
		Status: "created", Runtime: "acp",
	}
	if strings.TrimSpace(initialText) != "" {
		clientMessageID := cmd.GetClientMessageId()
		if clientMessageID == "" {
			clientMessageID = "create:" + cmd.GetCommandId()
		}
		promptCtx, cancelPrompt := r.detachedContext(ctx)
		defer cancelPrompt()
		run := &activeRun{cancel: cancelPrompt, accessInterrupt: func(stopCtx context.Context) error {
			_, err := adapter.Cancel(stopCtx, session.NativeSessionID)
			return err
		}}
		runningSessionID := session.SessionID
		if r.acpDriverIsBound(adapter) {
			if canonical := r.canonicalSessionIDForKind(acpFamilyKind(adapter.Name()), session.NativeSessionID); canonical != "" {
				runningSessionID = canonical
			}
		}
		r.mu.Lock()
		r.running[runningSessionID] = run
		r.mu.Unlock()
		sent, sendErr := adapter.SendWithAttachments(promptCtx, session.NativeSessionID, initialText, clientMessageID, materialized)
		r.mu.Lock()
		if r.running[runningSessionID] == run {
			delete(r.running, runningSessionID)
		}
		r.mu.Unlock()
		if sendErr != nil {
			return "failed", nil, sendErr
		}
		result = sent
		if sent.Status == "cancelled" {
			// A create command has no incoming session ID; preserve the
			// interrupted marker on the session returned by the agent.
			r.mu.Lock()
			if run.interrupted {
				r.interrupted[runningSessionID] = true
			}
			r.mu.Unlock()
		}
	}
	data, _ := json.Marshal(result)
	return "succeeded", data, nil
}

type codexRunResult struct {
	NativeSessionID      string `json:"nativeSessionId,omitempty"`
	SessionID            string `json:"sessionId,omitempty"`
	ExitCode             int    `json:"exitCode"`
	LastMessage          string `json:"lastMessage,omitempty"`
	Status               string `json:"status,omitempty"`
	UserMessageItemID    string `json:"userMessageItemId,omitempty"`
	Runtime              string `json:"runtime,omitempty"`
	ApprovalsUnavailable bool   `json:"approvalsUnavailable,omitempty"`
}

func (r *Runtime) runCodexResume(ctx context.Context, commandID string, session *ParsedSession, prompt string, descriptors []attachmentDescriptor) (codexRunResult, error) {
	if strings.TrimSpace(prompt) == "" {
		return codexRunResult{}, &commandError{Code: "invalid_payload", Err: errors.New("message text is empty")}
	}
	if session.Cwd != "" {
		if err := r.validateWorkspacePath(session.Cwd); err != nil {
			return codexRunResult{}, &commandError{Code: "invalid_workspace", Err: err}
		}
	}
	if !r.approvalsAvailable() {
		if _, err := exec.LookPath("codex"); err != nil {
			return codexRunResult{}, &commandError{Code: "codex_unavailable", Err: errors.New("codex CLI is not installed or not in PATH")}
		}
	}
	// No wall-clock cap on an agent turn: an explicit stop still cancels runCtx.
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	run := &activeRun{cancel: cancel}
	r.mu.Lock()
	if existing := r.running[session.SessionID]; existing != nil {
		r.mu.Unlock()
		return codexRunResult{}, &commandError{Code: "session_busy", Err: errors.New("this session already has an active Codex run")}
	}
	beforeItems := sessionItemIDs(r.scan.ByID[session.SessionID])
	r.running[session.SessionID] = run
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		if r.running[session.SessionID] == run {
			delete(r.running, session.SessionID)
		}
		r.mu.Unlock()
	}()

	materialized, cleanup, err := r.attachments.Materialize(runCtx, commandID, descriptors)
	if err != nil {
		r.mu.Lock()
		interrupted := run.interrupted
		r.mu.Unlock()
		if interrupted && runCtx.Err() != nil {
			return codexRunResult{Status: "interrupted", SessionID: session.SessionID, NativeSessionID: session.NativeSessionID}, nil
		}
		return codexRunResult{}, err
	}
	defer cleanup()
	r.recordAttachmentProvenance(materialized)
	imagePaths := materializedImagePaths(materialized)

	if r.approvalsAvailable() {
		result, started, err := r.runCodexAppServerTurn(runCtx, appServerTurnOptions{
			SessionID: session.SessionID, NativeSessionID: session.NativeSessionID,
			Cwd: session.Cwd, Model: session.Model, ReasoningEffort: session.ReasoningEffort,
			PermissionMode: session.PermissionMode, Prompt: prompt, ImagePaths: imagePaths, Run: run,
		})
		if err == nil {
			if scan, scanErr := r.scanAll(ctx); scanErr == nil {
				result.UserMessageItemID = findNewUserMessageItemID(scan.ByID[session.SessionID], beforeItems, prompt)
			}
			return result, nil
		}
		r.mu.Lock()
		interrupted := run.interrupted
		r.mu.Unlock()
		if interrupted && (runCtx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			result.Status = "interrupted"
			return result, nil
		}
		if started || commandFailureCode(err) == codexWriterConflict {
			return result, err
		}
		// No turn and no approval was started, so the exec fallback cannot
		// strip a decision. It is surfaced explicitly instead of silently
		// pretending interactive approvals were available.
		r.logger.Warn("codex app-server turn unavailable; falling back to codex exec without interactive approvals", "session", session.SessionID, "error", err)
		r.mu.Lock()
		if active := r.running[session.SessionID]; active == run {
			run.interrupt = nil
		}
		r.mu.Unlock()
		result, execErr := r.runCodexExecResume(runCtx, run, session, prompt, beforeItems, imagePaths)
		if execErr == nil {
			result.Runtime = "codex_exec_fallback"
			result.ApprovalsUnavailable = true
		}
		return result, execErr
	}
	return r.runCodexExecResume(runCtx, run, session, prompt, beforeItems, imagePaths)
}

func (r *Runtime) runCodexExecResume(runCtx context.Context, run *activeRun, session *ParsedSession, prompt string, beforeItems map[string]struct{}, imagePaths []string) (codexRunResult, error) {
	binary, err := exec.LookPath("codex")
	if err != nil {
		return codexRunResult{}, &commandError{Code: "codex_unavailable", Err: errors.New("codex CLI is not installed or not in PATH")}
	}
	args := buildCodexResumeArgs(session.NativeSessionID, session.Model, session.ReasoningEffort, session.PermissionMode, imagePaths...)
	cmd := exec.CommandContext(runCtx, binary, args...)
	cmd.Env = codexEnv(r.cfg.CodexHome)
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return cmd.Process.Signal(os.Interrupt)
	}
	cmd.WaitDelay = 5 * time.Second
	if session.Cwd != "" {
		cmd.Dir = session.Cwd
	}
	cmd.Stdin = strings.NewReader(prompt)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	result := codexRunResult{
		NativeSessionID: session.NativeSessionID, SessionID: session.SessionID,
		LastMessage: lastJSONLineMessage(stdout.String()), Runtime: "codex_exec",
	}
	if cmd.ProcessState != nil {
		result.ExitCode = cmd.ProcessState.ExitCode()
	}
	r.mu.Lock()
	interrupted := run.interrupted
	r.mu.Unlock()
	if interrupted {
		result.Status = "interrupted"
		return result, nil
	}
	if err != nil {
		if runCtx.Err() != nil {
			return result, fmt.Errorf("codex exec interrupted: %w", runCtx.Err())
		}
		if !bytes.Contains(stdout.Bytes(), []byte(`"thread.started"`)) {
			if conflict := codexWriterConflictError(session.NativeSessionID, stderr.String()); conflict != nil {
				return result, conflict
			}
		}
		return result, fmt.Errorf("codex exec failed: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	if scan, scanErr := r.scanAll(runCtx); scanErr == nil {
		result.UserMessageItemID = findNewUserMessageItemID(scan.ByID[session.SessionID], beforeItems, prompt)
	}
	return result, nil
}

func (r *Runtime) runCodexCreate(ctx context.Context, commandID, cwd, prompt, model, reasoningEffort, permissionMode string, descriptors []attachmentDescriptor) (codexRunResult, error) {
	if strings.TrimSpace(cwd) == "" {
		return codexRunResult{}, &commandError{Code: "invalid_workspace", Err: errors.New("cwd is required")}
	}
	if strings.TrimSpace(prompt) == "" {
		return codexRunResult{}, &commandError{Code: "invalid_payload", Err: errors.New("initial message is required for a new Codex session")}
	}
	if err := validateCreateSelection(model, reasoningEffort, permissionMode); err != nil {
		return codexRunResult{}, err
	}
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return codexRunResult{}, &commandError{Code: "invalid_workspace", Err: err}
	}
	if err := r.validateWorkspacePath(abs); err != nil {
		return codexRunResult{}, &commandError{Code: "invalid_workspace", Err: err}
	}
	if !r.approvalsAvailable() {
		if _, err := exec.LookPath("codex"); err != nil {
			return codexRunResult{}, &commandError{Code: "codex_unavailable", Err: errors.New("codex CLI is not installed or not in PATH")}
		}
	}
	materialized, cleanup, err := r.attachments.Materialize(ctx, commandID, descriptors)
	if err != nil {
		return codexRunResult{}, err
	}
	defer cleanup()
	r.recordAttachmentProvenance(materialized)
	imagePaths := materializedImagePaths(materialized)
	// No wall-clock cap on an agent turn: explicit Stop still cancels runCtx.
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if r.approvalsAvailable() {
		run := &activeRun{cancel: cancel}
		result, started, err := r.runCodexAppServerTurn(runCtx, appServerTurnOptions{
			Cwd: abs, Model: model, ReasoningEffort: reasoningEffort, PermissionMode: permissionMode,
			Prompt: prompt, NewSession: true, ImagePaths: imagePaths, Run: run,
		})
		if err == nil {
			result.Status = "created"
			return result, nil
		}
		if started {
			return result, err
		}
		r.logger.Warn("codex app-server create unavailable; falling back to codex exec without interactive approvals", "cwd", abs, "error", err)
		result, execErr := r.runCodexExecCreate(runCtx, abs, prompt, model, reasoningEffort, permissionMode, imagePaths)
		if execErr == nil {
			result.Runtime = "codex_exec_fallback"
			result.ApprovalsUnavailable = true
		}
		return result, execErr
	}
	return r.runCodexExecCreate(runCtx, abs, prompt, model, reasoningEffort, permissionMode, imagePaths)
}

func (r *Runtime) runCodexExecCreate(runCtx context.Context, cwd, prompt, model, reasoningEffort, permissionMode string, imagePaths []string) (codexRunResult, error) {
	binary, err := exec.LookPath("codex")
	if err != nil {
		return codexRunResult{}, &commandError{Code: "codex_unavailable", Err: errors.New("codex CLI is not installed or not in PATH")}
	}
	cmd := exec.CommandContext(runCtx, binary, buildCodexCreateArgs(cwd, model, reasoningEffort, permissionMode, imagePaths...)...)
	cmd.Env = codexEnv(r.cfg.CodexHome)
	cmd.Dir = cwd
	cmd.Stdin = strings.NewReader(prompt)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	result := codexRunResult{ExitCode: 0, Status: "created", Runtime: "codex_exec"}
	if cmd.ProcessState != nil {
		result.ExitCode = cmd.ProcessState.ExitCode()
	}
	result.NativeSessionID = findNativeSessionID(stdout.String())
	if result.NativeSessionID != "" {
		result.SessionID = SessionID(r.state.DeviceID, HarnessID(r.state.DeviceID, "codex", codexHarnessRoot(r.cfg.CodexHome)), result.NativeSessionID)
	}
	result.LastMessage = lastJSONLineMessage(stdout.String())
	if err != nil {
		if runCtx.Err() != nil {
			return result, fmt.Errorf("codex create interrupted: %w", runCtx.Err())
		}
		return result, fmt.Errorf("codex create failed: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	if result.NativeSessionID == "" {
		return result, &commandError{Code: "session_id_missing", Err: errors.New("Codex did not report a native session id")}
	}
	return result, nil
}

func materializedImagePaths(attachments []materializedAttachment) []string {
	paths := make([]string, 0, len(attachments))
	for _, attachment := range attachments {
		if attachment.Image {
			paths = append(paths, attachment.Path)
		}
	}
	return paths
}

// recordAttachmentProvenance remembers which server asset produced each
// materialized temp file. Codex records that temp path in its native session,
// but the file is deleted when the command finishes; the mapping is what lets a
// later scan restore the original Waystation asset instead of a path
// placeholder.
func (r *Runtime) recordAttachmentProvenance(attachments []materializedAttachment) {
	if r.index == nil {
		return
	}
	for _, attachment := range attachments {
		if !attachment.Image || strings.TrimSpace(attachment.Descriptor.ID) == "" {
			continue
		}
		var fileSize, fileMTimeNS int64
		if info, err := os.Stat(attachment.Path); err == nil {
			fileSize, fileMTimeNS = info.Size(), info.ModTime().UnixNano()
		}
		if width, height, ok := imageDimensionsFile(attachment.Path); ok {
			attachment.Descriptor.Width, attachment.Descriptor.Height = width, height
		}
		if err := r.index.SaveAttachmentProvenance(attachment.Path, attachment.Descriptor, fileSize, fileMTimeNS); err != nil {
			r.logger.Warn("persist materialized attachment provenance", "error", err)
		}
	}
}

func sessionItemIDs(session *ParsedSession) map[string]struct{} {
	out := make(map[string]struct{})
	if session == nil {
		return out
	}
	for _, item := range session.Items {
		out[item.ItemID] = struct{}{}
	}
	return out
}

func findNewUserMessageItemID(session *ParsedSession, before map[string]struct{}, prompt string) string {
	if session == nil {
		return ""
	}
	wanted := strings.TrimSpace(prompt)
	for _, item := range session.Items {
		if _, existed := before[item.ItemID]; existed {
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
		if json.Unmarshal(item.PayloadJSON, &payload) != nil || payload.Role != "user" {
			continue
		}
		var parts []string
		for _, block := range payload.Blocks {
			if block.Text != "" {
				parts = append(parts, block.Text)
			}
		}
		if strings.TrimSpace(strings.Join(parts, "\n\n")) == wanted {
			return item.ItemID
		}
	}
	return ""
}

var sessionIDPattern = regexp.MustCompile(`(?i)"(?:thread_id|session_id|threadId|sessionId)"\s*:\s*"([0-9a-f-]{16,})"`)

func findNativeSessionID(output string) string {
	for _, line := range strings.Split(output, "\n") {
		if match := sessionIDPattern.FindStringSubmatch(line); len(match) == 2 {
			return match[1]
		}
	}
	return ""
}

func lastJSONLineMessage(output string) string {
	last := ""
	for _, line := range strings.Split(output, "\n") {
		var event struct {
			Type    string `json:"type"`
			Message string `json:"message"`
			Text    string `json:"text"`
			Item    struct {
				Type    string `json:"type"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"item"`
		}
		if json.Unmarshal([]byte(line), &event) != nil {
			continue
		}
		if event.Message != "" {
			last = event.Message
		}
		if event.Text != "" {
			last = event.Text
		}
		for _, content := range event.Item.Content {
			if content.Text != "" {
				last = content.Text
			}
		}
	}
	return last
}

func websocketURL(serverURL string) (string, error) {
	u, err := url.Parse(serverURL)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("unsupported server scheme: %s", u.Scheme)
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/api/v1/connector/ws"
	return u.String(), nil
}

// ensureWorkspaceForCreate creates one missing leaf directory under a
// configured workspace root. The parent must already exist, be a directory, and
// resolve inside a configured root; this keeps the create gesture bounded
// (no recursive mkdir/symlink escapes) while allowing a new workspace path.
func (r *Runtime) ensureWorkspaceForCreate(candidate string) error {
	value := strings.TrimSpace(candidate)
	if value == "" {
		return errors.New("working directory is required")
	}
	absolute, err := filepath.Abs(value)
	if err != nil {
		return errors.New("working directory is invalid")
	}
	absolute = filepath.Clean(absolute)
	info, statErr := os.Stat(absolute)
	if statErr == nil {
		// Existing directories are validated by the harness-specific create
		// path, which also preserves its own error precedence (for example an
		// unsupported model must be reported before a workspace error).
		if !info.IsDir() {
			return errors.New("working directory is not a directory")
		}
		return nil
	}
	if !errors.Is(statErr, os.ErrNotExist) {
		return errors.New("working directory is not accessible")
	}
	// Resolve the nearest existing ancestor. New intermediate directories are
	// then created normally; any existing symlink in the path is resolved before
	// the root check, so a symlink cannot be used to escape a workspace root.
	ancestor := filepath.Dir(absolute)
	for {
		if _, err := os.Stat(ancestor); err == nil {
			break
		}
		next := filepath.Dir(ancestor)
		if next == ancestor {
			return errors.New("working directory parent does not exist")
		}
		ancestor = next
	}
	realAncestor, err := filepath.EvalSymlinks(ancestor)
	if err != nil {
		return errors.New("working directory parent cannot be resolved")
	}
	if err := r.workspaceWithinRoot(realAncestor); err != nil {
		return err
	}
	if err := os.MkdirAll(absolute, 0o755); err != nil {
		return errors.New("working directory could not be created")
	}
	return nil
}

func (r *Runtime) workspaceWithinRoot(candidate string) error {
	for _, root := range r.cfg.WorkspaceRoots {
		realRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(realRoot, candidate)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil
		}
	}
	return errors.New("working directory is outside configured workspace roots")
}

func (r *Runtime) validateWorkspacePath(candidate string) error {
	info, err := os.Stat(candidate)
	if err != nil || !info.IsDir() {
		return errors.New("working directory does not exist or is not a directory")
	}
	realCandidate, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return errors.New("working directory cannot be resolved")
	}
	for _, root := range r.cfg.WorkspaceRoots {
		realRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(realRoot, realCandidate)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil
		}
	}
	return fmt.Errorf("working directory is outside configured workspace roots")
}

func hostPlatform() string {
	return runtimeOS() + "/" + runtimeArch()
}
