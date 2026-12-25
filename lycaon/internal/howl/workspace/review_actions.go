package workspace

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// Actions lists what a person can do with a proposal in this state. A caller
// who may do less is offered less.
func (s ReviewState) Actions() []ReviewAction {
	switch s {
	case ReviewPending:
		return ReviewActionPendingValues()
	case ReviewReady:
		return ReviewActionReadyValues()
	case ReviewApplying, ReviewUnconfirmed:
		return ReviewActionUnsettledValues()
	case ReviewAwaitingApproval:
		return ReviewActionAwaitingApprovalValues()
	case ReviewRefused, ReviewCanceled, ReviewApplied, ReviewPartial, ReviewFailed, ReviewAuthorized, ReviewDeclined:
	}
	return nil
}

// Offers reports whether a proposal in this state accepts an action.
func (s ReviewState) Offers(action ReviewAction) bool { return slices.Contains(s.Actions(), action) }

// ofSource reports whether a proposal for source files can be in this state for
// this reason. The other states belong to SQL commands.
func (s ReviewState) ofSource(reason relation.ReviewReason) bool {
	raw := string(reason)
	switch s {
	case ReviewPending, ReviewReady, ReviewCanceled, ReviewApplying, ReviewApplied:
		return reason == ""
	case ReviewPartial:
		return reason == "" || raw == "apply_failed"
	case ReviewUnconfirmed:
		return reason == relation.ReasonInspectSourceLedger
	case ReviewFailed:
		return reason == relation.ReasonCannotValidateSource ||
			reason == relation.ReasonSourceChanged ||
			reason == relation.ReasonNoPublication ||
			strings.HasPrefix(raw, "stale_source:") ||
			raw == "apply_failed" || raw == "apply_busy" || raw == "apply_unavailable" || raw == "quota_exceeded" || raw == "interrupted"
	case ReviewRefused:
		if reason == relation.ReasonSourceChanged || strings.HasPrefix(raw, "stale_source:") || strings.HasPrefix(raw, "plan_already_") || raw == "missing_file" || raw == "apply_unavailable" || raw == "invalid_plan" {
			return true
		}
		return slices.Contains(relation.AllReviewReasonValues(), reason) && !ReviewUnconfirmed.ofSource(reason) && !ReviewFailed.ofSource(reason)
	case ReviewAwaitingApproval, ReviewAuthorized, ReviewDeclined:
	}
	return false
}

// Operation is what the proposal would do to the source.
func (item Review) Operation() ReviewOperation {
	if len(item.Intent.Rename) == 0 {
		return OperationRetarget
	}
	return OperationRename
}

// publish records what became of each file and reports whether that settles
// the proposal's state. It does not when no file was saved.
func (item *Review) publish(results []FileResult) bool {
	saved, unknown := 0, 0
	for _, result := range results {
		switch result {
		case FileSaved:
			saved++
		case FileNotSaved:
		case FileUnknown:
			unknown++
		}
	}
	item.Reason, item.Results = "", nil
	switch {
	case unknown > 0:
		item.State, item.Reason, item.Results = ReviewUnconfirmed, relation.ReasonInspectSourceLedger, results
	case saved == 0:
		return false
	case saved < len(results):
		item.State, item.Results = ReviewPartial, results
	default:
		item.State = ReviewApplied
	}
	return true
}

// Outcome is what became of one file of a proposal.
type Outcome struct {
	Path   string
	Result FileResult
}

// Outcomes lists what became of each file, when not all of them were saved.
func (item Review) Outcomes() []Outcome {
	if len(item.Results) == 0 {
		return nil
	}
	var outcomes []Outcome
	for _, h := range item.Preview.Hunks {
		if n := len(outcomes); (n == 0 || outcomes[n-1].Path != h.Path) && n < len(item.Results) {
			outcomes = append(outcomes, Outcome{h.Path, item.Results[n]})
		}
	}
	return outcomes
}
