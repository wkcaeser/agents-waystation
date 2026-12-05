package internal

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// Queue states. `dispatching`/`dispatched` are internal (inbox
// invisible); `done`/`failed`/`cancelled` are terminal for dispatch purposes.
const (
	queueStateQueued      = "queued"
	queueStateDispatching = "dispatching"
	queueStateDispatched  = "dispatched"
	queueStateDone        = "done"
	queueStateFailed      = "failed"
	queueStateCancelled   = "cancelled"
)

const (
	queuePlacementNextTurn = "next-turn"
	queueMaxItems          = 20
	queueMaxBlocks         = 20
	queueMaxAssets         = 8
	queueMaxTextBytes      = 32 * 1024
	queueMaxContentBytes   = 64 * 1024
	queueLease             = 60 * time.Second
	queueMaxDispatchTries  = 5
	queueRetention         = 7 * 24 * time.Hour
)

// QueueItem is one row of session_queue. Content is the validated JSON block
// array; LastError never contains prompt text.
type QueueItem struct {
	ID                string
	SessionID         string
	UserID            string
	HostID            string
	Position          int64
	Placement         string
	State             string
	Content           []byte
	ClientItemID      string
	Revision          int64
	DispatchCommandID string
	DispatchAttempts  int
	LeaseExpiresAt    *time.Time
	LastError         []byte
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

type QueueSnapshot struct {
	SessionID string
	Revision  int64
	Items     []QueueItem
}

// queueAPIError carries the exact HTTP status/code pair for queue failures.
type queueAPIError struct {
	Status  int
	Code    string
	Message string
}

func (e *queueAPIError) Error() string { return e.Code + ": " + e.Message }

func queueError(status int, code, message string) *queueAPIError {
	return &queueAPIError{Status: status, Code: code, Message: message}
}

var (
	errQueueFull             = queueError(http.StatusConflict, "queue_full", "the queue already has 20 pending items")
	errQueueRevisionConflict = queueError(http.StatusConflict, "queue_revision_conflict", "the queue item changed; refresh and retry")
	errQueueItemNotFound     = queueError(http.StatusNotFound, "queue_item_not_found", "queue item does not exist or is already dispatching")
	errQueuePayloadInvalid   = queueError(http.StatusUnprocessableEntity, "queue_payload_invalid", "queue content is invalid")
	errQueuePayloadTooLarge  = queueError(http.StatusUnprocessableEntity, "queue_payload_too_large", "queue content exceeds the size limits")
	errQueueAssetInvalid     = queueError(http.StatusUnprocessableEntity, "queue_asset_invalid", "an asset does not exist or belongs to another user")
	errQueueNotRunning       = queueError(http.StatusConflict, "session/not-running", "the session has no active turn to steer")
	errQueueSteerUnavailable = queueError(http.StatusConflict, "session/steer-unavailable", "this harness cannot steer an active turn")
	errQueueSteerStale       = queueError(http.StatusConflict, "session/steer-stale", "the active turn already changed")
	errQueueHostOffline      = queueError(http.StatusServiceUnavailable, "host_offline", "the host is offline")
	errQueueDisabled         = queueError(http.StatusNotFound, "host_queue_disabled", "the durable host queue is disabled")
	errQueueSessionNotFound  = queueError(http.StatusNotFound, "session_not_found", "session does not exist")
	errQueueInternal         = queueError(http.StatusInternalServerError, "internal", "could not process the queue request")
)

func asQueueError(err error) (*queueAPIError, bool) {
	qe, ok := err.(*queueAPIError)
	return qe, ok
}

// queueContentBlock mirrors the public JSON block shape. Server-side it is only
// validated and copied; rendering stays in the client.
type queueContentBlock struct {
	Type    string `json:"type"`
	Text    string `json:"text,omitempty"`
	AssetID string `json:"assetId,omitempty"`
	Mime    string `json:"mime,omitempty"`
	Name    string `json:"name,omitempty"`
}

type parsedQueueContent struct {
	Blocks   []queueContentBlock
	AssetIDs []string
	Text     string
}

// parseQueueContent enforces the documented limits and fills block defaults.
// It never logs or echoes the prompt text; errors only mention limits.
func parseQueueContent(raw json.RawMessage) (parsedQueueContent, *queueAPIError) {
	var out parsedQueueContent
	if len(raw) == 0 {
		return out, errQueuePayloadInvalid
	}
	if len(raw) > queueMaxContentBytes {
		return out, errQueuePayloadTooLarge
	}
	if err := json.Unmarshal(raw, &out.Blocks); err != nil {
		return out, errQueuePayloadInvalid
	}
	if len(out.Blocks) == 0 {
		return out, errQueuePayloadInvalid
	}
	if len(out.Blocks) > queueMaxBlocks {
		return out, errQueuePayloadTooLarge
	}
	var textBytes int
	seenAssets := map[string]struct{}{}
	for index := range out.Blocks {
		block := &out.Blocks[index]
		block.Type = strings.TrimSpace(block.Type)
		switch block.Type {
		case "text":
			if !utf8.ValidString(block.Text) {
				return out, errQueuePayloadInvalid
			}
			if block.Text == "" {
				continue
			}
			textBytes += len(block.Text)
			if textBytes > queueMaxTextBytes {
				return out, errQueuePayloadTooLarge
			}
			if out.Text != "" {
				out.Text += "\n\n"
			}
			out.Text += block.Text
			block.AssetID, block.Mime, block.Name = "", "", ""
		case "image", "file":
			block.Text = ""
			block.AssetID = strings.TrimSpace(block.AssetID)
			if block.AssetID == "" {
				return out, errQueueAssetInvalid
			}
			if block.Mime == "" {
				if block.Type == "image" {
					block.Mime = "image/png"
				} else {
					block.Mime = "application/octet-stream"
				}
			}
			if block.Name == "" {
				if block.Type == "image" {
					block.Name = "image"
				} else {
					block.Name = "file"
				}
			}
			if _, seen := seenAssets[block.AssetID]; !seen {
				seenAssets[block.AssetID] = struct{}{}
				out.AssetIDs = append(out.AssetIDs, block.AssetID)
			}
			if len(out.AssetIDs) > queueMaxAssets {
				return out, errQueuePayloadTooLarge
			}
		default:
			return out, errQueuePayloadInvalid
		}
	}
	if out.Text == "" && len(out.AssetIDs) == 0 {
		return out, errQueuePayloadInvalid
	}
	normalized, err := json.Marshal(out.Blocks)
	if err != nil || len(normalized) > queueMaxContentBytes {
		return out, errQueuePayloadTooLarge
	}
	return out, nil
}

// normalizeQueueContent returns the canonical JSON stored in session_queue.
func normalizeQueueContent(parsed parsedQueueContent) ([]byte, *queueAPIError) {
	normalized, err := json.Marshal(parsed.Blocks)
	if err != nil {
		return nil, errQueuePayloadInvalid
	}
	return normalized, nil
}

// queueDispatchPayload converts stored content blocks into the existing
// session.send payload (text + attachmentIds). The connector's attachment
// materialization path is unchanged.
func queueDispatchPayload(content []byte) ([]byte, error) {
	var blocks []queueContentBlock
	if err := json.Unmarshal(content, &blocks); err != nil {
		return nil, fmt.Errorf("decode queue content: %w", err)
	}
	var texts []string
	assetIDs := []string{}
	for _, block := range blocks {
		switch block.Type {
		case "text":
			if block.Text != "" {
				texts = append(texts, block.Text)
			}
		case "image", "file":
			if block.AssetID != "" {
				assetIDs = append(assetIDs, block.AssetID)
			}
		}
	}
	return json.Marshal(map[string]any{
		"text":          strings.Join(texts, "\n\n"),
		"attachmentIds": assetIDs,
		"mode":          "",
	})
}

func queueItemErrorJSON(code, message string) []byte {
	body, _ := json.Marshal(map[string]any{"code": code, "message": message})
	return body
}

// queueItemView is the public JSON shape.
func queueItemView(item QueueItem) map[string]any {
	var content any = []any{}
	_ = json.Unmarshal(item.Content, &content)
	var lastError any
	if len(item.LastError) > 0 {
		_ = json.Unmarshal(item.LastError, &lastError)
	}
	return map[string]any{
		"id":           item.ID,
		"sessionId":    item.SessionID,
		"position":     item.Position,
		"placement":    item.Placement,
		"state":        item.State,
		"revision":     item.Revision,
		"clientItemId": item.ClientItemID,
		"content":      content,
		"createdAt":    item.CreatedAt.UTC().Format(time.RFC3339),
		"updatedAt":    item.UpdatedAt.UTC().Format(time.RFC3339),
		"lastError":    lastError,
	}
}

func queueSnapshotView(snapshot QueueSnapshot) map[string]any {
	items := make([]any, 0, len(snapshot.Items))
	for _, item := range snapshot.Items {
		items = append(items, queueItemView(item))
	}
	return map[string]any{
		"sessionId": snapshot.SessionID,
		"revision":  snapshot.Revision,
		"items":     items,
	}
}

// queueItemToPB projects one durable queue row onto the canonical v2 frame
// shape. The queue keeps its existing HTTP API and persistence in this phase;
// only the realtime projection is protocol-shaped.
func queueItemToPB(item QueueItem) *waystationv2.QueueItem {
	return &waystationv2.QueueItem{
		ItemId:          item.ID,
		Placement:       item.Placement,
		Position:        item.Position,
		Revision:        uint64(item.Revision),
		ClientItemId:    item.ClientItemID,
		ContentJson:     string(item.Content),
		CreatedAtUnixMs: item.CreatedAt.UnixMilli(),
		State:           item.State,
		LastErrorJson:   string(item.LastError),
	}
}

func queueSnapshotToPB(snapshot QueueSnapshot) *waystationv2.QueueSnapshot {
	out := &waystationv2.QueueSnapshot{SessionId: snapshot.SessionID, Revision: uint64(snapshot.Revision)}
	for _, item := range snapshot.Items {
		out.Items = append(out.Items, queueItemToPB(item))
	}
	return out
}
