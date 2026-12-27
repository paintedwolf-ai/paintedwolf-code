package workerops_test

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type flakyHeld struct {
	*fixture
	releaseErr error
}

func (h *flakyHeld) ReleaseAdmitted(ctx context.Context, jobID string) error {
	if h.releaseErr != nil {
		return h.releaseErr
	}
	return h.fixture.ReleaseAdmitted(ctx, jobID)
}

func TestInstructAccountsAtomicallyAcrossInterruptions(t *testing.T) {
	setup := func(t *testing.T) (*fixture, *flakyHeld, *[]string) {
		t.Helper()
		f := newFixture(t)
		f.job(t, "job-1", api.WorkerStatusComplete, string(api.CompletionLegStatusComplete))
		_, err := f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-1"}, f.workerID, workerrecords.RoundSpec{
			JobID: "job-1", ExecutionTarget: "local",
		})
		testutil.FailErr(t, "admit round 1", err)
		f.settle(t, "job-1", string(api.CompletionLegStatusComplete), "")
		var signaled []string
		f.svc.Accounted = func(_ string, jobIDs []string) {
			signaled = append(signaled, jobIDs...)
		}
		held := &flakyHeld{fixture: f}
		f.svc.Held = held
		return f, held, &signaled
	}

	unaccounted := func(t *testing.T, f *fixture) []string {
		t.Helper()
		jobs, err := db.New(f.db).ListUnaccountedWorkerResultJobs(t.Context(), db.ListUnaccountedWorkerResultJobsParams{
			WorkerID: f.workerID, PageLimit: 10,
		})
		testutil.FailErr(t, "list unaccounted", err)
		return jobs
	}

	enqueueNext := func(t *testing.T, f *fixture, nextJobID string) workerops.Enqueuer {
		return func(_ context.Context, _ workerops.RoundJob) (string, string, error) {
			if _, exists := f.jobs[nextJobID]; !exists {
				f.job(t, nextJobID, api.WorkerStatusHeld, "")
			}
			return nextJobID, "local", nil
		}
	}

	errBreak := errors.New("broken before commit")
	errRelease := errors.New("broken after commit before release")

	for _, repeat := range []bool{false, true} {
		name := "broken_before_commit_not_repeated"
		if repeat {
			name = "broken_before_commit_then_repeated"
		}
		t.Run(name, func(t *testing.T) {
			f, _, signaled := setup(t)
			op := workerrecords.Op{
				ID: "inst-before",
				Hook: func(context.Context, *sql.Tx, any) error {
					return errBreak
				},
			}
			_, err := f.svc.Instruct(t.Context(), f.coord, op, workerops.Instruction{
				Worker: "surveyor", Instructions: "check edge cases", RoundCheck: workerops.RoundCheckExact, ExpectedRound: 1,
			}, enqueueNext(t, f, "job-2"))
			if !errors.Is(err, errBreak) {
				t.Fatalf("Instruct err = %v, want %v", err, errBreak)
			}
			if len(*signaled) != 0 {
				t.Fatalf("signaled before commit = %v, want empty", *signaled)
			}
			rounds, err := f.records.Rounds(t.Context(), f.coord, f.workerID)
			testutil.FailErr(t, "rounds", err)
			if len(rounds) != 1 {
				t.Fatalf("rounds after rollback = %d, want 1", len(rounds))
			}
			if got := unaccounted(t, f); !slices.Equal(got, []string{"job-1"}) {
				t.Fatalf("unaccounted after rollback = %v, want [job-1]", got)
			}

			if !repeat {
				return
			}
			rec, err := f.svc.Instruct(t.Context(), f.coord, workerrecords.Op{ID: "inst-before"}, workerops.Instruction{
				Worker: "surveyor", Instructions: "check edge cases", RoundCheck: workerops.RoundCheckExact, ExpectedRound: 1,
			}, enqueueNext(t, f, "job-3"))
			testutil.FailErr(t, "repeated Instruct", err)
			if rec.Round != 2 || rec.Accounted != "result-job-1" {
				t.Fatalf("repeated receipt = %+v, want Round=2 Accounted=result-job-1", rec)
			}
			if got := unaccounted(t, f); len(got) != 0 {
				t.Fatalf("unaccounted after repeated Instruct = %v, want empty", got)
			}
			if !slices.Equal(*signaled, []string{"job-1"}) {
				t.Fatalf("signaled = %v, want [job-1]", *signaled)
			}
		})
	}

	for _, repeat := range []bool{false, true} {
		name := "broken_after_commit_not_repeated"
		if repeat {
			name = "broken_after_commit_then_repeated"
		}
		t.Run(name, func(t *testing.T) {
			f, held, signaled := setup(t)
			held.releaseErr = errRelease

			_, err := f.svc.Instruct(t.Context(), f.coord, workerrecords.Op{ID: "inst-after"}, workerops.Instruction{
				Worker: "surveyor", Instructions: "follow up", RoundCheck: workerops.RoundCheckExact, ExpectedRound: 1,
			}, enqueueNext(t, f, "job-2"))
			if !errors.Is(err, errRelease) {
				t.Fatalf("Instruct err = %v, want %v", err, errRelease)
			}
			// Round 2 and accounting committed together: nothing stays open even without replay.
			rounds, err := f.records.Rounds(t.Context(), f.coord, f.workerID)
			testutil.FailErr(t, "rounds", err)
			if len(rounds) != 2 {
				t.Fatalf("rounds after commit = %d, want 2", len(rounds))
			}
			if got := unaccounted(t, f); len(got) != 0 {
				t.Fatalf("unaccounted after commit = %v, want empty", got)
			}

			if !repeat {
				return
			}
			held.releaseErr = nil
			rec, err := f.svc.Instruct(t.Context(), f.coord, workerrecords.Op{ID: "inst-after"}, workerops.Instruction{
				Worker: "surveyor", Instructions: "follow up", RoundCheck: workerops.RoundCheckExact, ExpectedRound: 1,
			}, enqueueNext(t, f, "job-never"))
			testutil.FailErr(t, "replayed Instruct", err)
			if rec.Round != 2 || rec.JobID != "job-2" || rec.Accounted != "result-job-1" {
				t.Fatalf("replayed receipt = %+v, want Round=2 JobID=job-2 Accounted=result-job-1", rec)
			}
			if got := unaccounted(t, f); len(got) != 0 {
				t.Fatalf("unaccounted after replay = %v, want empty", got)
			}
			if !slices.Equal(*signaled, []string{"job-1"}) {
				t.Fatalf("signaled on replay = %v, want [job-1]", *signaled)
			}
		})
	}
}

func TestShelveAccountsAtomicallyAcrossInterruptions(t *testing.T) {
	setup := func(t *testing.T) (*fixture, *[]string) {
		t.Helper()
		f := newFixture(t)
		f.job(t, "job-1", api.WorkerStatusComplete, string(api.CompletionLegStatusComplete))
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

	unaccounted := func(t *testing.T, f *fixture) []string {
		t.Helper()
		jobs, err := db.New(f.db).ListUnaccountedWorkerResultJobs(t.Context(), db.ListUnaccountedWorkerResultJobsParams{
			WorkerID: f.workerID, PageLimit: 10,
		})
		testutil.FailErr(t, "list unaccounted", err)
		return jobs
	}

	errBreak := errors.New("broken before shelve commit")

	for _, repeat := range []bool{false, true} {
		name := "broken_before_commit_not_repeated"
		if repeat {
			name = "broken_before_commit_then_repeated"
		}
		t.Run(name, func(t *testing.T) {
			f, signaled := setup(t)
			_, err := f.svc.Shelve(t.Context(), f.coord, workerrecords.Op{
				ID: "shelve-before",
				Hook: func(context.Context, *sql.Tx, any) error {
					return errBreak
				},
			}, "result-job-1", "hold for later")
			if !errors.Is(err, errBreak) {
				t.Fatalf("Shelve err = %v, want %v", err, errBreak)
			}
			if len(*signaled) != 0 {
				t.Fatalf("signaled before commit = %v, want empty", *signaled)
			}
			disps, err := f.records.Dispositions(t.Context(), f.coord, f.workerID)
			testutil.FailErr(t, "dispositions", err)
			if len(disps) != 0 {
				t.Fatalf("dispositions after rollback = %+v, want empty", disps)
			}
			if got := unaccounted(t, f); !slices.Equal(got, []string{"job-1"}) {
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
			if got := unaccounted(t, f); len(got) != 0 {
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
			f, signaled := setup(t)
			d, err := f.svc.Shelve(t.Context(), f.coord, workerrecords.Op{ID: "shelve-after"}, "result-job-1", "hold for later")
			testutil.FailErr(t, "Shelve", err)
			if d.ChangeState != workerrecords.ChangeShelved || d.AccountedAt == "" {
				t.Fatalf("shelve disposition = %+v, want shelved and accounted", d)
			}
			if got := unaccounted(t, f); len(got) != 0 {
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
			if got := unaccounted(t, f); len(got) != 0 {
				t.Fatalf("unaccounted after replay = %v, want empty", got)
			}
			if !slices.Equal(*signaled, []string{"job-1", "job-1"}) {
				t.Fatalf("signaled after replay = %v, want [job-1 job-1]", *signaled)
			}
		})
	}
}
