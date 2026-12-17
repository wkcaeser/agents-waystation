package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

const queueSelectColumns = `id,session_id,user_id,host_id,position,placement,state,content,client_item_id,revision,COALESCE(dispatch_command_id,''),dispatch_attempts,lease_expires_at,COALESCE(last_error::text,''),created_at,updated_at`

func scanQueueItem(row pgx.Row) (QueueItem, error) {
	var item QueueItem
	var lastError string
	err := row.Scan(&item.ID, &item.SessionID, &item.UserID, &item.HostID, &item.Position, &item.Placement,
		&item.State, &item.Content, &item.ClientItemID, &item.Revision, &item.DispatchCommandID,
		&item.DispatchAttempts, &item.LeaseExpiresAt, &lastError, &item.CreatedAt, &item.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return QueueItem{}, ErrNotFound
	}
	if err != nil {
		return QueueItem{}, err
	}
	if lastError != "" {
		item.LastError = []byte(lastError)
	}
	return item, nil
}

// lockQueueSession locks the session row and returns its owner/host/revision.
// It returns ErrNotFound for a missing or foreign session and for an archived
// session (archived sessions never dispatch).
func lockQueueSession(ctx context.Context, tx pgx.Tx, userID, sessionID string) (hostID string, revision int64, err error) {
	var archived *time.Time
	err = tx.QueryRow(ctx, `SELECT host_id, queue_revision, archived_at FROM agent_sessions
		WHERE id=$1 AND user_id=$2 FOR UPDATE`, sessionID, userID).Scan(&hostID, &revision, &archived)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", 0, ErrNotFound
	}
	if err != nil {
		return "", 0, err
	}
	if archived != nil {
		return "", 0, ErrNotFound
	}
	return hostID, revision, nil
}

func (s *Store) queueSessionRevision(ctx context.Context, tx pgx.Tx, sessionID string) (int64, error) {
	var revision int64
	if err := tx.QueryRow(ctx, `UPDATE agent_sessions SET queue_revision=queue_revision+1
		WHERE id=$1 RETURNING queue_revision`, sessionID).Scan(&revision); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, ErrNotFound
		}
		return 0, err
	}
	return revision, nil
}

// ValidateQueueAssets proves every referenced asset exists and belongs to the
// user. A row exists only after a completed upload.
func (s *Store) ValidateQueueAssets(ctx context.Context, userID string, assetIDs []string) error {
	if len(assetIDs) == 0 {
		return nil
	}
	var count int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM attachments WHERE user_id=$1 AND id = ANY($2)`,
		userID, assetIDs).Scan(&count); err != nil {
		return err
	}
	if count != len(assetIDs) {
		return errQueueAssetInvalid
	}
	return nil
}

func validateQueueAssetsTx(ctx context.Context, tx pgx.Tx, userID string, assetIDs []string) error {
	if len(assetIDs) == 0 {
		return nil
	}
	var count int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM attachments WHERE user_id=$1 AND id = ANY($2)`,
		userID, assetIDs).Scan(&count); err != nil {
		return err
	}
	if count != len(assetIDs) {
		return errQueueAssetInvalid
	}
	return nil
}

func replaceQueueAssets(ctx context.Context, tx pgx.Tx, itemID string, assetIDs []string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM session_queue_assets WHERE queue_item_id=$1`, itemID); err != nil {
		return err
	}
	for _, assetID := range assetIDs {
		if _, err := tx.Exec(ctx, `INSERT INTO session_queue_assets(queue_item_id,attachment_id) VALUES($1,$2)
			ON CONFLICT DO NOTHING`, itemID, assetID); err != nil {
			return err
		}
	}
	return nil
}

// QueueSnapshot returns the inbox-visible queue (queued + failed) and the
// session revision. Foreign or missing sessions are ErrNotFound.
func (s *Store) QueueSnapshot(ctx context.Context, userID, sessionID string) (QueueSnapshot, error) {
	if resolved, err := s.ResolveSessionID(ctx, userID, sessionID); err != nil {
		return QueueSnapshot{}, err
	} else {
		sessionID = resolved
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return QueueSnapshot{}, err
	}
	defer tx.Rollback(ctx)
	var revision int64
	if err := tx.QueryRow(ctx, `SELECT queue_revision FROM agent_sessions WHERE id=$1 AND user_id=$2`,
		sessionID, userID).Scan(&revision); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return QueueSnapshot{}, ErrNotFound
		}
		return QueueSnapshot{}, err
	}
	rows, err := tx.Query(ctx, `SELECT `+queueSelectColumns+` FROM session_queue
		WHERE session_id=$1 AND state IN ('queued','failed')
		ORDER BY position ASC, created_at ASC`, sessionID)
	if err != nil {
		return QueueSnapshot{}, err
	}
	defer rows.Close()
	out := QueueSnapshot{SessionID: sessionID, Revision: revision}
	for rows.Next() {
		item, err := scanQueueItem(rows)
		if err != nil {
			return QueueSnapshot{}, err
		}
		out.Items = append(out.Items, item)
	}
	if err := rows.Err(); err != nil {
		return QueueSnapshot{}, err
	}
	return out, tx.Commit(ctx)
}

// QueueSnapshotByRevision is QueueSnapshot for internal callers that already
// know the owner. It avoids a second ownership check on broadcast paths.
func (s *Store) QueueSnapshotForOwner(ctx context.Context, userID, sessionID string) (QueueSnapshot, error) {
	return s.QueueSnapshot(ctx, userID, sessionID)
}

type QueueAddResult struct {
	Item     QueueItem
	Revision int64
	Created  bool
}

// QueueAdd inserts one item. A duplicate clientItemId returns the original row
// with Created=false and never resets its position.
func (s *Store) QueueAdd(ctx context.Context, userID, sessionID, clientItemID string, content []byte, assetIDs []string, prepend bool) (QueueAddResult, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return QueueAddResult{}, err
	}
	defer tx.Rollback(ctx)
	hostID, _, err := lockQueueSession(ctx, tx, userID, sessionID)
	if err != nil {
		return QueueAddResult{}, err
	}
	existing, err := scanQueueItem(tx.QueryRow(ctx, `SELECT `+queueSelectColumns+` FROM session_queue
		WHERE session_id=$1 AND client_item_id=$2`, sessionID, clientItemID))
	if err == nil {
		// A duplicate clientItemId is a pure read: no position, revision, or
		// queue_revision change (idempotency).
		var revision int64
		if revErr := tx.QueryRow(ctx, `SELECT queue_revision FROM agent_sessions WHERE id=$1`, sessionID).Scan(&revision); revErr != nil {
			return QueueAddResult{}, revErr
		}
		return QueueAddResult{Item: existing, Revision: revision, Created: false}, tx.Commit(ctx)
	}
	if !errors.Is(err, ErrNotFound) {
		return QueueAddResult{}, err
	}
	var pending int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM session_queue
		WHERE session_id=$1 AND state IN ('queued','failed')`, sessionID).Scan(&pending); err != nil {
		return QueueAddResult{}, err
	}
	if pending >= queueMaxItems {
		return QueueAddResult{}, errQueueFull
	}
	if err := validateQueueAssetsTx(ctx, tx, userID, assetIDs); err != nil {
		return QueueAddResult{}, err
	}
	var position int64
	query := `SELECT COALESCE(MAX(position),0)+1 FROM session_queue WHERE session_id=$1`
	if prepend {
		query = `SELECT COALESCE(MIN(position),1)-1 FROM session_queue WHERE session_id=$1`
	}
	if err := tx.QueryRow(ctx, query, sessionID).Scan(&position); err != nil {
		return QueueAddResult{}, err
	}
	item := QueueItem{
		ID: newID(), SessionID: sessionID, UserID: userID, Position: position,
		Placement: queuePlacementNextTurn, State: queueStateQueued, Content: content,
		ClientItemID: clientItemID, Revision: 1,
	}
	var lastError string
	if err := tx.QueryRow(ctx, `INSERT INTO session_queue
		(id,session_id,user_id,host_id,position,placement,state,content,client_item_id,revision)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,1)
		RETURNING `+queueSelectColumns,
		item.ID, sessionID, userID, hostID, position, item.Placement, item.State, content, clientItemID).Scan(
		&item.ID, &item.SessionID, &item.UserID, &item.HostID, &item.Position, &item.Placement, &item.State,
		&item.Content, &item.ClientItemID, &item.Revision, &item.DispatchCommandID, &item.DispatchAttempts,
		&item.LeaseExpiresAt, &lastError, &item.CreatedAt, &item.UpdatedAt); err != nil {
		return QueueAddResult{}, err
	}
	if lastError != "" {
		item.LastError = []byte(lastError)
	}
	if err := replaceQueueAssets(ctx, tx, item.ID, assetIDs); err != nil {
		return QueueAddResult{}, err
	}
	revision, err := s.queueSessionRevision(ctx, tx, sessionID)
	if err != nil {
		return QueueAddResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return QueueAddResult{}, err
	}
	return QueueAddResult{Item: item, Revision: revision, Created: true}, nil
}

type QueueUpdateResult struct {
	Item     QueueItem
	Revision int64
}

func (s *Store) QueueUpdate(ctx context.Context, userID, sessionID, itemID string, expectedRevision int64, content []byte, assetIDs []string) (QueueUpdateResult, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return QueueUpdateResult{}, err
	}
	defer tx.Rollback(ctx)
	if _, _, err := lockQueueSession(ctx, tx, userID, sessionID); err != nil {
		return QueueUpdateResult{}, err
	}
	item, err := scanQueueItem(tx.QueryRow(ctx, `SELECT `+queueSelectColumns+` FROM session_queue
		WHERE id=$1 AND session_id=$2 FOR UPDATE`, itemID, sessionID))
	if errors.Is(err, ErrNotFound) {
		return QueueUpdateResult{}, errQueueItemNotFound
	}
	if err != nil {
		return QueueUpdateResult{}, err
	}
	if item.State != queueStateQueued && item.State != queueStateFailed {
		return QueueUpdateResult{}, errQueueItemNotFound
	}
	if expectedRevision > 0 && item.Revision != expectedRevision {
		return QueueUpdateResult{}, errQueueRevisionConflict
	}
	if err := validateQueueAssetsTx(ctx, tx, userID, assetIDs); err != nil {
		return QueueUpdateResult{}, err
	}
	nextState := item.State
	attempts := item.DispatchAttempts
	if item.State == queueStateFailed {
		// PATCH on a failed row is an explicit retry.
		nextState = queueStateQueued
		attempts = 0
	}
	updated, err := scanQueueItem(tx.QueryRow(ctx, `UPDATE session_queue
		SET content=$3,state=$4,dispatch_attempts=$5,last_error=NULL,lease_expires_at=NULL,
		    revision=revision+1,updated_at=now()
		WHERE id=$1 AND session_id=$2
		RETURNING `+queueSelectColumns, itemID, sessionID, content, nextState, attempts))
	if err != nil {
		return QueueUpdateResult{}, err
	}
	if err := replaceQueueAssets(ctx, tx, itemID, assetIDs); err != nil {
		return QueueUpdateResult{}, err
	}
	revision, err := s.queueSessionRevision(ctx, tx, sessionID)
	if err != nil {
		return QueueUpdateResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return QueueUpdateResult{}, err
	}
	return QueueUpdateResult{Item: updated, Revision: revision}, nil
}

// QueueRemove cancels one item (or every non-terminal item with all=true).
// Missing and already-terminal items are idempotent no-ops.
func (s *Store) QueueRemove(ctx context.Context, userID, sessionID, itemID string, expectedRevision int64, all bool) (int64, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	if _, _, err := lockQueueSession(ctx, tx, userID, sessionID); err != nil {
		return 0, err
	}
	if all {
		rows, err := tx.Query(ctx, `UPDATE session_queue
			SET state='cancelled',revision=revision+1,updated_at=now()
			WHERE session_id=$1 AND state IN ('queued','failed')
			RETURNING id`, sessionID)
		if err != nil {
			return 0, err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return 0, err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return 0, err
		}
		for _, id := range ids {
			if _, err := tx.Exec(ctx, `DELETE FROM session_queue_assets WHERE queue_item_id=$1`, id); err != nil {
				return 0, err
			}
		}
		if len(ids) == 0 {
			return 0, tx.Commit(ctx)
		}
		revision, err := s.queueSessionRevision(ctx, tx, sessionID)
		if err != nil {
			return 0, err
		}
		return revision, tx.Commit(ctx)
	}
	item, err := scanQueueItem(tx.QueryRow(ctx, `SELECT `+queueSelectColumns+` FROM session_queue
		WHERE id=$1 AND session_id=$2 FOR UPDATE`, itemID, sessionID))
	if errors.Is(err, ErrNotFound) {
		return 0, tx.Commit(ctx)
	}
	if err != nil {
		return 0, err
	}
	if item.State == queueStateDispatching || item.State == queueStateDispatched {
		return 0, errQueueItemNotFound
	}
	if item.State == queueStateDone || item.State == queueStateCancelled {
		return 0, tx.Commit(ctx)
	}
	if expectedRevision > 0 && item.Revision != expectedRevision {
		return 0, errQueueRevisionConflict
	}
	if _, err := tx.Exec(ctx, `UPDATE session_queue SET state='cancelled',revision=revision+1,updated_at=now()
		WHERE id=$1`, itemID); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM session_queue_assets WHERE queue_item_id=$1`, itemID); err != nil {
		return 0, err
	}
	revision, err := s.queueSessionRevision(ctx, tx, sessionID)
	if err != nil {
		return 0, err
	}
	return revision, tx.Commit(ctx)
}

// QueueRetry moves one failed item back to queued with a fresh attempt budget.
func (s *Store) QueueRetry(ctx context.Context, userID, sessionID, itemID string, expectedRevision int64) (QueueUpdateResult, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return QueueUpdateResult{}, err
	}
	defer tx.Rollback(ctx)
	if _, _, err := lockQueueSession(ctx, tx, userID, sessionID); err != nil {
		return QueueUpdateResult{}, err
	}
	item, err := scanQueueItem(tx.QueryRow(ctx, `SELECT `+queueSelectColumns+` FROM session_queue
		WHERE id=$1 AND session_id=$2 FOR UPDATE`, itemID, sessionID))
	if errors.Is(err, ErrNotFound) || (err == nil && item.State != queueStateFailed) {
		return QueueUpdateResult{}, errQueueItemNotFound
	}
	if err != nil {
		return QueueUpdateResult{}, err
	}
	if expectedRevision > 0 && item.Revision != expectedRevision {
		return QueueUpdateResult{}, errQueueRevisionConflict
	}
	updated, err := scanQueueItem(tx.QueryRow(ctx, `UPDATE session_queue
		SET state='queued',dispatch_attempts=0,last_error=NULL,lease_expires_at=NULL,
		    revision=revision+1,updated_at=now()
		WHERE id=$1 RETURNING `+queueSelectColumns, itemID))
	if err != nil {
		return QueueUpdateResult{}, err
	}
	revision, err := s.queueSessionRevision(ctx, tx, sessionID)
	if err != nil {
		return QueueUpdateResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return QueueUpdateResult{}, err
	}
	return QueueUpdateResult{Item: updated, Revision: revision}, nil
}

// ClaimQueueItem atomically moves the head item to dispatching and persists
// the dispatch command before the caller writes anything to the wire. build
// converts the stored content into the session.send payload inside the same
// transaction.
func (s *Store) ClaimQueueItem(ctx context.Context, sessionID string, ttl time.Duration, build func(QueueItem) ([]byte, error)) (QueueItem, Command, int64, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return QueueItem{}, Command{}, 0, err
	}
	defer tx.Rollback(ctx)
	var userID, hostID string
	var archived *time.Time
	if err := tx.QueryRow(ctx, `SELECT user_id,host_id,archived_at FROM agent_sessions
		WHERE id=$1 FOR UPDATE`, sessionID).Scan(&userID, &hostID, &archived); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return QueueItem{}, Command{}, 0, ErrNotFound
		}
		return QueueItem{}, Command{}, 0, err
	}
	if archived != nil {
		return QueueItem{}, Command{}, 0, ErrNotFound
	}
	var active bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM session_queue
		WHERE session_id=$1 AND state IN ('dispatching','dispatched'))`, sessionID).Scan(&active); err != nil {
		return QueueItem{}, Command{}, 0, err
	}
	if active {
		return QueueItem{}, Command{}, 0, errQueueItemNotFound
	}
	item, err := scanQueueItem(tx.QueryRow(ctx, `SELECT `+queueSelectColumns+` FROM session_queue
		WHERE session_id=$1 AND state='queued'
		ORDER BY position ASC, created_at ASC LIMIT 1 FOR UPDATE SKIP LOCKED`, sessionID))
	if errors.Is(err, ErrNotFound) {
		return QueueItem{}, Command{}, 0, errQueueItemNotFound
	}
	if err != nil {
		return QueueItem{}, Command{}, 0, err
	}
	payload, err := build(item)
	if err != nil {
		return QueueItem{}, Command{}, 0, err
	}
	attempt := item.DispatchAttempts + 1
	// Retrying a failed row resets dispatch_attempts, and the claim bumps the
	// revision, so the revision keeps every claim's command id unique. Without
	// it a retry reused the first attempt's id and the commands primary key
	// rejected the insert, leaving the item permanently unclaimable.
	commandID := fmt.Sprintf("queue:%s:%d:%d", item.ID, attempt, item.Revision)
	// The durable user message must carry the queue row's client item id: that is
	// the id the composer used for its optimistic queue placeholder, and clients
	// (and the E2E correlation contract) match the two by it. Attempts stay
	// distinguishable through the command id, which is also the idempotency key.
	clientMessageID := item.ClientItemID
	if clientMessageID == "" {
		clientMessageID = "queue-dispatch:" + item.ID + ":" + strconv.Itoa(attempt)
	}
	command, err := scanCommand(tx.QueryRow(ctx, `INSERT INTO commands
		(id,user_id,host_id,session_id,kind,payload,idempotency_key,client_message_id,expires_at)
		VALUES($1,$2,$3,$4,'session.send',$5,$1,$6,$7)
		RETURNING `+commandSelectColumns,
		commandID, userID, hostID, sessionID, payload, clientMessageID,
		commandExpiresAt(ttl)))
	if err != nil {
		return QueueItem{}, Command{}, 0, err
	}
	item, err = scanQueueItem(tx.QueryRow(ctx, `UPDATE session_queue
		SET state='dispatching',dispatch_command_id=$2,dispatch_attempts=$3,
		    lease_expires_at=now()+$4::interval,revision=revision+1,updated_at=now()
		WHERE id=$1 RETURNING `+queueSelectColumns,
		item.ID, commandID, attempt, fmt.Sprintf("%d seconds", int(queueLease.Seconds()))))
	if err != nil {
		return QueueItem{}, Command{}, 0, err
	}
	revision, err := s.queueSessionRevision(ctx, tx, sessionID)
	if err != nil {
		return QueueItem{}, Command{}, 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return QueueItem{}, Command{}, 0, err
	}
	return item, command, revision, nil
}

// RevertQueueDispatch is used only when the server never wrote the command to
// a live connector socket (host offline). The command is failed first so the
// reconnect redispatch cannot deliver it after the item is queued again.
func (s *Store) RevertQueueDispatch(ctx context.Context, sessionID, itemID, commandID, code, message string) (int64, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `UPDATE commands SET state='failed',last_error=$2::jsonb,updated_at=now()
		WHERE id=$1 AND state IN ('queued','dispatched')`, commandID, string(queueItemErrorJSON(code, message))); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `UPDATE session_queue
		SET state='queued',dispatch_command_id=NULL,lease_expires_at=NULL,revision=revision+1,updated_at=now()
		WHERE id=$1 AND state='dispatching' AND dispatch_command_id=$2`, itemID, commandID); err != nil {
		return 0, err
	}
	revision, err := s.queueSessionRevision(ctx, tx, sessionID)
	if err != nil {
		return 0, err
	}
	return revision, tx.Commit(ctx)
}

type queueCommandOutcome struct {
	SessionID string
	Revision  int64
	Changed   bool
	Retry     bool
}

// queueItemDeliveryEvidence reports whether the durable conversation log holds
// a user/message event for this queue item, i.e. the prompt reached the Harness
// even though the command result is unknown (a Connector restart mid-dispatch).
// Dispatch and steer commands carry the queue item's client item id since the
// correlation fix; older rows used the synthetic
// `queue-dispatch:<itemID>:<attempt>` / `queue-steer:<itemID>:<revision>` ids,
// so both shapes are matched. `item` must be the locked queue row.
func (s *Store) queueItemDeliveryEvidence(ctx context.Context, tx pgx.Tx, item QueueItem) (bool, error) {
	var delivered bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM session_events
		WHERE session_id=$1 AND type='user/message'
		  AND (($2 <> '' AND data->>'clientMessageId' = $2)
		       OR data->>'clientMessageId' LIKE $3
		       OR data->>'clientMessageId' LIKE $4))`,
		item.SessionID, item.ClientItemID,
		"queue-dispatch:"+item.ID+":%", "queue-steer:"+item.ID+":%").Scan(&delivered)
	return delivered, err
}

// UpdateQueueFromCommandResult maps one command lifecycle result onto its
// dispatch item. It is idempotent and ignores late results for items that
// already reached a terminal state.
func (s *Store) UpdateQueueFromCommandResult(ctx context.Context, command Command) (queueCommandOutcome, error) {
	out := queueCommandOutcome{SessionID: command.SessionID}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback(ctx)
	item, err := scanQueueItem(tx.QueryRow(ctx, `SELECT `+queueSelectColumns+` FROM session_queue
		WHERE dispatch_command_id=$1 FOR UPDATE`, command.ID))
	if errors.Is(err, ErrNotFound) {
		return out, tx.Commit(ctx)
	}
	if err != nil {
		return out, err
	}
	out.SessionID = item.SessionID
	steer := false
	var payload struct {
		Mode string `json:"mode"`
	}
	if len(command.PayloadJSON) > 0 && jsonUnmarshal(command.PayloadJSON, &payload) == nil {
		steer = payload.Mode == "steer"
	}
	code, message := commandErrorFields(command.ErrorJSON)
	nextState := ""
	lastError := []byte(nil)
	retry := false
	switch command.State {
	case commandAccepted, commandRunning:
		if steer {
			nextState = queueStateDone
		} else if item.State == queueStateDispatching {
			nextState = queueStateDispatched
		}
	case commandSucceeded:
		nextState = queueStateDone
	case commandResultUnknown:
		// The Connector restarted mid-dispatch, so the outcome is unknown. Do not
		// leave a permanent error strip: the prompt is delivered iff the durable
		// user/message event exists; otherwise compensate by re-dispatching while
		// attempts remain. Only an exhausted retry budget needs attention.
		delivered, deliveryErr := s.queueItemDeliveryEvidence(ctx, tx, item)
		if deliveryErr != nil {
			return out, deliveryErr
		}
		switch {
		case delivered:
			nextState = queueStateDone
		case item.DispatchAttempts < queueMaxDispatchTries:
			nextState = queueStateQueued
			lastError = nil
			retry = true
		default:
			nextState = queueStateFailed
			lastError = queueItemErrorJSON("needs_attention", "the connector restarted or the command result is unknown; the prompt was not re-sent")
		}
	case commandExpired:
		nextState = queueStateFailed
		lastError = queueItemErrorJSON("command_expired", "the command expired before the connector accepted it")
	case commandFailed:
		if steer && (code == "session/steer-unavailable" || code == "session/steer-stale" || code == "session/not-running" || code == "host_offline") {
			// A steer that failed before the turn accepted it falls back to the
			// queue instead of becoming a visible failure.
			nextState = queueStateQueued
			lastError = nil
		} else if !steer && (code == "session_busy" || code == "command_race") && item.DispatchAttempts < queueMaxDispatchTries {
			nextState = queueStateQueued
			retry = true
		} else {
			nextState = queueStateFailed
			if code == "" {
				code = "command_failed"
			}
			if message == "" {
				message = "the connector rejected the queued prompt"
			}
			lastError = queueItemErrorJSON(code, message)
		}
	}
	if nextState == "" {
		return out, tx.Commit(ctx)
	}
	if item.State == queueStateDone || item.State == queueStateCancelled {
		return out, tx.Commit(ctx)
	}
	updated, err := scanQueueItem(tx.QueryRow(ctx, `UPDATE session_queue
		SET state=$2,last_error=$3::jsonb,lease_expires_at=NULL,
		    dispatch_command_id=CASE WHEN $2='queued' THEN NULL ELSE dispatch_command_id END,
		    revision=revision+1,updated_at=now()
		WHERE id=$1 RETURNING `+queueSelectColumns,
		item.ID, nextState, nullableJSON(lastError)))
	if err != nil {
		return out, err
	}
	if nextState == queueStateDone {
		// done/cancelled release assets immediately; failed/needs_attention keep
		// them until retry/delete/retention so a retry cannot lose its asset.
		if _, err := tx.Exec(ctx, `DELETE FROM session_queue_assets WHERE queue_item_id=$1`, item.ID); err != nil {
			return out, err
		}
	}
	revision, err := s.queueSessionRevision(ctx, tx, item.SessionID)
	if err != nil {
		return out, err
	}
	if err := tx.Commit(ctx); err != nil {
		return out, err
	}
	out.Revision = revision
	out.Changed = updated.Revision != item.Revision
	out.Retry = retry
	return out, nil
}

func nullableJSON(raw []byte) any {
	if len(raw) == 0 {
		return nil
	}
	return string(raw)
}

// jsonUnmarshal is a tiny indirection so queue_store.go does not import
// encoding/json twice in tests' eyes; it keeps error handling uniform.
func jsonUnmarshal(raw []byte, dst any) error {
	return json.Unmarshal(raw, dst)
}

// QueueCandidates returns sessions with at least one queued item.
func (s *Store) QueueCandidates(ctx context.Context, limit int) ([]string, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT session_id FROM session_queue
		WHERE state='queued' LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// QueueCandidatesForHost is the connector-online trigger.
func (s *Store) QueueCandidatesForHost(ctx context.Context, hostID string, limit int) ([]string, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT session_id FROM session_queue
		WHERE host_id=$1 AND state='queued' LIMIT $2`, hostID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ReconcileQueueCommands applies terminal command results that were persisted
// while the queue update was lost (for example a server restart between the
// two writes). Returns the affected sessions.
func (s *Store) ReconcileQueueCommands(ctx context.Context, hostID string, limit int) ([]queueCommandOutcome, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `SELECT c.id FROM session_queue q
		JOIN commands c ON c.id=q.dispatch_command_id
		WHERE q.state IN ('dispatching','dispatched')
		  AND c.state IN ('succeeded','failed','result_unknown','expired')
		  AND ($1='' OR q.host_id=$1)
		LIMIT $2`, hostID, limit)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []queueCommandOutcome
	for _, id := range ids {
		command, err := s.commandByID(ctx, id)
		if err != nil {
			continue
		}
		outcome, err := s.UpdateQueueFromCommandResult(ctx, command)
		if err != nil {
			return out, err
		}
		if outcome.Changed {
			out = append(out, outcome)
		}
	}
	return out, nil
}

// RecoverQueueLeases reclaims dispatching items whose lease expired. A command
// that never left `queued` is safe to retry; anything that may have reached
// the host becomes needs_attention and is never re-sent automatically.
func (s *Store) RecoverQueueLeases(ctx context.Context, limit int) ([]queueCommandOutcome, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `SELECT q.id, q.session_id, COALESCE(q.dispatch_command_id,''),
		q.dispatch_attempts, COALESCE(c.state,'')
		FROM session_queue q LEFT JOIN commands c ON c.id=q.dispatch_command_id
		WHERE q.state='dispatching' AND q.lease_expires_at IS NOT NULL AND q.lease_expires_at < now()
		LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	type leaseRow struct {
		itemID    string
		sessionID string
		commandID string
		attempts  int
		commandSt string
	}
	var candidates []leaseRow
	for rows.Next() {
		var row leaseRow
		if err := rows.Scan(&row.itemID, &row.sessionID, &row.commandID, &row.attempts, &row.commandSt); err != nil {
			rows.Close()
			return nil, err
		}
		candidates = append(candidates, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []queueCommandOutcome
	for _, candidate := range candidates {
		outcome, err := s.recoverQueueLease(ctx, candidate.itemID, candidate.sessionID, candidate.commandID, candidate.attempts)
		if err != nil {
			return out, err
		}
		if outcome.Changed {
			out = append(out, outcome)
		}
	}
	return out, nil
}

func (s *Store) recoverQueueLease(ctx context.Context, itemID, sessionID, commandID string, attempts int) (queueCommandOutcome, error) {
	out := queueCommandOutcome{SessionID: sessionID}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback(ctx)
	item, err := scanQueueItem(tx.QueryRow(ctx, `SELECT `+queueSelectColumns+` FROM session_queue
		WHERE id=$1 FOR UPDATE`, itemID))
	if errors.Is(err, ErrNotFound) {
		return out, tx.Commit(ctx)
	}
	if err != nil {
		return out, err
	}
	if item.State != queueStateDispatching {
		return out, tx.Commit(ctx)
	}
	// The lease expired before a terminal command result: the prompt is delivered
	// iff the durable user/message event exists. Delivered items are done; an
	// unknown outcome is compensated by re-dispatching while attempts remain.
	delivered, err := s.queueItemDeliveryEvidence(ctx, tx, item)
	if err != nil {
		return out, err
	}
	nextState := queueStateFailed
	lastError := []byte(nil)
	retry := false
	switch {
	case delivered:
		nextState = queueStateDone
	case item.DispatchAttempts < queueMaxDispatchTries:
		nextState = queueStateQueued
		retry = true
	default:
		lastError = queueItemErrorJSON("needs_attention", "the dispatch lease expired and the prompt may have reached the host; it was not re-sent")
	}
	if commandID != "" && nextState != queueStateDone {
		if _, err := tx.Exec(ctx, `UPDATE commands SET state='failed',last_error=$2::jsonb,updated_at=now()
			WHERE id=$1 AND state IN ('queued','dispatched')`, commandID,
			string(queueItemErrorJSON("dispatch_abandoned", "the dispatch lease expired before the connector accepted it"))); err != nil {
			return out, err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE session_queue
		SET state=$2,last_error=$3::jsonb,dispatch_command_id=NULL,lease_expires_at=NULL,
		    revision=revision+1,updated_at=now()
		WHERE id=$1`, itemID, nextState, nullableJSON(lastError)); err != nil {
		return out, err
	}
	// failed keeps asset references until retry/delete/retention.
	revision, err := s.queueSessionRevision(ctx, tx, sessionID)
	if err != nil {
		return out, err
	}
	if err := tx.Commit(ctx); err != nil {
		return out, err
	}
	out.Revision = revision
	out.Changed = true
	out.Retry = retry
	return out, nil
}

// ResolveStuckQueueItems compensates queue rows that are already stuck in
// failed/needs_attention (for example rows left by a Connector restart before
// this compensation existed). The sweep resolves every such row by the same
// rule as a live unknown result: delivered -> done; otherwise re-queue while
// dispatch attempts remain; an exhausted budget -> cancelled with an explicit
// needs_attention_abandoned error instead of an undismissable sending-failed
// strip. Terminal rows are idempotent: a resolved row is never returned twice.
func (s *Store) ResolveStuckQueueItems(ctx context.Context, limit int) ([]queueCommandOutcome, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `SELECT id FROM session_queue
		WHERE state='failed' AND COALESCE(last_error->>'code','')='needs_attention'
		ORDER BY updated_at ASC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []queueCommandOutcome
	for _, id := range ids {
		outcome, err := s.resolveStuckQueueItem(ctx, id)
		if err != nil {
			return out, err
		}
		if outcome.Changed {
			out = append(out, outcome)
		}
	}
	return out, nil
}

func (s *Store) resolveStuckQueueItem(ctx context.Context, itemID string) (queueCommandOutcome, error) {
	out := queueCommandOutcome{}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback(ctx)
	item, err := scanQueueItem(tx.QueryRow(ctx, `SELECT `+queueSelectColumns+` FROM session_queue
		WHERE id=$1 FOR UPDATE`, itemID))
	if errors.Is(err, ErrNotFound) {
		return out, tx.Commit(ctx)
	}
	if err != nil {
		return out, err
	}
	out.SessionID = item.SessionID
	if item.State != queueStateFailed || !queueLastErrorCodeIs(item.LastError, "needs_attention") {
		return out, tx.Commit(ctx)
	}
	delivered, err := s.queueItemDeliveryEvidence(ctx, tx, item)
	if err != nil {
		return out, err
	}
	nextState := queueStateCancelled
	lastError := queueItemErrorJSON("needs_attention_abandoned", "the prompt could not be proven delivered after the retry budget was exhausted; it was abandoned")
	retry := false
	switch {
	case delivered:
		nextState = queueStateDone
		lastError = nil
	case item.DispatchAttempts < queueMaxDispatchTries && time.Since(item.UpdatedAt) <= queueCompensationRequeueWindow:
		nextState = queueStateQueued
		lastError = nil
		retry = true
	}
	if _, err := tx.Exec(ctx, `UPDATE session_queue
		SET state=$2,last_error=$3::jsonb,lease_expires_at=NULL,
		    dispatch_command_id=CASE WHEN $2='queued' THEN NULL ELSE dispatch_command_id END,
		    revision=revision+1,updated_at=now()
		WHERE id=$1`, itemID, nextState, nullableJSON(lastError)); err != nil {
		return out, err
	}
	if nextState == queueStateDone || nextState == queueStateCancelled {
		// Terminal compensation releases retained assets immediately.
		if _, err := tx.Exec(ctx, `DELETE FROM session_queue_assets WHERE queue_item_id=$1`, itemID); err != nil {
			return out, err
		}
	}
	revision, err := s.queueSessionRevision(ctx, tx, item.SessionID)
	if err != nil {
		return out, err
	}
	if err := tx.Commit(ctx); err != nil {
		return out, err
	}
	out.Revision = revision
	out.Changed = true
	out.Retry = retry
	return out, nil
}

// queueCompensationRequeueWindow bounds how old a stuck failed/needs_attention
// row may be while it is still re-dispatched automatically. A dispatch that
// became unknown minutes ago is the user's pending message and is worth
// re-sending; resurrecting a stale prompt hours later would surprise them with an
// unrelated turn, so older rows are abandoned (and leave the inbox) instead.
const queueCompensationRequeueWindow = 15 * time.Minute

// queueLastErrorCodeIs reports whether a serialized queue item error carries the
// given code.
func queueLastErrorCodeIs(raw []byte, code string) bool {
	if len(raw) == 0 {
		return false
	}
	var payload struct {
		Code string `json:"code"`
	}
	if jsonUnmarshal(raw, &payload) != nil {
		return false
	}
	return payload.Code == code
}

// GetQueueItem loads one queue row for the owner.
func (s *Store) GetQueueItem(ctx context.Context, userID, sessionID, itemID string) (QueueItem, error) {
	item, err := scanQueueItem(s.pool.QueryRow(ctx, `SELECT `+queueSelectColumns+` FROM session_queue
		WHERE id=$1 AND session_id=$2 AND user_id=$3`, itemID, sessionID, userID))
	if errors.Is(err, ErrNotFound) {
		return QueueItem{}, errQueueItemNotFound
	}
	return item, err
}

// QueueAssetInUse blocks asset deletion while a non-terminal queue item still
// references it.
func (s *Store) QueueAssetInUse(ctx context.Context, attachmentID string) (bool, error) {
	var inUse bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM session_queue_assets a JOIN session_queue q ON q.id=a.queue_item_id
		WHERE a.attachment_id=$1 AND q.state NOT IN ('done','cancelled'))`, attachmentID).Scan(&inUse)
	return inUse, err
}

// CleanupQueue deletes terminal rows older than retention. Assets cascade.
func (s *Store) CleanupQueue(ctx context.Context, retention time.Duration) (int64, error) {
	if retention <= 0 {
		return 0, nil
	}
	tag, err := s.pool.Exec(ctx, `DELETE FROM session_queue
		WHERE state IN ('done','failed','cancelled') AND updated_at < now()-$1::interval`,
		fmt.Sprintf("%d seconds", int(retention.Seconds())))
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// QueueSteerClaim atomically claims a queued item for an immediate steer and
// persists the steer command (POST steer).
func (s *Store) QueueSteerClaim(ctx context.Context, userID, sessionID, itemID string, expectedRevision int64, commandID string, payload []byte, ttl time.Duration) (QueueItem, Command, int64, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return QueueItem{}, Command{}, 0, err
	}
	defer tx.Rollback(ctx)
	hostID, _, err := lockQueueSession(ctx, tx, userID, sessionID)
	if err != nil {
		return QueueItem{}, Command{}, 0, err
	}
	item, err := scanQueueItem(tx.QueryRow(ctx, `SELECT `+queueSelectColumns+` FROM session_queue
		WHERE id=$1 AND session_id=$2 FOR UPDATE`, itemID, sessionID))
	if errors.Is(err, ErrNotFound) {
		return QueueItem{}, Command{}, 0, errQueueItemNotFound
	}
	if err != nil {
		return QueueItem{}, Command{}, 0, err
	}
	if item.State != queueStateQueued {
		return QueueItem{}, Command{}, 0, errQueueItemNotFound
	}
	if expectedRevision > 0 && item.Revision != expectedRevision {
		return QueueItem{}, Command{}, 0, errQueueRevisionConflict
	}
	// Same correlation rule as a normal dispatch: the durable message keeps the
	// queue row's client item id so the UI can match it to the queued placeholder.
	clientMessageID := item.ClientItemID
	if clientMessageID == "" {
		clientMessageID = "queue-steer:" + item.ID + ":" + strconv.FormatInt(item.Revision, 10)
	}
	command, err := scanCommand(tx.QueryRow(ctx, `INSERT INTO commands
		(id,user_id,host_id,session_id,kind,payload,idempotency_key,client_message_id,expires_at)
		VALUES($1,$2,$3,$4,'session.send',$5,$1,$6,$7)
		RETURNING `+commandSelectColumns,
		commandID, userID, hostID, sessionID, payload, clientMessageID,
		commandExpiresAt(ttl)))
	if err != nil {
		return QueueItem{}, Command{}, 0, err
	}
	item, err = scanQueueItem(tx.QueryRow(ctx, `UPDATE session_queue
		SET state='dispatching',dispatch_command_id=$2,dispatch_attempts=dispatch_attempts+1,
		    lease_expires_at=now()+$3::interval,revision=revision+1,updated_at=now()
		WHERE id=$1 RETURNING `+queueSelectColumns,
		item.ID, commandID, fmt.Sprintf("%d seconds", int(queueLease.Seconds()))))
	if err != nil {
		return QueueItem{}, Command{}, 0, err
	}
	revision, err := s.queueSessionRevision(ctx, tx, sessionID)
	if err != nil {
		return QueueItem{}, Command{}, 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return QueueItem{}, Command{}, 0, err
	}
	return item, command, revision, nil
}

// SessionHarnessCapabilities returns the Harness descriptor capabilities for a
// session; the server never inspects provider names.
func (s *Store) SessionHarnessCapabilities(ctx context.Context, userID, sessionID string) ([]string, error) {
	if resolved, err := s.ResolveSessionID(ctx, userID, sessionID); err != nil {
		return nil, err
	} else {
		sessionID = resolved
	}
	var raw []byte
	err := s.pool.QueryRow(ctx, `SELECT h.capabilities FROM agent_sessions s
		JOIN harnesses h ON h.id=s.harness_id
		WHERE s.id=$1 AND s.user_id=$2`, sessionID, userID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var caps []string
	if err := jsonUnmarshal(raw, &caps); err != nil {
		return nil, err
	}
	return caps, nil
}
