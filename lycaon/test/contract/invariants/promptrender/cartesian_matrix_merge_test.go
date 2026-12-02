package promptrender

import (
	"slices"
	"testing"
)

func TestMergeCartesianSummaryPartsPreservesPythonRoutingViolations(t *testing.T) {
	sum := &CartesianSummary{
		Violations:              []string{"base-v"},
		PythonRoutingViolations: []string{"base-py"},
	}
	parts := []CartesianSummary{
		{
			Violations:              []string{"part0-v"},
			PythonRoutingViolations: []string{"part0-py-1", "part0-py-2"},
			CoordinatorPromptCount:  3,
			CoordinatorProcCount:    2,
			WorkerArtifactCount:     4,
			ToolDescriptionCount:    5,
			OARRuleEvalCount:        6,
		},
		{
			PythonRoutingViolations: []string{"part1-py"},
			CoordinatorPromptCount:  1,
		},
	}

	mergeCartesianSummaryParts(sum, parts)

	if want := []string{"base-v", "part0-v"}; !slices.Equal(sum.Violations, want) {
		t.Fatalf("Violations = %v, want %v", sum.Violations, want)
	}
	if want := []string{"base-py", "part0-py-1", "part0-py-2", "part1-py"}; !slices.Equal(sum.PythonRoutingViolations, want) {
		t.Fatalf("PythonRoutingViolations = %v, want %v", sum.PythonRoutingViolations, want)
	}
	if sum.CoordinatorPromptCount != 4 || sum.CoordinatorProcCount != 2 || sum.WorkerArtifactCount != 4 || sum.ToolDescriptionCount != 5 || sum.OARRuleEvalCount != 6 {
		t.Fatalf("unexpected merged counters: %+v", sum)
	}
}
