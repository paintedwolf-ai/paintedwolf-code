package jobstate

import (
	"context"
	"database/sql"
	"log/slog"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/session/workerresults"
	"github.com/lycaon/lycaon/pkg/api"
)

// JobEventOutbox is the durable event surface a worker job transition needs.
// The workflow store holds, releases and cancels the same rows, so it announces
// through this too.
type JobEventOutbox interface {
	EnqueueTx(ctx context.Context, tx *sql.Tx, topic api.EventTopic, key events.PublishKey, data any) error
	Notify()
}

// EnqueueJobEventTx rereads the job and stages its event in the mutation transaction.
// A dependent whose row cannot be read has its event left out so its healthy
// predecessor still commits.
func (reader Reader) EnqueueJobEventTx(ctx context.Context, tx *sql.Tx, outbox JobEventOutbox, jobID string) error {
	if outbox == nil || tx == nil {
		return nil
	}
	if err := reader.enqueueSingleJobEventTx(ctx, tx, outbox, jobID); err != nil {
		return err
	}
	if reader.damaged != nil {
		reader.damaged.Read(jobID)
	}
	dependents, err := db.New(tx).WorkerPrerequisiteStates(ctx, db.WorkerPrerequisiteStatesParams{ProducerID: jobID})
	if err != nil {
		return err
	}
	// Two declared inputs may now point at the same effective round.
	var previous string
	for _, edge := range dependents {
		id := edge.ConsumerID
		if id == previous {
			continue
		}
		previous = id
		err := reader.enqueueSingleJobEventTx(ctx, tx, outbox, id)
		if err == nil {
			if reader.damaged != nil {
				reader.damaged.Read(id)
			}
			continue
		}
		if db.IsDamaged(err) {
			const msg = "a dependent worker job cannot be read and its event is left out until it is repaired"
			if reader.damaged != nil {
				reader.damaged.LeaveOut(ctx, id, msg, "job_id", id, "predecessor_job_id", jobID, "error", err)
			} else {
				slog.ErrorContext(ctx, msg, "job_id", id, "predecessor_job_id", jobID, "error", err)
			}
			continue
		}
		return err
	}
	return nil
}

func (reader Reader) enqueueSingleJobEventTx(ctx context.Context, tx *sql.Tx, outbox JobEventOutbox, jobID string) error {
	row, err := db.New(tx).GetWorkerJob(ctx, jobID)
	if db.IsNoRows(err) {
		return nil
	}
	if err != nil {
		return err
	}
	task, err := reader.FromRow(ctx, tx, row)
	if err != nil {
		return err
	}
	return enqueueTask(ctx, tx, outbox, *task)
}

// EnqueueRunJobEventsTx stages one event per job bound to a workflow run, for
// the bulk hold, release, and cancel transitions a run drives.
func (reader Reader) EnqueueRunJobEventsTx(ctx context.Context, tx *sql.Tx, outbox JobEventOutbox, workflowRunID string) error {
	if outbox == nil || tx == nil {
		return nil
	}
	rows, err := db.New(tx).ListWorkflowWorkerJobs(ctx, db.ListWorkflowWorkerJobsParams{WorkflowRunID: db.NullString(workflowRunID), StatusesJson: "[]"})
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err := reader.EnqueueJobEventTx(ctx, tx, outbox, row.ID); err != nil {
			return err
		}
	}
	return nil
}

func enqueueTask(ctx context.Context, tx *sql.Tx, outbox JobEventOutbox, task api.WorkerTask) error {
	return outbox.EnqueueTx(ctx, tx, api.EventTopicWorker, EventKey(task), JobEvent(task))
}

// EventKey scopes one job's transition. The job id facet keeps a debounce
// window from coalescing two workers under one coordinator session.
func EventKey(task api.WorkerTask) events.PublishKey {
	return events.PublishKey{Project: task.ProjectID, Session: task.ParentSessionID, Facet: task.ID}
}

// JobEvent projects a job row onto its wire event.
func JobEvent(task api.WorkerTask) api.WorkerEvent {
	return api.WorkerEvent{
		Label:                task.Label,
		WorkerID:             task.ID,
		WorkerRecordID:       task.WorkerRecordID,
		WorkerName:           task.WorkerName,
		Round:                task.Round,
		Dependencies:         task.Dependencies,
		Status:               task.Status,
		AgentType:            task.AgentType,
		ChildSessionID:       task.ChildSessionID,
		ParentSessionID:      task.ParentSessionID,
		Brief:                task.Brief,
		MergeStatus:          task.MergeStatus,
		ResultHandle:         task.ResultHandle,
		ResultDisposition:    task.ResultDisposition,
		ShelveReason:         task.ShelveReason,
		ReviewOf:             task.ReviewOf,
		ParkedReason:         task.ParkedReason,
		ParkedUntilAt:        task.ParkedUntilAt,
		ToolLoopsUsed:        task.ToolLoopsUsed,
		ToolCallsUsed:        task.ToolCallsUsed,
		ContextUsage:         task.ContextUsage,
		WorkspaceKind:        task.WorkspaceKind,
		Scope:                task.Scope,
		WorkspacePreparation: task.WorkspacePreparation,
		Result:               workerresults.PublicResult(task.Result),
		Failure:              task.Failure,
		Error:                task.Error,
	}
}
