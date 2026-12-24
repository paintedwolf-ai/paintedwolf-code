package workspace

import (
	"slices"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// Actions lists what a person can do with a proposal in this state. A caller
// who may do less is offered less.
func (s ReviewState) Actions() []ReviewAction {
	switch s {
	case ReviewReady:
		return ReviewActionReadyValues()
	case ReviewApplying, ReviewPartial:
		return ReviewActionUnsettledValues()
	case ReviewAwaitingApproval:
		return ReviewActionAwaitingApprovalValues()
	case ReviewPending, ReviewRefused, ReviewCanceled, ReviewApplied, ReviewFailed, ReviewAuthorized, ReviewDeclined:
	}
	return nil
}

// Offers reports whether a proposal in this state accepts an action.
func (s ReviewState) Offers(action ReviewAction) bool { return slices.Contains(s.Actions(), action) }

// ofSource reports whether a proposal for source files can be in this state for
// this reason. The other states belong to SQL commands.
func (s ReviewState) ofSource(reason relation.ReviewReason) bool {
	switch s {
	case ReviewPending, ReviewReady, ReviewCanceled, ReviewApplying, ReviewApplied:
		return reason == ""
	case ReviewPartial:
		return reason == relation.ReasonInspectSourceLedger
	case ReviewFailed:
		return reason == relation.ReasonCannotValidateSource || reason == relation.ReasonSourceChanged || reason == relation.ReasonNoPublication
	case ReviewRefused:
		return slices.Contains(relation.AllReviewReasonValues(), reason) && !ReviewPartial.ofSource(reason) && !ReviewFailed.ofSource(reason)
	case ReviewAwaitingApproval, ReviewAuthorized, ReviewDeclined:
	}
	return false
}

// Operation is what the proposal would do to the source.
func (item Review) Operation() ReviewOperation {
	if item.Intent.Rename == nil {
		return OperationRetarget
	}
	return OperationRename
}
