package command

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/watch/commandrun"
)

// Only a failure that no refusal explains is told as the host's own.
func TestRepeatOutcomeTellsAHostFaultFromARefusal(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want commandrun.Outcome
	}{
		"fault":             {errors.New("disk I/O error"), commandrun.OutcomeHostError},
		"refusal":           {toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, nil), commandrun.OutcomeRefused},
		"stopped by owner":  {repeatStop(&commandprogram.HostStop{Kind: commandprogram.StopOwner}), commandrun.OutcomeHostError},
		"interrupted":       {repeatStop(&commandprogram.HostStop{Kind: commandprogram.StopInterrupted}), commandrun.OutcomeCanceled},
		"without authority": {repeatStop(&commandprogram.HostStop{Kind: commandprogram.StopAuthority}), commandrun.OutcomeCeiling},
		"refused with code": {repeatStop(&commandprogram.HostStop{Kind: commandprogram.StopOwner, Result: toolcontract.ProducerResult{StopCode: policycode.CommandOperandInvalid}}), commandrun.OutcomeRefused},
	} {
		if got := repeatOutcome(t.Context(), tc.err); got != tc.want {
			t.Errorf("%s: %s, want %s", name, got, tc.want)
		}
	}
}
