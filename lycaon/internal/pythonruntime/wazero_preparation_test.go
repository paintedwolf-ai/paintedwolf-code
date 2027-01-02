package pythonruntime

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/tetratelabs/wazero"
)

type cancelledCompiler struct {
	wazero.Runtime
	cancel context.CancelFunc
	parent context.Context
}

func (c cancelledCompiler) CompileModule(ctx context.Context, _ []byte) (wazero.CompiledModule, error) {
	expected, parentBound := c.parent.Deadline()
	actual, bounded := ctx.Deadline()
	if parentBound != bounded || !actual.Equal(expected) {
		return nil, errors.New("compiler inherited the guest deadline")
	}
	c.cancel()
	return nil, c.parent.Err()
}

func TestWazeroRuntimeCancellationDuringPreparation(t *testing.T) {
	for _, fuel := range []uint64{0, 6} {
		rt, err := NewWazeroRuntime(t.Context(), RuntimeConfig{WasmBytes: wasmCountedLoopModule(5)})
		testutil.FailErr(t, "construct runtime", err)
		ctx, cancel := context.WithCancel(t.Context())
		base := rt.rt
		rt.rt = cancelledCompiler{Runtime: base, cancel: cancel, parent: ctx}
		ws := &stubWorkspaceAdapter{}
		inv := Invocation{
			ExecutionID: "cancel-compile", Mode: ModeCode, Code: "pass", Workspace: ws,
			Limits: ResourceLimits{MaxGuestWork: fuel, Timeout: time.Minute},
		}
		result, err := rt.Execute(ctx, inv)
		cancel()
		testutil.FailErr(t, "cancel compilation", err)
		if result.Stop == nil || result.Stop.Code != policycode.PythonCancelled || !ws.settled || ws.settledClean {
			t.Fatalf("fuel=%d result=%+v settlement=%+v", fuel, result, ws)
		}
		rt.rt = base
		inv.Workspace = &stubWorkspaceAdapter{}
		result, err = rt.Execute(t.Context(), inv)
		testutil.FailErr(t, "retry compilation", err)
		if !result.CleanCompletion || result.Usage.GuestWork != fuel {
			t.Fatalf("retry fuel=%d result=%+v", fuel, result)
		}
		closed := make(chan error, 2)
		for range 2 {
			go func() { closed <- rt.Close(t.Context()) }()
		}
		for range 2 {
			testutil.FailErr(t, "concurrent close", <-closed)
		}
		if _, err := rt.Execute(t.Context(), inv); !errors.Is(err, ErrRuntimeClosed) {
			t.Fatalf("admitted after shutdown: %v", err)
		}
	}
}

type failingCompiler struct {
	wazero.Runtime
}

func (failingCompiler) CompileModule(context.Context, []byte) (wazero.CompiledModule, error) {
	return nil, errors.New("unexpected recompilation after Prepare")
}

func TestWazeroRuntimePrepareLifecycle(t *testing.T) {
	for _, metered := range []bool{false, true} {
		rt, err := NewWazeroRuntime(t.Context(), RuntimeConfig{WasmBytes: wasmCountedLoopModule(5)})
		testutil.FailErr(t, "construct runtime", err)

		cancelledCtx, cancel := context.WithCancel(t.Context())
		cancel()
		testutil.FailErr(t, "cancelled Prepare", rt.Prepare(cancelledCtx, metered))
		if rt.compiled != nil || rt.compiledMetered != nil {
			t.Fatalf("metered=%v: cancelled Prepare compiled a module", metered)
		}

		testutil.FailErr(t, "live Prepare", rt.Prepare(t.Context(), metered))
		rt.rt = failingCompiler{Runtime: rt.rt}
		var fuel uint64
		if metered {
			fuel = 6
		}
		ws := &stubWorkspaceAdapter{}
		res, err := rt.Execute(t.Context(), Invocation{
			ExecutionID: "after-prepare", Mode: ModeCode, Code: "pass", Workspace: ws,
			Limits: ResourceLimits{MaxGuestWork: fuel, Timeout: time.Minute},
		})
		testutil.FailErr(t, "execute after Prepare", err)
		if !res.CleanCompletion || res.Usage.GuestWork != fuel || !ws.settledClean {
			t.Fatalf("metered=%v result=%+v settlement=%+v", metered, res, ws)
		}

		testutil.FailErr(t, "close runtime", rt.Close(t.Context()))
		if err := rt.Prepare(t.Context(), metered); !errors.Is(err, ErrRuntimeClosed) {
			t.Fatalf("metered=%v Prepare after Close = %v, want ErrRuntimeClosed", metered, err)
		}
	}
}

type blockingCompiler struct {
	wazero.Runtime
	entered chan struct{}
	release chan struct{}
}

func (c blockingCompiler) CompileModule(_ context.Context, _ []byte) (wazero.CompiledModule, error) {
	close(c.entered)
	<-c.release
	return nil, errors.New("compile released")
}

func TestWazeroRuntimePrepareRespectsContextWhileWaitingAndCompiling(t *testing.T) {
	rt, err := NewWazeroRuntime(t.Context(), RuntimeConfig{WasmBytes: wasmCountedLoopModule(5)})
	testutil.FailErr(t, "construct runtime", err)
	defer func() { _ = rt.Close(context.Background()) }()

	base := rt.rt
	blocker := blockingCompiler{
		Runtime: base,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	rt.rt = blocker

	// Caller 1 enters CompileModule (which ignores ctx) with a short deadline.
	ctx1, cancel1 := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel1()
	done1 := make(chan error, 1)
	go func() { done1 <- rt.Prepare(ctx1, false) }()
	<-blocker.entered

	// Caller 2 waits on the compile gate while Caller 1's compilation holds it.
	ctx2, cancel2 := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel2()
	done2 := make(chan error, 1)
	go func() { done2 <- rt.Prepare(ctx2, false) }()

	select {
	case err := <-done1:
		testutil.FailErr(t, "caller 1 Prepare on deadline", err)
	case <-time.After(2 * time.Second):
		close(blocker.release)
		t.Fatal("caller 1 Prepare hung when CompileModule ignored context deadline")
	}

	select {
	case err := <-done2:
		testutil.FailErr(t, "caller 2 Prepare on deadline while waiting for compile gate", err)
	case <-time.After(2 * time.Second):
		close(blocker.release)
		t.Fatal("caller 2 Prepare hung waiting on compile gate after context deadline")
	}

	close(blocker.release)
	testutil.WaitFor(t, "blocking compile flight finishes", func() bool {
		rt.slotMu.Lock()
		active := rt.compileFlights[0]
		rt.slotMu.Unlock()
		return active == nil
	})
	rt.rt = base
	testutil.FailErr(t, "subsequent live Prepare", rt.Prepare(t.Context(), false))
}

type controlledCompiler struct {
	wazero.Runtime
	entered chan struct{}
	release chan struct{}
	calls   atomic.Int32
	panicOn bool
}

func (c *controlledCompiler) CompileModule(ctx context.Context, wasm []byte) (wazero.CompiledModule, error) {
	c.calls.Add(1)
	if c.entered != nil {
		select {
		case <-c.entered:
		default:
			close(c.entered)
		}
	}
	if c.release != nil {
		<-c.release
	}
	if c.panicOn {
		panic("boom in compile")
	}
	return c.Runtime.CompileModule(ctx, wasm)
}

// waitingContext reports when a call first waits for its end.
type waitingContext struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func (c *waitingContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestWazeroRuntimePrepareSharedRuntimeFlight(t *testing.T) {
	t.Run("caller_leaves_compile_finishes_and_is_reused_once", func(t *testing.T) {
		rt, err := NewWazeroRuntime(t.Context(), RuntimeConfig{WasmBytes: wasmCountedLoopModule(5)})
		testutil.FailErr(t, "construct runtime", err)
		defer func() { _ = rt.Close(context.Background()) }()

		ctrl := &controlledCompiler{
			Runtime: rt.rt,
			entered: make(chan struct{}),
			release: make(chan struct{}),
		}
		rt.rt = ctrl

		ctxA, cancelA := context.WithCancel(t.Context())
		doneA := make(chan error, 1)
		go func() { doneA <- rt.Prepare(ctxA, false) }()
		<-ctrl.entered
		cancelA()
		testutil.FailErr(t, "caller A leaves during compile", <-doneA)

		// Caller B joins the still-running runtime compile, then compile finishes.
		doneB := make(chan error, 1)
		joined := &waitingContext{Context: t.Context(), waiting: make(chan struct{})}
		go func() { doneB <- rt.Prepare(joined, false) }()
		testutil.AwaitClosed(t, "caller B waits for the compile", joined.waiting)
		close(ctrl.release)
		testutil.FailErr(t, "caller B gets finished module", <-doneB)

		if got := ctrl.calls.Load(); got != 1 {
			t.Fatalf("CompileModule called %d times, want 1", got)
		}
	})

	t.Run("concurrent_callers_share_single_compile", func(t *testing.T) {
		rt, err := NewWazeroRuntime(t.Context(), RuntimeConfig{WasmBytes: wasmCountedLoopModule(5)})
		testutil.FailErr(t, "construct runtime", err)
		defer func() { _ = rt.Close(context.Background()) }()

		ctrl := &controlledCompiler{
			Runtime: rt.rt,
			entered: make(chan struct{}),
			release: make(chan struct{}),
		}
		rt.rt = ctrl

		doneA := make(chan error, 1)
		doneB := make(chan error, 1)
		go func() { doneA <- rt.Prepare(t.Context(), false) }()
		<-ctrl.entered
		joined := &waitingContext{Context: t.Context(), waiting: make(chan struct{})}
		go func() { doneB <- rt.Prepare(joined, false) }()
		testutil.AwaitClosed(t, "caller B waits for the compile", joined.waiting)
		close(ctrl.release)

		testutil.FailErr(t, "caller A Prepare", <-doneA)
		testutil.FailErr(t, "caller B Prepare", <-doneB)
		if got := ctrl.calls.Load(); got != 1 {
			t.Fatalf("CompileModule called %d times, want 1", got)
		}
	})

	t.Run("panic_in_compile_recovers_for_waiters_and_releases_slot", func(t *testing.T) {
		rt, err := NewWazeroRuntime(t.Context(), RuntimeConfig{WasmBytes: wasmCountedLoopModule(5)})
		testutil.FailErr(t, "construct runtime", err)
		defer func() { _ = rt.Close(context.Background()) }()

		base := rt.rt
		ctrl := &controlledCompiler{
			Runtime: base,
			panicOn: true,
		}
		rt.rt = ctrl

		err = rt.Prepare(t.Context(), false)
		if err == nil {
			t.Fatal("Prepare after compile panic = nil, want error")
		}
		rt.rt = base
		testutil.FailErr(t, "subsequent Prepare after panic", rt.Prepare(t.Context(), false))
	})

	t.Run("close_during_compile_ends_waiter_with_ErrRuntimeClosed", func(t *testing.T) {
		rt, err := NewWazeroRuntime(t.Context(), RuntimeConfig{WasmBytes: wasmCountedLoopModule(5)})
		testutil.FailErr(t, "construct runtime", err)

		ctrl := &controlledCompiler{
			Runtime: rt.rt,
			entered: make(chan struct{}),
			release: make(chan struct{}),
		}
		rt.rt = ctrl

		doneA := make(chan error, 1)
		go func() { doneA <- rt.Prepare(t.Context(), false) }()
		<-ctrl.entered

		closeDone := make(chan error, 1)
		go func() { closeDone <- rt.Close(t.Context()) }()

		if err := <-doneA; !errors.Is(err, ErrRuntimeClosed) {
			close(ctrl.release)
			t.Fatalf("Prepare during Close err = %v, want ErrRuntimeClosed", err)
		}
		close(ctrl.release)
		testutil.FailErr(t, "Close after compile released", <-closeDone)
	})
}
