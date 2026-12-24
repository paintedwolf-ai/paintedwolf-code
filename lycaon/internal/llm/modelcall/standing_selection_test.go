package modelcall

import "testing"

// An activation explains a procedure change when it is new, its tool takes part
// and the previous request did not offer that tool.
func TestEligibleActivationsAcrossOfferAndParticipation(t *testing.T) {
	for _, seen := range []bool{false, true} {
		for _, offeredBefore := range []bool{false, true} {
			for _, participates := range []bool{false, true} {
				activation := StandingActivation{ID: 7, Tools: []string{"task"}}
				previous := StandingState{Offered: []string{"command"}}
				if offeredBefore {
					previous.Offered = append(previous.Offered, "task")
				}
				if seen {
					previous.Activations = []StandingActivation{activation}
				}
				current := StandingState{Offered: []string{"command", "task"}, Activations: []StandingActivation{activation}}
				if participates {
					current.ProcedureTools = []string{"task"}
				}
				want := !seen && !offeredBefore && participates
				if got := len(current.EligibleActivationsSince(previous)) == 1; got != want {
					t.Errorf("seen=%t offered before=%t participates=%t: eligible=%t, want %t", seen, offeredBefore, participates, got, want)
				}
			}
		}
	}
}
