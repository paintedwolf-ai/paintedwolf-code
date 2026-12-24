package pythonruntime

import (
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCPythonWASIFuel(t *testing.T) {
	// Keep the two CPython variants out of memory at the same time.
	closeSharedCPythonRuntime()
	t.Cleanup(closeSharedCPythonRuntime)
	rt := loadRealCPythonRuntime(t)
	ctx := t.Context()

	t.Run("deterministic Wasm fuel stops pure-Python loop without timeout", func(t *testing.T) {
		ws := newMemWorkspaceAdapter(nil)
		res, err := rt.Execute(ctx, Invocation{
			ExecutionID: "cpython-fuel-py-loop",
			Mode:        ModeCode,
			Code:        "while True:\n    pass\n",
			Workspace:   ws,
			Limits: ResourceLimits{
				MaxGuestWork: 2_000_000,
			},
		})
		testutil.FailErr(t, "execute fuel-bounded python loop", err)
		if res.CleanCompletion {
			t.Fatal("expected CleanCompletion=false on fuel exhaustion")
		}
		if res.Stop == nil || res.Stop.Code != policycode.PythonWorkLimitExceeded {
			t.Fatalf("expected policycode.PythonWorkLimitExceeded, got %+v (guestWork=%d)", res.Stop, res.Usage.GuestWork)
		}
	})

	t.Run("deterministic Wasm fuel stops compiled C regex backtracking without timeout", func(t *testing.T) {
		ws := newMemWorkspaceAdapter(nil)
		res, err := rt.Execute(ctx, Invocation{
			ExecutionID: "cpython-fuel-c-regex",
			Mode:        ModeCode,
			Code:        "import re\nre.match(r'(a+)+b', 'a' * 28 + 'c')\n",
			Workspace:   ws,
			Limits: ResourceLimits{
				MaxGuestWork: 3_000_000,
			},
		})
		testutil.FailErr(t, "execute fuel-bounded C regex", err)
		if res.CleanCompletion {
			t.Fatal("expected CleanCompletion=false on C regex fuel exhaustion")
		}
		if res.Stop == nil || res.Stop.Code != policycode.PythonWorkLimitExceeded {
			t.Fatalf("expected policycode.PythonWorkLimitExceeded, got %+v (guestWork=%d)", res.Stop, res.Usage.GuestWork)
		}
	})
}
