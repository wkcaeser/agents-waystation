package internal

import (
	"context"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// session_files is a small derived index of files produced by tool calls. It
// outlives turn eviction (the windowed log drops the tool/call events) and is
// removed only when the whole session log is reclaimed.

// SessionFileRef is one entry of the derived file index.
type SessionFileRef struct {
	Path      string
	TurnID    string
	TurnIndex int
	Tool      string
}

// upsertSessionFilesTx records paths from the accepted tool/call events of one
// ingest transaction.
func (s *Store) upsertSessionFilesTx(ctx context.Context, tx pgx.Tx, sessionID, cwd string, events []ingestedEvent) error {
	type fileRef struct {
		path   string
		turnID string
		tool   string
	}
	refs := make([]fileRef, 0, 8)
	seen := make(map[string]struct{}, 8)
	turnIDs := make([]string, 0, 4)
	turnSeen := make(map[string]struct{}, 4)
	for _, item := range events {
		if item.event.GetType() != eventToolCall {
			continue
		}
		call := item.event.GetBody().GetToolCall()
		for _, path := range extractFilePaths(item.encoded, cwd) {
			if _, ok := seen[path]; ok {
				continue
			}
			seen[path] = struct{}{}
			refs = append(refs, fileRef{path: path, turnID: item.event.GetTurnId(), tool: call.GetName()})
		}
		if id := item.event.GetTurnId(); id != "" {
			if _, ok := turnSeen[id]; !ok {
				turnSeen[id] = struct{}{}
				turnIDs = append(turnIDs, id)
			}
		}
	}
	if len(refs) == 0 {
		return nil
	}
	turnIndexes := map[string]int{}
	if len(turnIDs) > 0 {
		rows, err := tx.Query(ctx, `SELECT turn_id, turn_index FROM session_turn_index
			WHERE session_id=$1 AND turn_id = ANY($2)`, sessionID, turnIDs)
		if err != nil {
			return err
		}
		for rows.Next() {
			var turnID string
			var index int
			if err := rows.Scan(&turnID, &index); err != nil {
				rows.Close()
				return err
			}
			turnIndexes[turnID] = index
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	args := make([]any, 0, len(refs)*5)
	var builder strings.Builder
	builder.WriteString(`INSERT INTO session_files(session_id,path,turn_id,turn_index,tool) VALUES `)
	for index, ref := range refs {
		if index > 0 {
			builder.WriteString(",")
		}
		base := index * 5
		builder.WriteString("(")
		for column := 0; column < 5; column++ {
			if column > 0 {
				builder.WriteString(",")
			}
			builder.WriteString("$")
			builder.WriteString(strconv.Itoa(base + column + 1))
		}
		builder.WriteString(")")
		args = append(args, sessionID, ref.path, ref.turnID, turnIndexes[ref.turnID], ref.tool)
	}
	builder.WriteString(` ON CONFLICT (session_id,path) DO UPDATE SET
		turn_id=EXCLUDED.turn_id, turn_index=EXCLUDED.turn_index, tool=EXCLUDED.tool, updated_at=now()`)
	_, err := tx.Exec(ctx, builder.String(), args...)
	return err
}

// SessionFiles returns the derived file index, newest turn first.
func (s *Store) SessionFiles(ctx context.Context, sessionID string, limit int) ([]SessionFileRef, error) {
	if limit <= 0 {
		limit = 30
	}
	rows, err := s.pool.Query(ctx, `SELECT path, turn_id, turn_index, tool FROM session_files
		WHERE session_id=$1 ORDER BY turn_index DESC, updated_at DESC LIMIT $2`, sessionID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	files := make([]SessionFileRef, 0, limit)
	for rows.Next() {
		var file SessionFileRef
		if err := rows.Scan(&file.Path, &file.TurnID, &file.TurnIndex, &file.Tool); err != nil {
			return nil, err
		}
		files = append(files, file)
	}
	return files, rows.Err()
}
