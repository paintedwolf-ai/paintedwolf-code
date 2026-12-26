package contract

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/test/contract/internal/rejectinventory"
)

func collectBatch8AuthorityWitnesses(t *testing.T) []rejectinventory.Witness {
	t.Helper()
	var witnesses []rejectinventory.Witness
	recordReject := func(name string, err error, wantCode, decision string, sources ...rejectinventory.Source) {
		t.Helper()
		var gotCode string
		if reject := toolrejection.AsToolReject(err); reject != nil {
			gotCode = reject.Code.String()
		} else if refusal, ok := guidance.RefusalFromError(err); ok {
			gotCode = refusal.Code().String()
		} else {
			var direct *toolrejection.ToolReject
			if errors.As(err, &direct) && direct != nil {
				gotCode = direct.Code.String()
			} else {
				t.Fatalf("%s: expected ToolReject or Refusal, got %v", name, err)
			}
		}
		if gotCode != wantCode {
			t.Fatalf("%s: reject code = %q, want %q", name, gotCode, wantCode)
		}
		witnesses = append(witnesses, rejectinventory.Witness{
			Code:     gotCode,
			Decision: decision,
			Sources:  sources,
		})
	}

	ctx := t.Context()

	preInvokeRule := &oar.Rule{
		ID:          policycode.ApprovalRuleDenied.String(),
		Kind:        oar.KindPolicy,
		Anchor:      oar.AnchorToolPreInvoke,
		Effect:      oarcore.EffectBlock,
		Enforcement: "enforce",
	}
	preInvokePipeline := oar.NewGuardPipeline(oar.NewRuleSet([]*oar.Rule{preInvokeRule}), nil, nil)
	preInvokePipeline.EnableAnchor(oar.AnchorToolPreInvoke)

	bpNilRenderer := &toolfeedback.BlockPlane{Pipeline: preInvokePipeline}
	err := bpNilRenderer.Evaluate(ctx, oar.AnchorToolPreInvoke, "read", "implement", nil, nil)
	recordReject(
		"block_plane nil renderer fallback",
		err,
		policycode.ApprovalRuleDenied.String(),
		"field github.com/lycaon/lycaon/internal/toolfeedback.BlockPlane.Renderer",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolfeedback.BlockPlane)(nil), "renderBlock"), Target: rejectinventory.DecisionIdentity(toolrejection.FormatDecisionReject), Branch: "if =="},
	)

	postTurnRule := &oar.Rule{
		ID:          policycode.ApprovalRuleDenied.String(),
		Kind:        oar.KindPolicy,
		Anchor:      oar.AnchorCoordinatorPostTurn,
		Effect:      oarcore.EffectBlock,
		Enforcement: "enforce",
	}
	postTurnPipeline := oar.NewGuardPipeline(oar.NewRuleSet([]*oar.Rule{postTurnRule}), nil, nil)
	postTurnPipeline.EnableAnchor(oar.AnchorCoordinatorPostTurn)
	bpEmptyRenderer := &toolfeedback.BlockPlane{
		Pipeline: postTurnPipeline,
		Renderer: oar.NewRenderer(nil, nil),
	}
	emptyEngine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	if err := emptyEngine.Register("guidance/reject/_reject.md", ""); err != nil {
		t.Fatalf("register empty reject template: %v", err)
	}
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(emptyEngine))
	err = bpEmptyRenderer.Evaluate(ctx, oar.AnchorCoordinatorPostTurn, "read", "implement", nil, nil)
	guidance.SetGuidanceRenderer(
		prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})),
	)
	if toolrejection.AsToolReject(err) == nil {
		t.Fatalf("empty rendered block must use the structured fallback, got %v", err)
	}
	recordReject(
		"block_plane empty rendered block fallback",
		err,
		policycode.ApprovalRuleDenied.String(),
		"github.com/lycaon/lycaon/internal/oar.FirstBlock",
	)

	err = bpNilRenderer.EvaluateProgram(
		ctx,
		oar.AnchorToolPreInvoke,
		"read",
		"implement",
		nil,
		nil,
		func(context.Context, int64) error { return nil },
	)
	recordReject(
		"program_policy_block retained block",
		err,
		policycode.ApprovalRuleDenied.String(),
		"field github.com/lycaon/lycaon/internal/oar.Decision.Effect",
	)

	workerRule := &oar.Rule{
		ID:          policycode.ApprovalRuleDenied.String(),
		Kind:        oar.KindPolicy,
		Anchor:      oar.AnchorWorkerReportCheck,
		Effect:      oarcore.EffectBlock,
		Enforcement: "enforce",
	}
	workerPipeline := oar.NewGuardPipeline(oar.NewRuleSet([]*oar.Rule{workerRule}), nil, nil)
	workerPipeline.EnableAnchor(oar.AnchorWorkerReportCheck)
	_, err = workercompletion.AcceptWorkerReport(ctx, "b8-job", workercompletion.WorkerSummaryEvalInput{
		AgentType:      "security-reviewer",
		ChildSessionID: "b8-child",
		Pipeline:       workerPipeline,
		Report: workercompletion.WorkerCompletionReport{
			LegStatus: "partial",
			Brief:     "",
		},
	})
	recordReject(
		"worker_report_acceptance rejected by OAR rule",
		err,
		policycode.ApprovalRuleDenied.String(),
		"field github.com/lycaon/lycaon/internal/session/workercompletion.WorkerSummaryEvalResult.HintCode",
	)

	reg := tools.NewDefaultRegistry()
	if err := reg.Register("command", func(
		context.Context,
		map[string]any,
		tools.ToolContext,
	) (string, error) {
		t.Fatal("unexpected tool dispatch: expected execution boundary refusal")
		return "", nil
	}); err != nil {
		t.Fatalf("register command: %v", err)
	}
	cmdContract, ok := toolcontract.Lookup("command")
	if !ok {
		t.Fatal("command tool contract missing")
	}
	exec := toolexecution.NewExecutor(nil, reg, "implement")
	_, err = exec.Invoke(ctx, "command", map[string]any{
		"command":            "ps",
		"capability_request": map[string]any{"process_control": true},
	}, tools.ToolContext{
		Invocation: tools.Invocation{Contract: cmdContract},
		Identity:   tools.InvocationIdentity{SessionID: "b8-chat", ToolCallID: "call-b8"},
	})
	recordReject(
		"process_control without fs jail",
		err,
		policycode.SandboxExecutionBoundaryUnavailable.String(),
		"field github.com/lycaon/lycaon/internal/capabilityrequest.CapabilityRequest.ProcessControl",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.ProcessAuthority)(nil), "reviewExecutionCapabilities"), Target: rejectCarrier},
	)

	edits := tools.NewDefaultRegistry()
	before := "old\n"
	if err := edits.Register("command", func(ctx context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
		return "", tc.ReviewFileChanges(ctx, tools.ProposedText("notes.txt", &before, "new\n"))
	}); err != nil {
		t.Fatalf("register editing command: %v", err)
	}
	_, err = toolexecution.NewExecutor(retiredEditorDenied{}, edits, "implement").Invoke(ctx, "command", map[string]any{
		"command": "sed -i s/old/new/ notes.txt",
	}, tools.ToolContext{
		Invocation: tools.Invocation{Contract: cmdContract},
		Identity:   tools.InvocationIdentity{SessionID: "b8-chat", ToolCallID: "call-b8-edit"},
	})
	recordReject(
		"edit under a profile that denies a retired editor",
		err,
		policycode.CommandOperationNotAllowed.String(),
		"(*github.com/lycaon/lycaon/internal/toolexecution.Metadata).explicitToolDenied",
		rejectinventory.Source{Function: "(*github.com/lycaon/lycaon/internal/toolexecution.Executor).checkRetiredEdit", Target: rejectCarrier},
	)

	return witnesses
}

// retiredEditorDenied allows every call under a profile that denies one
// retired editing tool.
type retiredEditorDenied struct{}

func (retiredEditorDenied) Evaluate(context.Context, platform.PolicyContext) (*platform.PolicyDecision, error) {
	return &platform.PolicyDecision{Allowed: true}, nil
}

func (retiredEditorDenied) ExplicitToolDenied(_ context.Context, _, tool string) (bool, error) {
	return tool == toolcontract.RetiredEditors()[0], nil
}
