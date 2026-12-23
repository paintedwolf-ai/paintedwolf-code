package loopwake

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/egressproxy"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestOutputIdleHandleValidationAndPollScheduling(t *testing.T) {
	t.Run("validateOutputIdleHandles_rejects_invalid_and_unavailable", func(t *testing.T) {
		loop := NewLoopEngine()
		// Missing handles fails with TOOL_ARGS_INVALID.
		err := validateOutputIdleHandles(loop.Subscriptions, "s1", []awaitstore.Condition{
			{Kind: string(WaitTriggerOutputIdle), IdleMS: 100},
		})
		if rej := toolrejection.AsToolReject(err); rej == nil || rej.Code != policycode.ToolArgsInvalid {
			t.Fatalf("missing handles err = %v, want TOOL_ARGS_INVALID", err)
		}

		// Nil OutputActivity fails with BACKGROUND_HANDLE_NOT_FOUND.
		err = validateOutputIdleHandles(loop.Subscriptions, "s1", []awaitstore.Condition{
			{Kind: string(WaitTriggerOutputIdle), Handles: []string{"h1"}, IdleMS: 100},
		})
		if rej := toolrejection.AsToolReject(err); rej == nil || rej.Code != policycode.BackgroundHandleNotFound {
			t.Fatalf("nil activity err = %v, want BACKGROUND_HANDLE_NOT_FOUND", err)
		}

		// Unknown handle fails with BACKGROUND_HANDLE_NOT_FOUND; known handle passes.
		deps := busyWaitLoopDeps()
		deps.OutputActivity = func(sessionID, handle string) (bool, bool, bool, time.Time) {
			return sessionID == "s1" && handle == "known-1", true, false, time.Time{}
		}
		loop.SetDeps(deps)

		err = validateOutputIdleHandles(loop.Subscriptions, "s1", []awaitstore.Condition{
			{Kind: string(WaitTriggerOutputIdle), Handles: []string{"missing"}, IdleMS: 100},
		})
		if rej := toolrejection.AsToolReject(err); rej == nil || rej.Code != policycode.BackgroundHandleNotFound {
			t.Fatalf("unknown handle err = %v, want BACKGROUND_HANDLE_NOT_FOUND", err)
		}
		if err := validateOutputIdleHandles(loop.Subscriptions, "s1", []awaitstore.Condition{
			{Kind: string(WaitTriggerOutputIdle), Handles: []string{"known-1"}, IdleMS: 100},
		}); err != nil {
			t.Fatalf("known handle unexpectedly rejected: %v", err)
		}
	})

	t.Run("outputIdleConditionOutcome_handles_nil_and_active_windows", func(t *testing.T) {
		var nilSubs *WaitSubscriptions
		if _, ok := nilSubs.outputIdleConditionOutcome("s1", awaitstore.Condition{Kind: string(WaitTriggerOutputIdle), Handles: []string{"h1"}, IdleMS: 100}); ok {
			t.Fatal("nil subscriptions must not report satisfied")
		}

		loop := NewLoopEngine()
		// Nil OutputActivity returns false.
		if _, ok := loop.Subscriptions.outputIdleConditionOutcome("s1", awaitstore.Condition{Kind: string(WaitTriggerOutputIdle), Handles: []string{"h1"}, IdleMS: 100}); ok {
			t.Fatal("nil OutputActivity must not report satisfied")
		}

		t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		clock := newWW03ManualClock(t0)
		loop.Subscriptions.SetClock(clock)
		deps := busyWaitLoopDeps()
		deps.OutputActivity = func(_, handle string) (bool, bool, bool, time.Time) {
			switch handle {
			case "active":
				return true, true, true, t0
			case "just-before":
				return true, true, true, t0.Add(-99 * time.Millisecond)
			case "exact":
				return true, true, true, t0.Add(-100 * time.Millisecond)
			default:
				return true, false, true, t0
			}
		}
		loop.SetDeps(deps)

		if _, ok := loop.Subscriptions.outputIdleConditionOutcome("s1", awaitstore.Condition{Kind: string(WaitTriggerOutputIdle), Handles: []string{"active"}, IdleMS: 100}); ok {
			t.Fatal("0ms elapsed must not satisfy 100ms idle window")
		}
		if _, ok := loop.Subscriptions.outputIdleConditionOutcome("s1", awaitstore.Condition{Kind: string(WaitTriggerOutputIdle), Handles: []string{"just-before"}, IdleMS: 100}); ok {
			t.Fatal("99ms elapsed must not satisfy 100ms idle window")
		}
		gotIdle, ok := loop.Subscriptions.outputIdleConditionOutcome("s1", awaitstore.Condition{Kind: string(WaitTriggerOutputIdle), Handles: []string{"exact"}, IdleMS: 100})
		if !ok || gotIdle.Outcome != "idle" {
			t.Fatalf("exact 100ms boundary outcome = (%+v, %t), want idle", gotIdle, ok)
		}
		gotEnded, ok := loop.Subscriptions.outputIdleConditionOutcome("s1", awaitstore.Condition{Kind: string(WaitTriggerOutputIdle), Handles: []string{"ended"}, IdleMS: 100})
		if !ok || gotEnded.Outcome != "ended" {
			t.Fatalf("ended outcome = (%+v, %t), want ended", gotEnded, ok)
		}

		// Disappearance after admission (known=false) must report "unavailable",
		// never certifying a clean "ended" or "idle" outcome.
		deps.OutputActivity = func(_, handle string) (bool, bool, bool, time.Time) {
			if handle == "lost" {
				return false, false, false, time.Time{}
			}
			return true, true, true, t0
		}
		loop.SetDeps(deps)
		gotLost, ok := loop.Subscriptions.outputIdleConditionOutcome("s1", awaitstore.Condition{Kind: string(WaitTriggerOutputIdle), Handles: []string{"lost"}, IdleMS: 100})
		if !ok || gotLost.Outcome != "unavailable" {
			t.Fatalf("disappeared handle outcome = (%+v, %t), want unavailable", gotLost, ok)
		}

		// Advancing the controlled clock across the exact boundary transitions active from unsatisfied to idle.
		clock.Advance(99 * time.Millisecond)
		if _, ok := loop.Subscriptions.outputIdleConditionOutcome("s1", awaitstore.Condition{Kind: string(WaitTriggerOutputIdle), Handles: []string{"active"}, IdleMS: 100}); ok {
			t.Fatal("active handle at 99ms must not satisfy 100ms idle window")
		}
		clock.Advance(time.Millisecond)
		gotAfter, ok := loop.Subscriptions.outputIdleConditionOutcome("s1", awaitstore.Condition{Kind: string(WaitTriggerOutputIdle), Handles: []string{"active"}, IdleMS: 100})
		if !ok || gotAfter.Outcome != "idle" {
			t.Fatalf("active handle at 100ms outcome = (%+v, %t), want idle", gotAfter, ok)
		}
	})

	t.Run("nextOutputIdleDelay_clamps_and_selects_earliest_poll", func(t *testing.T) {
		if _, ok := nextOutputIdleDelay(nil, awaitstore.Lease{}); ok {
			t.Fatal("nil loop must return ok=false")
		}
		loop := NewLoopEngine()
		if _, ok := nextOutputIdleDelay(loop.Subscriptions, awaitstore.Lease{SessionID: "s1"}); ok {
			t.Fatal("nil OutputActivity must return ok=false")
		}

		t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		clock := newWW03ManualClock(t0)
		loop.Subscriptions.SetClock(clock)
		deps := busyWaitLoopDeps()
		deps.OutputActivity = func(_, handle string) (bool, bool, bool, time.Time) {
			switch handle {
			case "ended":
				return true, false, true, t0
			case "silent":
				return true, true, false, time.Time{}
			case "almost":
				return true, true, true, t0.Add(-98 * time.Millisecond)
			case "mid":
				return true, true, true, t0.Add(-77 * time.Millisecond)
			case "far":
				return true, true, true, t0
			default:
				return false, false, false, time.Time{}
			}
		}
		loop.SetDeps(deps)

		// Ended handle schedules min poll.
		delay, ok := nextOutputIdleDelay(loop.Subscriptions, awaitstore.Lease{
			SessionID:  "s1",
			Conditions: []awaitstore.Condition{{Kind: string(WaitTriggerOutputIdle), Handles: []string{"ended"}, IdleMS: 100}},
		})
		if !ok || delay != outputIdleMinPoll {
			t.Fatalf("ended delay = (%v, %t), want (%v, true)", delay, ok, outputIdleMinPoll)
		}

		// Silent handle schedules max poll.
		delay, ok = nextOutputIdleDelay(loop.Subscriptions, awaitstore.Lease{
			SessionID:  "s1",
			Conditions: []awaitstore.Condition{{Kind: string(WaitTriggerOutputIdle), Handles: []string{"silent"}, IdleMS: 100}},
		})
		if !ok || delay != outputIdleMaxPoll {
			t.Fatalf("silent delay = (%v, %t), want (%v, true)", delay, ok, outputIdleMaxPoll)
		}

		// Unclamped remaining delay within [minPoll, maxPoll] is returned verbatim.
		delay, ok = nextOutputIdleDelay(loop.Subscriptions, awaitstore.Lease{
			SessionID:  "s1",
			Conditions: []awaitstore.Condition{{Kind: string(WaitTriggerOutputIdle), Handles: []string{"mid"}, IdleMS: 100}},
		})
		if !ok || delay != 23*time.Millisecond {
			t.Fatalf("mid delay = (%v, %t), want (23ms, true)", delay, ok)
		}

		// Almost-idle clamps to min poll; far clamps to max poll; earliest wins.
		delay, ok = nextOutputIdleDelay(loop.Subscriptions, awaitstore.Lease{
			SessionID: "s1",
			Conditions: []awaitstore.Condition{
				{Kind: string(WaitTriggerOutputIdle), Handles: []string{"far"}, IdleMS: 5000},
				{Kind: string(WaitTriggerOutputIdle), Handles: []string{"almost"}, IdleMS: 100},
			},
		})
		if !ok || delay != outputIdleMinPoll {
			t.Fatalf("mixed delay = (%v, %t), want (%v, true)", delay, ok, outputIdleMinPoll)
		}
	})
}

func TestConditionMonitorMixedIdleAndProbePreservesBackoffAndEarlyWake(t *testing.T) {
	confine.SetEgressResolver(func(context.Context, confine.EgressCommand, egressproxy.Endpoint, *confine.EgressDetectionCitation) bool {
		return true
	})
	t.Cleanup(func() { confine.SetEgressResolver(nil) })

	var probeHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		probeHits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	parsedURL, err := url.Parse(srv.URL)
	testutil.FailErr(t, "parse test server URL", err)
	portNum, err := strconv.Atoi(parsedURL.Port())
	testutil.FailErr(t, "parse test server port", err)

	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "sess-mixed", testdbseed.DefaultProjectID)
	store := &awaitstore.Store{DB: database}
	loop := NewLoopEngine()
	t.Cleanup(func() { loop.ForgetSession(context.Background(), "sess-mixed") })
	clock := newWW03ManualClock(time.Now().UTC().Add(time.Hour))
	t0 := clock.Now()
	loop.Subscriptions.SetClock(clock)

	var idleActive atomic.Bool
	idleActive.Store(true)
	var lastOut atomic.Int64
	lastOut.Store(t0.UnixNano())
	var idleChecks atomic.Int32

	deps := busyWaitLoopDeps()
	deps.RunWaitResume = func(context.Context, string, WaitDelivery) (*promptresult.Result, error) {
		return &promptresult.Result{}, nil
	}
	deps.OutputActivity = func(_, handle string) (bool, bool, bool, time.Time) {
		if handle == "job-idle" {
			idleChecks.Add(1)
			return true, idleActive.Load(), true, time.Unix(0, lastOut.Load()).UTC()
		}
		return false, false, false, time.Time{}
	}
	loop.SetDeps(deps)

	lease, err := store.Arm(t.Context(), awaitstore.Lease{
		SessionID:     "sess-mixed",
		ProjectID:     testdbseed.DefaultProjectID,
		ToolCallID:    "tc-mixed-1",
		Deadline:      t0.Add(10 * time.Second),
		LoopbackPorts: []uint16{uint16(portNum)},
		Conditions: []awaitstore.Condition{
			{Kind: string(WaitTriggerHTTPReady), Method: http.MethodGet, URL: srv.URL, StatusMin: 200, StatusMax: 299},
			{Kind: string(WaitTriggerOutputIdle), Handles: []string{"job-idle"}, IdleMS: 400},
		},
	})
	testutil.FailErr(t, "arm mixed lease", err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		monitorConditions(ctx, loop.Subscriptions, store, lease)
	}()

	// Initial check at t=0 fires 1 HTTP probe and 1 idle check.
	testutil.WaitFor(t, "initial mixed probe", func() bool {
		return probeHits.Load() == 1 && clock.Pending() == 1
	})

	// Advance 4 x 50ms (= 200ms): output_idle wakes early every 50ms,
	// keeping output active at t0+100ms, while HTTP probe MUST stay at 1 hit!
	for step := 1; step <= 4; step++ {
		if step == 2 {
			lastOut.Store(t0.Add(100 * time.Millisecond).UnixNano())
		}
		before := idleChecks.Load()
		clock.Advance(50 * time.Millisecond)
		testutil.WaitFor(t, "idle wake step", func() bool {
			return idleChecks.Load() >= before+2 && clock.Pending() == 1
		})
	}
	if got := probeHits.Load(); got != 1 {
		t.Fatalf("HTTP probes at t=200ms = %d, want 1 (output_idle must not pull HTTP backoff forward)", got)
	}

	// Advance +50ms to t=250ms: HTTP probe #2 fires (exact 250ms backoff).
	beforeProbe2 := idleChecks.Load()
	clock.Advance(50 * time.Millisecond)
	testutil.WaitFor(t, "second HTTP probe at 250ms", func() bool {
		return probeHits.Load() == 2 && idleChecks.Load() >= beforeProbe2+2 && clock.Pending() == 1
	})

	// Advance +250ms in 50ms steps to t=500ms: lastOut was t0+100ms so at t0+500ms
	// the 400ms output_idle window elapses and settles early BEFORE HTTP probe #3 (due at t=750ms)!
	for step := 0; step < 5; step++ {
		before := idleChecks.Load()
		clock.Advance(50 * time.Millisecond)
		if step < 4 {
			testutil.WaitFor(t, "idle step before settlement", func() bool {
				return idleChecks.Load() >= before+2 && clock.Pending() == 1
			})
		}
	}
	testutil.AwaitClosed(t, "monitor exits on output_idle settlement", done)
	if got := probeHits.Load(); got != 2 {
		t.Fatalf("HTTP probes at settlement (t=500ms) = %d, want 2 (next probe was due at 750ms)", got)
	}
}
