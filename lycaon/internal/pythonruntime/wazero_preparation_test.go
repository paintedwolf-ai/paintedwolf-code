package pythonruntime

import (
	"context"
	"errors"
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
	return nil, ctx.Err()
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
