package workspace

import "slices"

// Actions lists what a person can do with a proposal in this state. A caller
// who may do less is offered less.
func (s ReviewState) Actions() []ReviewAction {
	switch s {
	case ReviewReady:
		return []ReviewAction{ActionInspect, ActionApply, ActionCancel}
	case ReviewApplying, ReviewPartial:
		return []ReviewAction{ActionReconcile}
	case ReviewAwaitingApproval:
		return []ReviewAction{ActionAuthorize, ActionDecline}
	case ReviewPending, ReviewRefused, ReviewCanceled, ReviewApplied, ReviewFailed, ReviewAuthorized, ReviewDeclined:
	}
	return nil
}

// Offers reports whether a proposal in this state accepts an action.
func (s ReviewState) Offers(action ReviewAction) bool { return slices.Contains(s.Actions(), action) }

// Operation is what the proposal would do to the source.
func (item Review) Operation() ReviewOperation {
	if item.Intent.Rename == nil {
		return OperationRetarget
	}
	return OperationRename
}
