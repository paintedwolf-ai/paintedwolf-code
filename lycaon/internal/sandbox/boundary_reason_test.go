package sandbox

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/enumvalues"
)

func TestBoundaryReasonBudgetedFollowsTheSurveyBounds(t *testing.T) {
	reasons, err := enumvalues.Of[BoundaryReason]()
	testutil.FailErr(t, "enumerate boundary reasons", err)
	for _, reason := range reasons {
		bound := reason == BoundaryDirectoryCap || reason == BoundarySubtreeCap || reason == BoundaryWalkBudget
		if reason.Budgeted() != bound {
			t.Errorf("%q budgeted=%v, want %v", reason, reason.Budgeted(), bound)
		}
	}
	if !BoundaryReason("undeclared").Budgeted() {
		t.Fatal("an undeclared boundary reason must never pass as complete observation")
	}
}
