package internal

import (
	"context"
	"strings"

	waystationv2 "waystation.dev/protocol/gen/go/waystation/v2"
)

// Event asset references are durable ids only. Signed content URLs are minted
// when an event is read and written into the in-memory copy, never back into
// session_events; a later read signs a fresh URL. Decoration happens on the
// in-memory projection only, so image positions stay structurally stable.
//
// Only assets owned by the viewing user are hydrated, so a malicious connector
// cannot make the server sign another account's asset by guessing its id.

// conversationEventAssetRefs returns every AssetRef in one typed event body.
func conversationEventAssetRefs(event *waystationv2.ConversationEvent) []*waystationv2.AssetRef {
	if event == nil || event.GetBody() == nil {
		return nil
	}
	var blocks []*waystationv2.ContentBlock
	switch event.GetType() {
	case eventUserMessage:
		blocks = event.GetBody().GetUserMessage().GetContent()
	case eventAssistantMessage:
		blocks = event.GetBody().GetAssistantMessage().GetContent()
	case eventToolResult:
		blocks = event.GetBody().GetToolResult().GetContent()
	default:
		return nil
	}
	refs := make([]*waystationv2.AssetRef, 0, len(blocks))
	for _, block := range blocks {
		if block == nil {
			continue
		}
		if image := block.GetImage(); image.GetAsset() != nil && strings.TrimSpace(image.GetAsset().GetAssetId()) != "" {
			refs = append(refs, image.GetAsset())
		}
		if file := block.GetFile(); file.GetAsset() != nil && strings.TrimSpace(file.GetAsset().GetAssetId()) != "" {
			refs = append(refs, file.GetAsset())
		}
	}
	return refs
}

// hydrateConversationEvents decorates in-memory copies of events with signed
// asset URLs plus missing display metadata. It never persists the decorated
// copy.
func (s *Server) hydrateConversationEvents(ctx context.Context, userID string, events []*waystationv2.ConversationEvent) {
	if s.assets == nil || len(events) == 0 {
		return
	}
	refs := make([]*waystationv2.AssetRef, 0, len(events)*2)
	ids := make([]string, 0, len(events)*2)
	seen := make(map[string]struct{}, len(events)*2)
	for _, event := range events {
		for _, ref := range conversationEventAssetRefs(event) {
			id := strings.TrimSpace(ref.GetAssetId())
			refs = append(refs, ref)
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return
	}
	owned, err := s.store.GetAttachments(ctx, userID, ids)
	if err != nil {
		s.requestLogger(ctx).Warn("load event asset ownership", "assets", len(ids), "error", err)
		return
	}
	if len(owned) == 0 {
		return
	}
	for _, ref := range refs {
		attachment, ok := owned[strings.TrimSpace(ref.GetAssetId())]
		if !ok {
			continue
		}
		if url := s.assets.url(attachment.ID); url != "" {
			ref.Url = url
		}
		if ref.GetMime() == "" && attachment.Mime != "" {
			ref.Mime = attachment.Mime
		}
		if ref.GetName() == "" && attachment.Name != "" {
			ref.Name = attachment.Name
		}
		if ref.GetSize() == 0 && attachment.Size > 0 {
			ref.Size = attachment.Size
		}
		if ref.GetSha256() == "" && attachment.SHA256 != "" {
			ref.Sha256 = attachment.SHA256
		}
	}
}
