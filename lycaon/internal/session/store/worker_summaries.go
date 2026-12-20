package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/pkg/api"
)

const latestWorkerSummarySQL = `SELECT COALESCE(worker_summary_json, ''), COALESCE(source_context_json, ''), ord
FROM messages
WHERE session_id = ?
  AND worker_job_id = ?
  AND worker_summary_json IS NOT NULL
  AND worker_summary_json != ''
ORDER BY ord DESC, seq DESC, id DESC
LIMIT 1`

// LatestWorkerSummary reads the newest durable WorkerSummary and paired
// SourceContext for one worker job in sessionID, deterministically ordered by
// (ord DESC, seq DESC, id DESC) and bounded to a single row.
func LatestWorkerSummary(ctx context.Context, database *db.DB, sessionID, jobID string) (messageview.WorkerSummaryProjection, bool, error) {
	if database == nil {
		return messageview.WorkerSummaryProjection{}, false, nil
	}
	sessionID = strings.TrimSpace(sessionID)
	jobID = strings.TrimSpace(jobID)
	if sessionID == "" || jobID == "" {
		return messageview.WorkerSummaryProjection{}, false, nil
	}
	var rawSummary, rawSourceContext string
	var ord int64
	err := database.QueryRowContext(ctx, latestWorkerSummarySQL, sessionID, jobID).Scan(&rawSummary, &rawSourceContext, &ord)
	if errors.Is(err, sql.ErrNoRows) {
		return messageview.WorkerSummaryProjection{}, false, nil
	}
	if err != nil {
		return messageview.WorkerSummaryProjection{}, false, err
	}
	rawSummary = strings.TrimSpace(rawSummary)
	if rawSummary == "" {
		return messageview.WorkerSummaryProjection{}, false, nil
	}
	var summary api.WorkerSummaryMeta
	if err := json.Unmarshal([]byte(rawSummary), &summary); err != nil {
		return messageview.WorkerSummaryProjection{}, false, err
	}
	var srcCtx *api.SourceContext
	if trimmed := strings.TrimSpace(rawSourceContext); trimmed != "" {
		var parsed api.SourceContext
		if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil {
			srcCtx = &parsed
		}
	}
	if srcCtx == nil {
		srcCtx = summary.SourceContext
	}
	return messageview.WorkerSummaryProjection{
		Summary:       &summary,
		SourceContext: srcCtx,
		Ord:           ord,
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
