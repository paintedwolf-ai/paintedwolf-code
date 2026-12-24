package store

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// LateDecision is a person's decision about a call whose result was already
// recorded. It waits here until a message has taken it to the model.
type LateDecision struct {
	ToolCallID string
	Decision   api.CheckpointDecisionMeta
	stored     string
}

func (s *sqlTranscript) LateDecisions(ctx context.Context, sessionID string) ([]LateDecision, error) {
	rows, err := s.core.queries.ListCheckpointDecisionStamps(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	var late []LateDecision
	for _, row := range rows {
		entry := LateDecision{ToolCallID: row.ToolCallID, stored: row.DecisionJson}
		if err := json.Unmarshal([]byte(row.DecisionJson), &entry.Decision); err != nil {
			return nil, fmt.Errorf("decode checkpoint decision for call %s: %w", row.ToolCallID, err)
		}
		if entry.Decision.AfterResult {
			late = append(late, entry)
		}
	}
	return late, nil
}

// SettleLateDecision forgets a delivered decision. A newer decision about the
// same call stays.
func (s *sqlTranscript) SettleLateDecision(ctx context.Context, sessionID string, late LateDecision) error {
	return s.core.queries.SettleCheckpointDecisionStamp(ctx, db.SettleCheckpointDecisionStampParams{
		SessionID: sessionID, ToolCallID: late.ToolCallID, DecisionJson: late.stored,
	})
}
