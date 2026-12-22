package worker

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/pkg/api"
)

func appendWorkerCompletionEventsTx(ctx context.Context, tx *sql.Tx, jobID, resultID, summaryStatus string, hasOverlay bool, mergeStatus api.WorkerMergeStatus) error {
	var parentSessionID, childSessionID string
	var round int64
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(j.parent_session_id, ''),
		       COALESCE(j.child_session_id, ''),
		       COALESCE((SELECT r.ordinal FROM worker_rounds r WHERE r.job_id = j.id LIMIT 1), 0)
		FROM worker_jobs j WHERE j.id = ?`,
		jobID,
	).Scan(&parentSessionID, &childSessionID, &round); err != nil {
		return err
	}
	var visible []string
	if p := strings.TrimSpace(parentSessionID); p != "" {
		visible = append(visible, p)
	}
	if c := strings.TrimSpace(childSessionID); c != "" {
		visible = append(visible, c)
	}
	if len(visible) == 0 {
		return nil
	}

	now := time.Now().UTC()
	outcome := mapWorkerSummaryOutcome(summaryStatus)
	if _, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind:              "worker_finished",
		TaskID:            jobID,
		Round:             round,
		SourceRecordID:    resultID,
		TaskOutcome:       outcome,
		VisibleSessionIDs: visible,
		CreatedAt:         now,
	}); err != nil {
		return err
	}

	if hasOverlay && (strings.TrimSpace(summaryStatus) == "" || summaryStatus == string(api.WorkerSummaryStatusComplete)) {
		if _, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
			Kind:              "result_published",
			TaskID:            jobID,
			Round:             round,
			SourceRecordID:    resultID,
			VisibleSessionIDs: visible,
			CreatedAt:         now,
		}); err != nil {
			return err
		}
	}

	if mergeStatus == api.WorkerMergeStatusPending && strings.TrimSpace(parentSessionID) != "" {
		if _, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
			Kind:              "promotion_opened",
			TaskID:            jobID,
			RequirementID:     "promotion:" + resultID,
			Round:             round,
			SourceRecordID:    resultID,
			RequirementState:  "open",
			VisibleSessionIDs: []string{strings.TrimSpace(parentSessionID)},
			CreatedAt:         now,
		}); err != nil {
			return err
		}
	}
	return nil
}

func mapWorkerSummaryOutcome(status string) string {
	switch strings.TrimSpace(status) {
	case "", string(api.WorkerSummaryStatusComplete), "completed":
		return "succeeded"
	case string(api.WorkerSummaryStatusPartial):
		return "partial"
	case string(api.WorkerSummaryStatusCanceled):
		return "canceled"
	default:
		return "failed"
	}
}
