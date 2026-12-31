package workerrecords_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

func TestSetChangeAtomicAccounting(t *testing.T) {
	t.Run("fresh_and_already_accounted", func(t *testing.T) {
		f := newFixture(t)
		f.workerWithRound(t, "fixer", "child-1", "job-1")
		f.insertResult(t, "result-1", "job-1")
		f.settle(t, "job-1", "cp-1")

		d, err := f.store.SetChange(t.Context(), f.coord, op("shelve-fresh"), "result-1", workerrecords.Change{
			State:              workerrecords.ChangeShelved,
			ShelveReason:       "later",
			AccountOperationID: "shelve-fresh:account",
		})
		testutil.FailErr(t, "shelve fresh", err)
		if d.ChangeState != workerrecords.ChangeShelved || d.AccountedAt == "" {
			t.Fatalf("disposition = %+v, want shelved and accounted", d)
		}

		// A second SetChange with AccountOperationID on an already-accounted
		// result succeeds without failing on ErrAlreadyAccounted.
		d2, err := f.store.SetChange(t.Context(), f.coord, op("reject-already"), "result-1", workerrecords.Change{
			State:              workerrecords.ChangeRejected,
			AccountOperationID: "reject-already:account",
		})
		testutil.FailErr(t, "reject already accounted", err)
		if d2.ChangeState != workerrecords.ChangeRejected || d2.AccountedAt == "" {
			t.Fatalf("disposition = %+v, want rejected and accounted", d2)
		}
	})

	t.Run("rolls_back_on_account_operation_conflict", func(t *testing.T) {
		f := newFixture(t)
		w, _ := f.workerWithRound(t, "fixer", "child-1", "job-1")
		f.insertResult(t, "result-1", "job-1")
		f.settle(t, "job-1", "cp-1")

		// Reuse an existing non-account operation ID ("create-fixer" was used by workerWithRound)
		// to trigger ErrOperationConflict inside accountResultInTx and verify rollback.
		_, err := f.store.SetChange(t.Context(), f.coord, op("shelve-conflict"), "result-1", workerrecords.Change{
			State:              workerrecords.ChangeShelved,
			ShelveReason:       "later",
			AccountOperationID: "create-fixer",
		})
		wantErr(t, "conflicting account op", err, workerrecords.ErrOperationConflict)

		dispositions, err := f.store.Dispositions(t.Context(), f.coord, w.WorkerID)
		testutil.FailErr(t, "read dispositions after conflict", err)
		for _, d := range dispositions {
			if d.ResultID == "result-1" && (d.ChangeState != "" || d.ShelveReason != "" || d.AccountedAt != "") {
				t.Fatalf("refused SetChange left partial disposition = %+v", d)
			}
		}
		_, _, replayed, err := f.store.Operation(t.Context(), f.coord, op("shelve-conflict"))
		testutil.FailErr(t, "check shelve-conflict receipt", err)
		if replayed {
			t.Fatal("refused SetChange recorded operation receipt")
		}
	})
}
