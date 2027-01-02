package feedback

import (
	"slices"
	"testing"
)

// A leaf that the person or a review settles is not work for the agent.
func TestActionableFailedLeavesLeavesOutWhatOthersSettle(t *testing.T) {
	got := ActionableFailedLeaves([]string{"human_approval", " plan_stub_valid ", "evidence_passed:survey_challenged", ""})
	if want := []string{"plan_stub_valid"}; !slices.Equal(got, want) {
		t.Fatalf("leaves = %v, want %v", got, want)
	}
}
