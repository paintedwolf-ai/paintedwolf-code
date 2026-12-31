package rules_test

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolscope"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestNoFolderPostureRuleOptInAgreesWithNoFolderSurface(t *testing.T) {
	engine := newBundledPostureEngine(t)
	ctx := context.Background()
	const noFolderRule = "config/packs/painted-wolf/platform/host/posture-rules/no_folder.yaml"

	allowlist, err := toolscope.NoFolderAllowlist()
	testutil.FailErr(t, "NoFolderAllowlist", err)
	if len(allowlist) == 0 {
		t.Fatal("expected non-empty no_folder_allowlist")
	}

	// Opt-in consumer with 0 roots: allowlisted no-folder surface tools are permitted.
	for _, tool := range allowlist {
		rootlessArgs, _ := toolcontract.RootlessCallArgs(tool)
		args := make(map[string]any, len(rootlessArgs))
		for _, k := range rootlessArgs {
			args[k] = "value"
		}
		out, evalErr := engine.Evaluate(ctx, rules.EvalContext{
			EvalContext: conditions.EvalContext{
				SessionPosture:   api.SessionPostureBuild,
				ToolName:         tool,
				ToolArgs:         args,
				ProjectRootCount: 0,
			},
			PostureRules: []string{noFolderRule},
		})
		testutil.FailErr(t, "evaluate allowlisted tool "+tool, evalErr)
		if !out.Allowed {
			t.Errorf("no_folder.yaml denied allowlisted tool %q at 0 roots: code=%q", tool, out.Code)
		}
	}

	// Opt-in consumer with 0 roots: root-requiring tools are denied with PROJECT_HAS_NO_ROOTS.
	for _, tool := range []string{"read", "write", "command", "verify", "terminal_open"} {
		out, evalErr := engine.Evaluate(ctx, rules.EvalContext{
			EvalContext: conditions.EvalContext{
				SessionPosture:   api.SessionPostureBuild,
				ToolName:         tool,
				ProjectRootCount: 0,
			},
			PostureRules: []string{noFolderRule},
		})
		testutil.FailErr(t, "evaluate root-requiring tool "+tool, evalErr)
		if out.Allowed || out.Code != policycode.ProjectHasNoRoots {
			t.Errorf("no_folder.yaml for %q at 0 roots = (allowed=%v, code=%q), want deny %q",
				tool, out.Allowed, out.Code, policycode.ProjectHasNoRoots)
		}
	}

	// With at least one root attached, no_folder.yaml allows root-requiring tools.
	withRoot, err := engine.Evaluate(ctx, rules.EvalContext{
		EvalContext: conditions.EvalContext{
			SessionPosture:   api.SessionPostureBuild,
			ToolName:         "read",
			ProjectRootCount: 1,
		},
		PostureRules: []string{noFolderRule},
	})
	testutil.FailErr(t, "evaluate read with 1 root", err)
	if !withRoot.Allowed {
		t.Fatalf("no_folder.yaml denied read with 1 root: code=%q", withRoot.Code)
	}

	// Without opting into no_folder.yaml, the default build posture does not evaluate it.
	withoutOptIn, err := engine.Evaluate(ctx, rules.EvalContext{
		EvalContext: conditions.EvalContext{
			SessionPosture:   api.SessionPostureBuild,
			ToolName:         "read",
			ProjectRootCount: 0,
		},
	})
	testutil.FailErr(t, "evaluate build posture without no_folder.yaml", err)
	if !withoutOptIn.Allowed {
		t.Fatalf("default build posture unexpectedly denied read without no_folder.yaml opt-in: code=%q", withoutOptIn.Code)
	}
}
