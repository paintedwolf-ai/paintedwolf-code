package toolexecution

import (
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestVerifyRejectionPreservesTheDeclaredCommandAndBoundary(t *testing.T) {
	executor := NewExecutor(nil, nil, "implement")
	executor.Rejections.SetBlockPlane(stockBlockPlane(t))
	for name, args := range map[string]map[string]any{
		"command":  {"command": "python3 -B check.py"},
		"pipeline": {"pipeline": []any{"python3 -B check.py"}},
	} {
		t.Run(name, func(t *testing.T) {
			reject := &toolrejection.ToolReject{Code: policycode.SandboxDirectIpDenied}
			err := executor.Rejections.rejectBeforeInvoke(t.Context(), "verify", "coordinator", args, reject)
			refusal, ok := guidance.RefusalFromError(err)
			if !ok || refusal.Code().String() != policycode.SandboxDirectIpDenied.String() {
				t.Fatalf("verify boundary was replaced: %v", err)
			}
			failure := toolrejection.CompleteFailureMetadata(toolrejection.AsToolReject(err), "verify", "verification")
			if failure == nil || failure.Code.String() != refusal.Code().String() || failure.FailureClass != api.FailureClassIsolationRejection {
				t.Fatalf("refusal and invocation failure disagree: %+v", failure)
			}
		})
	}
}
