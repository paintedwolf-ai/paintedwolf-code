package worker

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/pkg/api"
)

// appendWorkerCompletionEventsTx records a settled round. hasChanges reports
// that the round left changes under its result, whether the host stores them as
// a sealed overlay, a checkpoint or an unsealed branch.
func appendWorkerCompletionEventsTx(ctx context.Context, tx *sql.Tx, jobID, resultID, summaryStatus string, hasChanges bool, mergeStatus api.WorkerMergeStatus) error {
	var parentSessionID, childSessionID, legID, delegationID string
	var round int64
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(j.parent_session_id, ''),
		       COALESCE(j.child_session_id, ''),
		       COALESCE(j.leg_id, ''),
		       COALESCE(j.delegation_id, ''),
		       COALESCE((SELECT r.ordinal FROM worker_rounds r WHERE r.job_id = j.id LIMIT 1), 0)
		FROM worker_jobs j WHERE j.id = ?`,
		jobID,
	).Scan(&parentSessionID, &childSessionID, &legID, &delegationID, &round); err != nil {
		return err
	}
	if strings.TrimSpace(parentSessionID) == "" && strings.TrimSpace(childSessionID) == "" {
		return nil
	}

	mapped, err := questionledgers.MapWorkerStatus(summaryStatus)
	if err != nil {
		return fmt.Errorf("worker completion event for job %s: %w", jobID, err)
	}
	// Non-terminal summary statuses (such as "held" or "open") do not emit a
	// terminal worker_finished event or seal the task's settled_seq watermark.
	if mapped.State != questionledgers.TaskDone || mapped.Outcome == "" {
		return nil
	}

	now := time.Now().UTC()
	if _, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind:           "worker_finished",
		TaskID:         jobID,
		Round:          round,
		SourceRecordID: resultID,
		TaskOutcome:    string(mapped.Outcome),
		CreatedAt:      now,
	}); err != nil {
		return err
	}

	if hasChanges && strings.TrimSpace(summaryStatus) == string(api.WorkerSummaryStatusComplete) {
		if _, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
			Kind:           "result_published",
			TaskID:         jobID,
			Round:          round,
			SourceRecordID: resultID,
			CreatedAt:      now,
		}); err != nil {
			return err
		}
	}

	if mergeStatus == api.WorkerMergeStatusPending && strings.TrimSpace(parentSessionID) != "" {
		if _, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
			Kind:             "promotion_opened",
			TaskID:           jobID,
			RequirementID:    "promotion:" + resultID,
			Round:            round,
			SourceRecordID:   resultID,
			RequirementState: string(questionledgers.ReqOpen),
			CreatedAt:        now,
		}); err != nil {
			return err
		}
	}

	if strings.TrimSpace(legID) != "" || strings.TrimSpace(delegationID) != "" {
		legSource := strings.TrimSpace(legID)
		if legSource == "" {
			legSource = strings.TrimSpace(delegationID)
		}
		if _, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
			Kind:           "leg_finished",
			TaskID:         jobID,
			Round:          round,
			SourceRecordID: "leg:" + legSource + ":" + resultID,
			CreatedAt:      now,
		}); err != nil {
			return err
		}
	}

	// Capture the final committing high-water mark ONCE after worker_finished,
	// result_published, promotion_opened, and leg_finished have all been appended.
	if err := questionledgers.RecordTaskSettledTx(ctx, tx, "worker", jobID); err != nil {
		return err
	}
	return nil
}
