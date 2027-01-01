package promptrender

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/testutil/enumvalues"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// runPlanOAR refuses, for every recipient, each change of the plan that the
// report turn does not take, and a plan with too many rows.
func runPlanOAR(ctx context.Context, s *Stock, h *oarproducers.Harness, cells []oarproducers.AuthCell, sum *CartesianSummary) error {
	stops := []toolrejection.ToolReject{{
		Code: policycode.ProgressTooManyRows,
		Data: map[string]any{"row_count": progress.MaxAuthorProgressRows + 1, "max_rows": progress.MaxAuthorProgressRows},
	}}
	changes, err := enumvalues.Of[progress.PlanChange]()
	if err != nil {
		return err
	}
	for _, change := range changes {
		stops = append(stops, toolrejection.ToolReject{
			Code: policycode.ProgressSynthesisReconcileOnly, Data: map[string]any{string(change): true, "label": "Verify the rollout"},
		})
	}
	return runCellSweeps(ctx, cells, sum, func(ctx context.Context, _ int, cell oarproducers.AuthCell, sum *CartesianSummary) error {
		recipient := cell.RefusalRecipient()
		texts := map[string]string{}
		for i, stop := range stops {
			obs := h.ObserveRejectedToolOnce(ctx, cell, recipient, fmt.Sprintf("plan/%d", i), toolcontract.ToolUpdateProgress, map[string]any{}, &stop)
			label := fmt.Sprintf("plan/%s/%v/%s", stop.Code, stop.Data, cell.Label)
			if obs.Kind != oarproducers.RefusalDeliveryPolicyRule || obs.Code != stop.Code.String() || obs.Historical == "" {
				return fmt.Errorf("%s: unexpected refusal delivery %+v", label, obs)
			}
			if same, found := texts[obs.Body]; found {
				return fmt.Errorf("%s: refused with the text of %s: %s", label, same, obs.Body)
			}
			texts[obs.Body] = label
			sum.Violations = append(sum.Violations, EvaluateDeliveredRefusalForTest(s, label, obs, cell.Auth, cell.Mode, cell.Posture, nil)...)
		}
		return nil
	})
}
