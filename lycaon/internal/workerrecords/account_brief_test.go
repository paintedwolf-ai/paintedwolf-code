package workerrecords_test

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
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

	_, err = f.store.SetCharter(t.Context(), f.coord, op("brief-empty"), w.WorkerID, api.WorkerTaskCharter{Goal: "   ", DoneWhen: []string{"d"}})
	wantErr(t, "empty goal", err, workerrecords.ErrInvalidProfile)
	charter := api.WorkerTaskCharter{
		Goal:       "Map the parser",
		DoneWhen:   []string{"Entry points listed"},
		KnownFacts: []string{"The lexer is hand-written."},
		Supplement: &api.WorkerTaskCharter{Goal: "Check error recovery", DoneWhen: []string{"Recovery paths noted"}},
	}
	updated, err := f.store.SetCharter(t.Context(), f.coord, op("brief-1"), w.WorkerID, charter)
	testutil.FailErr(t, "set charter", err)
	stored, err := f.store.Resolve(t.Context(), f.coord, updated.Name)
	testutil.FailErr(t, "resolve", err)
	if !reflect.DeepEqual(updated.Charter, charter) || !reflect.DeepEqual(stored.Charter, charter) {
		t.Fatalf("charter = %+v, stored %+v, want %+v", updated.Charter, stored.Charter, charter)
	}

	_, _, ok, err := f.store.Operation(t.Context(), f.coord, workerrecords.Op{ID: "never-used"})
	testutil.FailErr(t, "missing operation", err)
	if ok {
		t.Fatal("unexpected receipt for unused operation")
	}
	kind, raw, ok, err := f.store.Operation(t.Context(), f.coord, workerrecords.Op{ID: "brief-1"})
	testutil.FailErr(t, "lookup operation", err)
	if !ok || kind != "set_charter" || len(raw) == 0 {
		t.Fatalf("operation lookup = (%q, %s, %v)", kind, string(raw), ok)
	}
	_, _, _, err = f.store.Operation(t.Context(), f.other, workerrecords.Op{ID: "brief-1"})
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
