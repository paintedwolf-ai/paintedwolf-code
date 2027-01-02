package workerops_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestHistoryResultAcrossRoundPages(t *testing.T) {
	f := newFixture(t)
	f.round(t, "first", "complete", "cp-first")
	f.round(t, "second", "complete", "cp-second")
	for i := 3; i <= workerops.MaxHistoryRounds+1; i++ {
		f.round(t, fmt.Sprintf("job-%d", i), "complete", "")
	}
	_, err := f.instruct(t, "start-next", workerops.Instruction{Worker: "surveyor", Instructions: "continue"}, f.enqueue("running"))
	testutil.FailErr(t, "start next round", err)
	pageOps := func(t *testing.T, before int64) []workerstate.Operation {
		t.Helper()
		page, err := f.svc.HistoryPaged(t.Context(), f.coord, "surveyor", workerops.HistoryQuery{BeforeRound: before})
		testutil.FailErr(t, "read history", err)
		_, first := page.ResultOps["result-first"]
		second, ok := page.ResultOps["result-second"]
		if first != (before == 3) || !ok {
			t.Fatalf("unexpected result page before %d: %+v", before, page.ResultOps)
		}
		return second
	}

	t.Run("later round outside page", func(t *testing.T) {
		ops := pageOps(t, 3)
		if !slices.Contains(ops, workerstate.OpPromote) || slices.Contains(ops, workerstate.OpReject) || slices.Contains(ops, workerstate.OpShelve) {
			t.Fatalf("operations during a later round = %v", ops)
		}
	})
	t.Run("earlier landing outside page", func(t *testing.T) {
		f.jobs["first"].MergeStatus = api.WorkerMergeStatusApplying
		inside, outside := pageOps(t, 3), pageOps(t, workerops.MaxHistoryRounds+2)
		if !slices.Equal(inside, outside) || slices.Contains(inside, workerstate.OpPromote) || !slices.Contains(inside, workerstate.OpPreview) {
			t.Fatalf("second result with predecessor inside page %v, outside %v", inside, outside)
		}
	})
}
