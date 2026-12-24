package workertopology_test

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

// settleNeedsDecision ends a unit's job with a question to the coordinator.
func (f *topoFixture) settleNeedsDecision(unit int) {
	f.t.Helper()
	ctx := f.t.Context()
	dispatched, err := f.rt.DispatchUnit(ctx, f.batch.ID, f.units[unit].ID)
	testutil.FailErr(f.t, "DispatchUnit", err)
	claimed, err := f.sql.ClaimNext(ctx, worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID})
	testutil.FailErr(f.t, "ClaimNext", err)
	if claimed.ID != dispatched.JobID {
		f.t.Fatalf("claimed job %s, want %s", claimed.ID, dispatched.JobID)
	}
	won, err := f.sql.Complete(ctx, claimed, api.WorkerResult{Status: "complete", Summary: "placeholder"})
	testutil.FailErr(f.t, "Complete", err)
	if !won {
		f.t.Fatal("lost the claim")
	}
	_, err = f.sqlDB.ExecContext(ctx, `UPDATE worker_jobs SET result_json = ? WHERE id = ?`,
		`{"status":"needs_decision","summary":"which one?"}`, claimed.ID)
	testutil.FailErr(f.t, "store the question", err)
}

// A unit that waits for a decision has no job to cancel. The abort closes its
// worker, keeps what other units completed, and a failed attempt is retried.
func TestAbortClosesWorkersThatWaitForADecision(t *testing.T) {
	for _, completed := range []int{0, 1} {
		name := "every unit waits"
		if completed > 0 {
			name = "one unit is complete"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			f := newTopoFixture(t, 2)
			for unit := range f.units {
				if unit < completed {
					f.settle(unit, "complete")
				} else {
					f.settleNeedsDecision(unit)
				}
			}
			unavailable := errors.New("cancel unavailable")
			f.queue.set(func(q *interceptQueue) { q.onBeforeCancel = func(string) error { return unavailable } })
			if err := f.rt.AbortBatch(ctx, f.batch.ID, abortReason); !errors.Is(err, unavailable) {
				t.Fatalf("abort = %v, want %v", err, unavailable)
			}
			if _, err := f.rt.DispatchUnit(ctx, f.batch.ID, f.units[1].ID); err == nil || errors.Is(err, orchestration.ErrTopologyBatchAborted) {
				t.Fatalf("dispatch beside an unfinished abort = %v, want an unconfirmed abort", err)
			}
			f.queue.set(func(q *interceptQueue) { q.onBeforeCancel = nil })
			for range 2 {
				testutil.FailErr(t, "abort", f.rt.AbortBatch(ctx, f.batch.ID, abortReason))
			}
			f.requireEnded()
			f.requireOutcome(orchestration.TopologyBatchAborted)

			units, err := f.rt.ListUnits(ctx, f.batch.ID)
			testutil.FailErr(t, "ListUnits", err)
			for i, u := range units {
				w, err := f.records.Worker(ctx, f.actor, u.WorkerID)
				testutil.FailErr(t, "Worker", err)
				if i < completed {
					if u.Status != api.LegStatusComplete || u.Summary == "" || w.ClosedAt != "" {
						t.Errorf("completed unit = %+v, worker closed %q, want it kept", u, w.ClosedAt)
					}
				} else if u.Status != api.LegStatusCanceled || w.ClosedAt == "" || w.ClosedReason != abortReason {
					t.Errorf("unit = %+v, worker closed (%q, %q), want canceled and closed by the abort", u, w.ClosedAt, w.ClosedReason)
				}
			}
		})
	}
}

// A job that cannot be read is not a missing job: whichever read of an abort
// fails, nothing lasting is recorded from it and the retried abort is complete.
func TestAbortIsNotDecidedFromAFailedRead(t *testing.T) {
	unreadable := errors.New("job unreadable")
	for failing, reached := 1, true; reached; failing++ {
		ctx := t.Context()
		f := newTopoFixture(t, 2)
		f.settle(0, "complete")
		f.settleNeedsDecision(1)
		reads := 0
		f.queue.set(func(q *interceptQueue) {
			q.onRead = func() error {
				if reads++; reads == failing {
					return unreadable
				}
				return nil
			}
		})
		err := f.rt.AbortBatch(ctx, f.batch.ID, abortReason)
		f.queue.set(func(q *interceptQueue) { q.onRead = nil })
		if reached = reads >= failing; !reached && failing == 1 {
			t.Fatal("the abort read no job")
		}
		if reached != errors.Is(err, unreadable) || (err != nil && !reached) {
			t.Fatalf("read %d of %d fails: abort = %v", failing, reads, err)
		}
		if _, recorded, err := f.records.BatchAbortOutcome(ctx, f.actor, f.batch.ID); err != nil || recorded == reached {
			t.Fatalf("read %d fails: outcome recorded = %t (%v), want %t", failing, recorded, err, !reached)
		}
		testutil.FailErr(t, "retried abort", f.rt.AbortBatch(ctx, f.batch.ID, abortReason))
		f.requireEnded()
		f.requireOutcome(orchestration.TopologyBatchAborted)
	}
}

// One unit canceled by an abort is enough: a unit that completes before the
// retry does not make the batch read as failed.
func TestAbortThatEndedOneUnitStaysAnAbort(t *testing.T) {
	ctx := t.Context()
	f := newTopoFixture(t, 2)
	for unit := range f.units {
		testutil.FailErr(t, "dispatch", <-f.dispatch(unit))
	}
	last := f.queue.jobs()[1]
	unavailable := errors.New("cancel unavailable")
	f.queue.set(func(q *interceptQueue) {
		q.onBeforeCancel = func(jobID string) error {
			if jobID == last {
				return unavailable
			}
			return nil
		}
	})
	if err := f.rt.AbortBatch(ctx, f.batch.ID, abortReason); !errors.Is(err, unavailable) {
		t.Fatalf("abort = %v, want %v", err, unavailable)
	}
	claimed, err := f.sql.ClaimNext(ctx, worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID})
	testutil.FailErr(t, "ClaimNext", err)
	if claimed.ID != last {
		t.Fatalf("claimed %s, want the unit the abort did not reach", claimed.ID)
	}
	_, err = f.sql.Complete(ctx, claimed, api.WorkerResult{Status: "complete", Summary: "late"})
	testutil.FailErr(t, "Complete", err)
	f.requireOutcome(orchestration.TopologyBatchAborted)
	testutil.FailErr(t, "retried abort", f.rt.AbortBatch(ctx, f.batch.ID, abortReason))
	f.requireOutcome(orchestration.TopologyBatchAborted)
}
