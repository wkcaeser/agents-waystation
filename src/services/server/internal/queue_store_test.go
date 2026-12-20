package internal

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

func queueTestContent(t *testing.T, blocks ...map[string]any) ([]byte, []string) {
	t.Helper()
	raw, err := json.Marshal(blocks)
	if err != nil {
		t.Fatal(err)
	}
	parsed, qerr := parseQueueContent(raw)
	if qerr != nil {
		t.Fatalf("parse content: %v", qerr)
	}
	normalized, qerr := normalizeQueueContent(parsed)
	if qerr != nil {
		t.Fatalf("normalize content: %v", qerr)
	}
	return normalized, parsed.AssetIDs
}

func queueTextContent(t *testing.T, text string) []byte {
	t.Helper()
	content, _ := queueTestContent(t, map[string]any{"type": "text", "text": text})
	return content
}

func queueTestAttachment(t *testing.T, store *Store, userID, sessionID string) string {
	t.Helper()
	ctx := context.Background()
	attachment, err := store.CreateAttachment(ctx, Attachment{
		ID: newID(), UserID: userID, SessionID: sessionID, SHA256: newID(),
		Name: "shot.png", Mime: "image/png", Size: 12, StorageKey: "test/" + newID(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return attachment.ID
}

func TestParseQueueContentLimits(t *testing.T) {
	tooManyBlocks := make([]map[string]any, 21)
	for index := range tooManyBlocks {
		tooManyBlocks[index] = map[string]any{"type": "text", "text": "x"}
	}
	raw, _ := json.Marshal(tooManyBlocks)
	if _, qerr := parseQueueContent(raw); qerr == nil || qerr.Code != "queue_payload_too_large" {
		t.Fatalf("21 blocks error = %v", qerr)
	}
	raw, _ = json.Marshal([]map[string]any{{"type": "text", "text": strings.Repeat("x", queueMaxTextBytes+1)}})
	if _, qerr := parseQueueContent(raw); qerr == nil || qerr.Code != "queue_payload_too_large" {
		t.Fatalf("oversize text error = %v", qerr)
	}
	raw, _ = json.Marshal([]map[string]any{{"type": "image"}})
	if _, qerr := parseQueueContent(raw); qerr == nil || qerr.Code != "queue_asset_invalid" {
		t.Fatalf("asset without id error = %v", qerr)
	}
	raw, _ = json.Marshal([]map[string]any{{"type": "text", "text": "hi"}, {"type": "video", "assetId": "x"}})
	if _, qerr := parseQueueContent(raw); qerr == nil || qerr.Code != "queue_payload_invalid" {
		t.Fatalf("unknown block error = %v", qerr)
	}
	raw, _ = json.Marshal([]map[string]any{{"type": "text", "text": ""}})
	if _, qerr := parseQueueContent(raw); qerr == nil || qerr.Code != "queue_payload_invalid" {
		t.Fatalf("empty content error = %v", qerr)
	}
}

func TestQueueAddIsIdempotentAndBumpsRevisionOnce(t *testing.T) {
	store := NewStore(testStorePool(t))
	fx := setupCommandFixture(t, store)
	ctx := context.Background()
	content := queueTextContent(t, "first")

	first, err := store.QueueAdd(ctx, fx.user.ID, fx.session, "client-1", content, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if !first.Created || first.Item.State != queueStateQueued || first.Item.Position != 1 {
		t.Fatalf("first add = %+v", first)
	}
	second, err := store.QueueAdd(ctx, fx.user.ID, fx.session, "client-1", content, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if second.Created || second.Item.ID != first.Item.ID {
		t.Fatalf("duplicate add = %+v", second)
	}
	if second.Revision != first.Revision {
		t.Fatalf("duplicate changed revision: %d -> %d", first.Revision, second.Revision)
	}
	snapshot, err := store.QueueSnapshot(ctx, fx.user.ID, fx.session)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Items) != 1 || snapshot.Revision != first.Revision {
		t.Fatalf("snapshot = %+v", snapshot)
	}
}

func TestQueueFullAndPrepend(t *testing.T) {
	store := NewStore(testStorePool(t))
	fx := setupCommandFixture(t, store)
	ctx := context.Background()
	content := queueTextContent(t, "item")
	for index := 0; index < queueMaxItems; index++ {
		if _, err := store.QueueAdd(ctx, fx.user.ID, fx.session, "client-"+string(rune('a'+index)), content, nil, false); err != nil {
			t.Fatalf("add %d: %v", index, err)
		}
	}
	if _, err := store.QueueAdd(ctx, fx.user.ID, fx.session, "client-overflow", content, nil, false); !errors.Is(err, errQueueFull) {
		t.Fatalf("overflow error = %v", err)
	}
	other := setupCommandFixture(t, store)
	head, err := store.QueueAdd(ctx, other.user.ID, other.session, "head", content, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	prepended, err := store.QueueAdd(ctx, other.user.ID, other.session, "prepended", content, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if prepended.Item.Position >= head.Item.Position {
		t.Fatalf("prepend position %d >= %d", prepended.Item.Position, head.Item.Position)
	}
	snapshot, err := store.QueueSnapshot(ctx, other.user.ID, other.session)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Items[0].ID != prepended.Item.ID {
		t.Fatalf("prepend not first: %+v", snapshot.Items)
	}
}

func TestQueueUpdateRevisionConflictAndFailedRetry(t *testing.T) {
	store := NewStore(testStorePool(t))
	fx := setupCommandFixture(t, store)
	ctx := context.Background()
	added, err := store.QueueAdd(ctx, fx.user.ID, fx.session, "client-1", queueTextContent(t, "before"), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.QueueUpdate(ctx, fx.user.ID, fx.session, added.Item.ID, added.Item.Revision+1, queueTextContent(t, "stale"), nil); !errors.Is(err, errQueueRevisionConflict) {
		t.Fatalf("stale update error = %v", err)
	}
	updated, err := store.QueueUpdate(ctx, fx.user.ID, fx.session, added.Item.ID, added.Item.Revision, queueTextContent(t, "after"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Item.Revision != added.Item.Revision+1 {
		t.Fatalf("revision = %d", updated.Item.Revision)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE session_queue SET state='failed',last_error='{"code":"command_failed"}'::jsonb WHERE id=$1`, added.Item.ID); err != nil {
		t.Fatal(err)
	}
	retried, err := store.QueueRetry(ctx, fx.user.ID, fx.session, added.Item.ID, updated.Item.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if retried.Item.State != queueStateQueued || retried.Item.DispatchAttempts != 0 {
		t.Fatalf("retried = %+v", retried.Item)
	}
}

func TestQueueRetryClaimGetsFreshCommandID(t *testing.T) {
	store := NewStore(testStorePool(t))
	fx := setupCommandFixture(t, store)
	ctx := context.Background()
	if _, err := store.QueueAdd(ctx, fx.user.ID, fx.session, "client-retry", queueTextContent(t, "please retry"), nil, false); err != nil {
		t.Fatal(err)
	}
	claim := func() (QueueItem, Command) {
		t.Helper()
		item, command, _, err := store.ClaimQueueItem(ctx, fx.session, time.Minute, func(item QueueItem) ([]byte, error) {
			return queueDispatchPayload(item.Content)
		})
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
		return item, command
	}
	item, firstCommand := claim()
	// The Host rejected the first attempt: mark the item failed, then retry it
	// like the queue dock's retry action does.
	if _, err := store.pool.Exec(ctx, `UPDATE session_queue
		SET state='failed',last_error='{"code":"command_failed"}'::jsonb WHERE id=$1`, item.ID); err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.QueueSnapshot(ctx, fx.user.ID, fx.session)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Items) != 1 {
		t.Fatalf("items = %+v", snapshot.Items)
	}
	retried, err := store.QueueRetry(ctx, fx.user.ID, fx.session, item.ID, snapshot.Items[0].Revision)
	if err != nil {
		t.Fatal(err)
	}
	if retried.Item.DispatchAttempts != 0 {
		t.Fatalf("retried attempts = %d", retried.Item.DispatchAttempts)
	}
	// Claiming the retried row must insert a NEW command row: the first attempt's
	// command id is still in `commands`, and reusing it failed the primary key.
	_, secondCommand := claim()
	if secondCommand.ID == firstCommand.ID {
		t.Fatalf("retry reused command id %q", secondCommand.ID)
	}
	if secondCommand.ClientMessageID != "client-retry" {
		t.Fatalf("client message id = %q, want the queue row client item id", secondCommand.ClientMessageID)
	}
}

func TestQueueRemoveIsIdempotent(t *testing.T) {
	store := NewStore(testStorePool(t))
	fx := setupCommandFixture(t, store)
	ctx := context.Background()
	added, err := store.QueueAdd(ctx, fx.user.ID, fx.session, "client-1", queueTextContent(t, "bye"), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.QueueRemove(ctx, fx.user.ID, fx.session, added.Item.ID, added.Item.Revision, false); err != nil {
		t.Fatal(err)
	}
	if _, err := store.QueueRemove(ctx, fx.user.ID, fx.session, added.Item.ID, added.Item.Revision, false); err != nil {
		t.Fatalf("second delete = %v", err)
	}
	snapshot, err := store.QueueSnapshot(ctx, fx.user.ID, fx.session)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Items) != 0 {
		t.Fatalf("snapshot after remove = %+v", snapshot.Items)
	}
}

func TestQueueDispatchResultLifecycle(t *testing.T) {
	store := NewStore(testStorePool(t))
	fx := setupCommandFixture(t, store)
	ctx := context.Background()
	assetID := queueTestAttachment(t, store, fx.user.ID, fx.session)
	content, assetIDs := queueTestContent(t,
		map[string]any{"type": "text", "text": "with image"},
		map[string]any{"type": "image", "assetId": assetID, "mime": "image/png", "name": "shot.png"},
	)
	if _, err := store.QueueAdd(ctx, fx.user.ID, fx.session, "client-1", content, assetIDs, false); err != nil {
		t.Fatal(err)
	}
	item, command, revision, err := store.ClaimQueueItem(ctx, fx.session, time.Minute, func(item QueueItem) ([]byte, error) {
		return queueDispatchPayload(item.Content)
	})
	if err != nil {
		t.Fatal(err)
	}
	if item.State != queueStateDispatching || item.DispatchCommandID != command.ID {
		t.Fatalf("claimed item = %+v", item)
	}
	if command.Kind != "session.send" || !strings.Contains(string(command.PayloadJSON), assetID) {
		t.Fatalf("command = %+v payload=%s", command, command.PayloadJSON)
	}
	if _, _, _, err := store.ClaimQueueItem(ctx, fx.session, time.Minute, func(item QueueItem) ([]byte, error) {
		return queueDispatchPayload(item.Content)
	}); !errors.Is(err, errQueueItemNotFound) {
		t.Fatalf("second claim error = %v", err)
	}
	if _, err := store.MarkCommandDispatched(ctx, command.ID); err != nil {
		t.Fatal(err)
	}
	running, err := store.ApplyCommandResult(ctx, command.HostID, command.UserID, command.ID, commandRunning, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := store.UpdateQueueFromCommandResult(ctx, running)
	if err != nil {
		t.Fatal(err)
	}
	if !outcome.Changed || outcome.SessionID != fx.session || outcome.Revision <= revision {
		t.Fatalf("running outcome = %+v (revision %d)", outcome, revision)
	}
	succeeded, err := store.ApplyCommandResult(ctx, command.HostID, command.UserID, command.ID, commandSucceeded, []byte(`{"status":"ok"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateQueueFromCommandResult(ctx, succeeded); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := store.pool.QueryRow(ctx, `SELECT state FROM session_queue WHERE id=$1`, item.ID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != queueStateDone {
		t.Fatalf("final state = %q", state)
	}
	var assets int
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM session_queue_assets WHERE queue_item_id=$1`, item.ID).Scan(&assets); err != nil {
		t.Fatal(err)
	}
	if assets != 0 {
		t.Fatalf("assets retained = %d", assets)
	}
}

func TestQueueSessionBusyRetriesThenSucceeds(t *testing.T) {
	store := NewStore(testStorePool(t))
	fx := setupCommandFixture(t, store)
	ctx := context.Background()
	if _, err := store.QueueAdd(ctx, fx.user.ID, fx.session, "client-1", queueTextContent(t, "retry me"), nil, false); err != nil {
		t.Fatal(err)
	}
	item, command, _, err := store.ClaimQueueItem(ctx, fx.session, time.Minute, func(item QueueItem) ([]byte, error) {
		return queueDispatchPayload(item.Content)
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkCommandDispatched(ctx, command.ID); err != nil {
		t.Fatal(err)
	}
	failed, err := store.ApplyCommandResult(ctx, command.HostID, command.UserID, command.ID, commandFailed, nil, queueItemErrorJSON("session_busy", "busy"))
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := store.UpdateQueueFromCommandResult(ctx, failed)
	if err != nil {
		t.Fatal(err)
	}
	if !outcome.Retry {
		t.Fatalf("session_busy outcome = %+v", outcome)
	}
	var state string
	var attempts int
	if err := store.pool.QueryRow(ctx, `SELECT state,dispatch_attempts FROM session_queue WHERE id=$1`, item.ID).Scan(&state, &attempts); err != nil {
		t.Fatal(err)
	}
	if state != queueStateQueued || attempts != 1 {
		t.Fatalf("state/attempts = %s/%d", state, attempts)
	}
	// A retry uses a new command id and the same item.
	second, secondCommand, _, err := store.ClaimQueueItem(ctx, fx.session, time.Minute, func(item QueueItem) ([]byte, error) {
		return queueDispatchPayload(item.Content)
	})
	if err != nil {
		t.Fatal(err)
	}
	if second.ID != item.ID || secondCommand.ID == command.ID {
		t.Fatalf("retry claim = %+v / %s", second, secondCommand.ID)
	}
}

// queueDeliverPrompt ingests the durable user/message event a dispatched queue
// item produces once the prompt reaches the Harness. clientMessageID is the id
// carried by the dispatch command (item client id or the synthetic form).
func queueDeliverPrompt(t *testing.T, store *Store, fx commandFixture, item QueueItem, clientMessageID string) {
	t.Helper()
	event := ev2UserMessage("ev-"+item.ID+"-user", "turn-"+item.ID, "rpc-"+item.ID, "queued prompt", time.Now().UnixMilli())
	event.ClientMessageId = clientMessageID
	ev2Ingest(t, store, fx.host.ID, item.SessionID, []*waystationv2.ConversationEvent{event}, false)
}

func queueItemStateAndError(t *testing.T, store *Store, itemID string) (string, int, string, string) {
	t.Helper()
	var state, lastError, commandID string
	var attempts int
	if err := store.pool.QueryRow(context.Background(), `SELECT state,dispatch_attempts,COALESCE(last_error::text,''),COALESCE(dispatch_command_id,'')
		FROM session_queue WHERE id=$1`, itemID).Scan(&state, &attempts, &lastError, &commandID); err != nil {
		t.Fatal(err)
	}
	return state, attempts, lastError, commandID
}

func TestQueueUnknownOutcomeIsCompensated(t *testing.T) {
	store := NewStore(testStorePool(t))
	fx := setupCommandFixture(t, store)
	ctx := context.Background()

	// Unknown outcome, no delivery evidence, retry budget left: re-queue it so
	// the dispatcher re-sends instead of leaving a permanent failed strip.
	if _, err := store.QueueAdd(ctx, fx.user.ID, fx.session, "client-1", queueTextContent(t, "unknown"), nil, false); err != nil {
		t.Fatal(err)
	}
	item, command, _, err := store.ClaimQueueItem(ctx, fx.session, time.Minute, func(item QueueItem) ([]byte, error) {
		return queueDispatchPayload(item.Content)
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkCommandDispatched(ctx, command.ID); err != nil {
		t.Fatal(err)
	}
	unknown, err := store.ApplyCommandResult(ctx, command.HostID, command.UserID, command.ID, commandResultUnknown, nil, queueItemErrorJSON("result_unknown", "unknown"))
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := store.UpdateQueueFromCommandResult(ctx, unknown)
	if err != nil {
		t.Fatal(err)
	}
	if !outcome.Changed || !outcome.Retry {
		t.Fatalf("unknown outcome = %+v, want changed retry", outcome)
	}
	state, attempts, lastError, commandID := queueItemStateAndError(t, store, item.ID)
	if state != queueStateQueued || attempts != 1 || lastError != "" || commandID != "" {
		t.Fatalf("compensated state=%s attempts=%d error=%q command=%q", state, attempts, lastError, commandID)
	}
	// The retry re-claims the same row with a fresh command id.
	second, secondCommand, _, err := store.ClaimQueueItem(ctx, fx.session, time.Minute, func(item QueueItem) ([]byte, error) {
		return queueDispatchPayload(item.Content)
	})
	if err != nil {
		t.Fatal(err)
	}
	if second.ID != item.ID || second.DispatchAttempts != 2 || secondCommand.ID == command.ID {
		t.Fatalf("retry claim = %+v / %s", second, secondCommand.ID)
	}
	succeeded, err := store.ApplyCommandResult(ctx, secondCommand.HostID, secondCommand.UserID, secondCommand.ID, commandSucceeded, []byte(`{"status":"ok"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateQueueFromCommandResult(ctx, succeeded); err != nil {
		t.Fatal(err)
	}

	// Delivery evidence: the durable user message exists, so the same unknown
	// result is a silent success and the row leaves the inbox.
	if _, err := store.QueueAdd(ctx, fx.user.ID, fx.session, "client-1b", queueTextContent(t, "delivered unknown"), nil, false); err != nil {
		t.Fatal(err)
	}
	deliveredItem, deliveredCommand, _, err := store.ClaimQueueItem(ctx, fx.session, time.Minute, func(item QueueItem) ([]byte, error) {
		return queueDispatchPayload(item.Content)
	})
	if err != nil {
		t.Fatal(err)
	}
	queueDeliverPrompt(t, store, fx, deliveredItem, deliveredItem.ClientItemID)
	deliveredUnknown, err := store.ApplyCommandResult(ctx, deliveredCommand.HostID, deliveredCommand.UserID, deliveredCommand.ID, commandResultUnknown, nil, queueItemErrorJSON("result_unknown", "unknown"))
	if err != nil {
		t.Fatal(err)
	}
	deliveredOutcome, err := store.UpdateQueueFromCommandResult(ctx, deliveredUnknown)
	if err != nil {
		t.Fatal(err)
	}
	if !deliveredOutcome.Changed || deliveredOutcome.Retry {
		t.Fatalf("delivered unknown outcome = %+v", deliveredOutcome)
	}
	state, _, lastError, _ = queueItemStateAndError(t, store, deliveredItem.ID)
	if state != queueStateDone || lastError != "" {
		t.Fatalf("delivered unknown state=%s error=%q", state, lastError)
	}

	// Retry budget exhausted: only then a needs_attention row remains, and the
	// sweep abandons it (cancelled) instead of keeping the error strip forever.
	if _, err := store.QueueAdd(ctx, fx.user.ID, fx.session, "client-2", queueTextContent(t, "exhausted"), nil, false); err != nil {
		t.Fatal(err)
	}
	exhausted, exhaustedCommand, _, err := store.ClaimQueueItem(ctx, fx.session, time.Minute, func(item QueueItem) ([]byte, error) {
		return queueDispatchPayload(item.Content)
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE session_queue SET dispatch_attempts=$2 WHERE id=$1`, exhausted.ID, queueMaxDispatchTries); err != nil {
		t.Fatal(err)
	}
	exhaustedUnknown, err := store.ApplyCommandResult(ctx, exhaustedCommand.HostID, exhaustedCommand.UserID, exhaustedCommand.ID, commandResultUnknown, nil, queueItemErrorJSON("result_unknown", "unknown"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateQueueFromCommandResult(ctx, exhaustedUnknown); err != nil {
		t.Fatal(err)
	}
	state, _, lastError, _ = queueItemStateAndError(t, store, exhausted.ID)
	if state != queueStateFailed || !strings.Contains(lastError, "needs_attention") {
		t.Fatalf("exhausted state=%s error=%q", state, lastError)
	}
	if _, err := store.ResolveStuckQueueItems(ctx, 10); err != nil {
		t.Fatal(err)
	}
	state, _, lastError, _ = queueItemStateAndError(t, store, exhausted.ID)
	if state != queueStateCancelled || !strings.Contains(lastError, "needs_attention_abandoned") {
		t.Fatalf("abandoned state=%s error=%q", state, lastError)
	}
}

func TestQueueLeaseRecovery(t *testing.T) {
	store := NewStore(testStorePool(t))
	fx := setupCommandFixture(t, store)
	ctx := context.Background()

	// Command still queued and no delivery evidence: safe to requeue.
	if _, err := store.QueueAdd(ctx, fx.user.ID, fx.session, "client-1", queueTextContent(t, "queued lease"), nil, false); err != nil {
		t.Fatal(err)
	}
	item, command, _, err := store.ClaimQueueItem(ctx, fx.session, time.Minute, func(item QueueItem) ([]byte, error) {
		return queueDispatchPayload(item.Content)
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE session_queue SET lease_expires_at=now()-interval '1 second' WHERE id=$1`, item.ID); err != nil {
		t.Fatal(err)
	}
	outcomes, err := store.RecoverQueueLeases(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(outcomes) != 1 || !outcomes[0].Retry {
		t.Fatalf("lease outcomes = %+v", outcomes)
	}
	var state string
	if err := store.pool.QueryRow(ctx, `SELECT state FROM session_queue WHERE id=$1`, item.ID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != queueStateQueued {
		t.Fatalf("requeued state = %s", state)
	}
	commandState, _ := store.commandByID(ctx, command.ID)
	if commandState.State != commandFailed {
		t.Fatalf("abandoned command state = %s", commandState.State)
	}

	// Command already dispatched, no delivery evidence: the lease expiry is an
	// unknown outcome, so compensate by re-dispatching (attempt < cap).
	second, secondCommand, _, err := store.ClaimQueueItem(ctx, fx.session, time.Minute, func(item QueueItem) ([]byte, error) {
		return queueDispatchPayload(item.Content)
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkCommandDispatched(ctx, secondCommand.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE session_queue SET lease_expires_at=now()-interval '1 second' WHERE id=$1`, second.ID); err != nil {
		t.Fatal(err)
	}
	outcomes, err = store.RecoverQueueLeases(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(outcomes) != 1 || !outcomes[0].Retry {
		t.Fatalf("dispatched lease outcomes = %+v", outcomes)
	}
	if err := store.pool.QueryRow(ctx, `SELECT state FROM session_queue WHERE id=$1`, second.ID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != queueStateQueued {
		t.Fatalf("dispatched lease state = %s", state)
	}

	// Delivered evidence turns an expired lease into done, not a failure.
	third, thirdCommand, _, err := store.ClaimQueueItem(ctx, fx.session, time.Minute, func(item QueueItem) ([]byte, error) {
		return queueDispatchPayload(item.Content)
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkCommandDispatched(ctx, thirdCommand.ID); err != nil {
		t.Fatal(err)
	}
	queueDeliverPrompt(t, store, fx, third, third.ClientItemID)
	if _, err := store.pool.Exec(ctx, `UPDATE session_queue SET lease_expires_at=now()-interval '1 second' WHERE id=$1`, third.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecoverQueueLeases(ctx, 10); err != nil {
		t.Fatal(err)
	}
	if err := store.pool.QueryRow(ctx, `SELECT state FROM session_queue WHERE id=$1`, third.ID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != queueStateDone {
		t.Fatalf("delivered lease state = %s", state)
	}

	// Exhausted budget and no evidence: needs_attention (the sweep abandons it).
	if _, err := store.QueueAdd(ctx, fx.user.ID, fx.session, "client-2", queueTextContent(t, "exhausted lease"), nil, false); err != nil {
		t.Fatal(err)
	}
	fourth, fourthCommand, _, err := store.ClaimQueueItem(ctx, fx.session, time.Minute, func(item QueueItem) ([]byte, error) {
		return queueDispatchPayload(item.Content)
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkCommandDispatched(ctx, fourthCommand.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE session_queue SET dispatch_attempts=$2,lease_expires_at=now()-interval '1 second' WHERE id=$1`,
		fourth.ID, queueMaxDispatchTries); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecoverQueueLeases(ctx, 10); err != nil {
		t.Fatal(err)
	}
	var lastError string
	if err := store.pool.QueryRow(ctx, `SELECT state,COALESCE(last_error::text,'') FROM session_queue WHERE id=$1`, fourth.ID).Scan(&state, &lastError); err != nil {
		t.Fatal(err)
	}
	if state != queueStateFailed || !strings.Contains(lastError, "needs_attention") {
		t.Fatalf("exhausted lease state/error = %s/%s", state, lastError)
	}
}

func TestResolveStuckQueueItemsAbandonsStaleRows(t *testing.T) {
	store := NewStore(testStorePool(t))
	fx := setupCommandFixture(t, store)
	ctx := context.Background()
	added, err := store.QueueAdd(ctx, fx.user.ID, fx.session, "stuck-stale", queueTextContent(t, "hours old"), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	// A needs_attention row that has been sitting for hours (e.g. left by a
	// Connector restart before this compensation existed) must not be re-sent as
	// a surprise turn; it is abandoned and leaves the inbox.
	if _, err := store.pool.Exec(ctx, `UPDATE session_queue
		SET state='failed',dispatch_attempts=1,last_error=$2::jsonb,dispatch_command_id=NULL,
		    updated_at=now()-interval '2 hours'
		WHERE id=$1`, added.Item.ID,
		string(queueItemErrorJSON("needs_attention", "the connector restarted or the command result is unknown; the prompt was not re-sent"))); err != nil {
		t.Fatal(err)
	}
	outcomes, err := store.ResolveStuckQueueItems(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(outcomes) != 1 || outcomes[0].Retry {
		t.Fatalf("outcomes = %+v", outcomes)
	}
	state, _, lastError, _ := queueItemStateAndError(t, store, added.Item.ID)
	if state != queueStateCancelled || !strings.Contains(lastError, "needs_attention_abandoned") {
		t.Fatalf("stale row state=%s error=%q", state, lastError)
	}
}

func TestResolveStuckQueueItems(t *testing.T) {
	store := NewStore(testStorePool(t))
	fx := setupCommandFixture(t, store)
	ctx := context.Background()

	// Simulate the rows a pre-compensation deployment left behind: terminal
	// failed/needs_attention rows in the inbox with different delivery evidence
	// and attempt counts.
	addStuck := func(clientID, text string, attempts int) QueueItem {
		added, err := store.QueueAdd(ctx, fx.user.ID, fx.session, clientID, queueTextContent(t, text), nil, false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.pool.Exec(ctx, `UPDATE session_queue
			SET state='failed',dispatch_attempts=$2,last_error=$3::jsonb,dispatch_command_id=NULL,updated_at=now()
			WHERE id=$1`, added.Item.ID, attempts,
			string(queueItemErrorJSON("needs_attention", "the connector restarted or the command result is unknown; the prompt was not re-sent"))); err != nil {
			t.Fatal(err)
		}
		return added.Item
	}
	delivered := addStuck("stuck-delivered", "already delivered", 1)
	queueDeliverPrompt(t, store, fx, delivered, delivered.ClientItemID)
	toRetry := addStuck("stuck-retry", "not delivered", 1)
	abandoned := addStuck("stuck-abandoned", "never proves delivery", queueMaxDispatchTries)
	// A row that is not needs_attention (or not failed) must be left alone.
	done, err := store.QueueAdd(ctx, fx.user.ID, fx.session, "stuck-done", queueTextContent(t, "done"), nil, false)
	if err != nil {
		t.Fatal(err)
	}

	outcomes, err := store.ResolveStuckQueueItems(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(outcomes) != 3 {
		t.Fatalf("resolved outcomes = %d: %+v", len(outcomes), outcomes)
	}
	state, _, lastError, _ := queueItemStateAndError(t, store, delivered.ID)
	if state != queueStateDone || lastError != "" {
		t.Fatalf("delivered stuck row state=%s error=%q", state, lastError)
	}
	state, _, lastError, commandID := queueItemStateAndError(t, store, toRetry.ID)
	if state != queueStateQueued || lastError != "" || commandID != "" {
		t.Fatalf("retry stuck row state=%s error=%q command=%q", state, lastError, commandID)
	}
	state, _, lastError, _ = queueItemStateAndError(t, store, abandoned.ID)
	if state != queueStateCancelled || !strings.Contains(lastError, "needs_attention_abandoned") {
		t.Fatalf("abandoned stuck row state=%s error=%q", state, lastError)
	}
	state, _, _, _ = queueItemStateAndError(t, store, done.Item.ID)
	if state != queueStateQueued {
		t.Fatalf("untouched row state = %s", state)
	}
	// Idempotent: a second sweep finds nothing to resolve.
	again, err := store.ResolveStuckQueueItems(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != 0 {
		t.Fatalf("second sweep resolved %d rows: %+v", len(again), again)
	}
}

func TestQueueAssetsBlockDeletion(t *testing.T) {
	store := NewStore(testStorePool(t))
	fx := setupCommandFixture(t, store)
	ctx := context.Background()
	assetID := queueTestAttachment(t, store, fx.user.ID, fx.session)
	content, assetIDs := queueTestContent(t, map[string]any{"type": "file", "assetId": assetID, "name": "spec.pdf"})
	added, err := store.QueueAdd(ctx, fx.user.ID, fx.session, "client-1", content, assetIDs, false)
	if err != nil {
		t.Fatal(err)
	}
	inUse, err := store.QueueAssetInUse(ctx, assetID)
	if err != nil {
		t.Fatal(err)
	}
	if !inUse {
		t.Fatal("queued asset must be in use")
	}
	if _, err := store.QueueRemove(ctx, fx.user.ID, fx.session, added.Item.ID, added.Item.Revision, false); err != nil {
		t.Fatal(err)
	}
	inUse, err = store.QueueAssetInUse(ctx, assetID)
	if err != nil {
		t.Fatal(err)
	}
	if inUse {
		t.Fatal("removed item must release its asset")
	}
}

func TestQueueSteerPayloadKeepsAttachments(t *testing.T) {
	content := []byte(`[{"type":"file","assetId":"asset-1","mime":"image/png","name":"shot.png"},{"type":"text","text":"look"}]`)
	payload, assetIDs, err := queueSteerPayload(content)
	if err != nil {
		t.Fatal(err)
	}
	if len(assetIDs) != 1 || assetIDs[0] != "asset-1" {
		t.Fatalf("asset ids = %v", assetIDs)
	}
	var decoded struct {
		Text          string   `json:"text"`
		Mode          string   `json:"mode"`
		AttachmentIDs []string `json:"attachmentIds"`
	}
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Text != "look" || decoded.Mode != "steer" || len(decoded.AttachmentIDs) != 1 || decoded.AttachmentIDs[0] != "asset-1" {
		t.Fatalf("steer payload = %+v", decoded)
	}
}

func TestQueueSteerClaimAndResult(t *testing.T) {
	store := NewStore(testStorePool(t))
	fx := setupCommandFixture(t, store)
	ctx := context.Background()
	// Steer capability lives on the harness descriptor, not on a provider name.
	harnessByKey, err := store.UpsertHarnesses(ctx, fx.user.ID, fx.host.ID, []*waystationv2.HarnessDescriptor{{
		HarnessId: fx.harness, Kind: "codex", DisplayName: "Codex", Enabled: true, SyncPolicy: "on_open",
		Capabilities: []string{"send", "steer"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	_ = harnessByKey
	caps, err := store.SessionHarnessCapabilities(ctx, fx.user.ID, fx.session)
	if err != nil || !containsString(caps, "steer") {
		t.Fatalf("harness caps = %v err=%v", caps, err)
	}
	added, err := store.QueueAdd(ctx, fx.user.ID, fx.session, "client-1", queueTextContent(t, "steer me"), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	payload, _, err := queueSteerPayload(added.Item.Content)
	if err != nil {
		t.Fatal(err)
	}
	item, command, _, err := store.QueueSteerClaim(ctx, fx.user.ID, fx.session, added.Item.ID, added.Item.Revision, "queue-steer:"+uuid.NewString(), payload, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if item.State != queueStateDispatching || command.Kind != "session.send" {
		t.Fatalf("steer claim = %+v / %+v", item, command)
	}
	if _, err := store.MarkCommandDispatched(ctx, command.ID); err != nil {
		t.Fatal(err)
	}
	running, err := store.ApplyCommandResult(ctx, command.HostID, command.UserID, command.ID, commandRunning, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateQueueFromCommandResult(ctx, running); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := store.pool.QueryRow(ctx, `SELECT state FROM session_queue WHERE id=$1`, item.ID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != queueStateDone {
		t.Fatalf("steer item state = %s", state)
	}
}

func TestQueueSteerFailureFallsBackToQueued(t *testing.T) {
	store := NewStore(testStorePool(t))
	fx := setupCommandFixture(t, store)
	ctx := context.Background()
	added, err := store.QueueAdd(ctx, fx.user.ID, fx.session, "client-1", queueTextContent(t, "fallback"), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	payload, _, err := queueSteerPayload(added.Item.Content)
	if err != nil {
		t.Fatal(err)
	}
	item, command, _, err := store.QueueSteerClaim(ctx, fx.user.ID, fx.session, added.Item.ID, added.Item.Revision, "queue-steer:"+uuid.NewString(), payload, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkCommandDispatched(ctx, command.ID); err != nil {
		t.Fatal(err)
	}
	failed, err := store.ApplyCommandResult(ctx, command.HostID, command.UserID, command.ID, commandFailed, nil, queueItemErrorJSON("session/steer-unavailable", "not steerable"))
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := store.UpdateQueueFromCommandResult(ctx, failed)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Retry {
		t.Fatalf("steer fallback should not be a retry: %+v", outcome)
	}
	var state string
	if err := store.pool.QueryRow(ctx, `SELECT state FROM session_queue WHERE id=$1`, item.ID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != queueStateQueued {
		t.Fatalf("steer fallback state = %s", state)
	}
}

func TestQueueUserIsolation(t *testing.T) {
	store := NewStore(testStorePool(t))
	fx := setupCommandFixture(t, store)
	other := setupCommandFixture(t, store)
	ctx := context.Background()
	if _, err := store.QueueAdd(ctx, fx.user.ID, fx.session, "client-1", queueTextContent(t, "private"), nil, false); err != nil {
		t.Fatal(err)
	}
	if _, err := store.QueueSnapshot(ctx, other.user.ID, fx.session); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign snapshot error = %v", err)
	}
	if _, err := store.QueueAdd(ctx, other.user.ID, fx.session, "client-2", queueTextContent(t, "hijack"), nil, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign add error = %v", err)
	}
}

// applyMigrationsUpTo applies the embedded migrations through the named file,
// so the queue migration can be tested against a real pre-014 database.
func applyMigrationsUpTo(t *testing.T, pool *pgxpool.Pool, last string) {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		t.Fatal(err)
	}
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") || entry.Name() > last {
			continue
		}
		body, err := migrationsFS.ReadFile("migrations/" + entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		for _, stmt := range splitSQL(string(body)) {
			if _, err := pool.Exec(ctx, stmt); err != nil {
				t.Fatalf("migration %s: %v", entry.Name(), err)
			}
		}
		if _, err := pool.Exec(ctx, `INSERT INTO schema_migrations(version) VALUES($1)`, entry.Name()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSessionQueueMigrationIsAdditiveAndReversible(t *testing.T) {
	dbURL := strings.TrimSpace(os.Getenv("WAYSTATION_TEST_DB_URL"))
	if dbURL == "" {
		t.Skip("WAYSTATION_TEST_DB_URL is not set; skipping PostgreSQL migration test")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	schema := "waystation_queue_migration_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+quoted); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+quoted+" CASCADE")
		admin.Close()
	})
	cfg, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	// Pre-014 schema with an existing session.
	applyMigrationsUpTo(t, pool, "013_push_subscriptions.sql")
	store := NewStore(pool)
	user, err := store.CreateUser(ctx, "migration-"+uuid.NewString()+"@example.com", "hash", "Migration")
	if err != nil {
		t.Fatal(err)
	}
	code, err := store.CreatePairingCode(ctx, user.ID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	host, _, _, err := store.PairConnector(ctx, code, uuid.NewString(), "Host", "host", "linux", "test", "desktop")
	if err != nil {
		t.Fatal(err)
	}
	harnessID := uuid.NewString()
	sessionID := uuid.NewString()
	harnessByKey, err := store.UpsertHarnesses(ctx, user.ID, host.ID, []*waystationv2.HarnessDescriptor{{
		HarnessId: harnessID, Kind: "codex", DisplayName: "Codex", Enabled: true, SyncPolicy: "on_open",
	}})
	if err != nil {
		t.Fatal(err)
	}
	_ = harnessByKey
	// Insert with the pre-014/pre-015 column set so the additive migrations are
	// exercised against a real old schema.
	if _, err := pool.Exec(ctx, `INSERT INTO agent_sessions
		(id,user_id,host_id,harness_id,native_session_id,origin,title,cwd,latest_native_msg_id,materialization,source_state)
		VALUES($1,$2,$3,$4,'native-migration','scanned','Pre-014','', '', 'metadata_only','available')`,
		sessionID, user.ID, host.ID, harnessID); err != nil {
		t.Fatal(err)
	}

	// Apply 014 only: the old session gets queue_revision=0 (no backfill).
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var revision int64
	if err := pool.QueryRow(ctx, `SELECT queue_revision FROM agent_sessions WHERE id=$1`, sessionID).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	if revision != 0 {
		t.Fatalf("queue_revision backfill = %d", revision)
	}
	if _, err := store.QueueAdd(ctx, user.ID, sessionID, "client-1", queueTextContent(t, "post migration"), nil, false); err != nil {
		t.Fatalf("queue after migration: %v", err)
	}

	// Rollback: drop the new objects and prove the old read path still works.
	for _, stmt := range []string{
		`DROP TABLE session_queue_assets`,
		`DROP TABLE session_queue`,
		`ALTER TABLE agent_sessions DROP COLUMN queue_revision`,
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("rollback %q: %v", stmt, err)
		}
	}
	if _, err := store.GetSession(ctx, user.ID, sessionID); err != nil {
		t.Fatalf("old session read after rollback: %v", err)
	}
	if _, _, err := store.ListSessions(ctx, user.ID, "", "", 10, ""); err != nil {
		t.Fatalf("old session list after rollback: %v", err)
	}
}

func TestQueueFailedItemRetainsAssetsUntilDelete(t *testing.T) {
	store := NewStore(testStorePool(t))
	fx := setupCommandFixture(t, store)
	ctx := context.Background()
	assetID := queueTestAttachment(t, store, fx.user.ID, fx.session)
	content, assetIDs := queueTestContent(t,
		map[string]any{"type": "text", "text": "attachment failure"},
		map[string]any{"type": "file", "assetId": assetID, "name": "spec.pdf"},
	)
	if _, err := store.QueueAdd(ctx, fx.user.ID, fx.session, "client-1", content, assetIDs, false); err != nil {
		t.Fatal(err)
	}
	item, command, _, err := store.ClaimQueueItem(ctx, fx.session, time.Minute, func(item QueueItem) ([]byte, error) {
		return queueDispatchPayload(item.Content)
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.MarkCommandDispatched(ctx, command.ID); err != nil {
		t.Fatal(err)
	}
	failed, err := store.ApplyCommandResult(ctx, command.HostID, command.UserID, command.ID, commandFailed, nil, queueItemErrorJSON("command_failed", "boom"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateQueueFromCommandResult(ctx, failed); err != nil {
		t.Fatal(err)
	}
	var assets int
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM session_queue_assets WHERE queue_item_id=$1`, item.ID).Scan(&assets); err != nil {
		t.Fatal(err)
	}
	if assets != 1 {
		t.Fatalf("failed item assets = %d, want 1", assets)
	}
	inUse, err := store.QueueAssetInUse(ctx, assetID)
	if err != nil || !inUse {
		t.Fatalf("asset in use = %v err=%v", inUse, err)
	}
	var revision int64
	if err := store.pool.QueryRow(ctx, `SELECT revision FROM session_queue WHERE id=$1`, item.ID).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	if _, err := store.QueueRemove(ctx, fx.user.ID, fx.session, item.ID, revision, false); err != nil {
		t.Fatal(err)
	}
	inUse, err = store.QueueAssetInUse(ctx, assetID)
	if err != nil || inUse {
		t.Fatalf("asset after delete in use = %v err=%v", inUse, err)
	}
}
