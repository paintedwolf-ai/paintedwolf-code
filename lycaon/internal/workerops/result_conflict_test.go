package workerops_test

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// A result that conflicts with the project since another landed is settled like
// one that does not, and so is what the same worker delivered after it.
func TestAResultInConflictCanStillBeDecided(t *testing.T) {
	f := newFixture(t)
	f.round(t, "job-1", "complete", "cp-1")
	_, err := f.instruct(t, "start-2", workerops.Instruction{Worker: "surveyor", Instructions: "round 2"}, f.enqueue("job-2"))
	testutil.FailErr(t, "start round 2", err)
	f.settle(t, "job-2", "complete", "cp-2")
	f.jobs["job-1"].MergeStatus = api.WorkerMergeStatusRebasing

	w, err := f.records.Worker(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "worker", err)
	snap, err := f.svc.Reader.Read(t.Context(), f.coord, w)
	testutil.FailErr(t, "read", err)
	for _, result := range []string{"result-job-1", "result-job-2"} {
		ops, err := f.svc.Reader.ResultOps(t.Context(), snap, result)
		testutil.FailErr(t, "operations of "+result, err)
		for _, op := range []workerstate.Operation{workerstate.OpPromote, workerstate.OpReject, workerstate.OpShelve} {
			if !slices.Contains(ops, op) {
				t.Errorf("%s admits %v, without %s", result, ops, op)
			}
		}
	}
}
