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
	if reportTurn {
		if change, label := beyondClosing(before, after); change != "" {
			return &MutationRejection{
				Code: policycode.ProgressSynthesisReconcileOnly,
				Data: map[string]any{
					"label":                   PreviewLabel(label),
					string(PlanItemAdded):     change == PlanItemAdded,
					string(PlanItemRemoved):   change == PlanItemRemoved,
					string(PlanItemMoved):     change == PlanItemMoved,
					string(PlanItemRelabeled): change == PlanItemRelabeled,
					string(PlanItemReopened):  change == PlanItemReopened,
					string(PlanCheckChanged):  change == PlanCheckChanged,
				},
			}
		}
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

// PlanChange names, as a fact of the refusal, what a change does beyond closing
// items.
type PlanChange string

// The report turn takes none of these.
const (
	PlanItemAdded     PlanChange = "plan_item_added"
	PlanItemRemoved   PlanChange = "plan_item_removed"
	PlanItemMoved     PlanChange = "plan_item_moved"
	PlanItemRelabeled PlanChange = "plan_item_relabeled"
	PlanItemReopened  PlanChange = "plan_item_reopened"
	PlanCheckChanged  PlanChange = "plan_check_changed"
)

// beyondClosing returns the first change from before to after other than setting
// an item to done or na, with the label of its item. An item may bring its check
// when it closes, and keeps it afterwards.
func beyondClosing(before, after []Row) (PlanChange, string) {
	byID := func(rows []Row, id string) int {
		return slices.IndexFunc(rows, func(r Row) bool { return r.ID == id })
	}
	for _, now := range after {
		if byID(before, now.ID) < 0 {
			return PlanItemAdded, now.Label
		}
	}
	for _, was := range before {
		if byID(after, was.ID) < 0 {
			return PlanItemRemoved, was.Label
		}
	}
	for i, now := range after {
		was := before[byID(before, now.ID)]
		if now.State == ProgressStateNA {
			was.skipCheck()
		}
		closed := now.State == ProgressStateDone || now.State == ProgressStateNA
		switch {
		case before[i].ID != now.ID:
			return PlanItemMoved, now.Label
		case now.Label != was.Label:
			return PlanItemRelabeled, was.Label
		case now.State != was.State && !closed:
			return PlanItemReopened, now.Label
		case now.State == was.State && !reflect.DeepEqual(now.Verification, was.Verification):
			return PlanCheckChanged, now.Label
		}
	}
	return "", ""
}
