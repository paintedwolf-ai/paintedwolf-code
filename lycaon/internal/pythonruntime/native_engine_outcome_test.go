package pythonruntime

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythonnative"
)

func TestNativeEngineStopsReportTheirPolicyDecision(t *testing.T) {
	for _, tc := range []struct {
		status pythonnative.Status
		code   policycode.Code
	}{
		{pythonnative.StatusFuelExhausted, policycode.PythonWorkLimitExceeded},
		{pythonnative.StatusMemoryLimit, policycode.PythonMemoryLimitExceeded},
		{pythonnative.StatusHostStop, policycode.CommandEffectNotAllowed},
	} {
		t.Run(tc.code.String(), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			latch := NewStopLatch(cancel)
			var result ExecutionResult
			var engine NativeEngineRuntime
			engine.classifyNativeOutcome(ctx, latch, pythonnative.RunResult{Status: tc.status}, 100, &result)

			if result.Stop == nil || result.Stop.Code != tc.code || result.CleanCompletion || result.ExitCode != 1 {
				t.Fatalf("result: stop %v, clean %v, exit %d", result.Stop, result.CleanCompletion, result.ExitCode)
			}
			if stop := latch.Stop(); stop == nil || stop.Code != tc.code || ctx.Err() != context.Canceled {
				t.Fatalf("engine stop did not cancel the invocation: stop %v, context %v", stop, ctx.Err())
			}
		})
	}
}
