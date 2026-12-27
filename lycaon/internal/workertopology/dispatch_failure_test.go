package workertopology_test

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// interceptQueue wraps a WorkerQueue for topology failure fixtures.
type interceptQueue struct {
	worker.WorkerQueue
}

// recordsHandle calls onBegin once, before the next transaction of the records.
type recordsHandle struct {
	db.Handle
	mu      sync.Mutex
	onBegin func()
}

func (h *recordsHandle) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	h.mu.Lock()
	onBegin := h.onBegin
	h.onBegin = nil
	h.mu.Unlock()
	if onBegin != nil {
		onBegin()
	}
	return h.Handle.BeginTx(ctx, opts)
}

func (h *recordsHandle) beforeNextTx(fn func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.onBegin = fn
}

// A dispatch that fails rolls back its transaction and leaves no job behind.
func TestFailedDispatchLeavesNoJob(t *testing.T) {
	f := newCanceledRun(t, 1)
	actor := workerrecords.Actor{SessionID: f.run.SessionID, Role: workerrecords.RoleCoordinator, PrincipalID: f.run.SessionID}
	_, err := f.records.Close(f.t.Context(), actor, workerrecords.Op{ID: "elsewhere"}, f.units[0].WorkerID, "closed elsewhere")
	testutil.FailErr(f.t, "close worker", err)
	if _, err := f.rt.DispatchUnit(t.Context(), f.batch.ID, f.units[0].ID); !errors.Is(err, workerrecords.ErrWorkerClosed) {
		t.Fatalf("dispatch = %v, want %v", err, workerrecords.ErrWorkerClosed)
	}
	var count int
	testutil.FailErr(t, "count worker jobs", f.sqlDB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM worker_jobs`).Scan(&count))
	if count != 0 {
		t.Fatalf("worker_jobs = %d, want 0 after failed atomic dispatch", count)
	}
}

func TestDispatchUnitSameCallRetryAfterWriteFailureLeavesOneClaimableRound(t *testing.T) {
	cases := []struct {
		name    string
		trigger string
	}{
		{
			name:    "fail_before_job_insert",
			trigger: `CREATE TEMP TRIGGER fail_dispatch_write BEFORE INSERT ON worker_jobs BEGIN SELECT RAISE(ABORT, 'fail job insert'); END;`,
		},
		{
			name:    "fail_before_round_insert",
			trigger: `CREATE TEMP TRIGGER fail_dispatch_write BEFORE INSERT ON worker_rounds BEGIN SELECT RAISE(ABORT, 'fail round insert'); END;`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newCanceledRun(t, 1)

			_, err := f.sqlDB.ExecContext(ctx, tc.trigger)
			testutil.FailErr(t, "install trigger", err)

			if _, err := f.rt.DispatchUnit(ctx, f.batch.ID, f.units[0].ID); err == nil {
				t.Fatalf("%s: first DispatchUnit succeeded despite injected write failure", tc.name)
			}
			_, err = f.sqlDB.ExecContext(ctx, `DROP TRIGGER fail_dispatch_write;`)
			testutil.FailErr(t, "drop trigger", err)

			// Retry with the exact same batch and unit IDs (same round op ID).
			unit, err := f.rt.DispatchUnit(ctx, f.batch.ID, f.units[0].ID)
			testutil.FailErr(t, "same-call DispatchUnit retry", err)

			// Replaying after commit returns the same job without inserting another.
			replayed, err := f.rt.DispatchUnit(ctx, f.batch.ID, f.units[0].ID)
			testutil.FailErr(t, "post-commit DispatchUnit replay", err)
			if replayed.JobID != unit.JobID {
				t.Fatalf("%s: replayed job = %s, want %s", tc.name, replayed.JobID, unit.JobID)
			}

			actor := workerrecords.Actor{SessionID: f.run.SessionID, Role: workerrecords.RoleCoordinator, PrincipalID: f.run.SessionID}
			rounds, err := f.records.Rounds(ctx, actor, f.units[0].WorkerID)
			testutil.FailErr(t, "list rounds", err)
			if len(rounds) != 1 {
				t.Fatalf("%s: rounds = %d, want 1", tc.name, len(rounds))
			}

			var totalJobs int
			testutil.FailErr(t, "count worker jobs", f.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM worker_jobs`).Scan(&totalJobs))
			if totalJobs != 1 {
				t.Fatalf("%s: total jobs = %d, want 1", tc.name, totalJobs)
			}

			task, ok, err := f.tasks.ReadTask(ctx, rounds[0].JobID)
			testutil.FailErr(t, "read dispatched job", err)
			if !ok || task.Status != api.WorkerStatusPending {
				t.Fatalf("%s: dispatched job = %+v (ok=%v), want pending", tc.name, task, ok)
			}
			claimed, err := f.sql.ClaimNext(ctx, worker.ClaimRequest{
				ProjectID:       f.run.ProjectID,
				ClaimedBy:       "test-runner",
				ExecutionTarget: api.ExecutionTargetLocal,
			})
			testutil.FailErr(t, "claim dispatched job", err)
			if claimed.ID != task.ID {
				t.Fatalf("%s: claimed job = %s, want %s", tc.name, claimed.ID, task.ID)
			}
		})
	}
}
