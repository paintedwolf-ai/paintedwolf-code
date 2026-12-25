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

// interceptQueue lets a test act around the queue calls of a dispatch.
type interceptQueue struct {
	worker.WorkerQueue

	mu             sync.Mutex
	onAfterEnqueue func(task api.WorkerTask)
	onBeforeRel    func() error
	enqueued       []string
}

func (q *interceptQueue) set(change func(q *interceptQueue)) {
	q.mu.Lock()
	defer q.mu.Unlock()
	change(q)
}

func (q *interceptQueue) jobs() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]string(nil), q.enqueued...)
}

func (q *interceptQueue) Enqueue(ctx context.Context, task api.WorkerTask) (string, error) {
	jobID, err := q.WorkerQueue.Enqueue(ctx, task)
	if err != nil {
		return "", err
	}
	q.mu.Lock()
	q.enqueued = append(q.enqueued, jobID)
	after := q.onAfterEnqueue
	q.mu.Unlock()
	if after != nil {
		after(task)
	}
	return jobID, nil
}

func (q *interceptQueue) ReleaseAdmitted(ctx context.Context, jobID string) error {
	q.mu.Lock()
	before := q.onBeforeRel
	q.mu.Unlock()
	if before != nil {
		if err := before(); err != nil {
			return err
		}
	}
	return q.WorkerQueue.ReleaseAdmitted(ctx, jobID)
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

// A dispatch that fails for its own reason leaves no job behind, and a unit
// that never began has nothing to report to its coordinator.
func TestFailedDispatchCancelsItsJob(t *testing.T) {
	refused := errors.New("release refused")
	for _, tc := range []struct {
		name    string
		arrange func(f *canceledRun)
		want    error
	}{
		{"the worker takes no round", func(f *canceledRun) {
			actor := workerrecords.Actor{SessionID: f.run.SessionID, Role: workerrecords.RoleCoordinator, PrincipalID: f.run.SessionID}
			_, err := f.records.Close(f.t.Context(), actor, workerrecords.Op{ID: "elsewhere"}, f.units[0].WorkerID, "closed elsewhere")
			testutil.FailErr(f.t, "close worker", err)
		}, workerrecords.ErrWorkerClosed},
		{"the job is not released", func(f *canceledRun) {
			f.queue.set(func(q *interceptQueue) { q.onBeforeRel = func() error { return refused } })
		}, refused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCanceledRun(t, 1)
			tc.arrange(f)
			if _, err := f.rt.DispatchUnit(t.Context(), f.batch.ID, f.units[0].ID); !errors.Is(err, tc.want) {
				t.Fatalf("dispatch = %v, want %v", err, tc.want)
			}
			jobs := f.queue.jobs()
			if len(jobs) != 1 {
				t.Fatalf("jobs = %v, want one", jobs)
			}
			if task, ok := f.tasks.Get(jobs[0]); !ok || task.Status != api.WorkerStatusCanceled {
				t.Errorf("job = %+v, want canceled", task)
			}
			actor := workerrecords.Actor{SessionID: f.run.SessionID, Role: workerrecords.RoleCoordinator, PrincipalID: f.run.SessionID}
			rounds, err := f.records.Rounds(t.Context(), actor, f.units[0].WorkerID)
			testutil.FailErr(t, "read the rounds", err)
			pending, err := f.tasks.ListPendingOutcomes(t.Context())
			testutil.FailErr(t, "read the pending outcomes", err)
			if len(pending) != len(rounds) {
				t.Errorf("pending outcomes = %+v, want one for each of %d rounds", pending, len(rounds))
			}
		})
	}
}
