package loopwake

import (
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/watch"
)

func triggersFromConditions(conditions []awaitstore.Condition) ([]WaitTrigger, []string) {
	triggers := make([]WaitTrigger, 0, len(conditions)+1)
	for _, condition := range conditions {
		if condition.Kind == watch.ConditionWatchMatch {
			continue
		}
		triggers = append(triggers, WaitTrigger(condition.Kind))
	}
	return ensureTimerBackstop(triggers), conditionTargets(conditions, WaitTriggerProcessDone).filter()
}

// An unfiltered alternative accepts every event. Keep the named alternatives
// for validation and the direct check of commands that have already finished.
type waitTargets struct {
	named []string
	any   bool
}

func conditionTargets(conditions []awaitstore.Condition, trigger WaitTrigger) waitTargets {
	var targets waitTargets
	for _, condition := range conditions {
		if condition.Kind != string(trigger) {
			continue
		}
		if len(condition.Handles) == 0 {
			targets.any = true
		}
		targets.named = append(targets.named, condition.Handles...)
	}
	targets.named = normalizeProcessHandles(targets.named)
	return targets
}

func (targets waitTargets) filter() []string {
	if targets.any {
		return nil
	}
	return targets.named
}

func cloneConditions(conditions []awaitstore.Condition) []awaitstore.Condition {
	if len(conditions) == 0 {
		return nil
	}
	out := make([]awaitstore.Condition, len(conditions))
	for i, c := range conditions {
		c.Handles = append([]string(nil), c.Handles...)
		out[i] = c
	}
	return out
}

func hasUnscopedProcessCondition(conditions []awaitstore.Condition) bool {
	for _, c := range conditions {
		if c.Kind == string(WaitTriggerProcessDone) && len(c.Handles) == 0 {
			return true
		}
	}
	return false
}
