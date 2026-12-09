package sourceledger

import (
	"context"
	_ "embed"
	"fmt"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// WalkSummary counts the same grouped steps as Walk, only for requested transcript turns.
func (s *Walk) WalkSummary(ctx context.Context, projectID, sessionID string, messageIDs []string) ([]api.SourceWalkTurnSummary, error) {
	if len(messageIDs) > 100 {
		return nil, fmt.Errorf("at most 100 message ids are allowed")
	}
	out := make([]api.SourceWalkTurnSummary, 0, len(messageIDs))
	if len(messageIDs) == 0 {
		return out, nil
	}
	raw, err := db.MarshalJSON(messageIDs)
	if err != nil {
		return nil, err
	}
	rows, err := s.sqlDB.QueryContext(ctx, walkSummarySQL, sessionID, projectID, raw.String)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var summary api.SourceWalkTurnSummary
		if err := rows.Scan(&summary.MessageID, &summary.Turn, &summary.Steps, &summary.Items); err != nil {
			return nil, err
		}
		out = append(out, summary)
	}
	return out, rows.Err()
}

//go:embed walk_summary.sql
var walkSummarySQL string
