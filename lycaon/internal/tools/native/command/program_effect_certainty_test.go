package command

import (
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestProgramEffectAggregationPreservesStrongestUncertainty(t *testing.T) {
	t.Parallel()
	// A less certain child must not be hidden by completed work, whatever
	// order concurrent children are observed in.
	priority := []toolcontract.EffectCertainty{"", toolcontract.EffectNone, toolcontract.EffectCompleted, toolcontract.EffectAttempted, toolcontract.EffectUnknown}
	for i, a := range priority {
		for j, b := range priority {
			outcome := ProgramOutcome{NonzeroExecutions: []ProgramExecutionOutcome{
				{EffectCertainty: string(a)}, {EffectCertainty: string(b)},
			}}
			if got, want := programReceiptCertainty(outcome), priority[max(i, j)]; got != want {
				t.Errorf("aggregate %q and %q: got %q, want %q", a, b, got, want)
			}
		}
	}
	for _, invalid := range []string{"undeclared", " "} {
		outcome := ProgramOutcome{CompletedEffects: 1, NonzeroExecutions: []ProgramExecutionOutcome{{EffectCertainty: invalid}}}
		if got := programReceiptCertainty(outcome); got != toolcontract.EffectUnknown {
			t.Errorf("malformed child fact %q yielded %q", invalid, got)
		}
	}
}
