package await

import "testing"

func TestAnUndeclaredOutcomeReadsAsAFailure(t *testing.T) {
	if OutcomeCompleted.Failed() || OutcomePhaseAdvanced.Failed() || !OutcomeSourceLost.Failed() {
		t.Fatal("a completed or phase-advanced wait failed, or a lost source did not")
	}
	if !Outcome("undeclared").Failed() {
		t.Fatal("an undeclared outcome must read as a failure")
	}
}
