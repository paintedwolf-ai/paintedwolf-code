package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// DecisionMessageID names the message that takes a checkpoint's decision to
// the model. The decision is delivered while the chat holds that message.
func DecisionMessageID(checkpointID string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("late-decision:"+checkpointID)).String()
}

// WaitingDecision is a decision that no message has taken to the model.
type WaitingDecision struct {
	Decision  api.CheckpointDecisionMeta
	DecidedAt time.Time
}

// UndeliveredDecisions returns, oldest first, the decisions made after their
// call's result was recorded that no message has taken to the model. A rewind
// that removes the call leaves nothing to deliver.
func (s *sqlTranscript) UndeliveredDecisions(ctx context.Context, sessionID string) ([]WaitingDecision, error) {
	rows, err := s.core.queries.ListLateCheckpointDecisions(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	var waiting []WaitingDecision
	for _, row := range rows {
		if _, err := s.GetMessage(ctx, sessionID, DecisionMessageID(row.CheckpointID)); err == nil {
			continue
		} else if !errors.Is(err, ErrMessageNotFound) {
			return nil, err
		}
		held, err := s.HoldsToolCall(ctx, sessionID, row.ToolCallID)
		if err != nil {
			return nil, err
		}
		if !held {
			continue
		}
		decisions, err := decodeDecisions([]string{row.DecisionJson})
		if err != nil {
			return nil, err
		}
		decidedAt, err := db.ParseTime(row.CreatedAt)
		if err != nil {
			return nil, fmt.Errorf("read decision time: %w", err)
		}
		waiting = append(waiting, WaitingDecision{Decision: decisions[0], DecidedAt: decidedAt})
	}
	return waiting, nil
}

// HoldsToolCall reports whether the chat still stores a tool call or its
// result. A row that a summary covers is still stored.
func (s *sqlTranscript) HoldsToolCall(ctx context.Context, sessionID, toolCallID string) (bool, error) {
	held, err := s.core.queries.SessionHoldsToolCall(ctx, db.SessionHoldsToolCallParams{
		SessionID: sessionID, ToolCallID: db.NullString(toolCallID),
	})
	return held != 0, err
}

func decodeDecisions(rows []string) ([]api.CheckpointDecisionMeta, error) {
	decisions := make([]api.CheckpointDecisionMeta, len(rows))
	for i, row := range rows {
		if err := json.Unmarshal([]byte(row), &decisions[i]); err != nil {
			return nil, fmt.Errorf("decode checkpoint decision: %w", err)
		}
	}
	return decisions, nil
}
