package worker

import (
	"context"
	"database/sql"
	"encoding/json"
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
// Everything that ends a wait is a state it can read: an ending the wait loop
// holds, a deadline that has passed, an instruction the worker has not been
// shown. A caller that knows of such an event only asks sooner.
func (q *SQLQueue) ResumeReadyWaits(ctx context.Context) (int, error) {
	q.mu.Lock()
	loop := q.waitLoop
	q.mu.Unlock()
	if loop != nil {
		loop.AskAgain(ctx)
	}
	now := timelayout.Format(time.Now().UTC())
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	queries := q.store.queries.WithTx(tx)
	if _, err := queries.ExpireWorkerWaitLeases(ctx, db.ExpireWorkerWaitLeasesParams{
		UpdatedAt: now, ResolvedAt: sql.NullString{String: now, Valid: true}, ExpiredBefore: sql.NullString{String: now, Valid: true},
	}); err != nil {
		return 0, err
	}
	stop, err := endInstructedWaits(ctx, tx, queries)
	if err != nil {
		return 0, err
	}
	ready, err := queries.ListReadyWaitingWorkerJobs(ctx)
	if err != nil {
		return 0, err
	}
	resumed := make([]string, 0, len(ready))
	for _, job := range ready {
		changed, err := queries.ResumeWaitingWorkerJob(ctx, job.WorkerJobID)
		if err != nil {
			return 0, err
		}
		if changed == 1 {
			resumed = append(resumed, job.SessionID)
			if err := q.store.jobs.EnqueueJobEventTx(ctx, tx, q.store.outbox, job.WorkerJobID); err != nil {
				return 0, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if loop != nil {
		loop.StopCommands(ctx, stop)
		loop.Resumed(ctx, resumed)
	}
	if len(ready) > 0 {
		q.NotifyRunnable()
	}
	return len(ready), nil
}

// endInstructedWaits ends the wait of each parked worker whose round holds an
// instruction it has not been shown. A command has to stop before its wait can
// end, so the sessions parked on one are returned.
func endInstructedWaits(ctx context.Context, tx *sql.Tx, queries *db.Queries) ([]string, error) {
	parked, err := queries.ListParkedWorkerWaits(ctx)
	if err != nil {
		return nil, err
	}
	var stop []string
	for _, wait := range parked {
		unread, err := queries.ListUnreadRoundInstructions(ctx, wait.WorkerJobID)
		if err != nil {
			return nil, err
		}
		if len(unread) == 0 {
			continue
		}
		lease := awaitstore.Lease{ID: wait.ID}
		if err := json.Unmarshal([]byte(wait.ConditionsJson), &lease.Conditions); err != nil {
			// The other waits are still asked; this one stays as it is.
			workerPollerLog.Error("a parked wait's conditions cannot be read", "lease_id", wait.ID, "job_id", wait.WorkerJobID, "error", err)
			continue
		}
		if _, command := lease.Program(); command {
			stop = append(stop, wait.SessionID)
			continue
		}
		if _, err := awaitstore.SettleLeaseIn(ctx, tx, wait.ID, "resolved", awaitstore.Condition{Kind: "instruction", Outcome: "received"}); err != nil {
			return nil, err
		}
	}
	return stop, nil
}
