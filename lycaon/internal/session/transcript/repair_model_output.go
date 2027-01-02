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

const outputRepairPageSize = 256

// RepairPendingOutputs replays only unacknowledged immutable outputs, one chat at
// a time. Its work is bounded by interrupted/degraded projections, not project history.
func (m *Service) RepairPendingOutputs(ctx context.Context) error {
	return bootrecovery.EachPage(ctx, "chat", func(ctx context.Context, after string) ([]string, error) {
		chats, err := m.turnStore.ListSessionsWithPendingModelOutputs(ctx, after, outputRepairPageSize)
		if err != nil {
			return nil, fmt.Errorf("list chats with pending model outputs: %w", err)
		}
		return chats, nil
	}, bootrecovery.Self, m.RepairPendingOutputsForSession)
}

// RepairPendingOutputsForSession replays unacknowledged immutable outputs for
// one session without touching other sessions. An output that cannot be repaired
// keeps itself and the later ones for a later attempt.
func (m *Service) RepairPendingOutputsForSession(ctx context.Context, sessionID string) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	for {
		pending, err := m.turnStore.ListPendingModelOutputProjectionsForSession(ctx, sessionID)
		if err != nil {
			return fmt.Errorf("list pending model output projections: %w", err)
		}
		for _, item := range pending {
			if err := m.repairModelOutputProjection(ctx, item); err != nil {
				return err
			}
		}
		if len(pending) < outputRepairPageSize {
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
		if toolCalls != nil {
			msg.ToolCalls = toolCalls
		}
		return true, nil
	}
	// Recovery uses the same screened change as settlement.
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

// WithdrawUnsettledDrafts retracts the live drafts an interrupted turn left. Their
// text reached nobody as a reply, so no later prompt carries it as one. A note that
// was already published from a draft stays.
func (m *Service) WithdrawUnsettledDrafts(ctx context.Context, sessionID string) error {
	ids, err := m.turnStore.ListUnsettledLiveDrafts(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("list unsettled drafts: %w", err)
	}
	for _, id := range ids {
		if err := m.change(ctx, sessionID, id, func(msg *api.Message) (bool, error) {
			if msg.DraftStatus != api.DraftStatusLive {
				return false, nil
			}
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
