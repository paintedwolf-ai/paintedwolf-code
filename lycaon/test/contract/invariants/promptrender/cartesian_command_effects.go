package promptrender

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// commandEffectMarks is the reach mark of each effect a command can be refused.
var commandEffectMarks = map[toolcontract.CommandEffectClass]string{
	toolcontract.CommandMutation:      toolcontract.ReachCommandMutation,
	toolcontract.CommandExternalExec:  toolcontract.ReachCommandExternalExec,
	toolcontract.CommandNetworkEgress: toolcontract.ReachCommandNetworkEgress,
}

// runCommandEffectRefusals refuses each effect that a cell's command does not
// hold. Each refusal says which effect was missing, so no two read the same.
func runCommandEffectRefusals(ctx context.Context, s *Stock, h *oarproducers.Harness, cells []oarproducers.AuthCell, sum *CartesianSummary) error {
	faults := make([]error, len(cells))
	refused := make([]map[toolcontract.CommandEffectClass]bool, len(cells))
	err := runCellSweeps(ctx, cells, sum, func(ctx context.Context, i int, cell oarproducers.AuthCell, part *CartesianSummary) error {
		if cell.Reach.Status("command") != toolreach.Callable {
			return nil
		}
		refused[i] = map[toolcontract.CommandEffectClass]bool{}
		bodies := map[string]toolcontract.CommandEffectClass{}
		for class, mark := range commandEffectMarks {
			if cell.Auth.Reader.Held()[mark] {
				continue
			}
			label := fmt.Sprintf("command-effect/%s/%s", class, cell.Label)
			obs := h.ObserveRejectedTool(ctx, cell, "command", nil, &toolrejection.ToolReject{
				Code: policycode.CommandEffectNotAllowed,
				Data: map[string]any{"command": "fixture", "native_command": "fixture", "class": string(class)},
			})
			if obs.Kind != oarproducers.RefusalDeliveryPolicyRule || obs.Body == "" {
				faults[i] = fmt.Errorf("%s: the refusal lost its text: %+v", label, obs)
				return nil
			}
			if other, same := bodies[obs.Body]; same {
				faults[i] = fmt.Errorf("%s: reads the same as the refusal of %s: %s", label, other, obs.Body)
				return nil
			}
			bodies[obs.Body] = class
			refused[i][class] = true
			part.Violations = append(part.Violations, EvaluateDeliveredRefusalForTest(s, label, obs, cell.Auth, cell.Mode, cell.Posture, nil)...)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for class := range commandEffectMarks {
		found := false
		for i := range refused {
			found = found || refused[i][class]
		}
		if !found {
			faults = append(faults, fmt.Errorf("no cell refuses %s", class))
		}
	}
	return errors.Join(faults...)
}
