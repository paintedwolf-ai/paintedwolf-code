package visual

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// ProjectionStore preserves reads while measuring captures without publishing them.
func ProjectionStore(store Store) Store {
	if store == nil {
		return nil
	}
	return projectionStore{store}
}

type projectionStore struct{ Store }

func (projectionStore) Put(_ context.Context, _ string, entry Entry) (api.VisualArtifact, error) {
	meta, _, err := prepareEntry(entry)
	meta.StoreRef = true
	return meta, err
}

// AttachStoredPicture gives a restored tool result the picture its call stored
// before the host stopped. Providers reuse call IDs, so only a picture of this
// session since the call began counts. A live recording belongs to the chat's
// player, not to the result.
func AttachStoredPicture(ctx context.Context, store Store, rootSessionID, producerSessionID string, since time.Time, tr *api.ToolResult) (content string, err error) {
	stored, err := store.ListTree(ctx, rootSessionID)
	if err != nil {
		return tr.Content, err
	}
	for _, item := range stored {
		if item.ToolCallID != tr.ToolCallID || item.SessionID != producerSessionID || item.CreatedAt.Before(since) || item.RecordedAt != nil {
			continue
		}
		picture := store.Resolve(ctx, rootSessionID, item.ID)
		if !picture.IsPresent() {
			continue
		}
		return AttachToolResult(ctx, store, rootSessionID, producerSessionID, tr.ToolCallID, tr,
			&tools.VisualCapture{ArtifactID: item.ID, Perceive: picture.Meta().Perceive}, tr.Content)
	}
	return tr.Content, nil
}

// AttachToolResult stores a capture and stamps its ID into the tool result,
// which stays visible for its picture even when its text is benign.
func AttachToolResult(
	ctx context.Context,
	store Store,
	rootSessionID, producerSessionID, toolCallID string,
	tr *api.ToolResult,
	cap *tools.VisualCapture,
	content string,
) (stamped string, err error) {
	if store == nil || tr == nil || cap == nil {
		return content, nil
	}
	if id := strings.TrimSpace(cap.ArtifactID); id != "" {
		res := store.Resolve(ctx, rootSessionID, id)
		if !res.IsPresent() {
			return content, fmt.Errorf("visual artifact %s is not present", id)
		}
		meta := res.Meta()
		meta.Perceive = cap.Perceive
		tr.Visual, tr.UiVisibility = &meta, api.ToolResultUiVisibilityNormal
		return StampArtifactID(content, meta.ID), nil
	}
	if len(cap.Bytes) == 0 {
		return content, fmt.Errorf("visual capture bytes are empty")
	}
	if cap.Source != api.VisualArtifactSourceUser && cap.Source != api.VisualArtifactSourceWorkspace && !cap.Projected {
		return content, fmt.Errorf("visual capture is not a safe projection")
	}
	wire, err := store.Put(ctx, rootSessionID, Entry{
		Meta: api.VisualArtifact{
			Mime:       cap.Mime,
			Source:     cap.Source,
			Caption:    cap.Caption,
			Perceive:   cap.Perceive,
			ToolCallID: toolCallID,
			Width:      cap.Width,
			Height:     cap.Height,
		},
		ProducerSessionID: producerSessionID,
		Bytes:             cap.Bytes,
	})
	if err != nil {
		return content, err
	}
	tr.Visual, tr.UiVisibility = &wire, api.ToolResultUiVisibilityNormal
	return StampArtifactID(content, wire.ID), nil
}
