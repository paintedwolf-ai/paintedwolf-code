package toolhost

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/policycodetest"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
)

// TestPythonSessionPolicyEnforcesProjectWriteRules verifies for both direct
// ("python") and embedded ("command") routes that workspace writes are stopped
// before admission using toolcontract.ReachedEffect preserving initiating tool,
// exact target path (including legal leading/trailing spaces), and CommandMutation
// semantics, while workspace reads and @scratch writes remain allowed.
func TestPythonSessionPolicyEnforcesProjectWriteRules(t *testing.T) {
	denyWrite := policycodetest.Declare(t, "PROJECT_DENY_WRITE")
	reg := conditions.NewRegistry()
	if err := conditions.RegisterCoreConditions(reg, conditions.CoreDeps{}); err != nil {
		t.Fatalf("register core conditions: %v", err)
	}

	const exactSpacePath = " dir/ lead space.txt "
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
						Code: denyWrite,
						Data: map[string]any{"rule": "deny_write"},
					}
				}
				return nil
			}

			capture := &pythonRuleRejection{}
			policy := buildPythonSessionPolicy(tc, native.NewPythonMutationDoor(tc, nil).WithOperation(initiatingTool), false, false, capture)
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

			// 3. Workspace write triggers DecisionStop preserving exact path identity (no trimming).
			writeDec := policy(ctx, pythonruntime.ReachedOperation{
				Family: pythonruntime.EffectFilesystemWrite,
				Target: pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "workspace", RelPath: exactSpacePath},
			})
			if writeDec.Kind != pythonruntime.DecisionStop {
				t.Fatalf("workspace write decision = %+v, want DecisionStop", writeDec)
			}
			if len(seen) != 1 || seen[0].InitiatingTool != initiatingTool || seen[0].TargetPath != exactSpacePath || !seen[0].Effects.Allows(pyEffectMutation) {
				t.Fatalf("recorded reached effect = %+v, want initiating=%q exact target=%q mutation", seen, initiatingTool, exactSpacePath)
			}
			gotReject := capture.get()
			if gotReject == nil || gotReject.Code != denyWrite {
				t.Fatalf("captured rule rejection = %+v, want PROJECT_DENY_WRITE", gotReject)
			}
			merged := mergePythonRuleRejection(&toolrejection.ToolReject{
				Code: policycode.CommandEffectNotAllowed,
				Data: map[string]any{"prior_completed_effects": 0},
			}, gotReject)
			if merged.Code != denyWrite || merged.Data["stopped_operation"] != "workspace publication" || merged.Data["prior_completed_effects"] != 0 {
				t.Fatalf("merged terminal reject = %+v", merged)
			}
		})
	}
}

// A rename changes two paths, and a rule on either one stops it before the
// program goes on.
func TestPythonRenameAsksRulesAboutBothPaths(t *testing.T) {
	protected := policycodetest.Declare(t, "PROJECT_PROTECTED_PATH")
	var tc tools.ToolContext
	tc.Effects.EvaluateEffectRules = func(_ context.Context, effect toolcontract.ReachedEffect) error {
		if effect.TargetPath == "protected.txt" {
			return &toolrejection.ToolReject{Code: protected}
		}
		return nil
	}
	target := func(rel string) pythonruntime.CanonicalTarget {
		return pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "workspace", RelPath: rel}
	}
	policy := buildPythonSessionPolicy(tc, native.NewPythonMutationDoor(tc, nil), false, false, nil)
	for _, move := range []struct {
		from, to string
		want     pythonruntime.DecisionKind
	}{
		{"free.txt", "other.txt", pythonruntime.DecisionAllow},
		{"free.txt", "protected.txt", pythonruntime.DecisionStop},
		{"protected.txt", "free.txt", pythonruntime.DecisionStop},
	} {
		destination := target(move.to)
		decision := policy(t.Context(), pythonruntime.ReachedOperation{
			Family: pythonruntime.EffectFilesystemWrite, Operation: "rename", Target: target(move.from), Destination: &destination,
		})
		if decision.Kind != move.want {
			t.Errorf("%s to %s: %+v, want %s", move.from, move.to, decision, move.want)
		}
	}
}
