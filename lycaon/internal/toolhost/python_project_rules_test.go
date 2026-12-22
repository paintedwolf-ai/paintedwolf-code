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

// TestReview989PythonSessionPolicyEnforcesProjectWriteRules verifies Item 5 &
// Decision 992 for both direct ("python") and embedded ("command") routes:
// workspace writes are stopped before admission using the narrow typed
// toolcontract.ReachedEffect input preserving initiating tool, target path,
// and CommandMutation semantics, while workspace reads and @scratch writes
// remain allowed under when: tool_is_write.
func TestReview989PythonSessionPolicyEnforcesProjectWriteRules(t *testing.T) {
	reg := conditions.NewRegistry()
	if err := conditions.RegisterCoreConditions(reg, conditions.CoreDeps{}); err != nil {
		t.Fatalf("register core conditions: %v", err)
	}

	for _, initiatingTool := range []string{"python", "command"} {
		t.Run(initiatingTool, func(t *testing.T) {
			var seen []toolcontract.ReachedEffect
			var tc tools.ToolContext
			tc.Effects.EvaluateEffectRules = func(_ context.Context, effect toolcontract.ReachedEffect) error {
				seen = append(seen, effect)
				ef := effect
				isWrite, err := reg.Evaluate("tool_is_write", conditions.EvalContext{
					ToolName:      ef.InitiatingTool,
					ToolArgs:      map[string]any{"path": ef.TargetPath},
					ReachedEffect: &ef,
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
			policy := buildPythonSessionPolicy(tc, initiatingTool, false, capture)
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
				Target: pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "workspace", RelPath: "dir/out.txt"},
			})
			if writeDec.Kind != pythonruntime.DecisionStop {
				t.Fatalf("workspace write decision = %+v, want DecisionStop", writeDec)
			}
			if len(seen) != 1 || seen[0].InitiatingTool != initiatingTool || seen[0].TargetPath != "dir/out.txt" || !seen[0].Effects.Allows(pyEffectMutation) {
				t.Fatalf("recorded reached effect = %+v, want initiating=%q target=dir/out.txt mutation", seen, initiatingTool)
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
		})
	}
}
