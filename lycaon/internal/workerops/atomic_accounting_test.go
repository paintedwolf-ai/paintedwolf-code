package workerops_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/session/progressclosure"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type pendingChecklist struct{}

func (pendingChecklist) Snapshot(context.Context, string) (progress.Snapshot, error) {
	return progress.Snapshot{Rows: []progress.Row{{State: progress.ProgressStatePending}}}, nil
}

func TestInstructChecklistFollowsCommitAndNotRollback(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	f.job(t, "job-1", api.WorkerStatusRunning, "")
	_, err := f.records.AdmitRound(ctx, f.coord, op("admit"), f.workerID, workerrecords.RoundSpec{
		JobID: "job-1", ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round", err)
	f.settle(t, "job-1", string(api.CompletionLegStatusComplete), "")
	checklist := progressclosure.New(f.records)
	checklist.SetNames(f.records)
	checklist.SetProgress(pendingChecklist{})
	checklist.Arm(ctx, f.coord.SessionID, "job-1")
	f.svc.Accounted = checklist.Release
	in := workerops.Instruction{
		Worker: "surveyor", Instructions: "follow up", RoundCheck: workerops.RoundCheckExact, ExpectedRound: 1,
	}
	start := func(operation workerrecords.Op, jobID string) error {
		_, err := f.svc.Instruct(ctx, f.coord, operation, in, f.enqueue(jobID))
		return err
	}
	accept := f.refuseReceipts(t)
	if err := start(op("rollback"), "abandoned"); err == nil || !strings.Contains(err.Error(), receiptFault) {
		t.Fatalf("rolled back instruction = %v", err)
	}
	accept()
	if _, armed := checklist.Baseline(f.coord.SessionID); !armed {
		t.Fatal("rollback released the checklist")
	}
	// Simulate a commit whose post-commit checklist notification was interrupted.
	f.svc.Accounted = nil
	testutil.FailErr(t, "first commit", start(op("commit"), "job-2"))
	if _, armed := checklist.Baseline(f.coord.SessionID); !armed {
		t.Fatal("commit without notification released the checklist")
	}
	// Replaying the committed operation finishes the checklist release.
	f.svc.Accounted = checklist.Release
	testutil.FailErr(t, "replay commit", start(op("commit"), "job-2"))
	if _, armed := checklist.Baseline(f.coord.SessionID); armed {
		t.Error("replayed committed instruction left the prior result outstanding")
	}
}

func TestInstructReplaySignalsAccountedProgress(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prior   string
		claimed string
	}{
		{"interrupted after commit", "", "result-job-1"},
		{"another operation accounted first", "earlier", ""},
		{"accounting receipt already exists", "start:account", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			ctx := t.Context()
			f.job(t, "job-1", api.WorkerStatusRunning, "")
			_, err := f.records.AdmitRound(ctx, f.coord, op("admit-1"), f.workerID, workerrecords.RoundSpec{
				JobID: "job-1", ExecutionTarget: "local",
			})
			testutil.FailErr(t, "admit round 1", err)
			f.settle(t, "job-1", string(api.CompletionLegStatusComplete), "")
			checklist := progressclosure.New(f.records)
			checklist.SetNames(f.records)
			checklist.SetProgress(pendingChecklist{})
			checklist.Arm(ctx, f.coord.SessionID, "job-1")

			in := workerops.Instruction{
				Worker: "surveyor", Instructions: "follow up", RoundCheck: workerops.RoundCheckExact, ExpectedRound: 1,
			}
			enqueue := func(ctx context.Context, job workerops.RoundJob, write func(ctx context.Context, jobID, executionTarget string, hooks workerops.JobTxHooks) error) (api.WorkerTask, error) {
				if tc.prior != "" {
					_, err := f.records.AccountResult(ctx, f.coord, op(tc.prior), "result-job-1")
					testutil.FailErr(t, "account between read and start", err)
				}
				return f.enqueue("job-2")(ctx, job, write)
			}
			// Leave the checklist untouched until the committed instruction is replayed.
			first, err := f.svc.Instruct(ctx, f.coord, op("start"), in, enqueue)
			testutil.FailErr(t, "start next round", err)
			if first.Accounted != tc.claimed {
				t.Fatalf("first receipt = %+v, want accounted %q", first, tc.claimed)
			}
			if baseline, armed := checklist.Baseline(f.coord.SessionID); !armed || !slices.Equal(baseline.JobIDs, []string{"job-1"}) {
				t.Fatalf("before replay: %+v armed=%t", baseline, armed)
			}
			var signaled []string
			f.svc.Accounted = func(session string, jobIDs []string) {
				signaled = append(signaled, jobIDs...)
				checklist.Release(session, jobIDs)
			}
			for attempt := range 2 {
				replayed, err := f.svc.Instruct(ctx, f.coord, op("start"), in, enqueue)
				testutil.FailErr(t, "replay instruction", err)
				_, armed := checklist.Baseline(f.coord.SessionID)
				if replayed != first || armed != (tc.claimed == "") {
					t.Fatalf("replay %d: %+v, first %+v, armed=%t", attempt, replayed, first, armed)
				}
			}
			var want []string
			if tc.claimed != "" {
				want = []string{"job-1", "job-1"}
			}
			if !slices.Equal(signaled, want) {
				t.Fatalf("signaled %v, want %v", signaled, want)
			}
		})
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
		got, err := f.instruct(t, id, in, f.enqueue("unexpected"))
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
			f, signaled := newShelveFixture(t)
			accept := f.refuseReceipts(t)
			_, err := f.svc.Shelve(t.Context(), f.coord, op("shelve-before"), "result-job-1", "hold for later")
			if err == nil || !strings.Contains(err.Error(), receiptFault) {
				t.Fatalf("Shelve with a refused receipt = %v", err)
			}
			accept()
			if len(*signaled) != 0 {
				t.Fatalf("signaled before commit = %v, want empty", *signaled)
			}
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
			if !slices.Equal(*signaled, []string{"job-1"}) {
				t.Fatalf("signaled = %v, want [job-1]", *signaled)
			}
		})
	}

	for _, repeat := range []bool{false, true} {
		name := "committed_not_repeated"
		if repeat {
			name = "committed_then_repeated"
		}
		t.Run(name, func(t *testing.T) {
			f, signaled := newShelveFixture(t)
			d, err := f.svc.Shelve(t.Context(), f.coord, workerrecords.Op{ID: "shelve-after"}, "result-job-1", "hold for later")
			testutil.FailErr(t, "Shelve", err)
			if d.ChangeState != workerrecords.ChangeShelved || d.AccountedAt == "" {
				t.Fatalf("shelve disposition = %+v, want shelved and accounted", d)
			}
			if got := f.unaccounted(t); len(got) != 0 {
				t.Fatalf("unaccounted after Shelve = %v, want empty", got)
			}
			if !slices.Equal(*signaled, []string{"job-1"}) {
				t.Fatalf("signaled = %v, want [job-1]", *signaled)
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
			if !slices.Equal(*signaled, []string{"job-1", "job-1"}) {
				t.Fatalf("signaled after replay = %v, want [job-1 job-1]", *signaled)
			}
		})
	}

	t.Run("carried_changes_roll_back_together", func(t *testing.T) {
		f, signaled := newShelveFixture(t)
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
		if len(*signaled) != 0 {
			t.Fatalf("signaled after carried rollback = %v, want empty", *signaled)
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

	t.Run("carried_shelve_replay_reports_all_jobs_after_interrupted_accounted", func(t *testing.T) {
		f, signaled := newShelveFixture(t)
		f.job(t, "job-2", api.WorkerStatusRunning, "")
		_, err := f.records.AdmitRound(t.Context(), f.coord, op("admit-2"), f.workerID, workerrecords.RoundSpec{
			JobID: "job-2", ExecutionTarget: "local",
		})
		testutil.FailErr(t, "admit round 2", err)
		f.settle(t, "job-2", string(api.CompletionLegStatusComplete), "cp-2")

		// Stop between storing and Accounted by dropping Accounted on the first call.
		savedAccounted := f.svc.Accounted
		f.svc.Accounted = nil
		first, err := f.svc.Shelve(t.Context(), f.coord, workerrecords.Op{ID: "shelve-carried-replay"}, "result-job-2", "hold both for later")
		testutil.FailErr(t, "first Shelve", err)
		if first.ChangeState != workerrecords.ChangeShelved || first.AccountedAt == "" {
			t.Fatalf("first shelve disposition = %+v, want shelved and accounted", first)
		}
		if len(*signaled) != 0 {
			t.Fatalf("signaled during interrupted Accounted = %v, want empty", *signaled)
		}

		// Repeat Shelve with Accounted restored: must report both job-1 and job-2.
		f.svc.Accounted = savedAccounted
		replayed, err := f.svc.Shelve(t.Context(), f.coord, workerrecords.Op{ID: "shelve-carried-replay"}, "result-job-2", "hold both for later")
		testutil.FailErr(t, "replayed Shelve", err)
		if replayed.ChangeState != workerrecords.ChangeShelved || replayed.AccountedAt == "" {
			t.Fatalf("replayed shelve disposition = %+v, want shelved and accounted", replayed)
		}
		if !slices.Equal(*signaled, []string{"job-1", "job-2"}) {
			t.Fatalf("signaled on carried Shelve replay = %v, want [job-1 job-2]", *signaled)
		}
	})
}

// newShelveFixture holds one settled round with changes and lists the jobs reported as accounted.
func newShelveFixture(t *testing.T) (*fixture, *[]string) {
	t.Helper()
	f := newFixture(t)
	f.job(t, "job-1", api.WorkerStatusRunning, "")
	_, err := f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-1"}, f.workerID, workerrecords.RoundSpec{
		JobID: "job-1", ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round 1", err)
	f.settle(t, "job-1", string(api.CompletionLegStatusComplete), "cp-1")
	var signaled []string
	f.svc.Accounted = func(_ string, jobIDs []string) {
		signaled = append(signaled, jobIDs...)
	}
	return f, &signaled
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
