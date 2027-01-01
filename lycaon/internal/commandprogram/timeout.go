package commandprogram

import (
	"context"
	"errors"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/personwait"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// ParseDuration reads a sleep or timeout interval: decimal seconds with an
// optional s, m, h or d suffix.
func ParseDuration(word string) (time.Duration, bool) {
	unit := time.Second
	switch {
	case strings.HasSuffix(word, "s"):
		word = strings.TrimSuffix(word, "s")
	case strings.HasSuffix(word, "m"):
		word, unit = strings.TrimSuffix(word, "m"), time.Minute
	case strings.HasSuffix(word, "h"):
		word, unit = strings.TrimSuffix(word, "h"), time.Hour
	case strings.HasSuffix(word, "d"):
		word, unit = strings.TrimSuffix(word, "d"), 24*time.Hour
	}
	value, err := strconv.ParseFloat(word, 64)
	if err != nil || strings.ContainsAny(word, "eEnN+") {
		return 0, false
	}
	return ScaleDuration(value, unit)
}

// ScaleDuration converts a count of unit to a Duration, refusing negative,
// non-finite and unrepresentable values.
func ScaleDuration(value float64, unit time.Duration) (time.Duration, bool) {
	if value < 0 || math.IsInf(value, 0) || math.IsNaN(value) {
		return 0, false
	}
	// float64(math.MaxInt64) rounds up to 2^63, the first value a Duration cannot hold.
	scaled := value * float64(unit)
	if scaled >= float64(math.MaxInt64) {
		return 0, false
	}
	return time.Duration(scaled), true
}

// TimeoutPlan is one bound timeout invocation. A zero Duration or KillAfter
// disables that timer.
type TimeoutPlan struct {
	Duration, KillAfter time.Duration
	Signal              Signal
	PreserveStatus      bool
}

// TimedOutStatus reports an expired command.
const TimedOutStatus = 124

var errTimedOut = errors.New("timeout expired")

type timeoutBoundKey struct{}

// timeoutBound is the run time a timeout leaves its command, inside any
// enclosing timeout.
type timeoutBound struct {
	budget *personwait.Budget
	outer  *timeoutBound
}

// RemainingBound reports how long ctx's command has before a deadline or an
// enclosing timeout ends it. A timeout expires through its clock and the relay,
// so its context carries no deadline of its own.
func RemainingBound(ctx context.Context) (time.Duration, bool) {
	remaining, bounded := time.Duration(0), false
	if deadline, ok := ctx.Deadline(); ok {
		remaining, bounded = time.Until(deadline), true
	}
	for bound := innermostTimeout(ctx); bound != nil; bound = bound.outer {
		left := bound.budget.Remaining()
		if !bounded || left < remaining {
			remaining, bounded = left, true
		}
	}
	return max(remaining, 0), bounded
}

func innermostTimeout(ctx context.Context) *timeoutBound {
	bound, _ := ctx.Value(timeoutBoundKey{}).(*timeoutBound)
	return bound
}

func withTimeoutBound(ctx context.Context, budget *personwait.Budget) context.Context {
	return context.WithValue(ctx, timeoutBoundKey{}, &timeoutBound{budget: budget, outer: innermostTimeout(ctx)})
}

// TimeoutEnd is when the timeout that runs ctx's command expires. It moves
// while a person is waited on. ctx must come from RunTimeout with a Duration.
func TimeoutEnd(ctx context.Context) time.Time { return innermostTimeout(ctx).budget.End() }

// RunTimeout supervises one inner command. On expiry the plan's signal goes
// to the process the inner command attached to the relay; an inner command
// with no process (a native operation) is ended through its context. With
// KillAfter, KILL follows the same way. After the command returns, sent
// reports each signal in order. The caller's cancellation returns the inner
// outcome unchanged. Time the command waits on a person does not count.
func RunTimeout(ctx context.Context, clock Clock, plan TimeoutPlan, sent func(Signal), run func(context.Context, *SignalRelay) (toolcontract.ProducerResult, error)) (toolcontract.ProducerResult, error) {
	inner, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	relay := &SignalRelay{}
	var (
		mu       sync.Mutex
		finished bool
		signals  []Signal
		sending  sync.WaitGroup
		stops    []func() bool
	)
	schedule := func(d time.Duration, f func()) {
		if d <= 0 {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if !finished {
			stops = append(stops, clock.AfterFunc(d, f))
		}
	}
	send := func(sig Signal) {
		mu.Lock()
		if finished {
			mu.Unlock()
			return
		}
		signals = append(signals, sig)
		sending.Add(1)
		mu.Unlock()
		defer sending.Done()
		if !relay.Deliver(sig) {
			cancel(errTimedOut)
		}
	}
	if plan.Duration > 0 {
		limited, budget := personwait.Limit(inner, clock, plan.Duration, func() {
			send(plan.Signal)
			schedule(plan.KillAfter, func() { send(Kill) })
		})
		defer budget.Close()
		inner = withTimeoutBound(limited, budget)
	}
	result, err := run(inner, relay)
	mu.Lock()
	finished = true
	for _, stop := range stops {
		stop()
	}
	mu.Unlock()
	// Stopping an armed timer does not join a delivery already in progress.
	// Report from here so a blocked stderr cannot hold up either signal.
	sending.Wait()
	if sent != nil {
		for _, sig := range signals {
			sent(sig)
		}
	}
	if len(signals) == 0 || ctx.Err() != nil {
		return result, err
	}
	// An expiry before the inner command attached a process cancels it, and
	// whatever the interrupted launch reports, the timeout ended it.
	if err != nil && !errors.Is(context.Cause(inner), errTimedOut) {
		return result, err
	}
	status := TimedOutStatus
	if plan.PreserveStatus {
		status = result.Status
		if result.Terminal == toolcontract.ProducerInterrupted {
			// A native operation ended by its context reports the signal it stood for.
			status = 128 + signals[len(signals)-1].Number
		}
	}
	certainty := result.EffectCertainty
	if result.Validate() != nil {
		certainty = toolcontract.EffectUnknown
	}
	return toolcontract.ProducerResult{Status: status, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: certainty}, nil
}
