package workerops_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/session/progressclosure"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestVerdictRecoveryAccountsOnlyAcceptedResults(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	session := f.coord.SessionID
	closure := progressclosure.New(f.records)
	present := func(jobID string) {
		t.Helper()
		_, err := f.db.ExecContext(ctx, `INSERT INTO worker_result_presentations (result_id, notice_id) VALUES (?, ?)`, "result-"+jobID, "notice-"+jobID)
		testutil.FailErr(t, "present "+jobID, err)
	}

	f.round(t, "first", "complete", "")
	present("first")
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
	if rec, err := closure.Reconciliation(ctx, session); err != nil || rec != nil {
		t.Fatalf("accounted first result still owed: %+v, err=%v", rec, err)
	}

	f.settle(t, "next", "complete", "")
	present("next")
	f.round(t, "late", "complete", "")
	present("late")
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
		if rec, err := closure.Reconciliation(ctx, session); err != nil || rec == nil || !slices.Equal(rec.Jobs, []string{"late"}) {
			t.Fatalf("only the late result should remain outstanding: %+v, err=%v", rec, err)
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
	_, err = f.records.SetChange(ctx, f.coord, op("change"), "result-last", workerrecords.Change{State: workerrecords.ChangeRejected})
	if !errors.Is(err, workerrecords.ErrWorkerClosed) {
		t.Fatalf("change on closed worker = %v", err)
	}
}
