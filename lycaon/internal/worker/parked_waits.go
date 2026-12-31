package worker

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
)

// WaitLoop is what holds the endings of waits and the commands parked on them.
type WaitLoop interface {
	// AskAgain asks the store for all it could not take or answer: the endings
	// of waits, and the wakes whose state could not be read.
	AskAgain(ctx context.Context)
	// StopCommands begins to stop the commands these sessions wait for. How
	// each one ended is recorded once it has stopped.
	StopCommands(ctx context.Context, sessionIDs []string)
	// Resumed hears of sessions whose waits are over and whose jobs can run.
	Resumed(ctx context.Context, sessionIDs []string)
}

// SetWaitLoop installs what holds the endings of the waits this queue parks on.
func (q *SQLQueue) SetWaitLoop(loop WaitLoop) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.waitLoop = loop
}

// ResumeReadyWaits asks which waits are over and makes their workers runnable.
// Each worker settles in a transaction of its own: wait, transition, and event
// together. A job that cannot be read is left out until repaired; a database
// error ends the pass. Commands are stopped and workers told only for what was
// committed.
func (q *SQLQueue) ResumeReadyWaits(ctx context.Context) (int, error) {
	q.mu.Lock()
	loop := q.waitLoop
	q.mu.Unlock()
	if loop != nil {
		loop.AskAgain(ctx)
	}
	now := timelayout.Format(time.Now().UTC())
	var (
		resumed     []string
		stop        []string
		resumedJobs []string
	)
	notify := func() {
		if len(resumed) > 0 {
			if q.store.outbox != nil {
				q.store.outbox.Notify()
			}
			q.NotifyRunnable()
		}
		if loop != nil {
			if len(stop) > 0 {
				loop.StopCommands(ctx, stop)
			}
			if len(resumed) > 0 {
				loop.Resumed(ctx, resumed)
			}
		}
		// A paused run holds a job the moment it is runnable again.
		for _, jobID := range resumedJobs {
			q.notifyHeldByPause(ctx, jobID)
		}
	}

	parked, err := q.store.queries.ListParkedWorkerWaits(ctx)
	if err != nil {
		return 0, err
	}
	for _, wait := range parked {
		if wait.DeadlineAt.Valid && wait.DeadlineAt.String != "" && wait.DeadlineAt.String <= now {
			won, err := q.settleAndResumeWait(ctx, wait.WorkerJobID, wait.ID, "timed_out", awaitstore.Condition{Kind: "timer"})
			if err != nil {
				if db.IsDamaged(err) {
					q.damaged.LeaveOut(ctx, wait.WorkerJobID, "a waiting worker job cannot be read and is left out until it is repaired",
						"job_id", wait.WorkerJobID, "error", err)
					continue
				}
				notify()
				return len(resumed), err
			}
			if won {
				q.damaged.Read(wait.WorkerJobID)
				resumed = append(resumed, wait.SessionID)
				resumedJobs = append(resumedJobs, wait.WorkerJobID)
			}
			continue
		}
		unread, err := q.store.queries.HasUnreadRoundInstruction(ctx, wait.WorkerJobID)
		if err != nil {
			notify()
			return len(resumed), err
		}
		if unread == 0 {
			continue
		}
		lease := awaitstore.Lease{ID: wait.ID}
		if err := json.Unmarshal([]byte(wait.ConditionsJson), &lease.Conditions); err != nil {
			q.damaged.LeaveOut(ctx, wait.ID, "a parked wait's conditions cannot be read and is left out until it is repaired",
				"lease_id", wait.ID, "job_id", wait.WorkerJobID, "error", err)
			continue
		}
		q.damaged.Read(wait.ID)
		if _, command := lease.Program(); command {
			stop = append(stop, wait.SessionID)
			continue
		}
		won, err := q.settleAndResumeWait(ctx, wait.WorkerJobID, wait.ID, "resolved", awaitstore.Condition{Kind: "instruction", Outcome: "received"})
		if err != nil {
			if db.IsDamaged(err) {
				q.damaged.LeaveOut(ctx, wait.WorkerJobID, "a waiting worker job cannot be read and is left out until it is repaired",
					"job_id", wait.WorkerJobID, "error", err)
				continue
			}
			notify()
			return len(resumed), err
		}
		if won {
			q.damaged.Read(wait.WorkerJobID)
			resumed = append(resumed, wait.SessionID)
			resumedJobs = append(resumedJobs, wait.WorkerJobID)
		}
	}

	ready, err := q.store.queries.ListReadyWaitingWorkerJobs(ctx)
	if err != nil {
		notify()
		return len(resumed), err
	}
	for _, job := range ready {
		if slices.Contains(resumedJobs, job.WorkerJobID) {
			continue
		}
		won, err := q.settleAndResumeWait(ctx, job.WorkerJobID, "", "", awaitstore.Condition{})
		if err != nil {
			if db.IsDamaged(err) {
				q.damaged.LeaveOut(ctx, job.WorkerJobID, "a waiting worker job cannot be read and is left out until it is repaired",
					"job_id", job.WorkerJobID, "error", err)
				continue
			}
			notify()
			return len(resumed), err
		}
		if won {
			q.damaged.Read(job.WorkerJobID)
			resumed = append(resumed, job.SessionID)
			resumedJobs = append(resumedJobs, job.WorkerJobID)
		}
	}
	notify()
	return len(resumed), nil
}

// settleAndResumeWait settles one worker's wait (when leaseID is non-empty),
// moves the job back to pending, and stages its job event in one transaction.
func (q *SQLQueue) settleAndResumeWait(ctx context.Context, jobID, leaseID, leaseStatus string, winner awaitstore.Condition) (bool, error) {
	tx, err := q.store.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if leaseID != "" {
		won, err := awaitstore.SettleLeaseIn(ctx, tx, leaseID, leaseStatus, winner)
		if err != nil {
			return false, err
		}
		if !won {
			return false, nil
		}
	}
	changed, err := q.store.queries.WithTx(tx).ResumeWaitingWorkerJob(ctx, jobID)
	if err != nil {
		return false, err
	}
	if changed == 1 {
		if err := q.store.jobs.EnqueueJobEventTx(ctx, tx, q.store.outbox, jobID); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return changed == 1, nil
}
