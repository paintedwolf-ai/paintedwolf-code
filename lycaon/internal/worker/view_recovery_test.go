package worker

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/testutil"
)

type startupReports []recovery.WorkerRuntimeReport

func (r startupReports) RecoverWorkerViews(context.Context) ([]recovery.WorkerRuntimeReport, error) {
	return r, nil
}

func TestStartupFencesTheJobBoundToAnUnresolvedFolder(t *testing.T) {
	for _, round := range []bool{false, true} {
		name := "direct"
		if round {
			name = "round"
		}
		t.Run(name, func(t *testing.T) {
			f := newLayeredWorkerFixture(t, nil)
			job := f.claimIn(t, round)
			other := f.claim(t)
			reports := startupReports{{
				Branch:      enginepaths.BranchNameOf(job.WorkspaceRoot),
				Disposition: recovery.RuntimeUnresolved,
				Reason:      recovery.ReasonSalvageFailed,
				Err:         errors.New("cannot preserve interrupted changes"),
			}}
			testutil.FailErr(t, "settle views", SettleWorkerViewsAtStartup(t.Context(), f.queue, f.queue.Branches, reports))
			if !isJobCancellationRequested(t.Context(), f.queue, job.ID) {
				t.Errorf("job %s still admitted in unresolved folder %s", job.ID, reports[0].Branch)
			}
			if isJobCancellationRequested(t.Context(), f.queue, other.ID) {
				t.Error("unrelated job was fenced")
			}
		})
	}
}
