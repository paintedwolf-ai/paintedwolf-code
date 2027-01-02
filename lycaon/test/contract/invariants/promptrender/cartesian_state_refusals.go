package promptrender

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// stateRefusal is one state of a refusal whose text follows from facts of the case.
type stateRefusal struct {
	code  policycode.Code
	state string
	tool  string
	data  map[string]any
	// names are the values of this case that the text must show.
	names []string
	// role limits a state to the one that can meet it; empty means both.
	role string
}

func stateRefusals() []stateRefusal {
	return []stateRefusal{
		{code: policycode.PolicyContextChanged, state: "folder entered", tool: "command", data: map[string]any{"path": "src/one.go"}},
		{code: policycode.PolicyContextChanged, state: "too many folders", tool: "command", data: map[string]any{"path": "src/one.go", "reason": "scope_limit", "count": 70, "limit": 64}, names: []string{"70", "64"}},
	}
}

// runStateRefusals delivers each state to every recipient that can meet it. No
// two states of one code read the same, and each names what it is about.
func runStateRefusals(ctx context.Context, s *Stock, h *oarproducers.Harness, cells []oarproducers.AuthCell, sum *CartesianSummary) error {
	refusals := stateRefusals()
	faults := make([]error, len(cells))
	err := runCellSweeps(ctx, cells, sum, func(ctx context.Context, i int, cell oarproducers.AuthCell, part *CartesianSummary) error {
		bodies := map[string]string{}
		for _, refusal := range refusals {
			if refusal.role != "" && cell.Role != refusal.role || cell.Reach.Status(refusal.tool) != toolreach.Callable {
				continue
			}
			label := fmt.Sprintf("state/%s/%s/%s", refusal.code, refusal.state, cell.Label)
			obs := h.ObserveRejectedTool(ctx, cell, refusal.tool, nil, &toolrejection.ToolReject{Code: refusal.code, Data: refusal.data})
			if obs.Kind != oarproducers.RefusalDeliveryPolicyRule || obs.Code != refusal.code.String() || obs.Body == "" {
				faults[i] = errors.Join(faults[i], fmt.Errorf("%s: the refusal lost its text: %+v", label, obs))
				continue
			}
			for _, name := range refusal.names {
				if !strings.Contains(obs.Body, name) {
					faults[i] = errors.Join(faults[i], fmt.Errorf("%s: the refusal does not name %q: %s", label, name, obs.Body))
				}
			}
			if other, same := bodies[obs.Body]; same {
				faults[i] = errors.Join(faults[i], fmt.Errorf("%s: reads the same as %s: %s", label, other, obs.Body))
			}
			bodies[obs.Body] = refusal.state
			part.Violations = append(part.Violations, EvaluateDeliveredRefusalForTest(s, label, obs, cell.Auth, cell.Mode, cell.Posture, nil)...)
		}
		return nil
	})
	return errors.Join(append(faults, err)...)
}
