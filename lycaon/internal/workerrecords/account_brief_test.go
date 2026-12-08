package workerrecords_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

func TestAccountJobsTxSetBriefAndOperationLookup(t *testing.T) {
	f := newFixture(t)
	w, _ := f.workerWithRound(t, "fixer", "child-1", "job-1")
	f.insertResult(t, "res-1", "job-1")
	f.settle(t, "job-1", "")

	f.accountJobs(t, "", "  ", "job-1", "job-missing")
	dispositions, err := f.store.Dispositions(t.Context(), f.coord, w.WorkerID)
	testutil.FailErr(t, "dispositions", err)
	if len(dispositions) != 1 || dispositions[0].AccountedAt == "" {
		t.Fatalf("dispositions after AccountJobsTx = %+v", dispositions)
	}

	_, err = f.store.SetBrief(t.Context(), f.coord, op("brief-empty"), w.WorkerID, "   ")
	wantErr(t, "empty brief", err, workerrecords.ErrInvalidProfile)
	updated, err := f.store.SetBrief(t.Context(), f.coord, op("brief-1"), w.WorkerID, "Tighten parser framing")
	testutil.FailErr(t, "set brief", err)
	if updated.Brief != "Tighten parser framing" {
		t.Fatalf("updated brief = %q", updated.Brief)
	}
	chartered, err := f.store.SetCharter(t.Context(), f.coord, op("charter-1"), w.WorkerID, "Map the parser", "rendered charter")
	testutil.FailErr(t, "set charter", err)
	if chartered.Brief != "Map the parser" || chartered.Charter != "rendered charter" || chartered.StandingBrief() != chartered.Charter {
		t.Fatalf("chartered worker = %+v", chartered)
	}
	regoaled, err := f.store.SetBrief(t.Context(), f.coord, op("brief-2"), w.WorkerID, "Trace the lexer")
	testutil.FailErr(t, "replace goal", err)
	if regoaled.Charter != "" || regoaled.StandingBrief() != "Trace the lexer" {
		t.Fatalf("a new goal kept the old charter: %+v", regoaled)
	}

	_, _, ok, err := f.store.Operation(t.Context(), f.coord, "never-used")
	testutil.FailErr(t, "missing operation", err)
	if ok {
		t.Fatal("unexpected receipt for unused operation")
	}
	kind, raw, ok, err := f.store.Operation(t.Context(), f.coord, "brief-1")
	testutil.FailErr(t, "lookup operation", err)
	if !ok || kind != "set_brief" || len(raw) == 0 {
		t.Fatalf("operation lookup = (%q, %s, %v)", kind, string(raw), ok)
	}
	_, _, _, err = f.store.Operation(t.Context(), f.other, "brief-1")
	wantErr(t, "foreign session operation lookup", err, workerrecords.ErrOperationConflict)
}

func TestResolveResultForAckTxCoversOpenClosedAndForeignWorkers(t *testing.T) {
	f := newFixture(t)
	w, _ := f.workerWithRound(t, "fixer", "child-1", "job-1")
	f.insertResult(t, "fixer#1", "job-1")
	f.settle(t, "job-1", "")

	ref, err := f.store.ResolveResultForAckTx(t.Context(), nil, f.coord, "fixer#1")
	testutil.FailErr(t, "resolve open worker result", err)
	if ref.ResultID != "fixer#1" || ref.JobID != "job-1" || ref.WorkerID != w.WorkerID {
		t.Fatalf("open result ref = %+v", ref)
	}

	_, err = f.store.ResolveResultForAckTx(t.Context(), nil, f.other, "fixer#1")
	wantErr(t, "foreign session result lookup", err, workerrecords.ErrResultNotFound)

	_, err = f.store.ResolveResultForAckTx(t.Context(), nil, workerrecords.Actor{SessionID: coordSession}, "fixer#1")
	wantErr(t, "unauthenticated actor lookup", err, workerrecords.ErrInvalidActor)

	f.accountJobs(t, "job-1")
	_, err = f.store.Close(t.Context(), f.coord, op("close-fixer"), w.WorkerID, "settled")
	testutil.FailErr(t, "close worker", err)

	closedRef, err := f.store.ResolveResultForAckTx(t.Context(), nil, f.coord, "fixer#1")
	testutil.FailErr(t, "resolve closed worker result", err)
	if closedRef.JobID != "job-1" {
		t.Fatalf("closed result ref = %+v", closedRef)
	}
}

func (f *fixture) accountJobs(t *testing.T, jobIDs ...string) {
	t.Helper()
	tx, err := f.db.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin worker accounting", err)
	defer func() { _ = tx.Rollback() }()
	testutil.FailErr(t, "account jobs", f.store.AccountJobsTx(t.Context(), tx, jobIDs))
	testutil.FailErr(t, "commit worker accounting", tx.Commit())
}
