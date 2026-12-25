package projectcontrol

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/pkg/api"
)

// SetOpenChanges wires the giving up of open changes.
func (m *Service) SetOpenChanges(changes OpenChanges) {
	if m == nil {
		return
	}
	m.changes = changes
}

// GiveUpChange closes an open change and records it, with the changes built on
// it, in the chat it came from. A change whose chat is deleted has no sessionID.
func (m *Service) GiveUpChange(ctx context.Context, sessionID, overlayID, reason string, leaves func([]string) error) (api.OverlayRejectOutcome, error) {
	if m == nil || m.changes == nil {
		return api.OverlayRejectOutcome{}, fmt.Errorf("giving up changes not configured")
	}
	sessionID, overlayID = strings.TrimSpace(sessionID), strings.TrimSpace(overlayID)
	if sessionID == "" {
		return m.changes.GiveUpOverlay(ctx, overlayID, reason, leaves)
	}
	m.batch.Reconcile(ctx, sessionID)
	out, err := m.changes.GiveUpOverlay(ctx, overlayID, reason, leaves)
	if err != nil {
		return out, err
	}
	defer m.admission.MaybePromote(context.WithoutCancel(ctx), sessionID)
	banners, bErr := guidance.RenderOverlayParentRejectedBanners(ctx, overlayID, out.Orphaned)
	if bErr != nil {
		return out, bErr
	}
	if err := m.AppendHostEvent(ctx, sessionID, hostmarker.OverlayRejectEventPrefix, out, banners); err != nil {
		return out, err
	}
	m.batch.Reconcile(ctx, sessionID)
	return out, nil
}

// FormatOverlayHostToolContent renders an overlay event body.
func FormatOverlayHostToolContent(prefix string, payload any, banners string) (string, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	content := strings.TrimSpace(prefix) + " " + string(raw)
	if strings.TrimSpace(banners) != "" {
		content += "\n" + strings.TrimSpace(banners)
	}
	return content, nil
}

func (m *Service) AppendHostEvent(ctx context.Context, sessionID, prefix string, payload any, banners string) error {
	content, err := FormatOverlayHostToolContent(prefix, payload, banners)
	if err != nil {
		return err
	}
	return m.transcript.AppendPlain(ctx, sessionID, api.Message{
		ID:      uuid.NewString(),
		Role:    api.MessageRoleTool,
		Content: content,
		ToolResult: &api.ToolResult{
			Content: content,
			Outcome: api.ToolResultOutcomeCompleted,
		},
		// An empty run ID records an event outside a workflow run.
		WorkflowRunID: m.instructions.ActiveWorkflowRunID(ctx, sessionID),
		CreatedAt:     time.Now().UTC(),
	})
}
