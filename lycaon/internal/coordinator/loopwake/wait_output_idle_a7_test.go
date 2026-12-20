package loopwake

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
)

func TestOutputIdleConditionValidationAndSchemaProjection(t *testing.T) {
	invalidCases := []struct {
		name string
		cond map[string]any
	}{
		{"missing handles", map[string]any{"kind": "output_idle", "idle_ms": 100}},
		{"empty handles", map[string]any{"kind": "output_idle", "handles": []any{}, "idle_ms": 100}},
		{"two handles", map[string]any{"kind": "output_idle", "handles": []any{"h1", "h2"}, "idle_ms": 100}},
		{"missing idle_ms", map[string]any{"kind": "output_idle", "handles": []any{"h1"}}},
		{"zero idle_ms", map[string]any{"kind": "output_idle", "handles": []any{"h1"}, "idle_ms": 0}},
		{"negative idle_ms", map[string]any{"kind": "output_idle", "handles": []any{"h1"}, "idle_ms": -5}},
		{"over max idle_ms", map[string]any{"kind": "output_idle", "handles": []any{"h1"}, "idle_ms": 30001}},
		{"fractional idle_ms", map[string]any{"kind": "output_idle", "handles": []any{"h1"}, "idle_ms": 12.5}},
		{"string idle_ms", map[string]any{"kind": "output_idle", "handles": []any{"h1"}, "idle_ms": "100"}},
		{"unknown field", map[string]any{"kind": "output_idle", "handles": []any{"h1"}, "idle_ms": 100, "extra": true}},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := resolveConditions([]any{tc.cond}); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}

	// Valid boundary values: 1 and 30000.
	for _, ms := range []int{1, 30000} {
		sub, err := resolveConditions([]any{
			map[string]any{"kind": "output_idle", "handles": []any{"job-1"}, "idle_ms": ms},
		})
		testutil.FailErr(t, "valid output_idle", err)
		if len(sub.Conditions) != 1 || sub.Conditions[0].Kind != "output_idle" || sub.Conditions[0].IdleMS != ms {
			t.Fatalf("unexpected parsed condition: %+v", sub.Conditions)
		}
	}

	// Schema projection strips idle_ms when output_idle is disallowed.
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"conditions": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"kind":    map[string]any{"type": "string", "enum": []any{"process_done", "output_idle", "http_ready"}},
						"idle_ms": map[string]any{"type": "integer", "minimum": 1, "maximum": 30000},
					},
				},
			},
		},
	}
	pruned := toolschema.PruneWaitConditionSchema(schema, []string{"http_ready"})
	conds := pruned["properties"].(map[string]any)["conditions"].(map[string]any)
	itemProps := conds["items"].(map[string]any)["properties"].(map[string]any)
	if _, exists := itemProps["idle_ms"]; exists {
		t.Fatal("expected idle_ms to be pruned when output_idle is not allowed")
	}
	kept := toolschema.PruneWaitConditionSchema(schema, []string{"output_idle"})
	keptProps := kept["properties"].(map[string]any)["conditions"].(map[string]any)["items"].(map[string]any)["properties"].(map[string]any)
	if _, exists := keptProps["idle_ms"]; !exists {
		t.Fatal("expected idle_ms to be preserved when output_idle is allowed")
	}
}

func TestWaitOutputIdleSemanticsAndProfileEnforcement(t *testing.T) {
	ctx := t.Context()
	loop := NewLoopEngine()

	var mu sync.Mutex
	type handleState struct {
		sessionID    string
		running      bool
		hasOutput    bool
		lastActivity time.Time
	}
	handles := map[string]*handleState{
		"job-idle":   {sessionID: "sess-1", running: true, hasOutput: true, lastActivity: time.Now().Add(-500 * time.Millisecond)},
		"job-silent": {sessionID: "sess-1", running: true, hasOutput: false},
		"job-ended":  {sessionID: "sess-1", running: false, hasOutput: false},
		"job-other":  {sessionID: "sess-2", running: true, hasOutput: true, lastActivity: time.Now().Add(-500 * time.Millisecond)},
	}

	deps := busyWaitLoopDeps()
	deps.OutputActivity = func(sessionID, handle string) (bool, bool, bool, time.Time) {
		mu.Lock()
		defer mu.Unlock()
		st := handles[handle]
		if st == nil || st.sessionID != sessionID {
			return false, false, false, time.Time{}
		}
		return true, st.running, st.hasOutput, st.lastActivity
	}
	loop.SetDeps(deps)

	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "RegisterWaitTool", RegisterWaitTool(reg, loop.Subscriptions, WaitToolDeps{
		ProfileConditions: map[string]map[string]bool{
			"implement":    {"process_done": true, "output_idle": true},
			"web_research": {"http_ready": true, "port_ready": true},
		},
		WorkerKnown: func(context.Context, string, string) bool { return false },
	}))

	tctx := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "sess-1", Agent: "implement"}}

	// 1. Disallowed profile rejects with WAIT_CONDITION_NOT_ALLOWED.
	deniedCtx := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "sess-1", Agent: "web_research"}}
	_, err := reg.Run(ctx, "wait", map[string]any{
		"conditions": []any{map[string]any{"kind": "output_idle", "handles": []any{"job-idle"}, "idle_ms": 100}},
	}, deniedCtx)
	if rej := toolrejection.AsToolReject(err); rej == nil || rej.Code != "WAIT_CONDITION_NOT_ALLOWED" {
		t.Fatalf("expected WAIT_CONDITION_NOT_ALLOWED, got %v", err)
	}

	// 2. Wrong-session handle rejected with BACKGROUND_HANDLE_NOT_FOUND.
	_, err = reg.Run(ctx, "wait", map[string]any{
		"conditions": []any{map[string]any{"kind": "output_idle", "handles": []any{"job-other"}, "idle_ms": 100}},
	}, tctx)
	if rej := toolrejection.AsToolReject(err); rej == nil || rej.Code != "BACKGROUND_HANDLE_NOT_FOUND" {
		t.Fatalf("expected BACKGROUND_HANDLE_NOT_FOUND for cross-session handle, got %v", err)
	}

	// 3. Ended handle satisfies immediately.
	out, err := reg.Run(ctx, "wait", map[string]any{
		"conditions": []any{map[string]any{"kind": "output_idle", "handles": []any{"job-ended"}, "idle_ms": 5000}},
	}, tctx)
	testutil.FailErr(t, "ended handle output_idle", err)
	var endedRes WaitToolResult
	testutil.FailErr(t, "decode ended result", json.Unmarshal([]byte(out), &endedRes))
	if endedRes.Status != "output_idle" || len(endedRes.Conditions) != 1 || endedRes.Conditions[0].Outcome != "ended" {
		t.Fatalf("expected immediate ended satisfaction, got %+v", endedRes)
	}

	// 4. Active handle with previous output already idle >= idle_ms satisfies immediately.
	out, err = reg.Run(ctx, "wait", map[string]any{
		"conditions": []any{map[string]any{"kind": "output_idle", "handles": []any{"job-idle"}, "idle_ms": 100}},
	}, tctx)
	testutil.FailErr(t, "already-idle handle output_idle", err)
	var idleRes WaitToolResult
	testutil.FailErr(t, "decode idle result", json.Unmarshal([]byte(out), &idleRes))
	if idleRes.Status != "output_idle" || len(idleRes.Conditions) != 1 || idleRes.Conditions[0].Outcome != "idle" {
		t.Fatalf("expected immediate idle satisfaction, got %+v", idleRes)
	}

	// 5. Never-written active handle parks; parked settlement and resumption are
	// exercised end-to-end through the real condition monitor below.
	out, err = reg.Run(ctx, "wait", map[string]any{
		"conditions": []any{map[string]any{"kind": "output_idle", "handles": []any{"job-silent"}, "idle_ms": 10}},
		"timeout_ms": 2000,
	}, tctx)
	testutil.FailErr(t, "never-written handle parks", err)
	var parkedRes WaitToolResult
	testutil.FailErr(t, "decode parked result", json.Unmarshal([]byte(out), &parkedRes))
	if parkedRes.Status != "parked" {
		t.Fatalf("expected never-written active handle to park, got %+v", parkedRes)
	}
}

type outputIdleMonitorClock struct {
	*ww03ManualClock
	armed chan time.Duration
}

func newOutputIdleMonitorClock(start time.Time) *outputIdleMonitorClock {
	return &outputIdleMonitorClock{
		ww03ManualClock: newWW03ManualClock(start),
		armed:           make(chan time.Duration, 16),
	}
}

func (c *outputIdleMonitorClock) AfterFunc(d time.Duration, f func()) func() bool {
	stop := c.ww03ManualClock.AfterFunc(d, f)
	select {
	case c.armed <- d:
	default:
	}
	return stop
}

type outputIdleHandleState struct {
	sessionID    string
	running      bool
	hasOutput    bool
	lastActivity time.Time
}

type outputIdleMonitorFixture struct {
	t         *testing.T
	clock     *outputIdleMonitorClock
	loop      *LoopEngine
	store     *awaitstore.Store
	reg       *tools.DefaultRegistry
	mu        sync.Mutex
	handles   map[string]*outputIdleHandleState
	delivered chan awaitstore.Condition
	tctx      tools.ToolContext
}

func newOutputIdleMonitorFixture(t *testing.T, handles map[string]*outputIdleHandleState) *outputIdleMonitorFixture {
	t.Helper()
	clock := newOutputIdleMonitorClock(time.Now().UTC())
	profiles := map[string]map[string]bool{
		"implement": {"process_done": true, "output_idle": true},
	}
	loop, store, reg := ww03WaitFixture(t, clock.ww03ManualClock, profiles, func(context.Context, string, string) bool { return false })
	loop.Subscriptions.SetClock(clock)
	f := &outputIdleMonitorFixture{
		t:         t,
		clock:     clock,
		loop:      loop,
		store:     store,
		reg:       reg,
		handles:   handles,
		delivered: make(chan awaitstore.Condition, 4),
		tctx: tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "s1", Agent: "implement", ToolCallID: "call-output-idle"},
		},
	}
	deps := busyWaitLoopDeps()
	deps.OutputActivity = func(sessionID, handle string) (bool, bool, bool, time.Time) {
		f.mu.Lock()
		defer f.mu.Unlock()
		st := f.handles[handle]
		if st == nil || st.sessionID != sessionID {
			return false, false, false, time.Time{}
		}
		return true, st.running, st.hasOutput, st.lastActivity
	}
	deps.RunWaitResume = func(_ context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
		if err := delivery.Admitted(); err != nil {
			return nil, err
		}
		f.delivered <- delivery.Condition
		return &promptresult.Result{}, nil
	}
	loop.SetDeps(deps)
	return f
}

func (f *outputIdleMonitorFixture) setHandle(handle string, fn func(*outputIdleHandleState)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f.handles[handle])
}

func (f *outputIdleMonitorFixture) parkWait(args map[string]any) WaitToolResult {
	f.t.Helper()
	out, err := f.reg.Run(f.t.Context(), "wait", args, f.tctx)
	testutil.FailErr(f.t, "park output_idle wait", err)
	var res WaitToolResult
	testutil.FailErr(f.t, "decode parked wait result", json.Unmarshal([]byte(out), &res))
	if res.Status != "parked" {
		f.t.Fatalf("expected parked wait, got %+v", res)
	}
	return res
}

func (f *outputIdleMonitorFixture) awaitMonitorPoll(label string) time.Duration {
	f.t.Helper()
	return testutil.Receive(f.t, label+" monitor poll armed", f.clock.armed)
}

func (f *outputIdleMonitorFixture) awaitMonitorPollDelay(label string, step time.Duration) time.Duration {
	f.t.Helper()
	f.clock.Advance(step)
	delay := f.awaitMonitorPoll(label)
	select {
	case unexpected := <-f.delivered:
		f.t.Fatalf("%s: unexpected wake before condition was satisfied: %+v", label, unexpected)
	default:
	}
	return delay
}

func (f *outputIdleMonitorFixture) advanceAndExpectNoWake(label string, step time.Duration) {
	f.t.Helper()
	_ = f.awaitMonitorPollDelay(label, step)
}

func (f *outputIdleMonitorFixture) assertNoActiveLease(label string) {
	f.t.Helper()
	f.loop.Turns.WaitForAsyncTurns(f.t.Context())
	active, err := f.store.Active(f.t.Context())
	testutil.FailErr(f.t, label+" read active leases", err)
	if len(active) != 0 {
		f.t.Fatalf("%s: active lease remained after settlement: %+v", label, active)
	}
}

// TestWaitOutputIdleParkedSettlementAndResume exercises parked output_idle
// lease settlement and resumption through the real condition monitor,
// awaitstore lease resolution, and RunWaitResume delivery using a controlled
// clock and event barriers. Disconnecting output_idle from startConditionMonitor
// or resolveLease fails awaitMonitorPoll and delivery assertions.
func TestWaitOutputIdleParkedSettlementAndResume(t *testing.T) {
	t.Run("activity_resets_idle_interval_until_quiet_then_settles", func(t *testing.T) {
		f := newOutputIdleMonitorFixture(t, map[string]*outputIdleHandleState{
			"job-active": {sessionID: "s1", running: true, hasOutput: true},
		})
		f.setHandle("job-active", func(st *outputIdleHandleState) { st.lastActivity = f.clock.Now() })

		f.parkWait(map[string]any{
			"conditions": []any{map[string]any{"kind": "output_idle", "handles": []any{"job-active"}, "idle_ms": 120}},
			"timeout_ms": 60000,
		})
		f.awaitMonitorPoll("initial")

		// 50ms passes: still below 120ms.
		f.advanceAndExpectNoWake("after 50ms", 50*time.Millisecond)

		// Fresh output resets the idle interval at t+50ms.
		f.setHandle("job-active", func(st *outputIdleHandleState) { st.lastActivity = f.clock.Now() })

		// 50ms + 50ms after reset (150ms since park, 100ms since fresh output): must stay parked.
		f.advanceAndExpectNoWake("reset+50ms", 50*time.Millisecond)
		delay := f.awaitMonitorPollDelay("reset+100ms", 50*time.Millisecond)
		if delay != 20*time.Millisecond {
			t.Fatalf("expected monitor to arm exact 20ms remaining delay, got %v", delay)
		}

		// 19ms later (119ms since fresh output): 1ms short of 120ms, still no wake.
		f.clock.Advance(19 * time.Millisecond)
		select {
		case unexpected := <-f.delivered:
			f.t.Fatalf("reset+119ms: unexpected wake before 120ms boundary: %+v", unexpected)
		default:
		}

		// Final 1ms crosses 120ms since fresh output: real monitor resolves lease and delivers winner.
		f.clock.Advance(time.Millisecond)
		winner := testutil.Receive(t, "output_idle winner delivered", f.delivered)
		if winner.Kind != string(WaitTriggerOutputIdle) || winner.Outcome != "idle" || winner.Handle != "job-active" || winner.IdleMS != 120 {
			t.Fatalf("unexpected idle winner: %+v", winner)
		}
		f.assertNoActiveLease("activity_resets")
	})

	t.Run("silent_stays_parked_until_ended_settles_ended", func(t *testing.T) {
		f := newOutputIdleMonitorFixture(t, map[string]*outputIdleHandleState{
			"job-silent": {sessionID: "s1", running: true, hasOutput: false},
		})
		f.parkWait(map[string]any{
			"conditions": []any{map[string]any{"kind": "output_idle", "handles": []any{"job-silent"}, "idle_ms": 100}},
			"timeout_ms": 60000,
		})
		f.awaitMonitorPoll("initial silent")

		// Never-written handle stays parked well past idle_ms.
		for range 4 {
			f.advanceAndExpectNoWake("still silent", outputIdleMaxPoll)
		}

		// Handle ends without ever producing output: monitor settles with outcome=ended.
		f.setHandle("job-silent", func(st *outputIdleHandleState) { st.running = false })
		f.clock.Advance(outputIdleMaxPoll)
		winner := testutil.Receive(t, "ended winner delivered", f.delivered)
		if winner.Kind != string(WaitTriggerOutputIdle) || winner.Outcome != "ended" || winner.Handle != "job-silent" || winner.IdleMS != 100 {
			t.Fatalf("unexpected ended winner: %+v", winner)
		}
		f.assertNoActiveLease("silent_ended")
	})

	t.Run("silent_times_out_when_wait_deadline_expires", func(t *testing.T) {
		f := newOutputIdleMonitorFixture(t, map[string]*outputIdleHandleState{
			"job-silent-timeout": {sessionID: "s1", running: true, hasOutput: false},
		})
		f.parkWait(map[string]any{
			"conditions": []any{map[string]any{"kind": "output_idle", "handles": []any{"job-silent-timeout"}, "idle_ms": 100}},
			"timeout_ms": 25,
		})
		f.awaitMonitorPoll("initial silent timeout")

		winner := testutil.Receive(t, "timeout winner delivered", f.delivered)
		if winner.Kind != string(WaitTriggerTimer) || winner.Outcome != "timed_out" {
			t.Fatalf("unexpected timeout winner: %+v, want timer/timed_out", winner)
		}
		f.assertNoActiveLease("silent_timeout")
	})

	t.Run("independent_alternatives_settle_matching_handle_without_unrelated_wake", func(t *testing.T) {
		f := newOutputIdleMonitorFixture(t, map[string]*outputIdleHandleState{
			"job-a":         {sessionID: "s1", running: true, hasOutput: false},
			"job-b":         {sessionID: "s1", running: true, hasOutput: false},
			"job-unrelated": {sessionID: "s1", running: true, hasOutput: true},
		})
		f.setHandle("job-unrelated", func(st *outputIdleHandleState) { st.lastActivity = f.clock.Now() })

		f.parkWait(map[string]any{
			"conditions": []any{
				map[string]any{"kind": "output_idle", "handles": []any{"job-a"}, "idle_ms": 100},
				map[string]any{"kind": "output_idle", "handles": []any{"job-b"}, "idle_ms": 200},
			},
			"timeout_ms": 60000,
		})
		f.awaitMonitorPoll("initial alternatives")

		// Unrelated handle goes idle and ends: must not wake the lease.
		f.advanceAndExpectNoWake("unrelated idle", outputIdleMaxPoll)
		f.advanceAndExpectNoWake("unrelated past 100ms", outputIdleMaxPoll)
		f.setHandle("job-unrelated", func(st *outputIdleHandleState) { st.running = false })
		f.advanceAndExpectNoWake("unrelated ended", outputIdleMaxPoll)

		// job-b emits output while job-a stays silent; job-b requires its own 200ms window.
		f.setHandle("job-b", func(st *outputIdleHandleState) {
			st.hasOutput = true
			st.lastActivity = f.clock.Now()
		})
		f.advanceAndExpectNoWake("job-b 50ms", 50*time.Millisecond)
		f.advanceAndExpectNoWake("job-b 100ms", 50*time.Millisecond)
		f.advanceAndExpectNoWake("job-b 150ms", 50*time.Millisecond)
		f.clock.Advance(49 * time.Millisecond)
		select {
		case unexpected := <-f.delivered:
			t.Fatalf("job-b 199ms: unexpected wake before 200ms boundary: %+v", unexpected)
		default:
		}

		f.clock.Advance(time.Millisecond)
		winner := testutil.Receive(t, "job-b alternative settled", f.delivered)
		if winner.Kind != string(WaitTriggerOutputIdle) || winner.Outcome != "idle" || winner.Handle != "job-b" || winner.IdleMS != 200 {
			t.Fatalf("unexpected alternative winner: %+v", winner)
		}
		f.assertNoActiveLease("independent_alternatives")
	})

	t.Run("resumed_saved_wait_settles_through_real_monitor", func(t *testing.T) {
		f := newOutputIdleMonitorFixture(t, map[string]*outputIdleHandleState{
			"job-resume": {sessionID: "s1", running: true, hasOutput: false},
		})
		f.parkWait(map[string]any{
			"conditions": []any{map[string]any{"kind": "output_idle", "handles": []any{"job-resume"}, "idle_ms": 100}},
			"timeout_ms": 60000,
		})
		f.awaitMonitorPoll("initial before interrupt")

		// Interrupt the saved wait while preserving its deadline, then resume it.
		f.loop.Waits.BreakSleep(t.Context(), "s1", "user_interrupt", true)
		for len(f.clock.armed) > 0 {
			<-f.clock.armed
		}
		out, err := f.reg.Run(t.Context(), "wait", map[string]any{"resume": true}, f.tctx)
		testutil.FailErr(t, "resume saved output_idle wait", err)
		var resumed WaitToolResult
		testutil.FailErr(t, "decode resumed wait result", json.Unmarshal([]byte(out), &resumed))
		if resumed.Status != "parked" || !resumed.Resumed {
			t.Fatalf("expected resumed parked wait, got %+v", resumed)
		}
		f.awaitMonitorPoll("resumed monitor armed")
		f.setHandle("job-resume", func(st *outputIdleHandleState) {
			st.hasOutput = true
			st.lastActivity = f.clock.Now()
		})
		f.advanceAndExpectNoWake("resumed monitor at 50ms", outputIdleMaxPoll)
		f.clock.Advance(outputIdleMaxPoll)
		winner := testutil.Receive(t, "resumed output_idle winner delivered", f.delivered)
		if winner.Kind != string(WaitTriggerOutputIdle) || winner.Outcome != "idle" || winner.Handle != "job-resume" || winner.IdleMS != 100 {
			t.Fatalf("unexpected resumed winner: %+v", winner)
		}
		f.assertNoActiveLease("resumed_saved_wait")
	})
}
