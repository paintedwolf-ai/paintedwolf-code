package observability

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

func phaseClock(c *testutil.FakeClock) PhaseClock {
	return PhaseClock{Now: c.Now, After: c.After}
}

func newPrepClock() *testutil.FakeClock {
	return testutil.NewFakeClock(time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC))
}

// stalledStates collects the monitor's stall transitions.
func stalledStates(ctx context.Context) (context.Context, <-chan PrepProgressState) {
	ch := make(chan PrepProgressState, 8)
	return WithPrepStateObserver(ctx, func(st PrepProgressState) {
		if st.Stalled {
			ch <- st
		}
	}), ch
}

func awaitStalled(t *testing.T, ch <-chan PrepProgressState) PrepProgressState {
	t.Helper()
	select {
	case st := <-ch:
		return st
	case <-time.After(10 * time.Second):
		t.Fatal("monitor reported no stall")
	}
	return PrepProgressState{}
}

func awaitDone(t *testing.T, ctx context.Context, what string) {
	t.Helper()
	select {
	case <-ctx.Done():
	case <-time.After(10 * time.Second):
		t.Fatal(what)
	}
}

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestPrepProgressMonitorStallsAt30sAndCancelsAt90s(t *testing.T) {
	var buf syncLogBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	clock := newPrepClock()
	baseCtx := WithCallIdentity(t.Context(), CallIdentity{
		SessionID: "sess-stall",
		TurnID:    "turn-stall",
		AttemptID: "att-stall",
		CallID:    "call-stall",
		Role:      CallRoleCoordinator,
	})
	baseCtx, stalled := stalledStates(baseCtx)
	monCtx, mon := BeginPrepProgressMonitorWithClock(baseCtx, PhaseTurnPreparation, phaseClock(clock))
	defer mon.Stop()

	owner := PhaseOwner{JobSeq: 7, CallID: "owner-call-7", Role: CallRoleCoordinator, JoinedJob: "cred-job-7"}
	_, childSpan := BeginBlockingPhase(monCtx, PhaseCredentialWait, owner, nil)
	defer childSpan.End(nil)

	// Heartbeats do not count as progress.
	clock.Advance(5 * time.Second)
	if monCtx.Err() != nil {
		t.Fatalf("monitor canceled early at 5s: %v", context.Cause(monCtx))
	}
	// Unrelated and empty jobs do not count as progress.
	if mon.RecordCumulativeWork("", 5) || mon.RecordCumulativeWork("unrelated-title-job", 5) {
		t.Fatal("work on a job this attempt did not join reset its progress")
	}
	// Restarting an already entered phase does not count as progress.
	mon.enterChild("sp-restart", PhaseCredentialWait, owner)
	mon.exitChild("sp-restart")

	clock.Advance(25 * time.Second)
	if st := awaitStalled(t, stalled); st.Phase != PhaseCredentialWait {
		t.Fatalf("stalled phase = %s, want credential_wait", st.Phase)
	}
	if monCtx.Err() != nil {
		t.Fatalf("monitor canceled at 30s instead of 90s: %v", context.Cause(monCtx))
	}

	clock.AwaitTimers(t, PrepNoProgressCancelTimeout-PrepStallThreshold, 1)
	clock.Advance(PrepNoProgressCancelTimeout - PrepStallThreshold)
	awaitDone(t, monCtx, "monitor did not cancel at 90s")
	cause := context.Cause(monCtx)
	stalledErr, ok := errors.AsType[*LocalPreparationStalledError](cause)
	if !ok || stalledErr == nil || stalledErr.Phase != PhaseCredentialWait || stalledErr.Owner != owner {
		t.Fatalf("cancellation cause = %v", cause)
	}
	mon.Stop()
	childSpan.End(cause)

	var sawStalled, sawCanceled bool
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("invalid json log line: %v", err)
		}
		if rec["phase"] != "credential_wait" || rec["owner_job_seq"] != float64(7) || rec["joined_job_id"] != "cred-job-7" {
			continue
		}
		sawStalled = sawStalled || rec["state"] == string(PhaseStateStalled)
		sawCanceled = sawCanceled || (rec["state"] == string(PhaseStateCanceled) && rec["local_preparation_stalled"] == true)
	}
	if !sawStalled || !sawCanceled {
		t.Fatalf("missing owner-attributed log states: stalled=%v canceled=%v", sawStalled, sawCanceled)
	}
}

func TestPrepProgressMonitorIntermittentProgressAndShorterDeadline(t *testing.T) {
	clock := newPrepClock()
	monCtx, mon := BeginPrepProgressMonitorWithClock(t.Context(), PhaseTurnPreparation, phaseClock(clock))
	defer mon.Stop()

	mon.enterChild("sp-job-1", PhaseCredentialWait, PhaseOwner{JobSeq: 1, JoinedJob: "job-1"})
	// Joined work every 25s keeps the attempt alive past 90s.
	for n := range int64(4) {
		clock.AwaitTimers(t, PrepStallThreshold, 1)
		clock.Advance(25 * time.Second)
		if !mon.RecordCumulativeWork("job-1", n+1) {
			t.Fatal("joined job work was rejected")
		}
	}
	if monCtx.Err() != nil {
		t.Fatalf("progressing attempt was canceled: %v", context.Cause(monCtx))
	}

	// A shorter parent deadline still applies.
	shortCtx := newControllableDeadlineContext(t.Context(), clock.Now().Add(20*time.Millisecond))
	monShortCtx, monShort := BeginPrepProgressMonitorWithClock(shortCtx, PhaseTurnPreparation, phaseClock(clock))
	defer monShort.Stop()
	if monShortCtx.Err() != nil {
		t.Fatalf("monitor canceled before parent deadline expired: %v", monShortCtx.Err())
	}
	shortCtx.expire()
	awaitDone(t, monShortCtx, "shorter parent deadline was not respected")
	if !errors.Is(monShortCtx.Err(), context.DeadlineExceeded) {
		t.Fatalf("got err %v, want DeadlineExceeded", monShortCtx.Err())
	}
}

type controllableDeadlineContext struct {
	context.Context
	deadline time.Time
	done     chan struct{}
	once     sync.Once
	err      atomic.Value
}

func newControllableDeadlineContext(parent context.Context, deadline time.Time) *controllableDeadlineContext {
	return &controllableDeadlineContext{
		Context:  parent,
		deadline: deadline,
		done:     make(chan struct{}),
	}
}

func (c *controllableDeadlineContext) Deadline() (time.Time, bool) { return c.deadline, true }
func (c *controllableDeadlineContext) Done() <-chan struct{}       { return c.done }
func (c *controllableDeadlineContext) Err() error {
	if v := c.err.Load(); v != nil {
		return v.(error)
	}
	return c.Context.Err()
}

func (c *controllableDeadlineContext) expire() {
	c.once.Do(func() {
		c.err.Store(context.DeadlineExceeded)
		close(c.done)
	})
}

func TestPrepProgressMonitorNestedStackUtilityIsolationAndSlowObserver(t *testing.T) {
	clock := newPrepClock()
	observerStarted := make(chan PrepProgressState, 1)
	observerBlock := make(chan struct{})
	observerRelease := sync.OnceFunc(func() { close(observerBlock) })
	defer observerRelease()

	baseCtx := WithCallIdentity(t.Context(), CallIdentity{
		SessionID: "sess-nested",
		CallID:    "coord-call-1",
		Role:      CallRoleCoordinator,
	})
	baseCtx = WithPrepStateObserver(baseCtx, func(st PrepProgressState) {
		if !st.Stalled {
			return
		}
		observerStarted <- st
		// A slow observer must not hold the 90s deadline.
		<-observerBlock
	})

	monCtx, mon := BeginPrepProgressMonitorWithClock(baseCtx, PhaseTurnPreparation, phaseClock(clock))
	defer mon.Stop()

	owner := PhaseOwner{JobSeq: 42, CallID: "owner-42", Role: CallRoleCoordinator, JoinedJob: "parent-job-42"}
	parentCtx, parentSpan := BeginBlockingPhase(monCtx, PhasePolicyScopeResolve, owner, nil)
	defer parentSpan.End(nil)
	_, nestedSpan := BeginBlockingPhase(parentCtx, PhasePolicyIndexBuild, PhaseOwner{}, nil)
	nestedSpan.End(nil)

	// An independent utility call neither masks the parent phase nor counts as its progress.
	utilCtx, _ := WithIndependentCall(context.WithoutCancel(parentCtx), CallRoleUtility, "session_title", "sess-nested")
	utilPhaseCtx, utilSpan := BeginBlockingPhase(utilCtx, PhaseHistoryRead, owner, nil)
	RecordPhaseWork(utilPhaseCtx, 10)
	utilSpan.End(nil)

	clock.Advance(PrepStallThreshold)
	select {
	case st := <-observerStarted:
		if st.Phase != PhasePolicyScopeResolve {
			t.Fatalf("stalled phase = %s, want the restored parent phase", st.Phase)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("expected stall at 30s")
	}

	clock.AwaitTimers(t, PrepNoProgressCancelTimeout-PrepStallThreshold, 1)
	clock.Advance(PrepNoProgressCancelTimeout - PrepStallThreshold)
	awaitDone(t, monCtx, "slow state observer blocked the 90s cancellation")
	stalledErr, ok := errors.AsType[*LocalPreparationStalledError](context.Cause(monCtx))
	if !ok || stalledErr == nil || stalledErr.Phase != PhasePolicyScopeResolve || stalledErr.Owner.JobSeq != 42 {
		t.Fatalf("unexpected 90s cause: %v", context.Cause(monCtx))
	}
}

func TestPrepProgressMonitorCumulativeWorkAndRunnerIsolation(t *testing.T) {
	clock := newPrepClock()
	baseCtx := WithCallIdentity(t.Context(), CallIdentity{
		SessionID: "sess-cum",
		CallID:    "coord-cum-1",
		Role:      CallRoleCoordinator,
	})
	baseCtx, stalled := stalledStates(baseCtx)
	monCtx, mon := BeginPrepProgressMonitorWithClock(baseCtx, PhaseOutboundGate, phaseClock(clock))
	defer mon.Stop()

	job := "credential:p1:r1:9:3"
	_, waitSpan := BeginBlockingPhase(monCtx, PhaseCredentialWait, PhaseOwner{JobSeq: 3, CallID: "bg-owner-3", Role: CallRoleBackground, JoinedJob: job}, nil)
	defer waitSpan.End(nil)

	// A runner detached from the monitor keeps its identity but stays off the phase stack.
	runnerCtx := WithoutPrepProgressMonitor(context.WithoutCancel(monCtx))
	if got := CallIdentityFromContext(runnerCtx).CallID; got != "coord-cum-1" {
		t.Fatalf("runner CallID = %q, want coord-cum-1", got)
	}
	if PrepProgressMonitorFromContext(runnerCtx) != nil {
		t.Fatal("runner context still carries the foreground monitor")
	}
	_, stepSpan := BeginBlockingPhase(runnerCtx, PhaseCredentialStep, PhaseOwner{}, nil)
	defer stepSpan.End(nil)

	if !mon.RecordCumulativeWork(job, 1) {
		t.Fatal("first cumulative unit was rejected")
	}
	for _, rejected := range []struct {
		job   string
		total int64
	}{{job, 1}, {job, 0}, {"credential:p1:r1:9:4", 2}, {"", 2}} {
		if mon.RecordCumulativeWork(rejected.job, rejected.total) {
			t.Fatalf("non-advancing or unrelated work %+v was accepted", rejected)
		}
	}
	for u := int64(2); u <= 6; u++ {
		clock.AwaitTimers(t, PrepStallThreshold, 1)
		clock.Advance(20 * time.Second)
		if !mon.RecordCumulativeWork(job, u) {
			t.Fatalf("cumulative unit %d rejected", u)
		}
	}
	if monCtx.Err() != nil {
		t.Fatalf("monitor canceled despite monotonic cumulative progress: %v", context.Cause(monCtx))
	}

	// A repeated count does not reset the stall clock, and the stall names the
	// foreground wait rather than the detached runner's step.
	if mon.RecordCumulativeWork(job, 6) {
		t.Fatal("repeated count accepted")
	}
	clock.AwaitTimers(t, PrepStallThreshold, 1)
	clock.Advance(PrepStallThreshold)
	if st := awaitStalled(t, stalled); st.Phase != PhaseCredentialWait {
		t.Fatalf("stalled phase = %s, want credential_wait", st.Phase)
	}
}

func TestMonitorContextLivesThroughTransportUntilCallClose(t *testing.T) {
	for _, phase := range []PrepPhase{PhaseTurnPreparation, PhaseOutboundGate} {
		ctx, monitor := BeginPrepProgressMonitorWithClock(t.Context(), phase, phaseClock(newPrepClock()))
		monitor.Stop()
		if err := ctx.Err(); err != nil {
			t.Fatalf("timer stop canceled transport: %v", err)
		}
		monitor.Close()
		if !errors.Is(context.Cause(ctx), context.Canceled) || t.Context().Err() != nil {
			t.Fatal("close must cancel only the call context")
		}
	}
}
