package portablepython

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/personwait"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
)

type testWorkClock struct {
	mu     sync.Mutex
	now    time.Time
	timers map[int]testWorkTimer
	next   int
}

type testWorkTimer struct {
	at time.Time
	f  func()
}

func (c *testWorkClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testWorkClock) AfterFunc(d time.Duration, f func()) func() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.next++
	id := c.next
	c.timers[id] = testWorkTimer{at: c.now.Add(d), f: f}
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		_, pending := c.timers[id]
		delete(c.timers, id)
		return pending
	}
}

func (c *testWorkClock) advance(d time.Duration) int {
	c.mu.Lock()
	c.now = c.now.Add(d)
	var due []func()
	for id, timer := range c.timers {
		if !timer.at.After(c.now) {
			due = append(due, timer.f)
			delete(c.timers, id)
		}
	}
	c.mu.Unlock()
	for _, f := range due {
		f()
	}
	return len(due)
}

type preparingRuntime struct {
	fakeRuntime
	mu        sync.Mutex
	prepared  bool
	onPrepare func(ctx context.Context, metered bool) error
	execCalls atomic.Int32
}

func (r *preparingRuntime) Prepare(ctx context.Context, metered bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.prepared {
		return nil
	}
	if r.onPrepare != nil {
		if err := r.onPrepare(ctx, metered); err != nil {
			return err
		}
	}
	if ctx.Err() == nil {
		r.prepared = true
	}
	return nil
}

func (r *preparingRuntime) Execute(ctx context.Context, inv pythonruntime.Invocation) (*pythonruntime.ExecutionResult, error) {
	r.execCalls.Add(1)
	if err := r.Prepare(ctx, inv.Limits.MaxGuestWork > 0); err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return &pythonruntime.ExecutionResult{
			ExecutionID: inv.ExecutionID,
			ExitCode:    1,
			Stop: &pythonruntime.TerminalStop{
				Code:   policycode.PythonCancelled,
				Reason: ctx.Err().Error(),
			},
		}, nil
	}
	return r.fakeRuntime.Execute(ctx, inv)
}

func newTestServiceWithRuntime(rt pythonruntime.Runtime, workClock personwait.Clock) *Service {
	clk := pythonruntime.NewSystemClock()
	screener := pythonevidence.TestSecretScreener{}
	return &Service{
		runtime:         rt,
		runtimeManifest: rt.Manifest(),
		clock:           clk,
		workClock:       workClock,
		screener:        screener,
		retainedStore:   pythonevidence.NewTestRetainedArtifactStore(pythonevidence.RetainedArtifactConfig{Screener: screener, Now: clk.Now}),
		inlineBudget:    DefaultInlineBudgetBytes,
	}
}

// A spent run time ends the program as timed out, not as canceled.
func TestSpentRunTimeEndsTheProgramAsTimedOut(t *testing.T) {
	ctx, end := context.WithCancelCause(t.Context())
	ctx = limitRunTime(ctx, nil, 0, end)
	<-ctx.Done()
	if cause := context.Cause(ctx); !errors.Is(cause, context.DeadlineExceeded) {
		t.Fatalf("cause = %v, want the deadline", cause)
	}
}

func TestExecuteToolExcludesRuntimePreparationFromRunTimeLimit(t *testing.T) {
	const limit = time.Minute
	testGuestRunTimeAccounting(t, limit)
	testPreparationStopsBeforeExecution(t, limit)
}

func testGuestRunTimeAccounting(t *testing.T, limit time.Duration) {
	t.Run("preparation longer than run time limit does not cancel execution", func(t *testing.T) {
		clock := &testWorkClock{now: time.Unix(0, 0), timers: map[int]testWorkTimer{}}
		rt := &preparingRuntime{
			onPrepare: func(ctx context.Context, metered bool) error {
				if !metered {
					t.Errorf("metered = false, want true for default guest work limit")
				}
				if clock.advance(2*limit) > 0 {
					<-ctx.Done()
				}
				return nil
			},
		}
		svc := newTestServiceWithRuntime(rt, clock)
		resp, err := svc.ExecuteTool(t.Context(), ToolRequest{
			Mode:   pythonruntime.ModeCode,
			Code:   "print(42)",
			Limits: pythonruntime.ResourceLimits{Timeout: limit},
		})
		testutil.FailErr(t, "execute tool after long preparation", err)
		if !resp.CleanCompletion || resp.ExitCode != 0 || resp.Stop != nil {
			t.Fatalf("response after long preparation = exit:%d clean:%v stop:%+v, want clean exit 0", resp.ExitCode, resp.CleanCompletion, resp.Stop)
		}
	})

	t.Run("guest execution exceeding run time limit after preparation cancels as timed out", func(t *testing.T) {
		clock := &testWorkClock{now: time.Unix(0, 0), timers: map[int]testWorkTimer{}}
		var execCause error
		rt := &preparingRuntime{
			fakeRuntime: fakeRuntime{
				onExecute: func(ctx context.Context, inv pythonruntime.Invocation) (*pythonruntime.ExecutionResult, error) {
					clock.advance(limit)
					<-ctx.Done()
					execCause = context.Cause(ctx)
					return &pythonruntime.ExecutionResult{
						ExecutionID: inv.ExecutionID,
						ExitCode:    1,
						Stop: &pythonruntime.TerminalStop{
							Code:   policycode.PythonCancelled,
							Reason: ctx.Err().Error(),
						},
					}, nil
				},
			},
		}
		svc := newTestServiceWithRuntime(rt, clock)
		resp, err := svc.ExecuteTool(t.Context(), ToolRequest{
			Mode:   pythonruntime.ModeCode,
			Code:   "while True: pass",
			Limits: pythonruntime.ResourceLimits{Timeout: limit},
		})
		testutil.FailErr(t, "execute tool past run time limit", err)
		if !errors.Is(execCause, context.DeadlineExceeded) {
			t.Fatalf("execution cancel cause = %v, want context.DeadlineExceeded", execCause)
		}
		if resp.CleanCompletion || resp.Stop == nil || resp.Stop.Code != policycode.PythonCancelled {
			t.Fatalf("timed out response = clean:%v stop:%+v, want PYTHON_CANCELLED", resp.CleanCompletion, resp.Stop)
		}
	})
}

func testPreparationStopsBeforeExecution(t *testing.T, limit time.Duration) {
	t.Run("caller cancellation during preparation stops without timing out", func(t *testing.T) {
		clock := &testWorkClock{now: time.Unix(0, 0), timers: map[int]testWorkTimer{}}
		callCtx, cancelCall := context.WithCancel(t.Context())
		defer cancelCall()
		var prepareCause error
		rt := &preparingRuntime{
			onPrepare: func(ctx context.Context, _ bool) error {
				cancelCall()
				<-ctx.Done()
				prepareCause = context.Cause(ctx)
				return nil
			},
		}
		svc := newTestServiceWithRuntime(rt, clock)
		resp, err := svc.ExecuteTool(callCtx, ToolRequest{
			Mode:   pythonruntime.ModeCode,
			Code:   "print(1)",
			Limits: pythonruntime.ResourceLimits{Timeout: limit},
		})
		testutil.FailErr(t, "execute tool cancelled during preparation", err)
		if !errors.Is(prepareCause, context.Canceled) || errors.Is(prepareCause, context.DeadlineExceeded) {
			t.Fatalf("prepare cancel cause = %v, want context.Canceled", prepareCause)
		}
		if resp.CleanCompletion || resp.Stop == nil || resp.Stop.Code != policycode.PythonCancelled {
			t.Fatalf("cancelled response = clean:%v stop:%+v, want PYTHON_CANCELLED", resp.CleanCompletion, resp.Stop)
		}
		if got := rt.execCalls.Load(); got != 0 {
			t.Fatalf("Execute called %d times after cancelled Prepare, want 0", got)
		}
	})

	t.Run("hanging preparation without caller deadline ends at preparation limit", func(t *testing.T) {
		clock := &testWorkClock{now: time.Unix(0, 0), timers: map[int]testWorkTimer{}}
		var prepareCause error
		rt := &preparingRuntime{
			onPrepare: func(ctx context.Context, _ bool) error {
				if clock.advance(10*time.Minute) > 0 {
					<-ctx.Done()
					prepareCause = context.Cause(ctx)
				}
				return nil
			},
		}
		svc := newTestServiceWithRuntime(rt, clock)
		resp, err := svc.ExecuteTool(t.Context(), ToolRequest{
			Mode:   pythonruntime.ModeCode,
			Code:   "print(1)",
			Limits: pythonruntime.ResourceLimits{Timeout: limit},
		})
		testutil.FailErr(t, "execute tool with hanging preparation", err)
		if !errors.Is(prepareCause, errRuntimePrepareTimedOut) {
			t.Fatalf("hanging prepare cause = %v, want errRuntimePrepareTimedOut", prepareCause)
		}
		if resp.CleanCompletion || resp.Stop == nil || resp.Stop.Code != policycode.PythonWorkLimitExceeded {
			t.Fatalf("timed out prepare response = clean:%v stop:%+v, want PYTHON_WORK_LIMIT_EXCEEDED", resp.CleanCompletion, resp.Stop)
		}
		if got := rt.execCalls.Load(); got != 0 {
			t.Fatalf("Execute called %d times after timed out Prepare, want 0", got)
		}
	})

	t.Run("external caller deadline during preparation stays PYTHON_CANCELLED", func(t *testing.T) {
		clock := &testWorkClock{now: time.Unix(0, 0), timers: map[int]testWorkTimer{}}
		callCtx, cancelCall := context.WithDeadline(t.Context(), time.Now().Add(20*time.Millisecond))
		defer cancelCall()
		rt := &preparingRuntime{
			onPrepare: func(ctx context.Context, _ bool) error {
				<-ctx.Done()
				return nil
			},
		}
		svc := newTestServiceWithRuntime(rt, clock)
		resp, err := svc.ExecuteTool(callCtx, ToolRequest{
			Mode:   pythonruntime.ModeCode,
			Code:   "print(1)",
			Limits: pythonruntime.ResourceLimits{Timeout: limit},
		})
		testutil.FailErr(t, "execute tool with external deadline during preparation", err)
		if resp.CleanCompletion || resp.Stop == nil || resp.Stop.Code != policycode.PythonCancelled {
			t.Fatalf("external deadline prepare response = clean:%v stop:%+v, want PYTHON_CANCELLED", resp.CleanCompletion, resp.Stop)
		}
		if got := rt.execCalls.Load(); got != 0 {
			t.Fatalf("Execute called %d times after external deadline, want 0", got)
		}
	})

	t.Run("preparation error returns before starting execution", func(t *testing.T) {
		clock := &testWorkClock{now: time.Unix(0, 0), timers: map[int]testWorkTimer{}}
		rt := &preparingRuntime{
			onPrepare: func(context.Context, bool) error {
				return pythonruntime.ErrRuntimeClosed
			},
		}
		svc := newTestServiceWithRuntime(rt, clock)
		resp, err := svc.ExecuteTool(t.Context(), ToolRequest{
			Mode:   pythonruntime.ModeCode,
			Code:   "print(1)",
			Limits: pythonruntime.ResourceLimits{Timeout: limit},
		})
		if !errors.Is(err, pythonruntime.ErrRuntimeClosed) || resp != nil {
			t.Fatalf("prepare error outcome = (resp=%+v, err=%v), want (nil, ErrRuntimeClosed)", resp, err)
		}
		if got := rt.execCalls.Load(); got != 0 {
			t.Fatalf("Execute called %d times after Prepare error, want 0", got)
		}
	})
}
