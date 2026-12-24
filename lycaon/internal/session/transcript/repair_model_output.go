package transcript

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/pkg/api"
)

// RepairPendingOutputs replays only unacknowledged immutable outputs.
// Its work is bounded by interrupted/degraded projections, not project history.
func (m *Service) RepairPendingOutputs(ctx context.Context) error {
	for {
		pending, err := m.turnStore.ListPendingModelOutputProjections(ctx)
		if err != nil {
			return fmt.Errorf("list pending model output projections: %w", err)
		}
		for _, item := range pending {
			if err := m.repairModelOutputProjection(ctx, item); err != nil {
				return err
			}
		}
		if len(pending) < 256 {
			return nil
		}
	}
}

func (m *Service) repairModelOutputProjection(ctx context.Context, item store.PendingModelOutputProjection) error {
	output := item.Output
	ctx = workercontext.WithJob(ctx, item.WorkerJobID)
	var toolCalls []api.ToolCall
	if strings.TrimSpace(output.ToolCallsJSON) != "" {
		if err := json.Unmarshal([]byte(output.ToolCallsJSON), &toolCalls); err != nil {
			return fmt.Errorf("decode model output tool calls %s: %w", output.ID, err)
		}
	}
	var reasoning *api.ModelReasoning
	if strings.TrimSpace(output.ReasoningJSON) != "" && output.ReasoningJSON != "null" {
		if err := json.Unmarshal([]byte(output.ReasoningJSON), &reasoning); err != nil {
			return fmt.Errorf("decode model output reasoning %s: %w", output.ID, err)
		}
	}
	project := func(msg *api.Message) (bool, error) {
		msg.Content, msg.ModelReasoning = output.Content, reasoning
		if len(toolCalls) > 0 {
			msg.ToolCalls = toolCalls
		}
		return true, nil
	}
	// Recovery uses the same screened update door as settlement.
	err := m.change(ctx, output.SessionID, output.MessageID, project, nil)
	if errors.Is(err, store.ErrMessageNotFound) {
		if err := m.Append(ctx, output.SessionID, api.Message{
			ID: output.MessageID, Role: api.MessageRoleAssistant,
			Origin: api.MessageOriginModel, Authority: api.ContentAuthorityNone,
			TrustTier:  api.ContentTrustTierTrusted,
			Visibility: api.MessageVisibilityInternal, WorkerID: item.WorkerJobID, CreatedAt: output.CreatedAt,
		}); err != nil {
			return fmt.Errorf("restore model output placeholder %s: %w", output.ID, err)
		}
		err = m.change(ctx, output.SessionID, output.MessageID, project, nil)
	}
	if err != nil {
		return fmt.Errorf("repair model output projection %s: %w", output.ID, err)
	}
	if err := m.turnStore.MarkModelOutputProjected(ctx, output.ID); err != nil {
		return fmt.Errorf("acknowledge model output projection %s: %w", output.ID, err)
	}
	return nil
}

// WithdrawUnsettledDrafts retracts the live drafts an interrupted turn left
// before its model output settled, so no later prompt carries an empty reply.
func (m *Service) WithdrawUnsettledDrafts(ctx context.Context, sessionID string) error {
	ids, err := m.turnStore.ListUnsettledLiveDrafts(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("list unsettled drafts: %w", err)
	}
	for _, id := range ids {
		if err := m.change(ctx, sessionID, id, func(msg *api.Message) (bool, error) {
			msg.DraftStatus = api.DraftStatusWithdrawn
			msg.Kind = api.MessageKindDraft
			msg.Visibility = api.MessageVisibilityTranscript
			return true, nil
		}, nil); err != nil {
			return fmt.Errorf("withdraw unsettled draft %s: %w", id, err)
		}
	}
	return nil
}
