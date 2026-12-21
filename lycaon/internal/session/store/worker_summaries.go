package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/messageview"
)

// LatestWorkerSummary reads the newest durable WorkerSummary and paired
// SourceContext for one worker job in sessionID using the bounded generated
// GetLatestWorkerSummaryMessage query (ORDER BY ord DESC, seq DESC, id DESC
// LIMIT 1) and messageFromRow codec (which decodes SourceContext from
// navigation_refs_json via sourceref).
func LatestWorkerSummary(ctx context.Context, database db.DBTX, sessionID, jobID string) (messageview.WorkerSummaryProjection, bool, error) {
	if err := ctx.Err(); err != nil {
		return messageview.WorkerSummaryProjection{}, false, err
	}
	if database == nil {
		return messageview.WorkerSummaryProjection{}, false, nil
	}
	sessionID = strings.TrimSpace(sessionID)
	jobID = strings.TrimSpace(jobID)
	if sessionID == "" || jobID == "" {
		return messageview.WorkerSummaryProjection{}, false, nil
	}
	row, err := db.New(database).GetLatestWorkerSummaryMessage(ctx, db.GetLatestWorkerSummaryMessageParams{
		SessionID:   sessionID,
		WorkerJobID: db.NullString(jobID),
	})
	if errors.Is(err, sql.ErrNoRows) {
		return messageview.WorkerSummaryProjection{}, false, nil
	}
	if err != nil {
		return messageview.WorkerSummaryProjection{}, false, err
	}
	msg, err := messageFromRow(db.ListSessionMessagesRow(row))
	if err != nil {
		return messageview.WorkerSummaryProjection{}, false, err
	}
	if msg.WorkerSummary == nil {
		return messageview.WorkerSummaryProjection{}, false, nil
	}
	srcCtx := msg.SourceContext
	if srcCtx == nil {
		srcCtx = msg.WorkerSummary.SourceContext
	}
	return messageview.WorkerSummaryProjection{
		Summary:       msg.WorkerSummary,
		SourceContext: srcCtx,
		Ord:           msg.Ord,
	}, true, nil
}

// LatestWorkerSummaries returns the newest durable WorkerSummary and paired
// SourceContext for each requested worker job ID in sessionID.
func (s *sqlTranscript) LatestWorkerSummaries(ctx context.Context, sessionID string, jobIDs []string) (map[string]messageview.WorkerSummaryProjection, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(jobIDs) == 0 {
		return nil, nil
	}
	var out map[string]messageview.WorkerSummaryProjection
	for _, rawID := range jobIDs {
		jobID := strings.TrimSpace(rawID)
		if jobID == "" {
			continue
		}
		proj, ok, err := LatestWorkerSummary(ctx, s.core.db, sessionID, jobID)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if out == nil {
			out = make(map[string]messageview.WorkerSummaryProjection, len(jobIDs))
		}
		out[jobID] = proj
	}
	return out, nil
}
