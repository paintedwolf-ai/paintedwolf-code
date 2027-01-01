package loopwake

import (
	"context"
	"log/slog"
	"slices"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/readiness"
)

const (
	conditionProbeStart = 250 * time.Millisecond
	conditionProbeMax   = 2 * time.Second
)

func startConditionMonitor(ctx context.Context, loop *WaitSubscriptions, store *awaitstore.Store, lease awaitstore.Lease) {
	if loop == nil || loop.Waits == nil || store == nil || (!hasActiveCondition(lease.Conditions) && !hasConditionKind(lease.Conditions, WaitTriggerProcessDone)) {
		return
	}
	ctx, finish, err := loop.Waits.timerWork.Begin(ctx)
	if err != nil {
		return
	}
	go func() {
		defer finish()
		monitorConditions(ctx, loop, store, lease)
	}()
}

func hasActiveCondition(conditions []awaitstore.Condition) bool {
	return hasConditionKind(conditions, WaitTriggerHTTPReady) || hasConditionKind(conditions, WaitTriggerPortReady)
}

func hasConditionKind(conditions []awaitstore.Condition, kind WaitTrigger) bool {
	for _, condition := range conditions {
		if condition.Kind == string(kind) {
			return true
		}
	}
	return false
}

func monitorConditions(ctx context.Context, loop *WaitSubscriptions, store *awaitstore.Store, lease awaitstore.Lease) {
	defer confine.ForgetEgressAction(lease.SessionID, lease.ToolCallID)
	delay := conditionProbeStart
	for {
		if reconcileWaitConditions(ctx, loop, store, lease) {
			return
		}
		// Read command state once after registration to close the race with
		// completion. Later completions arrive through the process wake.
		if !hasActiveCondition(lease.Conditions) {
			return
		}
		if hasConditionKind(lease.Conditions, WaitTriggerProcessDone) {
			lease.Conditions = slices.DeleteFunc(slices.Clone(lease.Conditions), func(c awaitstore.Condition) bool {
				return c.Kind == string(WaitTriggerProcessDone)
			})
		}
		timerFired := make(chan struct{})
		stopTimer := loop.clock().AfterFunc(delay, func() { close(timerFired) })
		select {
		case <-ctx.Done():
			stopTimer()
			return
		case <-timerFired:
		}
		if delay < conditionProbeMax {
			delay *= 2
			if delay > conditionProbeMax {
				delay = conditionProbeMax
			}
		}
	}
}

// The store owns the winner. A failed read cannot authorize a network probe,
// but the host can still record an observed command end against its lease ID.
func reconcileWaitConditions(ctx context.Context, loop *WaitSubscriptions, store *awaitstore.Store, lease awaitstore.Lease) bool {
	if ctx.Err() != nil {
		return true
	}
	active, ok, err := store.ForSession(ctx, lease.SessionID)
	if err != nil {
		slog.WarnContext(ctx, "could not read a wait before checking its conditions",
			"component", loopLogComponent, "session_id", lease.SessionID, "lease_id", lease.ID, "error", err)
	} else if !ok || active.ID != lease.ID {
		return true
	}
	if waitDeadlineExpired(loop, lease) {
		return true
	}
	for _, condition := range lease.Conditions {
		var winner awaitstore.Condition
		var terminal bool
		if condition.Kind == string(WaitTriggerProcessDone) && len(condition.Handles) > 0 {
			winner, terminal = loop.processConditionOutcome(ctx, lease.SessionID, condition)
		} else if err == nil {
			winner, terminal = conditionOutcome(ctx, lease, condition)
		}
		if !terminal {
			continue
		}
		if waitDeadlineExpired(loop, lease) {
			return true
		}
		loop.end(ctx, &waitEnding{lease: lease, status: "resolved", winner: winner, settled: func(ctx context.Context, answer waitAnswer) {
			if answer.won {
				loop.resumeResolvedLease(ctx, lease, winner)
			}
		}})
		return true
	}
	return false
}

func waitDeadlineExpired(loop *WaitSubscriptions, lease awaitstore.Lease) bool {
	return !lease.Deadline.IsZero() && !loop.clock().Now().Before(lease.Deadline)
}

func conditionOutcome(ctx context.Context, lease awaitstore.Lease, condition awaitstore.Condition) (awaitstore.Condition, bool) {
	switch WaitTrigger(condition.Kind) {
	case WaitTriggerHTTPReady:
		return httpConditionOutcome(ctx, lease, condition)
	case WaitTriggerPortReady:
		if portConditionSatisfied(ctx, lease, condition) {
			condition.Outcome = awaitstore.OutcomeSatisfied
			return condition, true
		}
	default:
	}
	return awaitstore.Condition{}, false
}

func httpConditionOutcome(ctx context.Context, lease awaitstore.Lease, condition awaitstore.Condition) (awaitstore.Condition, bool) {
	result := readiness.HTTP(ctx, leaseAccess(lease), condition.Method, condition.URL)
	switch result.Verdict {
	case readiness.Answered:
		if result.Status < condition.StatusMin || result.Status > condition.StatusMax {
			return awaitstore.Condition{}, false
		}
		condition.Outcome = awaitstore.OutcomeSatisfied
	case readiness.HostDenied:
		condition.Outcome = awaitstore.OutcomeDenied
		condition.Code = policycode.HttpRequestHostDenied.String()
	case readiness.Unknown, readiness.Silent, readiness.OutOfReach:
		return awaitstore.Condition{}, false
	}
	return condition, true
}

func portConditionSatisfied(ctx context.Context, lease awaitstore.Lease, condition awaitstore.Condition) bool {
	return readiness.TCP(ctx, leaseAccess(lease), condition.Host, condition.Port).Verdict == readiness.Answered
}

func leaseAccess(lease awaitstore.Lease) readiness.Access {
	return readiness.Access{
		Command: confine.EgressCommand{
			SessionID: lease.SessionID, RootSessionID: lease.RootSessionID, ProjectID: lease.ProjectID,
			ProjectDir: lease.ProjectDir, ToolCallID: lease.ToolCallID, Image: "wait",
		},
		Loopback: func(port uint16) bool { return slices.Contains(lease.LoopbackPorts, port) },
	}
}
