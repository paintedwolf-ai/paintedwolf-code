package workflows

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workflow/blueprintfiles"
)

// PlanSettlement settles all plans of a call's project, because a command can
// read any of them. A call that a move still stops is refused with its facts.
func PlanSettlement(plans blueprintfiles.Settler) toolexecution.PlanSettlement {
	return func(ctx context.Context, projectID string) error {
		err := plans.Settle(ctx, projectID)
		var unfinished *blueprint.UnfinishedMoveError
		if !errors.As(err, &unfinished) {
			return err
		}
		return &toolrejection.ToolReject{
			Code: policycode.PlanMoveUnfinished,
			Data: map[string]any{
				"plan_path":          unfinished.To,
				"plan_expected_path": unfinished.From,
				"plan_path_occupied": unfinished.Occupied,
				"reason":             unfinished.Cause.Error(),
			},
		}
	}
}
