package commandprogram

import (
	"context"
	"errors"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/personwait"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// manualClock schedules timers that fire only when the test fires them; each
// scheduling is an observed event on scheduled.
type manualClock struct {
	mu        sync.Mutex
	now       time.Time
	timers    []*manualTimer
	scheduled chan time.Duration
}

type manualTimer struct {
	after   time.Duration
	fn      func()
	stopped bool
}

func newManualClock() *manualClock {
	return &manualClock{now: time.Unix(1_000_000, 0), scheduled: make(chan time.Duration, 8)}
}

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *manualClock) AfterFunc(d time.Duration, fn func()) func() bool {
	timer := &manualTimer{after: d, fn: fn}
	c.mu.Lock()
	c.timers = append(c.timers, timer)
	c.mu.Unlock()
	c.scheduled <- d
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		was := !timer.stopped
		timer.stopped = true
		return was
	}
}

// advance moves the clock by d without firing anything.
func (c *manualClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// fireNext waits for the next scheduled timer, checks its interval and runs it.
func (c *manualClock) fireNext(t *testing.T, want time.Duration) {
	t.Helper()
	if got := testutil.Receive(t, "timeout timer is scheduled", c.scheduled); got != want {
		t.Fatalf("scheduled %v, want %v", got, want)
	}
	c.mu.Lock()
	timer := c.timers[len(c.timers)-1]
	c.now = c.now.Add(timer.after)
	stopped := timer.stopped
	c.mu.Unlock()
	if !stopped {
		timer.fn()
	}
}

type timeoutRun struct {
	result toolcontract.ProducerResult
	err    error
}

func startTimeout(ctx context.Context, clock Clock, plan TimeoutPlan, sent func(Signal), run func(context.Context, *SignalRelay) (toolcontract.ProducerResult, error)) <-chan timeoutRun {
	done := make(chan timeoutRun, 1)
	go func() {
		result, err := RunTimeout(ctx, clock, plan, sent, run)
		done <- timeoutRun{result, err}
	}()
	return done
}

var term = Signal{Name: "TERM", Number: 15}

// nativeInner has no process to signal; it ends only through its context.
func nativeInner(ctx context.Context, _ *SignalRelay) (toolcontract.ProducerResult, error) {
	<-ctx.Done()
	return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, ctx.Err()
}

func TestRunTimeoutInterruptsANativeCommandOnExpiry(t *testing.T) {
	for _, tc := range []struct {
		name     string
		preserve bool
		want     int
	}{{"timed out status", false, TimedOutStatus}, {"preserved signal status", true, 128 + 15}} {
		t.Run(tc.name, func(t *testing.T) {
			clock := newManualClock()
			done := startTimeout(t.Context(), clock, TimeoutPlan{Duration: time.Second, Signal: term, PreserveStatus: tc.preserve}, nil, nativeInner)
			clock.fireNext(t, time.Second)
			got := <-done
			if got.err != nil || got.result.Status != tc.want || got.result.Terminal != toolcontract.ProducerCompleted || got.result.Validate() != nil {
				t.Fatalf("result = %+v, %v; want completed status %d", got.result, got.err, tc.want)
			}
		})
	}
}

// TestRunTimeoutExpiryBeforeLaunchIsATimeout fires the deadline, then lets the
// inner launch proceed: it finds its context ended before any process attached
// to the relay and fails with its own error, as an interrupted launch does.
func TestRunTimeoutExpiryBeforeLaunchIsATimeout(t *testing.T) {
	clock := newManualClock()
	launch := make(chan struct{})
	done := startTimeout(t.Context(), clock, TimeoutPlan{Duration: time.Second, Signal: term}, nil, func(ctx context.Context, _ *SignalRelay) (toolcontract.ProducerResult, error) {
		<-launch
		if ctx.Err() == nil {
			t.Error("the launch ran before the deadline ended it")
		}
		return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone}, errors.New("launch stopped before the process started")
	})
	clock.fireNext(t, time.Second)
	close(launch)
	got := <-done
	if got.err != nil || got.result.Status != TimedOutStatus || got.result.Terminal != toolcontract.ProducerCompleted || got.result.Validate() != nil {
		t.Fatalf("result = %+v, %v; want completed status %d", got.result, got.err, TimedOutStatus)
	}
}

// processInner stands for an external process that ignores TERM: it records
// every relayed signal and exits only on KILL, with the shell's 137.
func processInner(attached chan<- struct{}, received chan<- Signal) func(context.Context, *SignalRelay) (toolcontract.ProducerResult, error) {
	return func(ctx context.Context, relay *SignalRelay) (toolcontract.ProducerResult, error) {
		killed := make(chan struct{})
		var once sync.Once
		detach := relay.Attach(func(sig Signal) bool {
			received <- sig
			if sig == Kill {
				once.Do(func() { close(killed) })
			}
			return true
		})
		defer detach()
		close(attached)
		select {
		case <-killed:
			return toolcontract.ProducerResult{Status: 137, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectAttempted}, nil
		case <-ctx.Done():
			return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectUnknown}, ctx.Err()
		}
	}
}

func TestRunTimeoutEscalatesToKillAfterTheSignalIsIgnored(t *testing.T) {
	for _, tc := range []struct {
		name     string
		preserve bool
		want     int
	}{{"timed out status", false, TimedOutStatus}, {"preserved kill status", true, 137}} {
		t.Run(tc.name, func(t *testing.T) {
			clock := newManualClock()
			attached := make(chan struct{})
			received := make(chan Signal, 4)
			var sent []string
			var mu sync.Mutex
			done := startTimeout(t.Context(), clock, TimeoutPlan{Duration: time.Second, KillAfter: 2 * time.Second, Signal: term, PreserveStatus: tc.preserve}, func(sig Signal) {
				mu.Lock()
				sent = append(sent, sig.Name)
				mu.Unlock()
			}, processInner(attached, received))
			testutil.AwaitClosed(t, "the mock process attaches its signal relay", attached)
			for _, step := range []struct {
				after time.Duration
				want  Signal
			}{{time.Second, term}, {2 * time.Second, Kill}} {
				clock.fireNext(t, step.after)
				// A manual timer delivers its signal before returning.
				select {
				case sig := <-received:
					if sig != step.want {
						t.Fatalf("signal = %v, want %v", sig, step.want)
					}
				default:
					t.Fatalf("timer returned without delivering %v", step.want)
				}
			}
			got := testutil.Receive(t, "the signaled mock process settles", done)
			if got.err != nil || got.result.Status != tc.want || got.result.EffectCertainty != toolcontract.EffectAttempted {
				t.Fatalf("result = %+v, %v; want status %d with the process's effect certainty", got.result, got.err, tc.want)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(sent) != 2 || sent[0] != "TERM" || sent[1] != "KILL" {
				t.Fatalf("observed deliveries %v, want TERM then KILL", sent)
			}
		})
	}
}

func TestRunTimeoutPassesThroughACommandThatFinishes(t *testing.T) {
	clock := newManualClock()
	finished := toolcontract.ProducerResult{Status: 3, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectAttempted}
	result, err := RunTimeout(context.Background(), clock, TimeoutPlan{Duration: time.Minute, KillAfter: time.Second, Signal: term}, nil, func(context.Context, *SignalRelay) (toolcontract.ProducerResult, error) {
		return finished, nil
	})
	if err != nil || result != finished {
		t.Fatalf("result = %+v, %v; want the command's own %+v", result, err, finished)
	}
	if got := <-clock.scheduled; got != time.Minute {
		t.Fatalf("scheduled %v, want the duration only", got)
	}
	if len(clock.scheduled) != 0 || !clock.timers[0].stopped {
		t.Fatalf("expiry timer still armed after the command finished: %+v", clock.timers)
	}
}

func TestRunTimeoutZeroDurationDisablesTheTimer(t *testing.T) {
	clock := newManualClock()
	result, err := RunTimeout(context.Background(), clock, TimeoutPlan{Signal: term}, nil, func(context.Context, *SignalRelay) (toolcontract.ProducerResult, error) {
		return ordinaryResult(0), nil
	})
	if err != nil || result.Status != 0 || len(clock.timers) != 0 {
		t.Fatalf("result = %+v, %v with %d timers; want a plain run", result, err, len(clock.timers))
	}
}

func TestRunTimeoutOuterCancellationWins(t *testing.T) {
	clock := newManualClock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan timeoutRun, 1)
	go func() {
		result, err := RunTimeout(ctx, clock, TimeoutPlan{Duration: time.Hour, Signal: term}, nil, nativeInner)
		done <- timeoutRun{result, err}
	}()
	<-clock.scheduled
	cancel()
	got := <-done
	if !errors.Is(got.err, context.Canceled) || got.result.Status != 130 || got.result.Terminal != toolcontract.ProducerInterrupted {
		t.Fatalf("result = %+v, %v; want the inner interruption, not a timeout status", got.result, got.err)
	}
}

func TestParseSignalAndDuration(t *testing.T) {
	for word, want := range map[string]string{"TERM": "TERM", "sigkill": "KILL", "SIGINT": "INT", "9": "KILL", "1": "HUP", "hup": "HUP"} {
		if sig, ok := ParseSignal(word); !ok || sig.Name != want {
			t.Errorf("ParseSignal(%q) = %v, %v; want %s", word, sig, ok, want)
		}
	}
	for _, word := range []string{"", "BOGUS", "99", "SIG"} {
		if sig, ok := ParseSignal(word); ok {
			t.Errorf("ParseSignal(%q) = %v; want refused", word, sig)
		}
	}
	for word, want := range map[string]time.Duration{"1": time.Second, "0.5": 500 * time.Millisecond, "2m": 2 * time.Minute, "1.5h": 90 * time.Minute, "1d": 24 * time.Hour, "0": 0, "3s": 3 * time.Second} {
		if got, ok := ParseDuration(word); !ok || got != want {
			t.Errorf("ParseDuration(%q) = %v, %v; want %v", word, got, ok, want)
		}
	}
	for _, word := range []string{"", "-1", "1e3", "inf", "nan", "+1", "1x", "s"} {
		if got, ok := ParseDuration(word); ok {
			t.Errorf("ParseDuration(%q) = %v; want refused", word, got)
		}
	}
	if got, ok := ParseDuration("106751d"); !ok || got != 106751*24*time.Hour {
		t.Errorf("ParseDuration(106751d) = %v, %v; want accepted", got, ok)
	}
	if got, ok := ParseDuration("106752d"); ok {
		t.Errorf("ParseDuration(106752d) = %v; want refused", got)
	}
}

func TestScaleDurationAcceptsEveryRepresentableValue(t *testing.T) {
	largest := float64(math.MaxInt64 / int64(time.Second))
	for _, tc := range []struct {
		value float64
		unit  time.Duration
		want  time.Duration
	}{
		{0, time.Second, 0},
		{0.3, time.Second, 300 * time.Millisecond},
		{9.3, time.Second, 9300 * time.Millisecond},
		{10, time.Second, 10 * time.Second},
		{86400, time.Second, 24 * time.Hour},
		{largest, time.Second, time.Duration(largest) * time.Second},
		{1.5, time.Hour, 90 * time.Minute},
	} {
		if got, ok := ScaleDuration(tc.value, tc.unit); !ok || got != tc.want {
			t.Errorf("ScaleDuration(%v, %v) = %v, %v; want %v", tc.value, tc.unit, got, ok, tc.want)
		}
	}
	for _, value := range []float64{-1, math.Inf(1), math.Inf(-1), math.NaN(), 9223372037} {
		if got, ok := ScaleDuration(value, time.Second); ok {
			t.Errorf("ScaleDuration(%v) = %v; want refused", value, got)
		}
	}
}

func TestFormatTimesMatchesBash(t *testing.T) {
	real, user, sys := 61*time.Second+234567*time.Microsecond, 5*time.Millisecond+999*time.Microsecond, 0*time.Second
	if got, want := FormatTimes(real, user, sys, false), "\nreal\t1m1.234s\nuser\t0m0.005s\nsys\t0m0.000s\n"; got != want {
		t.Errorf("default report = %q, want %q", got, want)
	}
	if got, want := FormatTimes(real, user, sys, true), "real 61.23\nuser 0.00\nsys 0.00\n"; got != want {
		t.Errorf("posix report = %q, want %q", got, want)
	}
	if got, want := FormatTimes(-time.Second, 0, 0, true), "real 0.00\nuser 0.00\nsys 0.00\n"; got != want {
		t.Errorf("negative interval = %q, want %q", got, want)
	}
}

// A launch's bound is the earliest of a call deadline and every enclosing timeout.
func TestRemainingBoundTakesTheEarliestBound(t *testing.T) {
	clock := newManualClock()
	ctx := t.Context()
	if _, bounded := RemainingBound(ctx); bounded {
		t.Fatal("no deadline and no timeout reported a bound")
	}
	want := func(step string, ctx context.Context, remaining time.Duration) {
		t.Helper()
		got, bounded := RemainingBound(ctx)
		if !bounded || got != remaining {
			t.Fatalf("%s: remaining = %v (bounded %v), want %v", step, got, bounded, remaining)
		}
	}
	bound := func(ctx context.Context, d time.Duration) context.Context {
		limited, budget := personwait.Limit(ctx, clock, d, func() {})
		t.Cleanup(budget.Close)
		return withTimeoutBound(limited, budget)
	}
	outer := bound(ctx, 10*time.Second)
	want("one timeout", outer, 10*time.Second)
	want("a longer nested timeout keeps the outer", bound(outer, time.Hour), 10*time.Second)
	want("a shorter nested timeout wins", bound(outer, 2*time.Second), 2*time.Second)

	longCall, cancelLong := context.WithDeadline(ctx, time.Now().Add(time.Hour))
	defer cancelLong()
	want("a timeout before the call's deadline", bound(longCall, 10*time.Second), 10*time.Second)

	shortCall, cancelShort := context.WithDeadline(ctx, time.Now().Add(time.Minute))
	defer cancelShort()
	for step, limited := range map[string]context.Context{"the call's deadline alone": shortCall, "the call's deadline before a timeout": bound(shortCall, time.Hour)} {
		if got, bounded := RemainingBound(limited); !bounded || got <= 0 || got > time.Minute {
			t.Fatalf("%s: remaining = %v (bounded %v)", step, got, bounded)
		}
	}

	inner := bound(outer, 2*time.Second)
	end := personwait.Begin(inner)
	clock.advance(time.Hour)
	want("a person's hour does not count", inner, 2*time.Second)
	end()

	clock.advance(time.Minute)
	want("an expired timeout has nothing left", outer, 0)
}
