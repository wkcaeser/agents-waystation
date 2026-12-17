package internal

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// acpFamilyKind mirrors the Connector's Harness Resolver family mapping. It is
// only used during legacy-data migration and must stay limited to families
// where an ACP agent drove the same Native Store as a native Harness.
func acpFamilyKind(agentName string) string {
	name := strings.ToLower(strings.TrimSpace(agentName))
	switch name {
	case "claude", "claude-code", "claude_code":
		return "claude"
	case "codex", "codex-cli", "codex_cli":
		return "codex"
	case "dsh", "deepseek", "deepseek-harness", "deepseek_harness":
		return "dsh"
	default:
		return name
	}
}

// DisableHarnessesNotIn converges the host's Harness catalog to the Connector's
// effective descriptor set. When a native Harness absorbs an ACP driver (for
// example Claude Code + Claude Code ACP), the old ACP Harness row becomes
// disabled and disappears from host pickers.
func (s *Store) DisableHarnessesNotIn(ctx context.Context, userID, hostID string, keepIDs []string) error {
	if len(keepIDs) == 0 {
		// An empty snapshot is more likely a transient scan state than proof
		// that every Harness disappeared. Never disable the whole catalog here.
		return nil
	}
	_, err := s.pool.Exec(ctx, `UPDATE harnesses
		SET enabled=false, updated_at=now()
		WHERE user_id=$1 AND host_id=$2 AND enabled=true
		  AND id <> ALL($3::text[])`, userID, hostID, keepIDs)
	return err
}

// ResolveSessionID follows a legacy session alias created by Harness
// migration. Empty userID is allowed for internal owner lookups because WTP
// session ids are globally unique.
func (s *Store) ResolveSessionID(ctx context.Context, userID, sessionID string) (string, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return sessionID, nil
	}
	seen := make(map[string]struct{}, 4)
	for range 16 {
		if _, repeated := seen[sessionID]; repeated {
			break
		}
		seen[sessionID] = struct{}{}
		var canonical string
		err := s.pool.QueryRow(ctx, `SELECT canonical_session_id FROM session_aliases
			WHERE old_session_id=$1 AND ($2='' OR user_id=$2)`, sessionID, userID).Scan(&canonical)
		if errors.Is(err, pgx.ErrNoRows) {
			return sessionID, nil
		}
		if err != nil {
			return "", err
		}
		canonical = strings.TrimSpace(canonical)
		if canonical == "" || canonical == sessionID {
			return sessionID, nil
		}
		sessionID = canonical
	}
	return sessionID, nil
}

// migrateLegacyHarnessSessions moves an older ACP-owned session onto the
// canonical native Harness session that the Connector now reports. The native
// store is the system of record, so legacy transcript rows are not copied:
// their event ids were derived from the old ACP session identity and cannot be
// safely mixed with the canonical native identity. The canonical window is
// reset and re-materialized from the native store by the Connector when a
// client opens it. Queue/attachment/command/file metadata and selection fields
// are carried forward, the legacy row is archived and aliased, and the legacy
// transcript is removed from the archived row to reclaim storage.
func (s *Store) migrateLegacyHarnessSessions(ctx context.Context, userID, hostID, currentKind, canonicalSessionID, nativeSessionID string) error {
	if nativeSessionID == "" {
		return nil
	}
	if currentKind != "claude" && currentKind != "codex" && currentKind != "dsh" {
		return nil
	}
	var candidateExists bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM agent_sessions s JOIN harnesses h ON h.id=s.harness_id
		WHERE s.host_id=$1 AND s.user_id=$2 AND s.native_session_id=$3 AND s.id<>$4
		  AND h.kind='acp'
		  AND NOT EXISTS (SELECT 1 FROM session_aliases a WHERE a.old_session_id=s.id))`,
		hostID, userID, nativeSessionID, canonicalSessionID).Scan(&candidateExists); err != nil {
		return err
	}
	if !candidateExists {
		return nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		"harness-migration:"+hostID+":"+nativeSessionID); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT s.id, s.archived_at IS NOT NULL, h.kind, h.root_hint
		FROM agent_sessions s JOIN harnesses h ON h.id=s.harness_id
		WHERE s.host_id=$1 AND s.user_id=$2 AND s.native_session_id=$3 AND s.id<>$4
		  AND NOT EXISTS (SELECT 1 FROM session_aliases a WHERE a.old_session_id=s.id)
		ORDER BY s.created_at ASC`, hostID, userID, nativeSessionID, canonicalSessionID)
	if err != nil {
		return err
	}
	type legacySession struct {
		id       string
		archived bool
		kind     string
		rootHint string
	}
	legacyRows := make([]legacySession, 0, 2)
	for rows.Next() {
		var row legacySession
		if err := rows.Scan(&row.id, &row.archived, &row.kind, &row.rootHint); err != nil {
			rows.Close()
			return err
		}
		legacyRows = append(legacyRows, row)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, legacy := range legacyRows {
		if legacy.kind != "acp" {
			continue
		}
		agentName := strings.TrimPrefix(strings.TrimSpace(legacy.rootHint), "acp:")
		if acpFamilyKind(agentName) != currentKind {
			continue
		}
		if err := mergeLegacyACPSessionTx(ctx, tx, userID, legacy.id, canonicalSessionID); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func mergeLegacyACPSessionTx(ctx context.Context, tx pgx.Tx, userID, legacyID, canonicalID string) error {
	// Lock both session rows in deterministic order. Event ingest and queue
	// mutations take the same row lock, so a concurrent dispatch/ack/batch
	// cannot race the reset or queue move.
	lockRows, err := tx.Query(ctx, `SELECT id FROM agent_sessions
		WHERE id = ANY($1::text[]) ORDER BY id FOR UPDATE`, []string{legacyID, canonicalID})
	if err != nil {
		return err
	}
	for lockRows.Next() {
	}
	if err := lockRows.Err(); err != nil {
		lockRows.Close()
		return err
	}
	lockRows.Close()

	var canonicalEvents int64
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM session_events WHERE session_id=$1`, canonicalID).Scan(&canonicalEvents); err != nil {
		return err
	}
	resetCanonicalWindow := canonicalEvents == 0
	if resetCanonicalWindow {
		for _, statement := range []string{
			`DELETE FROM session_events WHERE session_id=$1`,
			`DELETE FROM session_turn_index WHERE session_id=$1`,
			`DELETE FROM session_event_coverage WHERE session_id=$1`,
			`DELETE FROM session_runtime WHERE session_id=$1`,
			`DELETE FROM session_view_sync WHERE session_id=$1`,
		} {
			if _, err := tx.Exec(ctx, statement, canonicalID); err != nil {
				return fmt.Errorf("reset canonical session window (%s): %w", statement, err)
			}
		}
	}

	// Queue rows: move every non-conflicting item. A duplicate client item is
	// already represented on the canonical row; a second active dispatch item
	// cannot coexist because of the partial unique index, so cancel that stale
	// legacy row instead of blocking the migration.
	type queueRow struct {
		id           string
		clientItemID string
		state        string
	}
	queueRows, err := tx.Query(ctx, `SELECT id, client_item_id, state FROM session_queue
		WHERE session_id=$1 ORDER BY position ASC, created_at ASC`, legacyID)
	if err != nil {
		return err
	}
	legacyQueue := make([]queueRow, 0)
	for queueRows.Next() {
		var row queueRow
		if err := queueRows.Scan(&row.id, &row.clientItemID, &row.state); err != nil {
			queueRows.Close()
			return err
		}
		legacyQueue = append(legacyQueue, row)
	}
	if err := queueRows.Err(); err != nil {
		queueRows.Close()
		return err
	}
	queueRows.Close()
	for _, row := range legacyQueue {
		var duplicate bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM session_queue
			WHERE session_id=$1 AND client_item_id=$2)`, canonicalID, row.clientItemID).Scan(&duplicate); err != nil {
			return err
		}
		if duplicate {
			if _, err := tx.Exec(ctx, `DELETE FROM session_queue WHERE id=$1`, row.id); err != nil {
				return err
			}
			continue
		}
		if row.state == "dispatching" || row.state == "dispatched" {
			var active bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM session_queue
				WHERE session_id=$1 AND state IN ('dispatching','dispatched'))`, canonicalID).Scan(&active); err != nil {
				return err
			}
			if active {
				if _, err := tx.Exec(ctx, `UPDATE session_queue
					SET state='cancelled', updated_at=now() WHERE id=$1`, row.id); err != nil {
					return err
				}
				continue
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE session_queue SET session_id=$2 WHERE id=$1`, row.id, canonicalID); err != nil {
			return fmt.Errorf("move legacy queue row: %w", err)
		}
	}

	// Attachments and files carry forward. Command rows are historical audit
	// entries; a duplicate client_message_id on the canonical row is cleared on
	// the legacy copy so the unique client-message index cannot abort migration.
	for _, statement := range []string{
		`UPDATE attachments SET session_id=$2 WHERE session_id=$1`,
		`INSERT INTO session_files(session_id,path,turn_id,turn_index,tool,updated_at)
			SELECT $2,path,turn_id,turn_index,tool,updated_at FROM session_files WHERE session_id=$1
			ON CONFLICT(session_id,path) DO UPDATE SET
				turn_id=EXCLUDED.turn_id, turn_index=EXCLUDED.turn_index,
				tool=EXCLUDED.tool, updated_at=GREATEST(session_files.updated_at,EXCLUDED.updated_at)
			`,
	} {
		if _, err := tx.Exec(ctx, statement, legacyID, canonicalID); err != nil {
			return fmt.Errorf("carry legacy session metadata (%s): %w", statement, err)
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM session_files WHERE session_id=$1`, legacyID); err != nil {
		return fmt.Errorf("clear legacy session files: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE commands c
		SET session_id=$2,
		    client_message_id=CASE
		      WHEN c.client_message_id <> ''
		           AND c.id NOT LIKE 'queue:%'
		           AND c.id NOT LIKE 'queue-steer:%'
		           AND EXISTS (
		             SELECT 1 FROM commands c2
		             WHERE c2.user_id=c.user_id AND c2.session_id=$2
		               AND c2.client_message_id=c.client_message_id
		               AND c2.id<>c.id
		               AND c2.id NOT LIKE 'queue:%'
		               AND c2.id NOT LIKE 'queue-steer:%'
		           )
		      THEN '' ELSE c.client_message_id END
		WHERE c.session_id=$1`, legacyID, canonicalID); err != nil {
		return fmt.Errorf("move legacy commands: %w", err)
	}

	if _, err := tx.Exec(ctx, `UPDATE agent_sessions c
		SET latest_seq=CASE WHEN $3 THEN 0 ELSE c.latest_seq END,
		    earliest_seq=CASE WHEN $3 THEN 0 ELSE c.earliest_seq END,
		    last_event_at=CASE WHEN $3 THEN NULL ELSE c.last_event_at END,
		    last_read_seq=CASE WHEN $3 THEN 0 ELSE c.last_read_seq END,
		    last_read_at=CASE WHEN $3 THEN NULL ELSE c.last_read_at END,
		    materialization=CASE WHEN $3 THEN 'metadata_only' ELSE c.materialization END,
		    materialized_at=CASE WHEN $3 THEN NULL ELSE c.materialized_at END,
		    queue_revision=GREATEST(c.queue_revision,l.queue_revision),
		    latest_native_msg_id=COALESCE(NULLIF(c.latest_native_msg_id,''),l.latest_native_msg_id),
		    title=COALESCE(NULLIF(c.title,''),l.title),
		    cwd=COALESCE(NULLIF(c.cwd,''),l.cwd),
		    native_created_at=COALESCE(c.native_created_at,l.native_created_at),
		    native_updated_at=GREATEST(c.native_updated_at,l.native_updated_at),
		    model=COALESCE(NULLIF(c.model,''),l.model),
		    reasoning_effort=COALESCE(NULLIF(c.reasoning_effort,''),l.reasoning_effort),
		    permission_mode=COALESCE(NULLIF(c.permission_mode,''),l.permission_mode),
		    archived_at=CASE WHEN l.archived_at IS NULL THEN NULL ELSE COALESCE(c.archived_at,l.archived_at) END,
		    updated_at=now()
		FROM agent_sessions l
		WHERE c.id=$1 AND l.id=$2`, canonicalID, legacyID, resetCanonicalWindow); err != nil {
		return fmt.Errorf("merge legacy session metadata: %w", err)
	}
	// Legacy transcript rows use ACP session-scoped event identities; never
	// merge them into the canonical log. The native store re-materializes the
	// canonical transcript with canonical identities on open.
	for _, statement := range []string{
		`DELETE FROM session_events WHERE session_id=$1`,
		`DELETE FROM session_turn_index WHERE session_id=$1`,
		`DELETE FROM session_event_coverage WHERE session_id=$1`,
		`DELETE FROM session_runtime WHERE session_id=$1`,
		`DELETE FROM session_view_sync WHERE session_id=$1`,
	} {
		if _, err := tx.Exec(ctx, statement, legacyID); err != nil {
			return fmt.Errorf("clear legacy transcript rows (%s): %w", statement, err)
		}
	}
	return archiveLegacySessionTx(ctx, tx, userID, legacyID, canonicalID)
}

func archiveLegacySessionTx(ctx context.Context, tx pgx.Tx, userID, legacyID, canonicalID string) error {
	if _, err := tx.Exec(ctx, `UPDATE agent_sessions
		SET archived_at=COALESCE(archived_at,now()), source_state='missing', updated_at=now()
		WHERE id=$1`, legacyID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO session_aliases(old_session_id,user_id,canonical_session_id)
		VALUES($1,$2,$3)
		ON CONFLICT(old_session_id) DO UPDATE SET canonical_session_id=EXCLUDED.canonical_session_id`,
		legacyID, userID, canonicalID)
	return err
}
