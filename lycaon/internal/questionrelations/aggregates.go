package questionrelations

// TaskChild is one child task's state and outcome for aggregate evaluation.
type TaskChild struct {
	State   TaskState
	Outcome TaskOutcome
}

// TaskAggregateResult is the computed state and outcome of an aggregate task.
type TaskAggregateResult struct {
	State      TaskState
	Outcome    TaskOutcome
	Incomplete bool
}

// AggregateTasks computes a parent task's state and outcome from its children.
// If childReadIncomplete is true, the aggregate is incomplete and never reports
// done.
func AggregateTasks(children []TaskChild, childReadIncomplete bool) TaskAggregateResult {
	if childReadIncomplete {
		return TaskAggregateResult{State: TaskRunning, Incomplete: true}
	}
	if len(children) == 0 {
		return TaskAggregateResult{State: TaskQueued}
	}
	allDone := true
	precedence := TaskOutcomePrecedence()
	worstRank := len(precedence)
	var worstOutcome TaskOutcome
	for _, ch := range children {
		if ch.State != TaskDone {
			allDone = false
			continue
		}
		rank := taskOutcomeRank(ch.Outcome)
		if rank < worstRank {
			worstRank = rank
			worstOutcome = ch.Outcome
		}
	}
	if !allDone {
		return TaskAggregateResult{State: TaskRunning}
	}
	return TaskAggregateResult{State: TaskDone, Outcome: worstOutcome}
}

func taskOutcomeRank(o TaskOutcome) int {
	for i, candidate := range TaskOutcomePrecedence() {
		if candidate == o {
			return i
		}
	}
	return 0 // Unknown outcome treated conservatively as worst.
}

// RequirementAggregateResult is the computed state and reason of an aggregate
// requirement parent.
type RequirementAggregateResult struct {
	State      RequirementState
	Reason     string
	Incomplete bool
}

// AggregateRequirements computes an aggregate requirement's state and reason
// from its children using the precedence blocked > unknown > open > met,
// ignoring void children. A parent with no remaining children is open with
// emptyReason (e.g. "no_items"), never met or unknown. An incomplete child read
// makes the parent incomplete and never reports met.
func AggregateRequirements(children []RequirementState, emptyReason string, childReadIncomplete bool) RequirementAggregateResult {
	if childReadIncomplete {
		return RequirementAggregateResult{
			State:      ReqUnknown,
			Reason:     "child_unknown",
			Incomplete: true,
		}
	}
	remaining := 0
	worstRank := len(RequirementStatePrecedence())
	var worst RequirementState
	for _, st := range children {
		if st == ReqVoid {
			continue
		}
		remaining++
		rank := requirementStateRank(st)
		if rank < worstRank {
			worstRank = rank
			worst = st
		}
	}
	if remaining == 0 {
		if emptyReason == "" {
			emptyReason = "no_items"
		}
		return RequirementAggregateResult{State: ReqOpen, Reason: emptyReason}
	}
	switch worst {
	case ReqBlocked:
		return RequirementAggregateResult{State: ReqBlocked, Reason: "child_blocked"}
	case ReqUnknown:
		return RequirementAggregateResult{State: ReqUnknown, Reason: "child_unknown"}
	case ReqOpen:
		return RequirementAggregateResult{State: ReqOpen, Reason: "child_open"}
	case ReqMet:
		return RequirementAggregateResult{State: ReqMet, Reason: ""}
	default:
		return RequirementAggregateResult{State: ReqUnknown, Reason: "child_unknown"}
	}
}

func requirementStateRank(st RequirementState) int {
	for i, candidate := range RequirementStatePrecedence() {
		if candidate == st {
			return i
		}
	}
	return 1 // Treat unexpected states as unknown.
}
