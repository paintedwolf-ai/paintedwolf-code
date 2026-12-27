package workerops_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/session/progressclosure"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type openChecklist struct{}

func (openChecklist) Snapshot(context.Context, string) (progress.Snapshot, error) {
	return progress.Snapshot{Rows: []progress.Row{{ID: "review", State: progress.ProgressStatePending}}}, nil
}

func TestVerdictRecoveryAccountsOnlyAcceptedResults(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	session := f.coord.SessionID
	latch := progressclosure.New(f.records)
	latch.SetNames(f.records)
	latch.SetProgress(openChecklist{})
	f.svc.Accounted = latch.Release

	f.round(t, "first", "complete", "")
	latch.Arm(ctx, session, "first")
	f.job(t, "next", api.WorkerStatusRunning, "")
	_, err := f.records.AdmitRound(ctx, f.coord, op("admit-next"), f.workerID, workerrecords.RoundSpec{JobID: "next", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit next round", err)
	accepted := []string{"first", "next"}
	for _, jobs := range [][]string{accepted, {"missing"}} {
		ok, err := f.records.SettledJobs(ctx, session, jobs)
		testutil.FailErr(t, "check incomplete verdict", err)
		if ok {
			t.Fatalf("premature verdict for %v", jobs)
		}
	}
	if err := f.svc.AccountVerdictJobs(ctx, "unrelated", "foreign", accepted[:1]); err == nil {
		t.Fatal("another session accounted for this worker")
	}
	if err := f.svc.AccountVerdictJobs(ctx, session, "review", accepted); err == nil {
		t.Fatal("unsettled result admitted")
	}
	first, err := f.records.Dispositions(ctx, f.coord, f.workerID)
	testutil.FailErr(t, "read partial accounting", err)
	if len(first) != 1 || first[0].ResultID != "result-first" || first[0].AccountedAt == "" {
		t.Fatalf("partial accounting = %+v", first)
	}
	if b, ok := latch.Baseline(session); !ok || !slices.Equal(b.JobIDs, accepted[:1]) {
		t.Fatalf("incomplete publication released the latch: %+v", b)
	}

	f.settle(t, "next", "complete", "")
	latch.Arm(ctx, session, "next")
	f.round(t, "late", "complete", "")
	latch.Arm(ctx, session, "late")
	for _, owner := range []string{session, "unrelated"} {
		ok, err := f.records.SettledJobs(ctx, owner, accepted)
		testutil.FailErr(t, "check settled jobs", err)
		if ok != (owner == session) {
			t.Fatalf("settled jobs visible to %s = %v", owner, ok)
		}
	}
	for range 2 {
		testutil.FailErr(t, "recover verdict", f.svc.AccountVerdictJobs(ctx, session, "review", accepted))
		got, err := f.records.Dispositions(ctx, f.coord, f.workerID)
		testutil.FailErr(t, "read recovered accounting", err)
		if len(got) != 2 || got[0].AccountedOperationID != first[0].AccountedOperationID ||
			got[0].AccountedAt != first[0].AccountedAt || got[1].ResultID != "result-next" || got[1].AccountedAt == "" {
			t.Fatalf("replayed accounting = %+v", got)
		}
		if b, ok := latch.Baseline(session); !ok || !slices.Equal(b.JobIDs, []string{"late"}) {
			t.Fatalf("only the late result should remain outstanding: %+v", b)
		}
	}
}

func TestVerdictAccountsClosedJobsWithoutReopeningWork(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	f.round(t, "early", "complete", "")
	first, err := f.records.AccountResult(ctx, f.coord, op("early-account"), "result-early")
	testutil.FailErr(t, "account first result", err)
	f.round(t, "last", "complete", "")
	_, err = f.records.Close(ctx, f.coord, op("close"), f.workerID, "withdrawn")
	testutil.FailErr(t, "close worker", err)
	jobs := []string{"early", "last"}
	if err := f.svc.AccountVerdictJobs(ctx, "unrelated", "foreign", jobs); !errors.Is(err, workerrecords.ErrResultNotFound) {
		t.Fatalf("foreign verdict = %v", err)
	}
	testutil.FailErr(t, "publish after close", f.svc.AccountVerdictJobs(ctx, f.coord.SessionID, "review", jobs))
	got, err := f.records.Dispositions(ctx, f.coord, f.workerID)
	testutil.FailErr(t, "read closed worker dispositions", err)
	if len(got) != 2 || got[0].AccountedOperationID != first.AccountedOperationID ||
		got[1].ResultID != "result-last" || got[1].AccountedAt == "" {
		t.Fatalf("closed worker accounting = %+v", got)
	}
	disp, err := f.records.SetChange(ctx, f.coord, op("change"), "result-last", workerrecords.Change{State: workerrecords.ChangeRejected})
	testutil.FailErr(t, "change on closed worker", err)
	if disp.ChangeState != workerrecords.ChangeRejected {
		t.Fatalf("closed worker change_state = %q, want %q", disp.ChangeState, workerrecords.ChangeRejected)
	}
	_, err = f.records.AdmitRound(ctx, f.coord, op("admit-closed"), f.workerID, workerrecords.RoundSpec{JobID: "after-close", ExecutionTarget: "local"})
	if !errors.Is(err, workerrecords.ErrWorkerClosed) {
		t.Fatalf("admit round on closed worker = %v, want ErrWorkerClosed", err)
	}
}
