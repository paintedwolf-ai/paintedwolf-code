package toolhost

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// TestReview989PythonSessionPolicyEnforcesProjectWriteRules verifies Item 5:
// direct Python workspace writes are stopped before admission when project rules
// deny tool_is_write, preserving the exact project rule rejection code while
// allowing workspace reads and scratch writes under the same rule.
func TestReview989PythonSessionPolicyEnforcesProjectWriteRules(t *testing.T) {
	reg := conditions.NewConditionRegistry()
	if err := conditions.RegisterCoreConditions(reg, conditions.CoreDeps{}); err != nil {
		t.Fatalf("register core conditions: %v", err)
	}

	var tc tools.ToolContext
	tc.Effects.EvaluateNativeRules = func(_ context.Context, bound toolcontract.BoundOperation, _ map[string]any) error {
		isWrite, err := reg.Evaluate("tool_is_write", conditions.EvalContext{
			ToolName:        bound.Definition().ReadOnlyFacts().Identity,
			NativeOperation: &bound,
		})
		if err != nil {
			return err
		}
		if isWrite {
			return &toolrejection.ToolReject{
				Code: "PROJECT_DENY_WRITE",
				Data: map[string]any{"rule": "deny_write"},
			}
		}
		return nil
	}

	capture := &pythonRuleRejection{}
	policy := buildPythonSessionPolicy(tc, "python", false, capture)
	ctx := context.Background()

	// 1. Workspace read is allowed under when: tool_is_write.
	readDec := policy(ctx, pythonruntime.ReachedOperation{
		Family: pythonruntime.EffectFilesystemRead,
		Target: pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "workspace", RelPath: "README.md"},
	})
	if readDec.Kind != pythonruntime.DecisionAllow {
		t.Fatalf("workspace read decision = %+v, want DecisionAllow", readDec)
	}
	if capture.get() != nil {
		t.Fatalf("workspace read unexpectedly recorded rejection: %+v", capture.get())
	}

	// 2. Scratch write is not blocked by workspace project write rule.
	scratchDec := policy(ctx, pythonruntime.ReachedOperation{
		Family: pythonruntime.EffectFilesystemWrite,
		Target: pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceScratch, RootID: "scratch", RelPath: "tmp.txt"},
	})
	if scratchDec.Kind != pythonruntime.DecisionAllow {
		t.Fatalf("scratch write decision = %+v, want DecisionAllow", scratchDec)
	}

	// 3. Workspace write triggers DecisionStop and records exact PROJECT_DENY_WRITE.
	writeDec := policy(ctx, pythonruntime.ReachedOperation{
		Family: pythonruntime.EffectFilesystemWrite,
		Target: pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "workspace", RelPath: "out.txt"},
	})
	if writeDec.Kind != pythonruntime.DecisionStop {
		t.Fatalf("workspace write decision = %+v, want DecisionStop", writeDec)
	}
	gotReject := capture.get()
	if gotReject == nil || gotReject.Code != "PROJECT_DENY_WRITE" {
		t.Fatalf("captured rule rejection = %+v, want PROJECT_DENY_WRITE", gotReject)
	}
	merged := mergePythonRuleRejection(&toolrejection.ToolReject{
		Code: string(pythonruntime.StopEffectNotAllowed),
		Data: map[string]any{"prior_completed_effects": 0},
	}, gotReject)
	if merged.Code != "PROJECT_DENY_WRITE" || merged.Data["stopped_operation"] != "workspace publication" || merged.Data["prior_completed_effects"] != 0 {
		t.Fatalf("merged terminal reject = %+v", merged)
	}
}
