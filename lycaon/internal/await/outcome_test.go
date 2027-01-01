package await

import "testing"

func TestAnUndeclaredOutcomeReadsAsAFailure(t *testing.T) {
	if OutcomeCompleted.Failed() || !OutcomeSourceLost.Failed() {
		t.Fatal("a completed wait failed, or a lost source did not")
	}
	if !Outcome("undeclared").Failed() {
		t.Fatal("an undeclared outcome must read as a failure")
	}
}
