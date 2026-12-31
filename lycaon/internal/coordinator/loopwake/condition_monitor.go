package loopwake

import (
	"context"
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
	if loop == nil || store == nil || (!hasActiveCondition(lease.Conditions) && !hasConditionKind(lease.Conditions, WaitTriggerProcessDone)) {
		return
	}
	go monitorConditions(ctx, loop, store, lease)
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
		if !hasActiveCondition(lease.Conditions) {
			delay = 30 * time.Second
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

// Reconciliation stops only for a terminal lease or a completed settlement.
// Store failures leave the host monitor alive for a later retry.
func reconcileWaitConditions(ctx context.Context, loop *WaitSubscriptions, store *awaitstore.Store, lease awaitstore.Lease) bool {
	if ctx.Err() != nil {
		return true
	}
	active, ok, err := store.ForSession(ctx, lease.SessionID)
	if err != nil {
		return false
	}
	if !ok || active.ID != lease.ID || waitDeadlineExpired(loop, lease) {
		return true
	}
	for _, condition := range lease.Conditions {
		winner, terminal := conditionOutcome(ctx, lease, condition)
		if condition.Kind == string(WaitTriggerProcessDone) && len(condition.Handles) > 0 {
			winner, terminal = loop.processConditionOutcome(ctx, lease.SessionID, condition)
		}
		if !terminal {
			continue
		}
		if waitDeadlineExpired(loop, lease) {
			return true
		}
		_, err := loop.resolveLease(ctx, store, lease, winner)
		return err == nil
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
		Loopback: func(port uint16) bool { return portCovered(lease.LoopbackPorts, port) },
	}
}

func portCovered(ports []uint16, port uint16) bool {
	for _, allowed := range ports {
		if allowed == port {
			return true
		}
	}
	return false
}
