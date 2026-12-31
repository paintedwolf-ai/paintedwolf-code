package questionledgers

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerFinish is how a worker job ended.
type WorkerFinish struct {
	JobID, ResultID string
	JobStatus       api.WorkerStatus
	// ResultStatus is the status the result declares.
	ResultStatus string
	HasOverlay   bool
	MergeStatus  api.WorkerMergeStatus
}

// RecordWorkerFinishedTx records that a job finished, in the transaction that
// finished it, with what its result declared.
func RecordWorkerFinishedTx(ctx context.Context, tx *sql.Tx, finish WorkerFinish) error {
	subject, err := db.New(tx).GetWorkerCompletionSubject(ctx, finish.JobID)
	if err != nil {
		return err
	}
	if strings.TrimSpace(subject.ParentSessionID) == "" && strings.TrimSpace(subject.ChildSessionID) == "" {
		return nil
	}

	mapped, err := MapWorkerStatus(finish.JobStatus, finish.ResultStatus)
	if err != nil {
		return fmt.Errorf("worker completion event for job %s: %w", finish.JobID, err)
	}
	if mapped.State != TaskDone {
		return fmt.Errorf("worker completion event for job %s: status %q is not final", finish.JobID, finish.JobStatus)
	}

	event := EventInput{
		TaskID:         finish.JobID,
		Round:          subject.Round,
		SourceRecordID: finish.ResultID,
		CreatedAt:      time.Now().UTC(),
	}
	finished := event
	finished.Kind, finished.TaskOutcome = "worker_finished", string(mapped.Outcome)
	events := []EventInput{finished}
	if finish.HasOverlay && strings.TrimSpace(finish.ResultStatus) == string(api.WorkerSummaryStatusComplete) {
		published := event
		published.Kind = "result_published"
		events = append(events, published)
	}
	if finish.MergeStatus == api.WorkerMergeStatusPending && strings.TrimSpace(subject.ParentSessionID) != "" {
		promotion := event
		promotion.Kind, promotion.RequirementID, promotion.RequirementState = "promotion_opened", "promotion:"+finish.ResultID, string(ReqOpen)
		events = append(events, promotion)
	}
	leg := strings.TrimSpace(subject.LegID)
	if leg == "" {
		leg = strings.TrimSpace(subject.DelegationID)
	}
	if leg != "" {
		legFinished := event
		legFinished.Kind, legFinished.SourceRecordID = "leg_finished", "leg:"+leg+":"+finish.ResultID
		events = append(events, legFinished)
	}
	for _, e := range events {
		if err := AppendEventTx(ctx, tx, e); err != nil {
			return err
		}
	}
	// The task ends behind the last of its events.
	return RecordTaskSettledTx(ctx, tx, "worker", finish.JobID)
}
