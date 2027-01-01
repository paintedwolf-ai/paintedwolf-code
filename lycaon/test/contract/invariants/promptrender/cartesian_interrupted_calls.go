package promptrender

import (
	"context"
	"errors"
	"fmt"
	"maps"

	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// interruptedCallStates lists what the host can know of a call that was cut
// off, and each refusal of the output it had already given.
func interruptedCallStates() map[string]*toolrejection.ToolReject {
	states := map[string]*toolrejection.ToolReject{}
	for ran, invoked := range map[string]*bool{"did not run": new(false), "unknown": nil, "result lost": new(true)} {
		for _, saved := range []int64{0, 2} {
			for _, jobs := range []int{0, 2} {
				if ran == "did not run" && (saved > 0 || jobs > 0) {
					continue
				}
				data := invocation.InterruptedCallFacts("command", invoked)
				if saved > 0 {
					data["changes_saved"] = saved
				}
				if jobs > 0 {
					data["jobs_stopped"] = jobs
				}
				states[fmt.Sprintf("%s/saved=%d/jobs=%d", ran, saved, jobs)] = &toolrejection.ToolReject{Code: policycode.ToolOwnerInterrupted, Data: data}
			}
		}
	}
	for _, code := range []policycode.Code{policycode.ToolResultTooLarge, policycode.ToolOutputSpillCapExceeded, policycode.ToolOutputSpillUnavailable} {
		states["output refused/"+code.String()] = &toolrejection.ToolReject{Code: code, Data: map[string]any{
			"tool": "command", "bytes": 2048, "cap": 1024, "execution_outcome": string(api.InvocationStatusInterrupted),
		}}
	}
	return states
}

// runInterruptedCalls delivers each state to one reader of each profile that
// can call the tool. No two states read the same.
func runInterruptedCalls(ctx context.Context, s *Stock, h *oarproducers.Harness, cells []oarproducers.AuthCell, sum *CartesianSummary) error {
	seen := map[string]bool{}
	var faults []error
	for _, cell := range cells {
		key := cell.Role + "|" + cell.ProfileID
		if cell.IsBoundary || seen[key] || cell.Reach.Status("command") != toolreach.Callable {
			continue
		}
		seen[key] = true
		stateOf := map[string]string{}
		for state, reject := range interruptedCallStates() {
			label := fmt.Sprintf("interrupted/%s/%s", state, cell.Label)
			delivered := *reject
			delivered.Data = maps.Clone(reject.Data)
			obs := h.ObserveRejectedToolOnce(ctx, cell, cell.RefusalRecipient(), "interrupted/"+state, "command", nil, &delivered)
			if obs.Kind != oarproducers.RefusalDeliveryPolicyRule || obs.Code != reject.Code.String() || obs.Body == "" {
				faults = append(faults, fmt.Errorf("%s: the call's answer lost its text: %+v", label, obs))
				continue
			}
			if other, ok := stateOf[obs.Body]; ok {
				faults = append(faults, fmt.Errorf("%s reads the same as %s", label, other))
			}
			stateOf[obs.Body] = state
			sum.Violations = append(sum.Violations, EvaluateDeliveredRefusalForTest(s, label, obs, cell.Auth, cell.Mode, cell.Posture, nil)...)
		}
	}
	if len(seen) == 0 {
		faults = append(faults, errors.New("no reader can call command"))
	}
	return errors.Join(faults...)
}
