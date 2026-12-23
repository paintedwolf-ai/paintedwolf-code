package loopwake

import (
	"context"
	"log/slog"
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

// monitorConditions reads the wait's process state once and probes outside
// servers until one answers. A completion published before the wait was armed is
// found by that read; a later one wakes the wait itself, so nothing reads
// process state again.
func monitorConditions(ctx context.Context, loop *WaitSubscriptions, store *awaitstore.Store, lease awaitstore.Lease) {
	defer confine.ForgetEgressAction(lease.SessionID, lease.ToolCallID)
	delay := conditionProbeStart
	for {
		done, err := reconcileWaitConditions(ctx, loop, store, lease)
		if err != nil {
			slog.WarnContext(ctx, "wait condition check failed", "session_id", lease.SessionID, "lease_id", lease.ID, "error", err)
		}
		if done || err == nil && !hasActiveCondition(lease.Conditions) {
			return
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

// reconcileWaitConditions reports whether the wait has ended, settling it when a
// condition already holds. An error means the store gave no answer.
func reconcileWaitConditions(ctx context.Context, loop *WaitSubscriptions, store *awaitstore.Store, lease awaitstore.Lease) (bool, error) {
	if ctx.Err() != nil {
		return true, nil
	}
	active, ok, err := store.ForSession(ctx, lease.SessionID)
	if err != nil {
		return false, err
	}
	if !ok || active.ID != lease.ID || waitDeadlineExpired(loop, lease) {
		return true, nil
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
			return true, nil
		}
		_, err := loop.resolveLease(ctx, store, lease, winner)
		return err == nil, err
	}
	return false, nil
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
