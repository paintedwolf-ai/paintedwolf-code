package toolpolicy

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestEvaluateReachedEffectEnforcesProjectRulesWithoutFabricatedContract verifies
// Decision 992: EvaluateReachedEffect evaluates project overlay rules using the
// narrow typed ReachedEffect input, preserving actual initiating tool ("python"
// vs "command"), target path, and mutation vs read-only semantics.
func TestEvaluateReachedEffectEnforcesProjectRulesWithoutFabricatedContract(t *testing.T) {
	t.Parallel()
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
	testutil.FailErr(t, "build conditions registry", err)

	projectDir := t.TempDir()
	rulesDir := rules.ProjectRulesDir(projectDir)
	testutil.FailErr(t, "create rules dir", os.MkdirAll(rulesDir, 0o755))
	rulesFile := filepath.Join(rulesDir, "rules.yaml")
	testutil.FailErr(t, "write project rule", os.WriteFile(rulesFile, []byte(`
rules:
  - when: tool_is_write
    code: PROJECT_DENY_WRITE
    message: workspace write denied
`), 0o644))

	overlay := rules.NewProjectRulesOverlay(reg, declaringCatalog("sess-1", "PROJECT_DENY_WRITE"))
	ruleEngine, err := rules.NewPostureRuleEngine(stubPosturesSource{}, map[string]*rules.RulesConfig{"noop": {}}, reg)
	testutil.FailErr(t, "build posture rule engine", err)
	ruleEngine.Overlay = overlay
	ruleEngine.ProjectSettingsApply = func(context.Context, string) bool { return true }

	eng := NewEngine(EngineDeps{
		Rules: ruleEngine,
		OverlayRootPaths: func(context.Context, *api.Session) []string {
			return []string{projectDir}
		},
	})
	effectEval, ok := eng.(ReachedEffectRuleEvaluator)
	if !ok {
		t.Fatal("engine does not implement ReachedEffectRuleEvaluator")
	}

	sess := &api.Session{
		ID:            "sess-1",
		ProjectID:     "proj-1",
		Posture:       api.SessionPostureBuild,
		WorkspacePath: projectDir,
		AgentType:     "implementer",
	}
	mutation, err := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	testutil.FailErr(t, "mutation effects", err)
	readOnly, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	testutil.FailErr(t, "readonly effects", err)

	ctx := context.Background()
	for _, initiatingTool := range []string{"python", "command"} {
		// Mutation effect is denied with PROJECT_DENY_WRITE.
		err := effectEval.EvaluateReachedEffect(ctx, sess, toolcontract.ReachedEffect{
			InitiatingTool: initiatingTool,
			TargetPath:     "src/out.txt",
			Effects:        mutation,
		})
		reject := toolrejection.AsToolReject(err)
		if reject == nil || reject.Code.String() != "PROJECT_DENY_WRITE" {
			t.Fatalf("%s mutation effect = %v, want PROJECT_DENY_WRITE", initiatingTool, err)
		}

		// Read-only effect under the same rule is allowed.
		if err := effectEval.EvaluateReachedEffect(ctx, sess, toolcontract.ReachedEffect{
			InitiatingTool: initiatingTool,
			TargetPath:     "src/in.txt",
			Effects:        readOnly,
		}); err != nil {
			t.Fatalf("%s read-only effect unexpectedly denied: %v", initiatingTool, err)
		}
	}

	// Rule targeting tool_is_command distinguishes initiating tool "command" from "python".
	testutil.FailErr(t, "write command rule", os.WriteFile(rulesFile, []byte(`
rules:
  - when: tool_is_command
    code: PROJECT_DENY_CMD
    message: command denied
`), 0o644))
	overlay = rules.NewProjectRulesOverlay(reg, declaringCatalog("sess-1", "PROJECT_DENY_CMD"))
	ruleEngine.Overlay = overlay

	if err := effectEval.EvaluateReachedEffect(ctx, sess, toolcontract.ReachedEffect{
		InitiatingTool: "python",
		TargetPath:     "src/out.txt",
		Effects:        mutation,
	}); err != nil {
		t.Fatalf("direct python must not match tool_is_command: %v", err)
	}
	cmdErr := effectEval.EvaluateReachedEffect(ctx, sess, toolcontract.ReachedEffect{
		InitiatingTool: "command",
		TargetPath:     "src/out.txt",
		Effects:        mutation,
	})
	if reject := toolrejection.AsToolReject(cmdErr); reject == nil || reject.Code.String() != "PROJECT_DENY_CMD" {
		t.Fatalf("embedded command effect = %v, want PROJECT_DENY_CMD", cmdErr)
	}
}
