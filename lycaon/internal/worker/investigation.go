package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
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
	err = q.admit(ctx, task, func() error {
		var e error
		out, e = workspace.Handoff(ctx, src, dst, a)
		return e
	})
	return out, err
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
	row, err := s.databaseJob(ctx, s.queries.WithTx(tx), task.ProjectID, task.ParentSessionID, task.ChildSessionID)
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
		var current string
		err := tx.QueryRowContext(ctx, investigationResult, task.ID, task.Attempt).Scan(&current)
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

// The assignment and successful attempt own settlement. Round cards are
// optional projections and may not have been created when delivery is lost.
const investigationResult = `SELECT r.id FROM worker_results r JOIN worker_attempts a
 ON a.id=r.worker_attempt_id AND a.worker_job_id=r.worker_job_id
 WHERE r.worker_job_id=? AND r.status='complete' AND a.attempt=? AND a.status='succeeded'`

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
			var id string
			err := q.store.db.QueryRowContext(ctx, investigationResult, t.ID, t.Attempt).Scan(&id)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
			if err != nil || id == "" || t.ResultHandle != "" && t.ResultHandle != id {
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
// task, its evidence, or any result data in the project registry guard.
// ErrStale means the child holds no current assignment.
func (r *TaskReads) DatabaseAssignment(ctx context.Context, project, parent, child string) (id string, attempt int64, status api.WorkerStatus, err error) {
	if r == nil || r.store == nil {
		return "", 0, "", workspace.ErrUnavailable
	}
	row, err := r.store.databaseJob(ctx, r.store.queries, project, parent, child)
	if err != nil {
		return "", 0, "", err
	}
	return row.ID, row.Attempt, api.WorkerStatus(row.Status), nil
}

func (s *SQLStore) databaseJob(ctx context.Context, queries *db.Queries, project, parent, child string) (db.WorkerJobs, error) {
	row, err := queries.GetLatestWorkerJobByChildSession(ctx, db.NullString(child))
	if err != nil {
		return db.WorkerJobs{}, assignmentRead(ctx, err)
	}
	valid, err := s.validDatabaseJob(row, project, parent, child)
	if err != nil {
		return db.WorkerJobs{}, workspace.Unreadable(err)
	}
	if !valid {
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
		if !row.LeaseExpiresAt.Valid {
			return true, nil
		}
		until, err := time.Parse(time.RFC3339Nano, row.LeaseExpiresAt.String)
		return err == nil && s.now().Before(until), err
	case api.WorkerStatusPending, api.WorkerStatusWaiting, api.WorkerStatusFailed, api.WorkerStatusCanceled, api.WorkerStatusHeld:
		return false, nil
	default:
		return false, fmt.Errorf("worker job %s has unknown status %q", row.ID, row.Status)
	}
}
