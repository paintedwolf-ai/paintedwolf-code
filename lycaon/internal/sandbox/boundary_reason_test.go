package sandbox

import "testing"

func TestBoundaryReasonBudgetedFollowsTheSurveyBounds(t *testing.T) {
	for _, reason := range AllBoundaryReasons() {
		bound := reason == BoundaryDirectoryCap || reason == BoundarySubtreeCap || reason == BoundaryWalkBudget
		if reason.Budgeted() != bound {
			t.Errorf("%q budgeted=%v, want %v", reason, reason.Budgeted(), bound)
		}
	}
	if !BoundaryReason("undeclared").Budgeted() {
		t.Fatal("an undeclared boundary reason must never pass as complete observation")
	}
}
