package portablepython

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestModuleOperandsReachGuestVerbatim(t *testing.T) {
	t.Parallel()
	for _, module := range []string{" pip ", "portablepython.help ", " http.server", "package.module"} {
		t.Run(module, func(t *testing.T) {
			t.Parallel()
			args := []string{"--option", "$HOME", "a b", ""}
			rt := &fakeRuntime{onExecute: func(_ context.Context, inv pythonruntime.Invocation) (*pythonruntime.ExecutionResult, error) {
				if inv.Mode != pythonruntime.ModeModule || inv.Module != module || !slices.Equal(inv.Args, args) {
					t.Fatalf("unexpected guest invocation %q %q %q", inv.Mode, inv.Module, inv.Args)
				}
				return &pythonruntime.ExecutionResult{ExecutionID: inv.ExecutionID, CleanCompletion: true}, nil
			}}
			svc := newFakeService(rt, &stepClock{now: time.Unix(1, 0)}, &captureReceiptStore{})
			_, err := svc.ExecuteTool(t.Context(), ToolRequest{Mode: pythonruntime.ModeModule, Module: module, Args: slices.Clone(args)})
			testutil.FailErr(t, "execute literal module", err)
			if got := rt.calls.Load(); got != 1 {
				t.Fatalf("guest executions = %d, want 1", got)
			}
		})
	}
}
