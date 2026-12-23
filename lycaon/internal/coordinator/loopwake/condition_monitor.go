package loopwake

import (
	"context"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/egressclass"
	"github.com/lycaon/lycaon/internal/egressgate"
	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/policycode"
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
	return hasProbeCondition(conditions) || hasConditionKind(conditions, WaitTriggerOutputIdle)
}

func hasProbeCondition(conditions []awaitstore.Condition) bool {
	return hasConditionKind(conditions, WaitTriggerHTTPReady) ||
		hasConditionKind(conditions, WaitTriggerPortReady)
}

func hasConditionKind(conditions []awaitstore.Condition, kind WaitTrigger) bool {
	for _, condition := range conditions {
		if condition.Kind == string(kind) {
			return true
		}
	}
	return false
}

type dueConditionKinds struct {
	probe   bool
	process bool
	idle    bool
}

func monitorConditions(ctx context.Context, loop *WaitSubscriptions, store *awaitstore.Store, lease awaitstore.Lease) {
	defer confine.ForgetEgressAction(lease.SessionID, lease.ToolCallID)
	hasProbe := hasProbeCondition(lease.Conditions)
	hasProcess := hasConditionKind(lease.Conditions, WaitTriggerProcessDone)
	hasIdle := hasConditionKind(lease.Conditions, WaitTriggerOutputIdle)

	now := loop.clock().Now()
	probeDelay := conditionProbeStart
	probeNextAt := now
	processNextAt := now
	idleNextAt := now

	for {
		now = loop.clock().Now()
		due := dueConditionKinds{
			probe:   hasProbe && !now.Before(probeNextAt),
			process: hasProcess && !now.Before(processNextAt),
			idle:    hasIdle && !now.Before(idleNextAt),
		}
		if reconcileWaitConditionsDue(ctx, loop, store, lease, due) {
			return
		}
		now = loop.clock().Now()
		if due.probe {
			probeNextAt = now.Add(probeDelay)
			if probeDelay < conditionProbeMax {
				probeDelay *= 2
				if probeDelay > conditionProbeMax {
					probeDelay = conditionProbeMax
				}
			}
		}
		if due.process {
			processNextAt = now.Add(30 * time.Second)
		}
		if hasIdle {
			if idleDelay, ok := nextOutputIdleDelay(loop, lease); ok {
				idleNextAt = now.Add(idleDelay)
			} else {
				idleNextAt = now.Add(conditionProbeStart)
			}
		}

		var nextWake time.Time
		haveWake := false
		consider := func(t time.Time) {
			if !haveWake || t.Before(nextWake) {
				nextWake = t
				haveWake = true
			}
		}
		if hasProbe {
			consider(probeNextAt)
		}
		if hasProcess {
			consider(processNextAt)
		}
		if hasIdle {
			consider(idleNextAt)
		}
		delay := 30 * time.Second
		if haveWake {
			delay = nextWake.Sub(now)
			if delay < 0 {
				delay = 0
			}
		}
		timerFired := make(chan struct{})
		stopTimer := loop.clock().AfterFunc(delay, func() { close(timerFired) })
		select {
		case <-ctx.Done():
			stopTimer()
			return
		case <-timerFired:
		}
	}
}

// Reconciliation stops only for a terminal lease or a completed settlement.
// Store failures leave the host monitor alive for a later retry.
func reconcileWaitConditions(ctx context.Context, loop *WaitSubscriptions, store *awaitstore.Store, lease awaitstore.Lease) bool {
	return reconcileWaitConditionsDue(ctx, loop, store, lease, dueConditionKinds{probe: true, process: true, idle: true})
}

func reconcileWaitConditionsDue(ctx context.Context, loop *WaitSubscriptions, store *awaitstore.Store, lease awaitstore.Lease, due dueConditionKinds) bool {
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
		var winner awaitstore.Condition
		var terminal bool
		switch condition.Kind {
		case string(WaitTriggerHTTPReady), string(WaitTriggerPortReady):
			if !due.probe {
				continue
			}
			winner, terminal = conditionOutcome(ctx, lease, condition)
		case string(WaitTriggerProcessDone):
			if !due.process || len(condition.Handles) == 0 {
				continue
			}
			winner, terminal = loop.processConditionOutcome(ctx, lease.SessionID, condition)
		case string(WaitTriggerOutputIdle):
			if !due.idle || len(condition.Handles) != 1 {
				continue
			}
			winner, terminal = loop.outputIdleConditionOutcome(lease.SessionID, condition)
		default:
			continue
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
	cmd := confine.EgressCommand{
		SessionID: lease.SessionID, RootSessionID: lease.RootSessionID, ProjectID: lease.ProjectID,
		ProjectDir: lease.ProjectDir, ToolCallID: lease.ToolCallID, Image: "wait",
	}
	requestCtx := egressgate.WithAttribution(ctx, cmd)
	response, err := outboundhttp.Do(requestCtx, outboundhttp.Request{
		Class: egressclass.AgentHTTPRequest, Method: condition.Method, URL: condition.URL,
		Timeout: 2 * time.Second, Redirects: outboundhttp.RedirectNone, DiscardBody: true,
		AllowAddress: loopbackAddressPolicy(lease.LoopbackPorts),
		BeforeHop: func(hopCtx context.Context, hopURL *url.URL) error {
			return egressgate.AwaitHTTPRequest(hopCtx, hopURL, condition.Method)
		},
	})
	if err == nil && response.Status >= condition.StatusMin && response.Status <= condition.StatusMax {
		condition.Outcome = awaitstore.OutcomeSatisfied
		return condition, true
	}
	if _, denied := egressgate.Denied(requestCtx); denied {
		condition.Outcome = awaitstore.OutcomeDenied
		condition.Code = policycode.HttpRequestHostDenied.String()
		return condition, true
	}
	return awaitstore.Condition{}, false
}

func portConditionSatisfied(ctx context.Context, lease awaitstore.Lease, condition awaitstore.Condition) bool {
	if !portCovered(lease.LoopbackPorts, condition.Port) {
		return false
	}
	lookupCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupNetIP(lookupCtx, "ip", condition.Host)
	if err != nil || len(addrs) == 0 {
		return false
	}
	dialer := net.Dialer{Timeout: 500 * time.Millisecond}
	dial := descriptors.Process().Dial(dialer.DialContext)
	for _, addr := range addrs {
		if !addr.IsLoopback() {
			return false
		}
		conn, dialErr := dial(ctx, "tcp", net.JoinHostPort(addr.String(), strconv.Itoa(int(condition.Port))))
		if dialErr == nil {
			_ = conn.Close()
			return true
		}
	}
	return false
}

func loopbackAddressPolicy(ports []uint16) func(netip.Addr, uint16) bool {
	return func(addr netip.Addr, port uint16) bool {
		return addr.IsLoopback() && portCovered(ports, port)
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
