package contract

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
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

// batch8AuthorityScope selects the 5 OAR block-plane, program-policy-block,
// worker-report-acceptance, and execution-boundary refusal sites (strictly
// disjoint from PRs #3122, #3129, #3130, #3134, #3137, #3138, and #3149).
func batch8AuthorityScope(site rejectinventory.Site) bool {
	switch site.Rel {
	case "internal/toolfeedback/block_plane.go",
		"internal/toolfeedback/program_policy_block.go",
		"internal/session/workercompletion/report_acceptance.go":
		return true
	case "internal/toolexecution/execution_capability_review.go":
		return site.Line == 35
	default:
		return false
	}
}

func collectBatch8AuthorityWitnesses(t *testing.T) []rejectinventory.Witness {
	t.Helper()
	var witnesses []rejectinventory.Witness
	recordReject := func(name string, err error, wantCode, decision string) {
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
		})
	}

	ctx := t.Context()

	// 1 & 2. toolfeedback/block_plane.go:61,73 — nil and empty renderer paths.
	preInvokeRule := &oar.Rule{
		ID:          policycode.ApprovalRuleDenied.String(),
		Code:        policycode.ApprovalRuleDenied,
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
	)

	postTurnRule := &oar.Rule{
		ID:          policycode.ApprovalRuleDenied.String(),
		Code:        policycode.ApprovalRuleDenied,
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

	// 3. toolfeedback/program_policy_block.go:74 — EvaluateProgram retains block.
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

	// 4. session/workercompletion/report_acceptance.go:26 — worker report rejected.
	workerRule := &oar.Rule{
		ID:          policycode.WorkerTurnNoProse.String(),
		Code:        policycode.WorkerTurnNoProse,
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
		"WORKER_TURN_NO_PROSE",
		"field github.com/lycaon/lycaon/internal/session/workercompletion.WorkerSummaryEvalResult.HintCode",
	)

	// 5. execution_capability_review.go:36 — process_control without FS jail.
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
	)

	return witnesses
}

// TestBatch8OARAndBoundaryRefusalSitesHaveExecutableWitnesses enforces real
// production occurrence witnesses across block_plane, program_policy_block,
// worker report acceptance, and execution boundary availability.
func TestBatch8OARAndBoundaryRefusalSitesHaveExecutableWitnesses(t *testing.T) {
	inv := scanToolRejectEmission(t)
	scoped := 0
	for _, site := range inv.Sites {
		if site.Authority && batch8AuthorityScope(site) {
			scoped++
		}
	}
	if scoped != 5 {
		t.Fatalf("expected 5 batch-8 authority refusal sites, found %d", scoped)
	}

	witnesses := collectBatch8AuthorityWitnesses(t)
	unwitnessed := rejectinventory.UnwitnessedDecisions(inv, batch8AuthorityScope, witnesses)
	if len(unwitnessed) > 0 {
		for _, finding := range unwitnessed {
			t.Errorf("unwitnessed batch-8 authority refusal site: %s", finding)
		}
	}
}

// TestBatch8OARAndBoundaryRefusalWitnessGateDetectsUnwitnessedSite is the
// negative control proving that dropping a required witness fails the gate
// and names the exact unwitnessed file and refusal code.
func TestBatch8OARAndBoundaryRefusalWitnessGateDetectsUnwitnessedSite(t *testing.T) {
	inv := scanToolRejectEmission(t)
	witnesses := collectBatch8AuthorityWitnesses(t)

	for _, drop := range []struct {
		name     string
		code     string
		decision string
		wantFile string
	}{
		{
			name:     "drop worker report acceptance witness",
			code:     "WORKER_TURN_NO_PROSE",
			decision: "field github.com/lycaon/lycaon/internal/session/workercompletion.WorkerSummaryEvalResult.HintCode",
			wantFile: "internal/session/workercompletion/report_acceptance.go",
		},
		{
			name:     "drop execution_capability_review process_control witness",
			code:     policycode.SandboxExecutionBoundaryUnavailable.String(),
			decision: "field github.com/lycaon/lycaon/internal/capabilityrequest.CapabilityRequest.ProcessControl",
			wantFile: "internal/toolexecution/execution_capability_review.go",
		},
	} {
		t.Run(drop.name, func(t *testing.T) {
			reduced := slices.DeleteFunc(slices.Clone(witnesses), func(w rejectinventory.Witness) bool {
				return w.Code == drop.code && w.Decision == drop.decision
			})
			unwitnessed := rejectinventory.UnwitnessedDecisions(inv, batch8AuthorityScope, reduced)
			if len(unwitnessed) != 1 {
				t.Fatalf(
					"dropping (%s, %s) produced %d findings, want 1: %v",
					drop.code, drop.decision, len(unwitnessed), unwitnessed,
				)
			}
			if !strings.Contains(unwitnessed[0].String(), drop.wantFile) {
				t.Fatalf("expected finding for %s, got %s", drop.wantFile, unwitnessed[0])
			}
		})
	}
}
