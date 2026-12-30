package workertopology_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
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

type failingTopologyOutbox struct {
	base     jobstate.JobEventOutbox
	failNext atomic.Bool
	notifies atomic.Int32
}

func (o *failingTopologyOutbox) EnqueueTx(ctx context.Context, tx *sql.Tx, topic api.EventTopic, key events.PublishKey, data any) error {
	if o.failNext.Load() {
		return errors.New("simulated topology outbox failure")
	}
	return o.base.EnqueueTx(ctx, tx, topic, key, data)
}

func (o *failingTopologyOutbox) Notify() {
	o.notifies.Add(1)
	o.base.Notify()
}

func TestDispatchUnitStagesOutboxEventBeforeClaimAndRollsBackOnStagingFailure(t *testing.T) {
	ctx := t.Context()
	f := newCanceledRun(t, 2)
	outbox := &failingTopologyOutbox{base: eventoutbox.New(f.sqlDB, nil)}
	f.sql.SetEventOutbox(outbox)

	readWorkerEvents := func() []api.WorkerEvent {
		t.Helper()
		rows, err := f.sqlDB.QueryContext(ctx, `SELECT data_json FROM event_outbox WHERE topic = 'worker' ORDER BY id`)
		testutil.FailErr(t, "query worker outbox events", err)
		defer func() { _ = rows.Close() }()
		var evs []api.WorkerEvent
		for rows.Next() {
			var raw string
			testutil.FailErr(t, "scan data_json", rows.Scan(&raw))
			var ev api.WorkerEvent
			testutil.FailErr(t, "unmarshal worker event", json.Unmarshal([]byte(raw), &ev))
			evs = append(evs, ev)
		}
		testutil.FailErr(t, "iterate worker outbox events", rows.Err())
		return evs
	}

	// 1. DispatchUnit stages the worker event BEFORE any claim and notifies on commit.
	unit, err := f.rt.DispatchUnit(ctx, f.batch.ID, f.units[0].ID)
	testutil.FailErr(t, "dispatch unit 0", err)
	if outbox.notifies.Load() == 0 {
		t.Fatal("outbox Notify was not called after DispatchUnit commit")
	}
	evs := readWorkerEvents()
	if len(evs) != 1 {
		t.Fatalf("worker outbox events after DispatchUnit = %d, want 1", len(evs))
	}
	if evs[0].WorkerID != unit.JobID || evs[0].WorkerRecordID != f.units[0].WorkerID || evs[0].Round != 1 || evs[0].Status != api.WorkerStatusPending {
		t.Fatalf("DispatchUnit outbox event = %+v, want pending round 1 for job %s worker %s", evs[0], unit.JobID, f.units[0].WorkerID)
	}

	// 2. Replaying DispatchUnit must NOT stage an extra outbox event.
	replayed, err := f.rt.DispatchUnit(ctx, f.batch.ID, f.units[0].ID)
	testutil.FailErr(t, "replay DispatchUnit", err)
	if replayed.JobID != unit.JobID {
		t.Fatalf("replayed job = %s, want %s", replayed.JobID, unit.JobID)
	}
	if got := len(readWorkerEvents()); got != 1 {
		t.Fatalf("worker outbox events after DispatchUnit replay = %d, want 1", got)
	}

	// 3. Outbox staging failure rolls back the entire DispatchUnit transaction.
	notifiesBefore := outbox.notifies.Load()
	outbox.failNext.Store(true)
	_, err = f.rt.DispatchUnit(ctx, f.batch.ID, f.units[1].ID)
	outbox.failNext.Store(false)
	if err == nil {
		t.Fatal("DispatchUnit succeeded despite outbox staging failure")
	}
	if got := outbox.notifies.Load(); got != notifiesBefore {
		t.Fatalf("failed DispatchUnit notified outbox: notifies=%d, want %d", got, notifiesBefore)
	}
	if got := len(readWorkerEvents()); got != 1 {
		t.Fatalf("worker outbox events after failed DispatchUnit = %d, want 1", got)
	}
	var jobCount, roundCount int
	testutil.FailErr(t, "count worker jobs", f.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM worker_jobs`).Scan(&jobCount))
	testutil.FailErr(t, "count worker rounds", f.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM worker_rounds`).Scan(&roundCount))
	if jobCount != 1 || roundCount != 1 {
		t.Fatalf("after failed DispatchUnit outbox staging: jobs=%d rounds=%d, want 1 and 1", jobCount, roundCount)
	}
}
