package resultlanding

import (
	"context"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// handleNames is the result handle of each job.
type handleNames map[string]string

func (h handleNames) NamesByJob(_ context.Context, jobID string) (workerrecords.JobNames, bool, error) {
	handle, ok := h[jobID]
	return workerrecords.JobNames{Handle: handle}, ok, nil
}

// Overlapping siblings and rebased children are named by result handle; a sibling
// with no settled result has no handle and is left out.
func TestMergeResultNamesOverlapsByHandle(t *testing.T) {
	s := &MergeService{Names: handleNames{"job-1": "result-1", "job-2": ""}}
	out := api.WorkerMergeResult{
		OverlapJobIDs: []string{"job-1", "job-2", "broken"},
		Rebased:       []api.OverlayRebaseOutcome{{OverlayID: "job-1", Status: api.WorkerMergeStatusRebasing}},
	}
	s.nameOverlaps(t.Context(), &out)
	if !slices.Equal(out.OverlapOverlayIDs, []string{"result-1"}) {
		t.Fatalf("overlaps = %v", out.OverlapOverlayIDs)
	}
	if out.Rebased[0].OverlayID != "result-1" {
		t.Fatalf("rebased child = %q, want its result handle", out.Rebased[0].OverlayID)
	}
}
