package command

import (
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestProgramReceiptReportsWeakestChildEffectCertainty(t *testing.T) {
	nonzero := []ProgramExecutionOutcome{
		{EffectCertainty: string(toolcontract.NoEffect)},
		{EffectCertainty: string(toolcontract.EffectCompleted)},
		{EffectCertainty: string(toolcontract.EffectAttempted)},
	}
	for _, tc := range []struct {
		name    string
		outcome ProgramOutcome
		want    toolcontract.EffectCertainty
	}{
		{"attempt despite earlier exit", ProgramOutcome{NonzeroExecutions: nonzero}, toolcontract.EffectAttempted},
		{"uncertain counter outranks child receipts", ProgramOutcome{NonzeroExecutions: nonzero, UncertainEffects: 1}, toolcontract.EffectUnknown},
		{"completed despite an unrelated no-effect exit", ProgramOutcome{NonzeroExecutions: nonzero[:1], CompletedEffects: 1}, toolcontract.EffectCompleted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := programReceiptCertainty(tc.outcome); got != tc.want {
				t.Fatalf("receipt certainty %q, want %q", got, tc.want)
			}
		})
	}
}
