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
)

type fakePrepTimer struct {
	deadline time.Time
	ch       chan time.Time
	fired    bool
}

type fakePrepClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakePrepTimer
	armed  chan struct{}
}

func newFakePrepClock(start time.Time) *fakePrepClock {
	return &fakePrepClock{
		now:   start,
		armed: make(chan struct{}, 32),
	}
}

func (c *fakePrepClock) PhaseClock() PhaseClock {
	return PhaseClock{
		Now: func() time.Time {
			c.mu.Lock()
			defer c.mu.Unlock()
			return c.now
		},
		After: func(d time.Duration) <-chan time.Time {
			c.mu.Lock()
			t := &fakePrepTimer{
				deadline: c.now.Add(d),
				ch:       make(chan time.Time, 1),
			}
			if d <= 0 {
				t.fired = true
				t.ch <- c.now
			} else {
				c.timers = append(c.timers, t)
			}
			c.mu.Unlock()
			select {
			case c.armed <- struct{}{}:
			default:
			}
			return t.ch
		},
	}
}

func (c *fakePrepClock) waitArmed(t *testing.T) {
	t.Helper()
	select {
	case <-c.armed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for fake clock timer registration")
	}
}

func (c *fakePrepClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	for _, t := range c.timers {
		if !t.fired && !t.deadline.After(now) {
			t.fired = true
			t.ch <- now
		}
	}
	c.mu.Unlock()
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

func TestPrepProgressMonitor30sStalledAnd90sCancelWithFakeClock(t *testing.T) {
	var buf syncLogBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	clock := newFakePrepClock(time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC))
	stalledCh := make(chan PrepStallSnapshot, 2)
	baseCtx := WithCallIdentity(t.Context(), CallIdentity{
		SessionID: "sess-a9",
		TurnID:    "turn-a9",
		AttemptID: "att-a9",
		CallID:    "call-a9",
		Role:      CallRoleCoordinator,
		Purpose:   "model_turn",
	})
	baseCtx = WithPrepStallObserver(baseCtx, func(snap PrepStallSnapshot) {
		stalledCh <- snap
	})

	monCtx, mon := BeginPrepProgressMonitorWithClock(baseCtx, "turn_preparation", clock.PhaseClock())
	defer mon.Stop()
	clock.waitArmed(t)

	// Enter a required child with owner info.
	childCtx, childSpan := BeginBlockingPhase(monCtx, "credential_wait", nil,
		"owner_job_seq", uint64(7),
		"owner_call_id", "owner-call-7",
		"owner_role", "coordinator",
		"joined_job_id", "cred-job-7",
	)
	defer childSpan.End(nil)
	clock.waitArmed(t)

	// 5s heartbeat must NOT reset the no-progress clock.
	clock.advance(5 * time.Second)
	if monCtx.Err() != nil {
		t.Fatalf("monitor canceled early at 5s: %v", context.Cause(monCtx))
	}

	// Empty jobID must be rejected and must NOT reset the no-progress clock.
	if RecordPrepWorkUnit(childCtx, "", 5) {
		t.Fatal("empty jobID unexpectedly reset prep progress")
	}

	// Unrelated utility completion must NOT reset the no-progress clock.
	if RecordPrepWorkUnit(childCtx, "unrelated-title-job", 5) {
		t.Fatal("unrelated job completion unexpectedly reset prep progress")
	}

	// Repeated restart of the same phase must NOT reset the no-progress clock.
	mon.EnterChild("sp-restart", "credential_wait", 7, "owner-call-7", "coordinator", "cred-job-7")
	mon.ExitChild("sp-restart")

	// Advance to 30s total without progress -> typed stalled phase surfaced.
	clock.advance(25 * time.Second)
	var snap PrepStallSnapshot
	select {
	case snap = <-stalledCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected stalled snapshot at 30s")
	}
	if snap.Phase != "credential_wait" || snap.OwnerJobSeq != 7 || snap.OwnerCallID != "owner-call-7" || snap.Cancel == nil {
		t.Fatalf("unexpected stalled snapshot: %+v", snap)
	}
	if monCtx.Err() != nil {
		t.Fatalf("monitor canceled at 30s instead of 90s: %v", context.Cause(monCtx))
	}

	// Advance another 60s (90s total without progress) -> retryable local cancel.
	clock.waitArmed(t)
	clock.advance(60 * time.Second)
	select {
	case <-monCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("expected monitor cancellation at 90s")
	}
	cause := context.Cause(monCtx)
	stalledErr, ok := AsLocalPreparationStalled(cause)
	if !ok || !stalledErr.Retryable() || stalledErr.Phase != "credential_wait" || stalledErr.OwnerJobSeq != 7 {
		t.Fatalf("unexpected cancellation cause: %v", cause)
	}
	mon.Stop()
	childSpan.End(cause)

	// Verify structured slog records include waiting, stalled, and canceled without raw paths.
	var sawStalled, sawCanceled bool
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("invalid json log line: %v", err)
		}
		if rec["phase"] == "credential_wait" && rec["state"] == string(PhaseStateStalled) && rec["cancelable"] == true {
			sawStalled = true
		}
		if rec["phase"] == "credential_wait" && rec["state"] == string(PhaseStateCanceled) && rec["local_preparation_stalled"] == true && rec["retryable"] == true {
			sawCanceled = true
		}
	}
	if !sawStalled || !sawCanceled {
		t.Fatalf("missing expected log states: stalled=%v canceled=%v", sawStalled, sawCanceled)
	}
}

func TestPrepProgressMonitorIntermittentProgressAndShorterDeadline(t *testing.T) {
	clock := newFakePrepClock(time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC))
	monCtx, mon := BeginPrepProgressMonitorWithClock(t.Context(), "turn_preparation", clock.PhaseClock())
	defer mon.Stop()
	clock.waitArmed(t)

	mon.EnterChild("sp-job-1", "credential_wait", 1, "owner-1", "coordinator", "job-1")
	// Intermittent completed work units every 25s keep the attempt alive past 90s.
	for range 4 {
		clock.advance(25 * time.Second)
		if !RecordPrepWorkUnit(monCtx, "job-1", 1) {
			t.Fatal("joined job work unit was rejected")
		}
		clock.waitArmed(t)
	}
	if monCtx.Err() != nil {
		t.Fatalf("progressing attempt was canceled: %v", context.Cause(monCtx))
	}

	// Shorter existing parent deadline must be respected without real-time waits.
	shortClock := newFakePrepClock(time.Date(2026, 12, 14, 13, 0, 0, 0, time.UTC))
	shortCtx := newControllableDeadlineContext(t.Context(), shortClock.now.Add(20*time.Millisecond))
	monShortCtx, monShort := BeginPrepProgressMonitorWithClock(shortCtx, "turn_preparation", shortClock.PhaseClock())
	defer monShort.Stop()
	shortClock.waitArmed(t)
	select {
	case <-monShortCtx.Done():
		t.Fatalf("monitor canceled before parent deadline expired: %v", monShortCtx.Err())
	default:
	}
	shortCtx.expire()
	select {
	case <-monShortCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("shorter parent deadline was not respected")
	}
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
	clock := newFakePrepClock(time.Date(2026, 12, 14, 14, 0, 0, 0, time.UTC))
	observerStarted := make(chan struct{})
	observerBlock := make(chan struct{})
	observerRelease := sync.OnceFunc(func() { close(observerBlock) })
	defer observerRelease()

	var observedPhase string
	var observedOwner uint64
	var observedMu sync.Mutex

	baseCtx := WithCallIdentity(t.Context(), CallIdentity{
		SessionID: "sess-nested",
		CallID:    "coord-call-1",
		Role:      CallRoleCoordinator,
	})
	baseCtx = WithPrepStallObserver(baseCtx, func(snap PrepStallSnapshot) {
		observedMu.Lock()
		observedPhase = snap.Phase
		observedOwner = snap.OwnerJobSeq
		observedMu.Unlock()
		close(observerStarted)
		// Deliberately block observer to prove slow observers cannot block the 90s deadline.
		<-observerBlock
	})

	monCtx, mon := BeginPrepProgressMonitorWithClock(baseCtx, "turn_preparation", clock.PhaseClock())
	defer mon.Stop()
	clock.waitArmed(t)

	// Enter parent phase, then nested child that completes quickly.
	parentCtx, parentSpan := BeginBlockingPhase(monCtx, "parent_required_wait", nil,
		"owner_job_seq", uint64(42),
		"owner_call_id", "owner-42",
		"owner_role", "coordinator",
		"joined_job_id", "parent-job-42",
	)
	defer parentSpan.End(nil)
	clock.waitArmed(t)

	_, nestedSpan := BeginBlockingPhase(parentCtx, "nested_helper_step", nil)
	nestedSpan.End(nil)

	// Independent utility derived from parentCtx via WithoutCancel + WithIndependentCall
	// must NOT mask the parent phase or reset the foreground stall clock.
	utilCtx, _ := WithIndependentCall(context.WithoutCancel(parentCtx), CallRoleUtility, "session_title", "sess-nested")
	_, utilSpan := BeginBlockingPhase(utilCtx, "utility_title_phase", nil, "joined_job_id", "parent-job-42")
	if RecordPrepWorkUnit(utilCtx, "parent-job-42", 10) {
		t.Fatal("utility context unexpectedly reset foreground prep progress")
	}
	utilSpan.End(nil)

	// Advance 30s -> parent_required_wait (restored on stack) must be surfaced,
	// not nested_helper_step or utility_title_phase.
	clock.advance(30 * time.Second)
	select {
	case <-observerStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("expected stalled observer at 30s")
	}
	observedMu.Lock()
	gotPhase, gotOwner := observedPhase, observedOwner
	observedMu.Unlock()
	if gotPhase != "parent_required_wait" || gotOwner != 42 {
		t.Fatalf("stalled phase = (%q, owner=%d), want (parent_required_wait, owner=42)", gotPhase, gotOwner)
	}

	// Even while observer is still blocked, advancing another 60s (90s total) must cancel monCtx!
	clock.waitArmed(t)
	clock.advance(60 * time.Second)
	select {
	case <-monCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("slow stall observer blocked 90s cancellation deadline")
	}
	stalledErr, ok := AsLocalPreparationStalled(context.Cause(monCtx))
	if !ok || stalledErr.Phase != "parent_required_wait" || stalledErr.OwnerJobSeq != 42 {
		t.Fatalf("unexpected 90s cause: %v", context.Cause(monCtx))
	}
}

func TestPrepProgressMonitorCumulativeWorkAndRunnerIsolation(t *testing.T) {
	clock := newFakePrepClock(time.Date(2026, 12, 14, 17, 0, 0, 0, time.UTC))
	baseCtx := WithCallIdentity(t.Context(), CallIdentity{
		SessionID: "sess-cum",
		CallID:    "coord-cum-1",
		Role:      CallRoleCoordinator,
	})
	stalledCh := make(chan PrepStallSnapshot, 2)
	baseCtx = WithPrepStallObserver(baseCtx, func(snap PrepStallSnapshot) {
		stalledCh <- snap
	})
	monCtx, mon := BeginPrepProgressMonitorWithClock(baseCtx, "outbound_gate", clock.PhaseClock())
	defer mon.Stop()
	clock.waitArmed(t)

	_, waitSpan := BeginBlockingPhase(monCtx, "credential_wait", nil,
		"owner_job_seq", uint64(3),
		"owner_call_id", "bg-owner-3",
		"owner_role", "background",
		"joined_job_id", "credential:p1:r1:9:3",
	)
	defer waitSpan.End(nil)
	clock.waitArmed(t)

	// Independent runner derived with WithoutPrepProgressMonitor keeps CallIdentity
	// but does not push onto the foreground monitor's phase stack.
	runnerCtx := WithoutPrepProgressMonitor(context.WithoutCancel(monCtx))
	if got := CallIdentityFromContext(runnerCtx).CallID; got != "coord-cum-1" {
		t.Fatalf("runner CallID = %q, want coord-cum-1", got)
	}
	if PrepProgressMonitorFromContext(runnerCtx) != nil {
		t.Fatal("runner context still carries foreground PrepProgressMonitor")
	}
	_, stepSpan := BeginBlockingPhase(runnerCtx, "credential_step", nil)
	defer stepSpan.End(nil)

	// Monotonic cumulative progress advances; duplicate/lower/unrelated/empty reports do not.
	if !mon.RecordCumulativeWork("credential:p1:r1:9:3", 1) {
		t.Fatal("first cumulative unit was rejected")
	}
	if mon.RecordCumulativeWork("credential:p1:r1:9:3", 1) {
		t.Fatal("duplicate cumulative unit unexpectedly accepted")
	}
	if mon.RecordCumulativeWork("credential:p1:r1:9:3", 0) {
		t.Fatal("zero cumulative unit unexpectedly accepted")
	}
	if mon.RecordCumulativeWork("credential:p1:r1:9:4", 2) {
		t.Fatal("unrelated job cumulative unit unexpectedly accepted")
	}
	if mon.RecordCumulativeWork("", 2) {
		t.Fatal("empty job cumulative unit unexpectedly accepted")
	}

	// Advancing 20s + recording cumulative unit 2..6 keeps attempt alive beyond 90s.
	for u := int64(2); u <= 6; u++ {
		clock.waitArmed(t)
		clock.advance(20 * time.Second)
		if !mon.RecordCumulativeWork("credential:p1:r1:9:3", u) {
			t.Fatalf("cumulative unit %d rejected", u)
		}
	}
	if monCtx.Err() != nil {
		t.Fatalf("monitor canceled despite monotonic cumulative progress: %v", context.Cause(monCtx))
	}

	// Duplicate count 6 does not reset the 30s stall timer; stalled phase must
	// still be credential_wait (not credential_step).
	if mon.RecordCumulativeWork("credential:p1:r1:9:3", 6) {
		t.Fatal("duplicate unit 6 unexpectedly accepted")
	}
	clock.waitArmed(t)
	clock.advance(30 * time.Second)
	select {
	case snap := <-stalledCh:
		if snap.Phase != "credential_wait" || snap.JoinedJobID != "credential:p1:r1:9:3" || snap.OwnerJobSeq != 3 || snap.OwnerRole != "background" {
			t.Fatalf("stalled snapshot = %+v", snap)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected stalled snapshot at 30s after duplicate cumulative count")
	}
}
