package heldcall

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/resourceguard"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestMain(m *testing.M) { resourceguard.VerifyNoLeaks(m, func() {}) }

type recorder struct {
	mu      sync.Mutex
	events  []api.BackgroundProcessEvent
	settled []string
	// settledCh, when set, receives each handle after its exit event is published.
	settledCh chan string
}

func (r *recorder) publish(_ context.Context, _, _ string, event api.BackgroundProcessEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
}

func (r *recorder) onSettle(_, handle string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.settled = append(r.settled, handle)
	if r.settledCh != nil {
		r.settledCh <- handle
	}
}

func awaitSettleCallback(t *testing.T, rec *recorder, handle string) {
	t.Helper()
	select {
	case got := <-rec.settledCh:
		if got != handle {
			t.Fatalf("settled handle = %q, want %q", got, handle)
		}
	case <-t.Context().Done():
		t.Fatal("the held call did not settle")
	}
}

func (r *recorder) snapshot() ([]api.BackgroundProcessEvent, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]api.BackgroundProcessEvent(nil), r.events...), append([]string(nil), r.settled...)
}

func spec(tool, digest string, budget time.Duration) Spec {
	return Spec{ProjectID: "p", SessionID: "s", ToolCallID: "tc", Tool: tool, ArgsDigest: digest, Budget: budget}
}

func done(content string) Func {
	return func(context.Context) Settled {
		return Settled{Content: content, Outcome: api.ToolResultOutcomeCompleted}
	}
}

func blocked(release <-chan struct{}) Func {
	return func(ctx context.Context) Settled {
		select {
		case <-release:
			return Settled{Content: "late", Outcome: api.ToolResultOutcomeCompleted}
		case <-ctx.Done():
			return Settled{Content: "canceled", Outcome: api.ToolResultOutcomeError}
		}
	}
}

func TestCallInsideTheBudgetReturnsInlineAndLeavesNoHandle(t *testing.T) {
	rec := &recorder{}
	registry := New(rec.publish, rec.onSettle)
	outcome, err := registry.Run(t.Context(), spec("find", "a", time.Second), done("ok"))
	if err != nil {
		testutil.FailErr(t, "run", err)
	}
	if outcome.Settled == nil || outcome.Settled.Content != "ok" || outcome.Handle != "" {
		t.Fatalf("outcome = %+v, want an inline result", outcome)
	}
	if handles := registry.List("s"); len(handles) != 0 {
		t.Fatal("an inline call left a handle behind")
	}
	if events, _ := rec.snapshot(); len(events) != 0 {
		t.Fatalf("inline call published %+v", events)
	}
}

func TestCallPastTheBudgetIsHeldAndSettlesOnItsOwn(t *testing.T) {
	rec := &recorder{settledCh: make(chan string, 1)}
	registry := New(rec.publish, rec.onSettle)
	release := make(chan struct{})
	request := spec("find", "a", 20*time.Millisecond)
	request.DisplayTitle = "find · **/*.go"
	outcome, err := registry.Run(t.Context(), request, blocked(release))
	if err != nil {
		testutil.FailErr(t, "run", err)
	}
	if outcome.Settled != nil || !strings.HasPrefix(outcome.Handle, "held-") {
		t.Fatalf("outcome = %+v, want a held handle", outcome)
	}
	if known, running := registry.State("s", outcome.Handle); !known || !running {
		t.Fatalf("state = known:%t running:%t", known, running)
	}
	if !registry.HasRunningHandles("s", []string{outcome.Handle}) || !registry.HasRunningHandles("s", nil) {
		t.Fatal("a running held call is not reported running")
	}

	status, err := registry.Status("s", outcome.Handle)
	testutil.FailErr(t, "read held target", err)
	if status.DisplayTitle != request.DisplayTitle {
		t.Fatalf("held target = %q", status.DisplayTitle)
	}

	close(release)
	awaitSettleCallback(t, rec, outcome.Handle)
	if known, running := registry.State("s", outcome.Handle); !known || running {
		t.Fatalf("settled state = known:%t running:%t", known, running)
	}
	status, err = registry.Status("s", outcome.Handle)
	if err != nil {
		testutil.FailErr(t, "status", err)
	}
	if status.Settled == nil || status.Settled.Content != "late" || status.Tool != "find" {
		t.Fatalf("status = %+v", status)
	}
	events, settled := rec.snapshot()
	if len(events) != 2 || !events[0].Running || events[1].Running || events[1].ExitCode != nil || events[1].Activity == nil || events[1].Activity.State != api.CommandActivityStateCompleted {
		t.Fatalf("events = %+v, want running then completed without a process status", events)
	}
	if len(settled) != 1 || settled[0] != outcome.Handle {
		t.Fatalf("settled callbacks = %v", settled)
	}
	list := registry.List("s")
	if len(list) != 1 || list[0].Running || list[0].ExitCode != nil || list[0].Activity == nil || *list[0].Activity != *events[1].Activity {
		t.Fatalf("list = %+v", list)
	}
}

func TestCallSettlingDuringPromotionPublishesRunningBeforeExit(t *testing.T) {
	rec := &recorder{settledCh: make(chan string, 1)}
	release := make(chan struct{})
	var registry *Registry
	registry = New(func(ctx context.Context, projectID, sessionID string, event api.BackgroundProcessEvent) {
		if event.Running {
			close(release)
			if status, err := registry.Await(ctx, sessionID, event.ProcessID, 5*time.Second); err != nil || status.Running {
				t.Errorf("await during promotion = %+v, %v", status, err)
			}
		}
		rec.publish(ctx, projectID, sessionID, event)
	}, rec.onSettle)
	outcome, err := registry.Run(t.Context(), spec("find", "a", 5*time.Millisecond), blocked(release))
	if err != nil {
		testutil.FailErr(t, "run", err)
	}
	awaitSettleCallback(t, rec, outcome.Handle)
	events, _ := rec.snapshot()
	if len(events) != 2 || !events[0].Running || events[1].Running {
		t.Fatalf("events = %+v, want running then exit", events)
	}
}

func TestIdenticalRunningCallReturnsItsHandle(t *testing.T) {
	registry := New(nil, nil)
	release := make(chan struct{})
	defer close(release)
	first, err := registry.Run(t.Context(), spec("grep", "same", 10*time.Millisecond), blocked(release))
	if err != nil {
		testutil.FailErr(t, "first run", err)
	}
	_, err = registry.Run(t.Context(), spec("grep", "same", 10*time.Millisecond), blocked(release))
	var duplicate *DuplicateError
	if !errors.As(err, &duplicate) || duplicate.Handle != first.Handle {
		t.Fatalf("second run error = %v, want a duplicate of %s", err, first.Handle)
	}
	other, err := registry.Run(t.Context(), spec("grep", "different", 10*time.Millisecond), blocked(release))
	if err != nil || other.Handle == first.Handle {
		t.Fatalf("different arguments = %+v, %v", other, err)
	}
}

func TestSessionCapacityBoundsHeldCalls(t *testing.T) {
	registry := New(nil, nil)
	release := make(chan struct{})
	defer close(release)
	for i := range MaxRunningPerSession {
		digest := string(rune('a' + i))
		if _, err := registry.Run(t.Context(), spec("find", digest, 5*time.Millisecond), blocked(release)); err != nil {
			testutil.FailErr(t, "fill capacity", err)
		}
	}
	_, err := registry.Run(t.Context(), spec("find", "overflow", 5*time.Millisecond), blocked(release))
	var capacity *CapacityError
	if !errors.As(err, &capacity) || len(capacity.Handles) != MaxRunningPerSession {
		t.Fatalf("overflow error = %v", err)
	}
}

func TestStopCancelsTheHeldCall(t *testing.T) {
	registry := New(nil, nil)
	release := make(chan struct{})
	defer close(release)
	outcome, err := registry.Run(t.Context(), spec("find", "a", 5*time.Millisecond), blocked(release))
	if err != nil {
		testutil.FailErr(t, "run", err)
	}
	stop, err := registry.Stop("s", outcome.Handle)
	if err != nil || !stop.Running {
		t.Fatalf("stop = %+v, %v", stop, err)
	}
	var status Status
	testutil.WaitFor(t, "the stopped call settles", func() bool {
		var statusErr error
		status, statusErr = registry.Status("s", outcome.Handle)
		testutil.FailErr(t, "status", statusErr)
		return status.Settled != nil
	})
	if status.Settled.Content != "canceled" || !status.Stopped {
		t.Fatalf("status = %+v", status)
	}
}

func TestTurnCancellationCancelsAnUnheldCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		registry := New(nil, nil)
		ctx, cancel := context.WithCancel(t.Context())
		release := make(chan struct{})
		defer close(release)
		go func() {
			// Cancel once the call is running and blocked, not before it starts.
			synctest.Wait()
			cancel()
		}()
		outcome, err := registry.Run(ctx, spec("find", "a", time.Minute), blocked(release))
		if err != nil {
			testutil.FailErr(t, "run", err)
		}
		if outcome.Settled == nil || outcome.Settled.Content != "canceled" {
			t.Fatalf("outcome = %+v, want the canceled result", outcome)
		}
	})
}

func TestPanickingCallSettlesAsAnError(t *testing.T) {
	registry := New(nil, nil)
	outcome, err := registry.Run(t.Context(), spec("find", "a", time.Second), func(context.Context) Settled { panic("boom") })
	if err != nil {
		testutil.FailErr(t, "run", err)
	}
	if outcome.Settled == nil || outcome.Settled.Outcome != api.ToolResultOutcomeError {
		t.Fatalf("outcome = %+v", outcome)
	}
}

func TestSettledResultsAreRetainedUpToTheBound(t *testing.T) {
	registry := New(nil, nil)
	var handles []string
	for i := range MaxSettledPerSession + 3 {
		digest := string(rune('a' + i))
		release := make(chan struct{})
		outcome, err := registry.Run(t.Context(), spec("find", digest, 5*time.Millisecond), func(ctx context.Context) Settled {
			<-release
			return Settled{Content: digest, Outcome: api.ToolResultOutcomeCompleted}
		})
		close(release)
		if err != nil {
			testutil.FailErr(t, "run", err)
		}
		if outcome.Handle == "" {
			t.Fatal("blocked call returned without a handle")
		}
		handles = append(handles, outcome.Handle)
		waitSettled(t, registry, outcome.Handle)
	}
	for i := range 3 {
		if _, err := registry.Status("s", handles[i]); !errors.Is(err, ErrNotFound) {
			t.Fatalf("evicted result %d error = %v, want ErrNotFound", i, err)
		}
	}
	for i := 3; i < len(handles); i++ {
		want := string(rune('a' + i))
		st, err := registry.Status("s", handles[i])
		if err != nil {
			t.Fatalf("retained result %d (%s) error = %v", i, want, err)
		}
		if st.Running || st.Settled == nil || st.Settled.Outcome != api.ToolResultOutcomeCompleted || st.Settled.Content != want {
			t.Fatalf("retained result %d = %+v, want completed with content %q", i, st, want)
		}
	}
}

func waitSettled(t *testing.T, registry *Registry, handle string) {
	t.Helper()
	testutil.WaitFor(t, handle+" settles", func() bool {
		known, running := registry.State("s", handle)
		return !known || !running
	})
}

func TestDisposeSessionCancelsAndForgetsHeldCalls(t *testing.T) {
	registry := New(nil, nil)
	release := make(chan struct{})
	defer close(release)
	outcome, err := registry.Run(t.Context(), spec("find", "a", 5*time.Millisecond), blocked(release))
	if err != nil {
		testutil.FailErr(t, "run", err)
	}
	registry.DisposeSession("s")
	if known, _ := registry.State("s", outcome.Handle); known {
		t.Fatal("a disposed session still holds the call")
	}
	if err := registry.Close(t.Context()); err != nil {
		testutil.FailErr(t, "close", err)
	}
}

func TestTenQuickCallsRunConcurrentlyWithoutHittingHeldCap(t *testing.T) {
	registry := New(nil, nil)
	const count = 10
	started := make(chan struct{}, count)
	release := make(chan struct{})
	errs := make(chan error, count)

	for i := range count {
		digest := string(rune('a' + i))
		go func() {
			out, err := registry.Run(t.Context(), spec("find", digest, 5*time.Second), func(ctx context.Context) Settled {
				started <- struct{}{}
				<-release
				return Settled{Content: digest, Outcome: api.ToolResultOutcomeCompleted}
			})
			if err != nil {
				errs <- err
				return
			}
			if out.Settled == nil || out.Handle != "" {
				errs <- fmt.Errorf("quick call promoted unexpectedly: %+v", out)
				return
			}
			errs <- nil
		}()
	}

	for range count {
		<-started
	}
	close(release)
	for range count {
		if err := <-errs; err != nil {
			t.Fatalf("quick call failed: %v", err)
		}
	}
}

func TestTwoSlowCallsCompetingForLastBackgroundSlotNeverExceedCap(t *testing.T) {
	registry := New(nil, nil)
	releaseHeld := make(chan struct{})
	defer close(releaseHeld)

	// Fill 3 of the 4 background slots.
	for i := range MaxRunningPerSession - 1 {
		outcome, err := registry.Run(t.Context(), spec("find", string(rune('a'+i)), 5*time.Millisecond), blocked(releaseHeld))
		testutil.FailErr(t, "seed held call", err)
		if outcome.Handle == "" {
			t.Fatalf("seed %d did not hold", i)
		}
	}

	// Start 2 slow calls concurrently for the 1 remaining background slot.
	// Only 1 may promote to the background (4 total); the 2nd stays in the foreground
	// until it finishes, never pushing running held calls to 5.
	bothStarted := make(chan struct{}, 2)
	releaseByDigest := map[string]chan struct{}{
		"x": make(chan struct{}),
		"y": make(chan struct{}),
	}
	type runRes struct {
		digest  string
		outcome Outcome
		err     error
	}
	results := make(chan runRes, 2)
	for _, digest := range []string{"x", "y"} {
		d := digest
		ch := releaseByDigest[d]
		go func() {
			out, err := registry.Run(t.Context(), spec("grep", d, 10*time.Millisecond), func(ctx context.Context) Settled {
				bothStarted <- struct{}{}
				<-ch
				return Settled{Content: "done-" + d, Outcome: api.ToolResultOutcomeCompleted}
			})
			results <- runRes{digest: d, outcome: out, err: err}
		}()
	}
	<-bothStarted
	<-bothStarted

	// Exactly one of the two promotes to become the 4th background call.
	first := <-results
	testutil.FailErr(t, "promoted fourth call", first.err)
	if first.outcome.Handle == "" {
		t.Fatalf("expected one call to promote to background, got %+v", first.outcome)
	}
	defer close(releaseByDigest[first.digest])

	// Verify active held count is capped at MaxRunningPerSession (4).
	runningHeld := 0
	for _, h := range registry.List("s") {
		if h.Running {
			runningHeld++
		}
	}
	if runningHeld != MaxRunningPerSession {
		t.Fatalf("running held calls = %d, want %d", runningHeld, MaxRunningPerSession)
	}

	// A new call started while 4 are in background is still refused at start.
	var capErr *CapacityError
	if _, err := registry.Run(t.Context(), spec("grep", "sixth", time.Second), done("no")); !errors.As(err, &capErr) {
		t.Fatalf("start while 4 held err = %v, want CapacityError", err)
	}

	// Keep the 4th background call running while releasing ONLY the 5th call:
	// it must finish inline without promoting.
	otherDigest := "y"
	if first.digest == "y" {
		otherDigest = "x"
	}
	close(releaseByDigest[otherDigest])
	second := <-results
	testutil.FailErr(t, "foreground fifth call", second.err)
	if second.outcome.Settled == nil || second.outcome.Handle != "" {
		t.Fatalf("second competing call outcome = %+v, want inline settled", second.outcome)
	}
}

// A call that finds every background place taken waits in the foreground. It
// moves to the background when a place frees, and ends when its turn is canceled.
func TestCallWaitingForABackgroundPlace(t *testing.T) {
	for name, freed := range map[string]bool{"a place frees": true, "the turn is canceled": false} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				registry := New(nil, nil)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				release := make(chan struct{})
				waiting := make(chan Outcome, 1)
				// The waiting call starts first and runs out of its budget last.
				go func() {
					out, err := registry.Run(ctx, spec("grep", "waiting", time.Minute), blocked(release))
					if err != nil {
						t.Errorf("waiting call: %v", err)
					}
					waiting <- out
				}()
				synctest.Wait()
				var held []string
				for i := range MaxRunningPerSession {
					out, err := registry.Run(t.Context(), spec("find", string(rune('a'+i)), time.Second), blocked(release))
					testutil.FailErr(t, "fill a background place", err)
					held = append(held, out.Handle)
				}
				time.Sleep(2 * time.Minute)
				synctest.Wait()
				select {
				case out := <-waiting:
					t.Fatalf("the call returned %+v while every place was taken", out)
				default:
				}

				if freed {
					_, err := registry.Stop("s", held[0])
					testutil.FailErr(t, "stop a held call", err)
				} else {
					cancel()
				}
				out := <-waiting
				if freed && (out.Handle == "" || !registry.HasRunningHandles("s", []string{out.Handle})) {
					t.Fatalf("outcome = %+v, want a running background call", out)
				}
				if !freed && (out.Settled == nil || out.Settled.Content != "canceled") {
					t.Fatalf("outcome = %+v, want the canceled result", out)
				}
				close(release)
				synctest.Wait()
			})
		})
	}
}
