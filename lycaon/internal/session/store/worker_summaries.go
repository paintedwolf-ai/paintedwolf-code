package store

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/messageview"
)

const workerSummaryScanPageSize = 16

// LatestWorkerSummary reads the newest durable WorkerSummary and paired
// SourceContext for one worker job in sessionID using the repository's
// generated sqlc queries and messageFromRow codec (which decodes SourceContext
// from navigation_refs_json via sourceref). Results are deterministically
// ordered newest-first by ord DESC and scanned in bounded pages.
func LatestWorkerSummary(ctx context.Context, database *db.DB, sessionID, jobID string) (messageview.WorkerSummaryProjection, bool, error) {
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
	q := db.New(database)
	var beforeOrd int64
	firstPage := true
	for {
		var rawRows []db.ListSessionMessagesRow
		if firstPage {
			rows, err := q.ListWorkerJobMessagesTail(ctx, db.ListWorkerJobMessagesTailParams{
				SessionID:   sessionID,
				WorkerJobID: db.NullString(jobID),
				Limit:       workerSummaryScanPageSize,
			})
			if err != nil {
				return messageview.WorkerSummaryProjection{}, false, err
			}
			rawRows = make([]db.ListSessionMessagesRow, len(rows))
			for i, r := range rows {
				rawRows[i] = db.ListSessionMessagesRow(r)
			}
			firstPage = false
		} else {
			rows, err := q.ListWorkerJobMessagesBeforeOrd(ctx, db.ListWorkerJobMessagesBeforeOrdParams{
				SessionID:   sessionID,
				WorkerJobID: db.NullString(jobID),
				Ord:         beforeOrd,
				Limit:       workerSummaryScanPageSize,
			})
			if err != nil {
				return messageview.WorkerSummaryProjection{}, false, err
			}
			rawRows = make([]db.ListSessionMessagesRow, len(rows))
			for i, r := range rows {
				rawRows[i] = db.ListSessionMessagesRow(r)
			}
		}
		if len(rawRows) == 0 {
			return messageview.WorkerSummaryProjection{}, false, nil
		}
		for _, r := range rawRows {
			if !r.WorkerSummaryJson.Valid || strings.TrimSpace(r.WorkerSummaryJson.String) == "" {
				continue
			}
			msg, err := messageFromRow(r)
			if err != nil {
				return messageview.WorkerSummaryProjection{}, false, err
			}
			if msg.WorkerSummary == nil {
				continue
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
		if len(rawRows) < workerSummaryScanPageSize {
			return messageview.WorkerSummaryProjection{}, false, nil
		}
		beforeOrd = rawRows[len(rawRows)-1].Ord
	}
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
