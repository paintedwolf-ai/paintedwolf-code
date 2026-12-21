package pythonadmission_test

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
	"github.com/lycaon/lycaon/internal/policycode"
)

func TestSharedAdmissionObserverWorkLimitAcrossMounts(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store := pythondocuments.NewMemoryDocumentStore()
	store.SetSaved("root-a", "", "a.txt", []byte("alpha"), 0o644)
	store.SetSaved("root-b", "", "b.txt", []byte("beta"), 0o644)

	overlay := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
		ExecutionID: "cross-mount-work-limit",
		Store:       store,
		Roots: []pythondocuments.RootSpec{
			{ID: "root-a", Label: "alpha", GuestPath: "/alpha", Default: true},
			{ID: "root-b", Label: "beta", GuestPath: "/beta"},
		},
	})

	gate := pythonruntime.NewViewGate()
	gate.Activate()
	latch := pythonruntime.NewStopLatch(nil)
	acc := pythonruntime.NewExecutionAccounting()
	obs := pythonadmission.NewAdmissionObserver(pythonadmission.ObserverConfig{
		ExecutionID:  "cross-mount-work-limit",
		CallID:       "call-1",
		Actor:        "agent:implement",
		View:         "workspace",
		Surface:      "python",
		AllowedRoots: []string{"root-a", "root-b"},
		MaxHostWork:  4,
		StopLatch:    latch,
		Policy: func(_ context.Context, _ pythonruntime.ReachedOperation) pythonadmission.PolicyDecision {
			return pythonadmission.PolicyDecision{Kind: pythonruntime.DecisionAllow}
		},
	})

	mountA := pythonruntime.NewWorkspaceSysFS(pythonruntime.WorkspaceSysFSConfig{
		Context:     ctx,
		ExecutionID: "cross-mount-work-limit",
		Namespace:   pythonruntime.NamespaceWorkspace,
		RootID:      "root-a",
		Adapter:     overlay.ForRoot("root-a", ""),
		Observer:    obs,
		Latch:       latch,
		ViewGate:    gate,
		Accounting:  acc,
	})
	mountB := pythonruntime.NewWorkspaceSysFS(pythonruntime.WorkspaceSysFSConfig{
		Context:     ctx,
		ExecutionID: "cross-mount-work-limit",
		Namespace:   pythonruntime.NamespaceWorkspace,
		RootID:      "root-b",
		Adapter:     overlay.ForRoot("root-b", ""),
		Observer:    obs,
		Latch:       latch,
		ViewGate:    gate,
		Accounting:  acc,
	})

	// Op 1 on mountA (host work 1 <= 2): individually admissible.
	fa, errno := mountA.OpenFile("a.txt", experimentalsys.O_RDONLY, 0)
	if errno != 0 {
		t.Fatalf("mountA OpenFile(a.txt): %v", errno)
	}
	_ = fa.Close()

	// Op 2 on mountB (cumulative host work 2 <= 2): individually admissible.
	fb1, errno := mountB.OpenFile("b.txt", experimentalsys.O_RDONLY, 0)
	if errno != 0 {
		t.Fatalf("mountB first OpenFile(b.txt): %v", errno)
	}
	_ = fb1.Close()
	if latch.Stopped() {
		t.Fatalf("latch stopped early at cumulative work 2: %+v", latch.Stop())
	}

	// Op 3 on mountB crosses cumulative MaxHostWork=2 and latches StopWorkLimitExceeded.
	if fb2, errno := mountB.OpenFile("b.txt", experimentalsys.O_RDONLY, 0); errno == 0 {
		_ = fb2.Close()
		t.Fatal("expected mountB second OpenFile(b.txt) to exceed shared MaxHostWork=2")
	}
	if !latch.Stopped() {
		t.Fatal("expected shared StopLatch to be latched after crossing MaxHostWork")
	}
	if got := latch.Stop().Code; got != policycode.PythonWorkLimitExceeded {
		t.Fatalf("latched stop code = %q, want %q", got, policycode.PythonWorkLimitExceeded)
	}

	// Subsequent operation on mountA is also stopped by the shared latch.
	if fa2, errno := mountA.OpenFile("a.txt", experimentalsys.O_RDONLY, 0); errno == 0 {
		_ = fa2.Close()
		t.Fatal("expected mountA to be blocked after shared StopWorkLimitExceeded latch")
	}
}
