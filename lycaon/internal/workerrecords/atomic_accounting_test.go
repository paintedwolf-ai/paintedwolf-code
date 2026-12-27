package workerrecords_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

func TestStartRoundAndSetChangeAtomicAccounting(t *testing.T) {
	t.Run("start_round_validation", func(t *testing.T) {
		f := newFixture(t)
		w, _ := f.workerWithRound(t, "fixer", "child-1", "job-1")
		f.settle(t, "job-1", "")
		f.insertJob(t, "job-2", coordSession, "child-1", "pending")

		_, err := f.store.StartRound(t.Context(), f.coord, op("missing-op"), w.WorkerID, workerrecords.RoundStart{
			JobID: "job-2", ExecutionTarget: "local", Instruction: "go", AccountResultID: "result-1",
		})
		wantErr(t, "missing account op", err, workerrecords.ErrOperationRequired)

		_, err = f.store.StartRound(t.Context(), f.coord, op("missing-result"), w.WorkerID, workerrecords.RoundStart{
			JobID: "job-2", ExecutionTarget: "local", Instruction: "go", AccountOperationID: "acct-op",
		})
		wantErr(t, "missing account result", err, workerrecords.ErrInvalidRound)
	})

	t.Run("start_round_rolls_back_when_account_result_missing", func(t *testing.T) {
		f := newFixture(t)
		w, _ := f.workerWithRound(t, "fixer", "child-1", "job-1")
		f.settle(t, "job-1", "")
		f.insertJob(t, "job-2", coordSession, "child-1", "pending")

		_, err := f.store.StartRound(t.Context(), f.coord, op("start-bad"), w.WorkerID, workerrecords.RoundStart{
			JobID: "job-2", ExecutionTarget: "local", Instruction: "go",
			AccountResultID: "result-missing", AccountOperationID: "start-bad:account",
		})
		wantErr(t, "missing result rolls back round", err, workerrecords.ErrResultNotFound)

		rounds, err := f.store.Rounds(t.Context(), f.coord, w.WorkerID)
		testutil.FailErr(t, "rounds", err)
		if len(rounds) != 1 {
			t.Fatalf("rounds = %d, want 1 after rollback", len(rounds))
		}
	})

	t.Run("start_round_and_set_change_succeed_when_already_accounted", func(t *testing.T) {
		f := newFixture(t)
		w, _ := f.workerWithRound(t, "fixer", "child-1", "job-1")
		f.insertResult(t, "result-1", "job-1")
		f.settle(t, "job-1", "cp-1")
		_, err := f.store.AccountResult(t.Context(), f.coord, op("pre-acct"), "result-1")
		testutil.FailErr(t, "pre-account", err)

		d, err := f.store.SetChange(t.Context(), f.coord, op("shelve-already"), "result-1", workerrecords.Change{
			State:              workerrecords.ChangeShelved,
			ShelveReason:       "later",
			AccountOperationID: "shelve-already:account",
		})
		testutil.FailErr(t, "shelve already accounted", err)
		if d.ChangeState != workerrecords.ChangeShelved || d.AccountedAt == "" {
			t.Fatalf("disposition = %+v, want shelved and accounted", d)
		}

		f.insertJob(t, "job-2", coordSession, "child-1", "pending")
		start, err := f.store.StartRound(t.Context(), f.coord, op("start-already"), w.WorkerID, workerrecords.RoundStart{
			JobID: "job-2", ExecutionTarget: "local", Instruction: "next",
			AccountResultID: "result-1", AccountOperationID: "start-already:account",
		})
		testutil.FailErr(t, "start round already accounted", err)
		if start.Ordinal != 2 || start.AccountedResultID != "" {
			t.Fatalf("start = %+v, want Ordinal=2 and empty AccountedResultID", start)
		}
	})
}
