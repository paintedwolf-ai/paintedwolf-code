package progress

import (
	"reflect"
	"slices"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/policycode"
)

// OnReportTurn reports whether a turn on the surface writes the final report. It
// reads the surface catalog, so it is asked before a transaction.
func OnReportTurn(surface string) bool {
	return surfacecatalog.ExecutionMode(surface) == surfacecatalog.ExecutionModeWrapup
}

// checkPlan refuses a plan that a turn may not leave, however it was written.
// The report turn may only close items.
func checkPlan(reportTurn bool, before, after []Row) error {
	if reportTurn && !onlyCloses(before, after) {
		return &MutationRejection{Code: policycode.ProgressSynthesisReconcileOnly, Data: map[string]any{}}
	}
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

// onlyCloses reports whether after is before with items set to done or na. An
// item may bring its check when it closes, and keeps it afterwards.
func onlyCloses(before, after []Row) bool {
	return slices.EqualFunc(before, after, func(was, now Row) bool {
		closed := now.State == ProgressStateDone || now.State == ProgressStateNA
		if now.State == ProgressStateNA {
			was.skipCheck()
		}
		return now.ID == was.ID && now.Label == was.Label &&
			(closed && now.State != was.State || now.State == was.State && reflect.DeepEqual(now.Verification, was.Verification))
	})
}
