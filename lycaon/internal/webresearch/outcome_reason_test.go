package webresearch

import "testing"

func TestEveryProviderErrorStateIsAClassifiedOutcomeReason(t *testing.T) {
	for _, state := range providerErrorStates() {
		if _, ok := outcomeReasonClasses[OutcomeReason(state)]; !ok {
			t.Errorf("provider error state %q has no outcome reason class", state)
		}
	}
}

func TestOutcomeReasonClassesAreExclusiveAndUndeclaredReasonsFail(t *testing.T) {
	for reason := range outcomeReasonClasses {
		if reason.softSkip() && reason.hardFailure() {
			t.Errorf("%q is both a soft skip and a hard failure", reason)
		}
	}
	undeclared := OutcomeReason("undeclared")
	if undeclared.softSkip() || !undeclared.hardFailure() {
		t.Fatalf("an undeclared reason must count as a hard failure, never a soft skip")
	}
}
