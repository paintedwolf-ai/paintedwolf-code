package workerrecords_test

import (
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// A round admits every declared execution target and refuses any other.
func TestRoundsAdmitOnlyDeclaredExecutionTargets(t *testing.T) {
	f := newFixture(t)
	targets := append(api.AllExecutionTargetValues(), api.ExecutionTarget("undeclared"))
	for i, target := range targets {
		child, job := fmt.Sprintf("child-target-%d", i), fmt.Sprintf("job-target-%d", i)
		f.childActor(t, child)
		w := f.createWorker(t, "create-target-"+child, workerrecords.WorkerSpec{Name: child, ChildSessionID: child})
		f.insertJob(t, job, coordSession, child, "running")
		_, err := f.store.AdmitRound(t.Context(), f.coord, op("admit-"+job), w.WorkerID, workerrecords.RoundSpec{JobID: job, ExecutionTarget: string(target)})
		if i < len(targets)-1 {
			testutil.FailErr(t, "admit declared target "+string(target), err)
			continue
		}
		wantErr(t, "undeclared execution target", err, workerrecords.ErrInvalidRound)
	}
}
