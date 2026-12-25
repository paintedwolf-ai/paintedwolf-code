package transcript

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/pkg/api"
)

// RepairPendingOutputs replays only unacknowledged immutable outputs. A chat whose outputs cannot be
// repaired is an item error.
// Its work is bounded by interrupted/degraded projections, not project history.
func (m *Service) RepairPendingOutputs(ctx context.Context) error {
	const pageSize = 256
	var left bootrecovery.Items
	for {
		pending, err := m.turnStore.ListPendingModelOutputProjections(ctx)
		if err := left.Listed(err); err != nil {
			return errors.Join(fmt.Errorf("list pending model output projections: %w", err), left.Err())
		}
		settled := 0
		for _, item := range pending {
			chat := item.Output.SessionID
			if left.Has(bootrecovery.ItemChat, chat) {
				continue
			}
			if err := left.Settled(ctx, bootrecovery.ItemChat, chat, m.repairModelOutputProjection(ctx, item)); err != nil {
				return err
			}
			if !left.Has(bootrecovery.ItemChat, chat) {
				settled++
			}
		}
		if more, err := left.NextPage(pageSize, len(pending), settled); !more || err != nil {
			return errors.Join(err, left.Err())
		}
	}
}

func (m *Service) repairModelOutputProjection(ctx context.Context, item store.PendingModelOutputProjection) error {
	output := item.Output
	ctx = workercontext.WithJob(ctx, item.WorkerJobID)
	message, messageErr := m.transcriptStore.GetMessage(ctx, output.SessionID, output.MessageID)
	if messageErr != nil {
		if !errors.Is(messageErr, store.ErrMessageNotFound) {
			return fmt.Errorf("read model output projection %s: %w", output.ID, messageErr)
		}
		message = api.Message{
			ID: output.MessageID, Role: api.MessageRoleAssistant,
			Origin: api.MessageOriginModel, Authority: api.ContentAuthorityNone,
			TrustTier:  api.ContentTrustTierTrusted,
			Visibility: api.MessageVisibilityInternal, WorkerID: item.WorkerJobID, CreatedAt: output.CreatedAt,
		}
		if err := m.Append(ctx, output.SessionID, message); err != nil {
			return fmt.Errorf("restore model output placeholder %s: %w", output.ID, err)
		}
	}
	message.Content = output.Content
	if strings.TrimSpace(output.ToolCallsJSON) != "" {
		if err := json.Unmarshal([]byte(output.ToolCallsJSON), &message.ToolCalls); err != nil {
			return fmt.Errorf("decode model output tool calls %s: %w", output.ID, err)
		}
	}
	message.ModelReasoning = nil
	if strings.TrimSpace(output.ReasoningJSON) != "" && output.ReasoningJSON != "null" {
		if err := json.Unmarshal([]byte(output.ReasoningJSON), &message.ModelReasoning); err != nil {
			return fmt.Errorf("decode model output reasoning %s: %w", output.ID, err)
		}
	}
	// Recovery uses the same screened update door as settlement.
	if err := m.Update(ctx, output.SessionID, output.MessageID, message); err != nil {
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
		message, err := m.transcriptStore.GetMessage(ctx, sessionID, id)
		if err != nil {
			return fmt.Errorf("read unsettled draft %s: %w", id, err)
		}
		message.DraftStatus = api.DraftStatusWithdrawn
		message.Kind = api.MessageKindDraft
		message.Visibility = api.MessageVisibilityTranscript
		if err := m.Update(ctx, sessionID, id, message); err != nil {
			return fmt.Errorf("withdraw unsettled draft %s: %w", id, err)
		}
	}
	return nil
}
