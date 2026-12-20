package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

const maxCommandAttachments = 20

type attachmentCommandError struct {
	code    string
	message string
}

func (e *attachmentCommandError) Error() string { return e.message }

func commandKindHasAttachments(kind string) bool {
	return kind == "session.create" || kind == "session.send"
}

// attachmentIDsFromPayload keeps attachmentIds on the wire for backward
// compatibility. It rejects non-string values and duplicate ids while
// preserving first-seen order.
func attachmentIDsFromPayload(payload []byte) ([]string, error) {
	if len(payload) == 0 {
		return nil, nil
	}
	var decoded struct {
		AttachmentIDs []string `json:"attachmentIds"`
	}
	if err := json.Unmarshal(payload, &decoded); err != nil {
		return nil, fmt.Errorf("attachmentIds must be an array of strings")
	}
	ids := make([]string, 0, len(decoded.AttachmentIDs))
	seen := make(map[string]struct{}, len(decoded.AttachmentIDs))
	for _, raw := range decoded.AttachmentIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			return nil, fmt.Errorf("attachmentIds must not contain empty ids")
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) > maxCommandAttachments {
		return nil, fmt.Errorf("a command may reference at most %d attachments", maxCommandAttachments)
	}
	return ids, nil
}

// validateCommandAttachmentsForRequest runs before a new command is persisted
// so a bad or foreign asset id fails the request instead of being queued
// forever. A retry of an already-recorded identical command skips this check:
// command idempotency must return the stored result even after the attachment
// was deleted. (If that command still needs redispatch, enrichment will fail
// it explicitly instead of dropping the attachment.)
func (s *Server) validateCommandAttachmentsForRequest(ctx context.Context, userID, hostID, sessionID, kind string, payload []byte, commandID, clientMessageID string) error {
	ids, err := attachmentIDsFromPayload(payload)
	if err != nil {
		return &attachmentCommandError{code: "invalid_command", message: err.Error()}
	}
	if len(ids) == 0 {
		return nil
	}
	if existing, findErr := s.store.GetCommand(ctx, userID, commandID); findErr == nil &&
		commandRequestMatches(existing, hostID, sessionID, kind, payload, clientMessageID) {
		return nil
	}
	return s.validateCommandAttachments(ctx, userID, payload)
}

// validateCommandAttachments verifies ownership and existence before a command
// is persisted.
func (s *Server) validateCommandAttachments(ctx context.Context, userID string, payload []byte) error {
	ids, err := attachmentIDsFromPayload(payload)
	if err != nil {
		return &attachmentCommandError{code: "invalid_command", message: err.Error()}
	}
	if len(ids) == 0 {
		return nil
	}
	if s.assets == nil {
		return &attachmentCommandError{code: "asset_storage_unavailable", message: "asset storage is unavailable"}
	}
	found, err := s.store.GetAttachments(ctx, userID, ids)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, ok := found[id]; !ok {
			return &attachmentCommandError{code: "asset_not_found", message: "one or more attachments do not exist"}
		}
	}
	return nil
}

// enrichAttachmentPayload is called at dispatch time, not creation time, so
// every delivery (including reconnect redelivery) carries a fresh signed URL.
// The persisted command payload keeps only attachmentIds.
func (s *Server) enrichAttachmentPayload(ctx context.Context, userID, kind string, payload []byte) ([]byte, error) {
	if !commandKindHasAttachments(kind) {
		return payload, nil
	}
	ids, err := attachmentIDsFromPayload(payload)
	if err != nil {
		return nil, &attachmentCommandError{code: "invalid_command", message: err.Error()}
	}
	if len(ids) == 0 {
		return payload, nil
	}
	if s.assets == nil {
		return nil, &attachmentCommandError{code: "asset_storage_unavailable", message: "asset storage is unavailable"}
	}
	found, err := s.store.GetAttachments(ctx, userID, ids)
	if err != nil {
		return nil, err
	}
	descriptors := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		attachment, ok := found[id]
		if !ok {
			return nil, &attachmentCommandError{code: "asset_not_found", message: "one or more attachments no longer exist"}
		}
		descriptors = append(descriptors, map[string]any{
			"id": attachment.ID, "name": attachment.Name, "mime": attachment.Mime,
			"size": attachment.Size, "sha256": attachment.SHA256, "url": s.assets.url(attachment.ID),
		})
	}
	var body map[string]any
	if err := json.Unmarshal(payload, &body); err != nil {
		return nil, &attachmentCommandError{code: "invalid_command", message: "command payload is not a JSON object"}
	}
	body["attachments"] = descriptors
	// Keep attachmentIds for older connectors, but expose the same normalized
	// (trimmed, de-duplicated, first-seen order) list the descriptors use.
	body["attachmentIds"] = ids
	enriched, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return enriched, nil
}

func (s *Server) connectorCommandFor(ctx context.Context, userID string, command Command) (*waystationv2.ConnectorCommand, error) {
	payload := command.PayloadJSON
	if commandKindHasAttachments(command.Kind) {
		enriched, err := s.enrichAttachmentPayload(ctx, userID, command.Kind, payload)
		if err != nil {
			return nil, err
		}
		payload = enriched
	}
	return &waystationv2.ConnectorCommand{
		CommandId: command.ID, SessionId: command.SessionID, Kind: command.Kind,
		PayloadJson: string(payload), ClientMessageId: command.ClientMessageID,
	}, nil
}

// failCommandForAttachments persists a terminal failure when a command can no
// longer be delivered with its attachments. It never sends a command with the
// attachment fields silently removed.
func (s *Server) failCommandForAttachments(ctx context.Context, command Command, cause error) (Command, error) {
	code, message := "asset_not_found", cause.Error()
	var attachmentErr *attachmentCommandError
	if errors.As(cause, &attachmentErr) {
		code, message = attachmentErr.code, attachmentErr.message
	}
	s.requestLogger(ctx).Warn("fail command with unresolved attachments", "command_id", command.ID, "session_id", command.SessionID, "code", code, "error", cause)
	updated, err := s.store.ApplyCommandResult(ctx, command.HostID, command.UserID, command.ID, commandFailed, nil, commandErrorJSON(code, message))
	if err != nil {
		return Command{}, err
	}
	s.observeCommandState(updated.Kind, updated.State)
	s.triggerCommandCleanup()
	return updated, nil
}
