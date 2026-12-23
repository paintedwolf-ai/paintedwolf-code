package worker

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/pkg/api"
)

// appendWorkerCompletionEventsTx records that a job finished, in the transaction
// that finished it, with what its result declared.
func appendWorkerCompletionEventsTx(ctx context.Context, qtx *db.Queries, tx *sql.Tx, jobID, resultID string, jobStatus api.WorkerStatus, resultStatus string, hasOverlay bool, mergeStatus api.WorkerMergeStatus) error {
	subject, err := qtx.GetWorkerCompletionSubject(ctx, jobID)
	if err != nil {
		return err
	}
	if strings.TrimSpace(subject.ParentSessionID) == "" && strings.TrimSpace(subject.ChildSessionID) == "" {
		return nil
	}

	mapped, err := questionledgers.MapWorkerStatus(jobStatus, resultStatus)
	if err != nil {
		return fmt.Errorf("worker completion event for job %s: %w", jobID, err)
	}
	if mapped.State != questionledgers.TaskDone {
		return fmt.Errorf("worker completion event for job %s: status %q is not final", jobID, jobStatus)
	}

	now := time.Now().UTC()
	if _, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind:           "worker_finished",
		TaskID:         jobID,
		Round:          subject.Round,
		SourceRecordID: resultID,
		TaskOutcome:    string(mapped.Outcome),
		CreatedAt:      now,
	}); err != nil {
		return err
	}

	if hasOverlay && strings.TrimSpace(resultStatus) == string(api.WorkerSummaryStatusComplete) {
		if _, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
			Kind:           "result_published",
			TaskID:         jobID,
			Round:          subject.Round,
			SourceRecordID: resultID,
			CreatedAt:      now,
		}); err != nil {
			return err
		}
	}

	if mergeStatus == api.WorkerMergeStatusPending && strings.TrimSpace(subject.ParentSessionID) != "" {
		if _, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
			Kind:             "promotion_opened",
			TaskID:           jobID,
			RequirementID:    "promotion:" + resultID,
			Round:            subject.Round,
			SourceRecordID:   resultID,
			RequirementState: string(questionledgers.ReqOpen),
			CreatedAt:        now,
		}); err != nil {
			return err
		}
	}

	if strings.TrimSpace(subject.LegID) != "" || strings.TrimSpace(subject.DelegationID) != "" {
		legSource := strings.TrimSpace(subject.LegID)
		if legSource == "" {
			legSource = strings.TrimSpace(subject.DelegationID)
		}
		if _, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
			Kind:           "leg_finished",
			TaskID:         jobID,
			Round:          subject.Round,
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

// openResultTx records that the coordinator has not been shown the result the
// settlement recorded, unless the coordinator ended the round itself.
func openResultTx(ctx context.Context, qtx *db.Queries, tx *sql.Tx, jobID string, settled settlementOutcome) error {
	if settled.coordinatorKnows {
		return nil
	}
	return openOwedTx(ctx, qtx, tx, owedresults.KindWorkerResult, jobID)
}

// openQuestionTx records that the coordinator has not been shown the question
// the job parked with.
func openQuestionTx(ctx context.Context, qtx *db.Queries, tx *sql.Tx, jobID string) error {
	return openOwedTx(ctx, qtx, tx, owedresults.KindWorkerQuestion, jobID)
}

func openOwedTx(ctx context.Context, qtx *db.Queries, tx *sql.Tx, kind owedresults.Kind, jobID string) error {
	subject, err := qtx.GetWorkerCompletionSubject(ctx, jobID)
	if err != nil {
		return err
	}
	parent := strings.TrimSpace(subject.ParentSessionID)
	if parent == "" {
		return nil
	}
	return owedresults.OpenTx(ctx, tx, parent, owedresults.Occurrence{
		Kind: kind, SourceID: jobID, Attempt: subject.Attempt,
	}, time.Now().UTC())
}
