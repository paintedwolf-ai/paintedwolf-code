package toolexecution

import (
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestRejectionPreservesTheCommandAndBoundary(t *testing.T) {
	executor := NewExecutor(nil, nil, "implement")
	executor.Rejections.SetBlockPlane(stockBlockPlane(t))
	args := map[string]any{"command": "python3 -B check.py"}
	reject := &toolrejection.ToolReject{Code: policycode.SandboxDirectIpDenied}
	err := executor.Rejections.rejectBeforeInvoke(t.Context(), "command", "coordinator", args, reject)
	refusal, ok := guidance.RefusalFromError(err)
	if !ok || refusal.Code().String() != policycode.SandboxDirectIpDenied.String() {
		t.Fatalf("boundary was replaced: %v", err)
	}
	failure := toolrejection.CompleteFailureMetadata(toolrejection.AsToolReject(err), "command", "verification")
	if failure == nil || failure.Code.String() != refusal.Code().String() || failure.FailureClass != api.FailureClassIsolationRejection {
		t.Fatalf("refusal and invocation failure disagree: %+v", failure)
	}
}
