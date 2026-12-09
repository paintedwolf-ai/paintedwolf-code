package await

import "testing"

func TestUndeclaredOutcomeReadsAsFailure(t *testing.T) {
	failures := 0
	for _, outcome := range AllOutcomes() {
		if outcome.Failed() {
			failures++
		}
	}
	if failures == 0 || failures == len(AllOutcomes()) {
		t.Fatalf("declared outcomes must include both successes and failures, got %d of %d failing", failures, len(AllOutcomes()))
	}
	if !Outcome("undeclared").Failed() {
		t.Fatal("an undeclared outcome must read as a failure")
	}
}
