package progress

import (
	"reflect"
	"slices"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/policycode"
)

// checkPlan refuses a plan that a turn on the surface may not leave, however it
// was written.
func checkPlan(surface string, before []Row, next plan) error {
	if surfacecatalog.ExecutionMode(surface) == surfacecatalog.ExecutionModeWrapup && !onlyCloses(before, next.rows) {
		return &MutationRejection{Code: policycode.ProgressSynthesisReconcileOnly, Data: map[string]any{}}
	}
	return checkPlanShape(before, next.rows)
}

// onlyCloses reports whether after is before with items set to done or na.
func onlyCloses(before, after []Row) bool {
	return slices.EqualFunc(before, after, func(was, now Row) bool {
		closed := now.State == ProgressStateDone || now.State == ProgressStateNA
		return now.ID == was.ID && now.Label == was.Label &&
			(closed || now.State == was.State && reflect.DeepEqual(now.Verification, was.Verification))
	})
}

func checkPlanShape(before, after []Row) error {
	// An item that was given up stays in the plan, so it takes no room.
	kept := 0
	for _, r := range after {
		if r.State != ProgressStateNA {
			kept++
		}
	}
	if kept > MaxAuthorProgressRows {
		return &MutationRejection{
			Code: policycode.ProgressTooManyRows,
			Data: map[string]any{"row_count": kept, "max_rows": MaxAuthorProgressRows},
		}
	}
	if len(before) == 0 && len(after) > 0 && OpenStepCount(after) == 0 {
		return &MutationRejection{Code: policycode.ProgressNoOpenStep, Data: map[string]any{}}
	}
	if label, found := FirstPendingAfterOptional(after); found {
		return &MutationRejection{
			Code: policycode.ProgressPendingAfterOptional,
			Data: map[string]any{"label": PreviewLabel(label)},
		}
	}
	return nil
}
