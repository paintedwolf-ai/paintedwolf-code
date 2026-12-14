package symbolsearch

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/enumvalues"
)

// For every declared gap reason, saved progress reports the gap exactly when
// a later pass cannot close it.
func TestSavedProgressKeepsOnlyUnretryableGaps(t *testing.T) {
	declared, err := enumvalues.Of[projectsource.DeclarationGapReason]()
	testutil.FailErr(t, "enumerate DeclarationGapReason", err)
	reasons := slices.Concat(declared, []projectsource.DeclarationGapReason{"undeclared"})
	run := &symbolSearchRun{}
	for _, reason := range reasons {
		run.coverage.Gaps = append(run.coverage.Gaps, projectsource.DeclarationGap{Reason: reason, Count: 1})
	}
	var state Progress
	run.saveProgress(&state)
	kept := map[projectsource.DeclarationGapReason]bool{}
	for _, gap := range state.gaps {
		kept[gap.Reason] = true
	}
	for _, reason := range reasons {
		if kept[reason] == reason.Retryable() {
			t.Errorf("gap %q kept = %t, retryable = %t", reason, kept[reason], reason.Retryable())
		}
	}
	if !kept["undeclared"] {
		t.Error("an undeclared gap reason must be reported, not retried")
	}
}
