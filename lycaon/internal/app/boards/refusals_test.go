package boards

import (
	"maps"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/pkg/api"
)

// A result nobody judged yet is neither ready nor refused, and one the plan is too
// small for can land.
func TestRefusalsNameOnlyWhatWouldNotLand(t *testing.T) {
	path := overlayplan.Path{RootID: "root", Rel: "a.go", Display: "project/a.go"}
	conflicts := func(job string, needs overlayplan.Reason) overlayplan.Entry {
		return overlayplan.Entry{JobID: job, Merge: api.WorkerMergeOutlookJudged, Needs: needs,
			Paths: []overlayplan.Path{path}, ConflictPaths: []string{path.Display}}
	}
	refused, unknown := refusals(overlayplan.Plan{Entries: []overlayplan.Entry{
		{JobID: "lands", Promotable: true, Merge: api.WorkerMergeOutlookJudged},
		{JobID: "unjudged", Promotable: true, Merge: api.WorkerMergeOutlookPending},
		{JobID: "large", Merge: api.WorkerMergeOutlookUnknown, Needs: overlayplan.ReasonTooManyFiles},
		{JobID: "closed", Reason: overlayplan.ReasonWorkerClosed},
		conflicts("choose", overlayplan.NeedsResolution),
		conflicts("later", overlayplan.NeedsOthersFirst),
	}})
	if want := []string{"unjudged", "large"}; !slices.Equal(unknown, want) {
		t.Errorf("unjudged results are %v, want %v", unknown, want)
	}
	if want := []string{"choose", "closed", "later"}; !slices.Equal(slices.Sorted(maps.Keys(refused)), want) {
		t.Fatalf("refused results are %v, want %v", refused, want)
	}
	for job, refusal := range refused {
		if got, want := len(refusal.Conflicts), map[string]int{"choose": 1}[job]; got != want {
			t.Errorf("%s names %d files to choose for, want %d", job, got, want)
		}
	}
	if at := refused["choose"].Conflicts[0]; at.RootID != path.RootID || at.Path != path.Rel {
		t.Errorf("the conflict is at %+v, want %+v", at, path)
	}
}
