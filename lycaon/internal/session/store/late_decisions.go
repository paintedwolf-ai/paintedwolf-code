package store

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// LateDecisions returns, oldest first, the decisions that no call result took
// to the model. Each waits until its own message has.
func (s *sqlTranscript) LateDecisions(ctx context.Context, sessionID string) ([]api.CheckpointDecisionMeta, error) {
	rows, err := s.core.queries.ListLateCheckpointDecisions(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	return decodeDecisions(rows)
}

// SettleLateDecision forgets a delivered decision.
func (s *sqlTranscript) SettleLateDecision(ctx context.Context, sessionID, checkpointID string) error {
	return s.core.queries.DeleteCheckpointDecisionStamp(ctx, db.DeleteCheckpointDecisionStampParams{
		SessionID: sessionID, CheckpointID: checkpointID,
	})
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
