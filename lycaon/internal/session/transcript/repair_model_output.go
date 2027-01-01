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

// RepairPendingOutputs replays only unacknowledged immutable outputs.
// Its work is bounded by interrupted/degraded projections, not project history.
func (m *Service) RepairPendingOutputs(ctx context.Context) error {
	return m.repairPendingOutputPages(ctx, m.turnStore.ListPendingModelOutputProjections)
}

// RepairPendingOutputsForSession replays unacknowledged immutable outputs for
// one session without touching other sessions.
func (m *Service) RepairPendingOutputsForSession(ctx context.Context, sessionID string) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	return m.repairPendingOutputPages(ctx, func(ctx context.Context) ([]store.PendingModelOutputProjection, error) {
		return m.turnStore.ListPendingModelOutputProjectionsForSession(ctx, sessionID)
	})
}

// repairPendingOutputPages keeps an output that cannot be repaired, and the later
// ones of its chat, for a later attempt and goes on with the other chats.
func (m *Service) repairPendingOutputPages(ctx context.Context, list func(context.Context) ([]store.PendingModelOutputProjection, error)) error {
	chats := bootrecovery.Items{Kind: "chat"}
	failed := map[string]bool{}
	for {
		pending, err := list(ctx)
		if err != nil {
			return errors.Join(chats.Err(), fmt.Errorf("list pending model output projections: %w", err))
		}
		repaired := 0
		for _, item := range pending {
			sessionID := item.Output.SessionID
			if failed[sessionID] {
				continue
			}
			if err := chats.Settle(ctx, sessionID, func(ctx context.Context) error {
				err := m.repairModelOutputProjection(ctx, item)
				failed[sessionID] = err != nil
				return err
			}); err != nil {
				return errors.Join(chats.Err(), err)
			}
			if !failed[sessionID] {
				repaired++
			}
		}
		if len(pending) < 256 || repaired == 0 {
			return chats.Err()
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

// WithdrawUnsettledDrafts retracts the live drafts an interrupted turn left. Their
// text reached nobody as a reply, so no later prompt carries it as one. A note that
// was already published from a draft stays.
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
