package tools_test

import (
	"context"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"testing"

	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestApprovalPolicyEvaluateForListDelegatesAskTools(t *testing.T) {
	t.Parallel()
	boundary := sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t))
	approvalStore := isolatedApprovalStore(t)
	// Standard auto-approves contained delete; assert delegation by explicitly asking on it.
	testutil.FailErr(t, "PutGlobal", approvalStore.UpdateGlobal(testutil.SetTo(settings.ApprovalConfig{
		Rules: []settings.ApprovalRule{
			{Category: settings.ApprovalCategoryTool, Pattern: "delete", Effect: settings.ApprovalEffectAsk},
		},
	})))
	gate := settings.NewRuleApprovalGate(approvalStore, settingstest.EmptySources())
	wrapped := toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), gate)

	ctx := context.Background()
	eval := platform.PolicyContext{
		ProfileID: "implement",
		ToolName:  "delete",
	}
	listDecision, err := wrapped.EvaluateForList(ctx, eval)
	testutil.FailErr(t, "EvaluateForList", err)
	if listDecision == nil || !listDecision.Allowed {
		t.Fatalf("delete should be list-visible on profile; got %+v", listDecision)
	}

	invokeDecision, err := wrapped.Evaluate(ctx, eval)
	testutil.FailErr(t, "Evaluate", err)
	if invokeDecision == nil || invokeDecision.Allowed || !invokeDecision.RequiresApproval {
		t.Fatalf("delete invoke should require approval; got %+v", invokeDecision)
	}
}

func TestApprovalPolicyEvaluateForListWriteAutoApprove(t *testing.T) {
	t.Parallel()
	boundary := sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t))
	approvalStore := isolatedApprovalStore(t)
	gate := settings.NewRuleApprovalGate(approvalStore, settingstest.EmptySources())
	wrapped := toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), gate)

	ctx := context.Background()
	eval := platform.PolicyContext{
		ProfileID: "implement",
		ToolName:  "write",
	}
	decision, err := wrapped.EvaluateForList(ctx, eval)
	testutil.FailErr(t, "EvaluateForList", err)
	if decision == nil || !decision.Allowed {
		t.Fatalf("write should be list-visible; got %+v", decision)
	}
	invoke, err := wrapped.Evaluate(ctx, eval)
	testutil.FailErr(t, "Evaluate", err)
	if invoke == nil || !invoke.Allowed {
		t.Fatalf("write invoke should auto-approve; got %+v", invoke)
	}
}

func TestApprovalPolicyListIncludesDeleteOnExecutor(t *testing.T) {
	t.Parallel()
	boundary := sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t))
	approvalStore := isolatedApprovalStore(t)
	gate := settings.NewRuleApprovalGate(approvalStore, settingstest.EmptySources())
	policy := toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), gate)
	reg := tools.NewDefaultRegistry()
	for _, name := range []string{"delete", "write"} {
		n := name
		if err := reg.Register(n, func(context.Context, map[string]any, tools.ToolContext) (string, error) {
			return n, nil
		}); err != nil {
			testutil.FailErr(t, "reg.Register failed", err)
		}
	}
	exec := toolexecution.NewExecutor(policy, reg, "implement")
	listed, err := exec.Metadata.List(context.Background(), platform.ToolFilter{ProfileID: "implement"})
	testutil.FailErr(t, "List", err)
	names := make(map[string]struct{}, len(listed))
	for _, meta := range listed {
		names[meta.Name] = struct{}{}
	}
	for _, want := range []string{"delete", "write"} {
		if _, ok := names[want]; !ok {
			t.Fatalf("List missing %q; have %v", want, names)
		}
	}
}
