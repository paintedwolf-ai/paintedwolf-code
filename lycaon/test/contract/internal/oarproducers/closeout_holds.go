package oarproducers

import (
	"fmt"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testutil/enumvalues"
)

// CloseoutHold is one state that holds an answer back.
type CloseoutHold struct {
	Name  string
	Code  policycode.Code
	Facts map[string]any
	open  int
}

// Observe sets the state as the host observes it at the end of a turn.
func (c CloseoutHold) Observe(gc *oar.GuardContext) {
	gc.Session.LastAssistant = "Done."
	if c.Code == policycode.CoordinatorHostTurnRequiresWait {
		gc.Session.IsHostCycleTurn = true
		gc.Workers.WorkersIdle = c.open > 0
		gc.Progress.ProgressHasOpenSteps = c.open > 0
	} else {
		gc.Workers.WorkersIdle = true
		gc.Progress.ProgressOpenItems = int64(c.open)
	}
	gc.PutRejectData(c.Code.String(), c.Facts)
}

// CloseoutHolds crosses every reason an answer is held for with the plan states
// that change its text: how many items are pending and how many of their checks
// failed.
func CloseoutHolds() ([]CloseoutHold, error) {
	reasons, err := enumvalues.Of[workeroutcomes.ReportEligibilityBlockReason]()
	if err != nil {
		return nil, err
	}
	holds := []CloseoutHold{{
		Name: "state_changed", Code: policycode.CoordinatorHostTurnRequiresWait, Facts: map[string]any{"closeout_state_changed": true},
	}}
	labels := []string{"Repair the parser", "Verify the rollout", "Update the guide", "Name the \"default\" case", "Close the report"}
	for _, reason := range reasons {
		decision := workeroutcomes.ReportEligibilityDecision{BlockReason: reason}
		if len(decision.RefusalFacts()) == 0 {
			return nil, fmt.Errorf("an answer held for %s is not explained", reason)
		}
		if reason != workeroutcomes.EligibilityBlockOpenProgress {
			holds = append(holds, CloseoutHold{Name: string(reason), Code: policycode.CoordinatorHostTurnRequiresWait, Facts: decision.RefusalFacts()})
			continue
		}
		for _, open := range []int{1, 2, len(labels)} {
			for _, failed := range []int{0, 1} {
				decision.PendingProgressCount, decision.PendingLabels, decision.FailedChecks = open, labels[:open], failed
				for _, code := range []policycode.Code{policycode.CoordinatorHostTurnRequiresWait, policycode.ProgressOpenBeforeCloseout} {
					holds = append(holds, CloseoutHold{
						Name: fmt.Sprintf("%s/%s/open=%d/failed=%d", reason, code, open, failed), Code: code, Facts: decision.RefusalFacts(), open: open,
					})
				}
			}
		}
	}
	return holds, nil
}
