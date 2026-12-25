package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// investigationAssignments reads assignment and result identity from the
// durable worker store. Transfer runs through the live queue admission hook.
type investigationAssignments struct {
	store *SQLStore
	admit func(context.Context, api.WorkerTask, func() error) error
}

// TransferInvestigation accepts a single explicit, parent-reviewed operation.
// Empty result means provisioning a running worker. A settled result is
// required for adoption. Neither operation changes source or worker outcomes.
func (q *investigationAssignments) TransferInvestigation(ctx context.Context, task api.WorkerTask, result string, src, dst shell.Invocation, a workspace.Assignment) (out shell.Result, err error) {
	out.Status = 1
	if q == nil || q.store == nil || q.admit == nil || task.ID == "" || task.ProjectID == "" || task.ParentSessionID == "" || task.ChildSessionID == "" || task.ParentSessionID == task.ChildSessionID || task.Attempt <= 0 || dst.AdmitWrite == nil || dst.OperationID == "" {
		return out, workspace.ErrUnavailable
	}
	a.Project = task.ProjectID
	a.ID = fmt.Sprintf("%q:%d:%q", task.ID, task.Attempt, result)
	a.SourceSession, a.DestinationSession = task.ParentSessionID, task.ChildSessionID
	if result != "" {
		if task.Status != api.WorkerStatusComplete {
			return out, workspace.ErrUnavailable
		}
		a.SourceSession, a.DestinationSession = a.DestinationSession, a.SourceSession
	} else if task.Status != api.WorkerStatusRunning || task.ClaimToken == "" {
		return out, workspace.ErrUnavailable
	}
	a.Guard = func(ctx context.Context, publish func() error) error {
		return q.store.guardInvestigation(ctx, task, result, publish)
	}
	a.Admit = func(ctx context.Context, fn func() error) error { return q.admit(ctx, task, fn) }
	return workspace.Handoff(ctx, src, dst, a)
}

// Serialize assignment identity with claim turnover and cancellation. Only
// read the admission rows inside the writer transaction. The workspace owns
// its independent receipt and is the sole commit point.
func (s *SQLStore) guardInvestigation(ctx context.Context, task api.WorkerTask, result string, publish func() error) (err error) {
	ctx, cancel := context.WithTimeout(ctx, sqlQueueGetTimeout)
	defer cancel()
	// Keep assignment ownership until publish returns, even if the
	// caller disappears during the *independent* destination commit.
	// Honor cancellation throughout admission, including writer contention.
	ownership, release := context.WithCancel(context.WithoutCancel(ctx))
	defer release()
	stop := context.AfterFunc(ctx, release)
	defer stop()
	tx, err := s.db.BeginTx(ownership, nil)
	if err != nil {
		return assignmentRead(ctx, err)
	}
	defer func() { err = errors.Join(err, tx.Rollback()) }()
	look := s.queries.WithTx(tx)
	settled := ""
	if result != "" {
		settled = task.ID
	}
	row, err := s.databaseJob(ctx, look, task.ProjectID, task.ParentSessionID, task.ChildSessionID, settled)
	if err != nil {
		return err
	}
	if row.ID != task.ID || row.Attempt != int64(task.Attempt) || row.Status != string(task.Status) {
		return workspace.ErrStale
	}
	if result == "" {
		if row.Status != string(api.WorkerStatusRunning) || row.ClaimToken.String != task.ClaimToken {
			return workspace.ErrStale
		}
	} else {
		current, err := settledResultID(ctx, look, task)
		if err != nil {
			return assignmentRead(ctx, err)
		}
		if result != current || row.Status != string(api.WorkerStatusComplete) {
			return workspace.ErrStale
		}
	}
	if !stop() || ctx.Err() != nil {
		return ctx.Err()
	}
	return publish()
}

// assignmentRead tells a missing assignment row from a failure to read it. A
// canceled transaction may surface as a driver error, so the cancellation
// itself is what the caller sees.
func assignmentRead(ctx context.Context, err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return workspace.ErrStale
	}
	if canceled := ctx.Err(); err != nil && canceled != nil {
		return canceled
	}
	return workspace.Unreadable(err)
}

// settledResultID finds the result that the task's own attempt completed and
// nobody rejected. Each round keeps its own database, so a later round neither
// changes nor contains this one.
func settledResultID(ctx context.Context, queries *db.Queries, task api.WorkerTask) (string, error) {
	id, err := queries.GetWorkerAttemptResultID(ctx, db.GetWorkerAttemptResultIDParams{
		WorkerJobID: task.ID, ResultStatus: string(api.WorkerStatusComplete),
		Attempt: int64(task.Attempt), AttemptStatus: string(db.WorkerAttemptStatusSucceeded),
		RejectedState: workerrecords.ChangeRejected,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

func (q *investigationAssignments) InvestigationTasks(ctx context.Context, project, parent string) ([]api.WorkerTask, error) {
	if q == nil || q.store == nil {
		return nil, workspace.ErrUnavailable
	}
	tasks, err := q.store.ListBySession(ctx, project, parent, api.WorkerStatusRunning, api.WorkerStatusComplete)
	if err != nil {
		return nil, err
	}
	out := tasks[:0]
	for _, t := range tasks {
		if t.ID == "" || t.ProjectID != project || t.ParentSessionID != parent || t.ChildSessionID == "" || t.Attempt < 1 {
			continue
		}
		if t.Status == api.WorkerStatusComplete {
			id, err := settledResultID(ctx, q.store.queries, t)
			if err != nil {
				return nil, err
			}
			if id == "" || t.ResultHandle != "" && t.ResultHandle != id {
				continue
			}
			t.ResultHandle = id
		} else if t.Status != api.WorkerStatusRunning || t.ClaimToken == "" {
			continue
		}
		out = append(out, t)
	}
	return out, nil
}

// DatabaseAssignment projects only durable identity, without hydrating a
// task, its evidence, or any result data in the project registry guard. An
// empty settled job selects the child's current one. ErrStale means that the
// child does not hold the selected assignment.
func (r *TaskReads) DatabaseAssignment(ctx context.Context, project, parent, child, settled string) (id string, attempt int64, status api.WorkerStatus, err error) {
	if r == nil || r.store == nil {
		return "", 0, "", workspace.ErrUnavailable
	}
	row, err := r.store.databaseJob(ctx, r.store.queries, project, parent, child, settled)
	if err != nil {
		return "", 0, "", err
	}
	return row.ID, row.Attempt, api.WorkerStatus(row.Status), nil
}

// Work belongs to the child's current job. A finished round is read by its own
// job, because the worker may already be running the next one.
func (s *SQLStore) databaseJob(ctx context.Context, queries *db.Queries, project, parent, child, settled string) (db.WorkerJobs, error) {
	var row db.WorkerJobs
	var err error
	if settled == "" {
		row, err = queries.GetLatestWorkerJobByChildSession(ctx, db.NullString(child))
	} else {
		row, err = queries.GetWorkerJob(ctx, settled)
	}
	if err != nil {
		return db.WorkerJobs{}, assignmentRead(ctx, err)
	}
	valid, err := s.validDatabaseJob(row, project, parent, child)
	if err != nil {
		return db.WorkerJobs{}, workspace.Unreadable(err)
	}
	if !valid || settled != "" && row.Status != string(api.WorkerStatusComplete) {
		return db.WorkerJobs{}, workspace.ErrStale
	}
	return row, nil
}

// A parked or held job has no live writer. A settled attempt can only be
// reviewed as a source, with its result identity checked at handoff.
func (s *SQLStore) validDatabaseJob(row db.WorkerJobs, project, parent, child string) (bool, error) {
	if row.ID == "" || row.Attempt < 1 || row.CancelRequestedAt.Valid || row.ProjectID != project || row.ParentSessionID.String != parent || row.ChildSessionID.String != child || parent == child || child == "" || parent == "" || project == "" {
		return false, nil
	}
	switch api.WorkerStatus(row.Status) {
	case api.WorkerStatusComplete:
		return true, nil
	case api.WorkerStatusRunning:
		if row.ClaimToken.String == "" {
			return false, nil
		}
		until, err := db.TimePtrFromNull(row.LeaseExpiresAt)
		return err == nil && jobstate.LeaseHeld(until, s.now()), err
	case api.WorkerStatusPending, api.WorkerStatusWaiting, api.WorkerStatusFailed, api.WorkerStatusCanceled, api.WorkerStatusHeld:
		return false, nil
	default:
		return false, fmt.Errorf("worker job %s has unknown status %q", row.ID, row.Status)
	}
}
