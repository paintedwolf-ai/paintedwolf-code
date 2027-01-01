package workerops_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults/owedtest"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/session/progressclosure"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// planStep opens a checklist step in the coordinator's session.
func (f *fixture) planStep(t *testing.T) {
	t.Helper()
	testdbseed.InsertWorkflowRun(t, f.db, "run-"+f.coord.SessionID, f.coord.SessionID, testdbseed.DefaultProjectID)
	progresstest.SeedRows(t, progresstest.Over(f.db, progress.NewSQLStore(f.db, sessionstore.NewSQL(f.db))), f.coord.SessionID, progresstest.Item{Label: "Review"})
}

// waiting lists the results the checklist waits for, oldest first.
func (f *fixture) waiting(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, result := range owedtest.Waiting(t, progressclosure.New(f.records), f.coord.SessionID) {
		out = append(out, result.Handle)
	}
	return out
}

// An instruction accounts for the worker's earlier result with its own commit:
// the checklist waits for it until then and not after, however often it is sent.
func TestAnInstructionEndsTheWaitWithItsCommit(t *testing.T) {
	f := newFixture(t)
	f.planStep(t)
	f.round(t, "job-1", "complete", "")
	owedtest.Owe(t, f.db, "job-1")
	in := workerops.Instruction{Worker: "surveyor", Instructions: "follow up", Observed: onRound(1)}
	accept := f.refuseReceipts(t)
	if _, err := f.instruct(t, "start", in, f.enqueue("abandoned")); err == nil || !strings.Contains(err.Error(), receiptFault) {
		t.Fatalf("rolled back instruction = %v", err)
	}
	accept()
	if got := f.waiting(t); !slices.Equal(got, []string{"result-job-1"}) {
		t.Fatalf("after the rollback the checklist waits for %v", got)
	}
	for _, send := range []func() (workerops.Receipt, error){
		func() (workerops.Receipt, error) { return f.instruct(t, "start", in, f.enqueue("job-2")) },
		func() (workerops.Receipt, error) { return f.again(t, "start", f.enqueue("job-2")) },
	} {
		_, err := send()
		testutil.FailErr(t, "instruct", err)
		if got := f.waiting(t); len(got) != 0 {
			t.Fatalf("after the commit the checklist waits for %v", got)
		}
	}
}

func TestReplayingInstructionsKeepsTheRecordedWorkerAndProfile(t *testing.T) {
	f := newFixture(t)
	addWorker(t, f, "peer", "peer-child")
	f.round(t, "job-1", "complete", "")
	in := workerops.Instruction{Worker: "surveyor", Instructions: "follow up"}
	start, err := f.instruct(t, "start", in, f.enqueue("job-2"))
	testutil.FailErr(t, "start second round", err)
	f.jobs["job-2"].Status = api.WorkerStatusRunning
	queued, err := f.instruct(t, "append", in, f.enqueue("unused"))
	testutil.FailErr(t, "append instruction", err)
	if start.ChildSessionID != "child" || start.AgentType != "repo-researcher" || queued.JobID != start.JobID {
		t.Fatalf("start=%+v queued=%+v", start, queued)
	}
	f.settle(t, "job-2", "complete", "")
	next := in
	next.AgentType = "implementer"
	changed, err := f.instruct(t, "change", next, f.enqueue("job-3"))
	testutil.FailErr(t, "change profile", err)
	if changed.AgentType != next.AgentType {
		t.Fatalf("new profile = %+v", changed)
	}
	for id, want := range map[string]workerops.Receipt{"start": start, "append": queued} {
		got, err := f.again(t, id, f.enqueue("unexpected"))
		testutil.FailErr(t, "replay after profile change", err)
		if got != want {
			t.Fatalf("%s replay=%+v, original=%+v", id, got, want)
		}
		wakes := f.passes
		other := in
		other.Worker = "peer"
		_, err = f.instruct(t, id, other, f.enqueue("wrong-worker"))
		if !errors.Is(err, workerrecords.ErrOperationConflict) || f.passes != wakes || len(f.enqueued) != 2 {
			t.Fatalf("%s for peer: %v woken=%v queued=%d", id, err, f.passes, len(f.enqueued))
		}
	}
}

func TestShelveAccountsAtomicallyAcrossInterruptions(t *testing.T) {
	for _, repeat := range []bool{false, true} {
		name := "broken_before_commit_not_repeated"
		if repeat {
			name = "broken_before_commit_then_repeated"
		}
		t.Run(name, func(t *testing.T) {
			f := newShelveFixture(t)
			accept := f.refuseReceipts(t)
			_, err := f.svc.Shelve(t.Context(), f.coord, op("shelve-before"), "result-job-1", "hold for later")
			if err == nil || !strings.Contains(err.Error(), receiptFault) {
				t.Fatalf("Shelve with a refused receipt = %v", err)
			}
			accept()
			disps, err := f.records.Dispositions(t.Context(), f.coord, f.workerID)
			testutil.FailErr(t, "dispositions", err)
			if len(disps) != 0 {
				t.Fatalf("dispositions after rollback = %+v, want empty", disps)
			}
			if got := f.unaccounted(t); !slices.Equal(got, []string{"job-1"}) {
				t.Fatalf("unaccounted after rollback = %v, want [job-1]", got)
			}

			if !repeat {
				return
			}
			d, err := f.svc.Shelve(t.Context(), f.coord, workerrecords.Op{ID: "shelve-before"}, "result-job-1", "hold for later")
			testutil.FailErr(t, "repeated Shelve", err)
			if d.ChangeState != workerrecords.ChangeShelved || d.AccountedAt == "" {
				t.Fatalf("repeated shelve disposition = %+v, want shelved and accounted", d)
			}
			if got := f.unaccounted(t); len(got) != 0 {
				t.Fatalf("unaccounted after repeated Shelve = %v, want empty", got)
			}
		})
	}

	for _, repeat := range []bool{false, true} {
		name := "committed_not_repeated"
		if repeat {
			name = "committed_then_repeated"
		}
		t.Run(name, func(t *testing.T) {
			f := newShelveFixture(t)
			d, err := f.svc.Shelve(t.Context(), f.coord, workerrecords.Op{ID: "shelve-after"}, "result-job-1", "hold for later")
			testutil.FailErr(t, "Shelve", err)
			if d.ChangeState != workerrecords.ChangeShelved || d.AccountedAt == "" {
				t.Fatalf("shelve disposition = %+v, want shelved and accounted", d)
			}
			if got := f.unaccounted(t); len(got) != 0 {
				t.Fatalf("unaccounted after Shelve = %v, want empty", got)
			}

			if !repeat {
				return
			}
			replayed, err := f.svc.Shelve(t.Context(), f.coord, workerrecords.Op{ID: "shelve-after"}, "result-job-1", "hold for later")
			testutil.FailErr(t, "replayed Shelve", err)
			if replayed.ChangeState != workerrecords.ChangeShelved || replayed.AccountedAt == "" {
				t.Fatalf("replayed shelve disposition = %+v, want shelved and accounted", replayed)
			}
			if got := f.unaccounted(t); len(got) != 0 {
				t.Fatalf("unaccounted after replay = %v, want empty", got)
			}
		})
	}

	t.Run("carried_changes_roll_back_together", func(t *testing.T) {
		f := newShelveFixture(t)
		f.job(t, "job-2", api.WorkerStatusRunning, "")
		_, err := f.records.AdmitRound(t.Context(), f.coord, op("admit-2"), f.workerID, workerrecords.RoundSpec{
			JobID: "job-2", ExecutionTarget: "local",
		})
		testutil.FailErr(t, "admit round 2", err)
		f.settle(t, "job-2", string(api.CompletionLegStatusComplete), "cp-2")

		f.refuseReceipts(t)
		_, err = f.svc.Shelve(t.Context(), f.coord, op("shelve-carried"), "result-job-2", "hold both for later")
		if err == nil || !strings.Contains(err.Error(), receiptFault) {
			t.Fatalf("Shelve with a refused receipt = %v", err)
		}
		disps, err := f.records.Dispositions(t.Context(), f.coord, f.workerID)
		testutil.FailErr(t, "dispositions after carried rollback", err)
		if len(disps) != 0 {
			t.Fatalf("dispositions after carried rollback = %+v, want empty (carried round must roll back with target)", disps)
		}
		if got := f.unaccounted(t); !slices.Equal(got, []string{"job-2", "job-1"}) {
			t.Fatalf("unaccounted after carried rollback = %v, want [job-2 job-1]", got)
		}
	})
}

// newShelveFixture holds one settled round with changes.
func newShelveFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	f.job(t, "job-1", api.WorkerStatusRunning, "")
	_, err := f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-1"}, f.workerID, workerrecords.RoundSpec{
		JobID: "job-1", ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round 1", err)
	f.settle(t, "job-1", string(api.CompletionLegStatusComplete), "cp-1")
	return f
}

const receiptFault = "injected receipt fault"

// refuseReceipts fails every operation at its last write until the returned
// function is called.
func (f *fixture) refuseReceipts(t *testing.T) func() {
	t.Helper()
	_, err := f.db.ExecContext(t.Context(), `CREATE TRIGGER refuse_receipts AFTER INSERT ON worker_operations
		BEGIN SELECT RAISE(ABORT, '`+receiptFault+`'); END`)
	testutil.FailErr(t, "refuse receipts", err)
	return func() {
		_, err := f.db.ExecContext(t.Context(), `DROP TRIGGER refuse_receipts`)
		testutil.FailErr(t, "accept receipts", err)
	}
}

func (f *fixture) unaccounted(t *testing.T) []string {
	t.Helper()
	jobs, err := db.New(f.db).ListUnaccountedWorkerResultJobs(t.Context(), db.ListUnaccountedWorkerResultJobsParams{
		WorkerID: f.workerID, PageLimit: 10,
	})
	testutil.FailErr(t, "list unaccounted", err)
	return jobs
}
