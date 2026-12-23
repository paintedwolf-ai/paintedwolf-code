package promptloop

import (
	"context"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/toolpolicy/toolpolicytest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type workflowRefusalProbe struct {
	toolpolicytest.NoProjectOverlay
	profiles []string
	roles    []string
}

func (p *workflowRefusalProbe) Name() string { return "workflow-invocation" }
func (p *workflowRefusalProbe) Inspect(gc *oar.GuardContext) ([]oar.Finding, error) {
	p.profiles = append(p.profiles, gc.Session.PermissionProfile)
	p.roles = append(p.roles, gc.SessionRole())
	return nil, nil
}
func (p *workflowRefusalProbe) Evaluate(context.Context, rules.EvalContext) (*rules.RuleOutcome, error) {
	return &rules.RuleOutcome{Code: policycode.SpecPostureStateForbidden}, nil
}

func TestWorkflowRefusalKeepsInvocationProfileAndRole(t *testing.T) {
	for _, test := range []struct {
		name, parent, agent, pinned, want string
		stale                             func(*tools.InvocationIdentity)
	}{
		{"implicit root", "", "", "", "coordinator", nil},
		{"root workflow", "", "coordinator", "explore_readonly", "explore_readonly", nil},
		{"worker profile", "parent", "implementer", "implement", "implement", nil},
		{"unassigned child", "parent", "", "", oar.SessionRoleWorker, nil},
		{"stale session", "", "", "other", toolcontract.CoordinatorProfileID, func(id *tools.InvocationIdentity) { id.SessionID = "elsewhere" }},
		{"stale project", "", "", "other", toolcontract.CoordinatorProfileID, func(id *tools.InvocationIdentity) { id.ProjectID = "elsewhere" }},
		{"stale parent", "parent", "worker", "other", "worker", func(id *tools.InvocationIdentity) { id.ParentSessionID = "elsewhere" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			probe := &workflowRefusalProbe{}
			code := policycode.SpecPostureStateForbidden
			rule := &oar.Rule{ID: code.String(), Code: code, Kind: oar.KindDetector, Detector: &oar.DetectorRef{Ref: probe.Name()}, Anchor: oar.AnchorToolRejected, Effect: oarcore.EffectBlock, Enforcement: "enforce"}
			pipeline := oar.NewGuardPipeline(oar.NewRuleSet([]*oar.Rule{rule}), nil, nil)
			detectors := oar.NewDetectorRegistry()
			detectors.Register(probe)
			pipeline.SetDetectors(detectors)
			pipeline.EnableAnchor(oar.AnchorToolRejected)
			engine := toolpolicy.NewEngine(toolpolicy.EngineDeps{Rules: probe, BlockPlane: &toolfeedback.BlockPlane{Pipeline: pipeline}})
			loop := NewPromptLoop(PromptLoopDeps{Context: ContextDeps{Policy: engine}})
			sess := &api.Session{ID: t.Name(), ProjectID: "project", ParentSessionID: test.parent, AgentType: test.agent}
			tc := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID, ProjectID: sess.ProjectID, ParentSessionID: test.parent, Agent: test.pinned}}
			if test.stale != nil {
				test.stale(&tc.Identity)
			}
			ctx := curationctx.WithSession(t.Context(), curationctx.Session{SessionID: "other", Agent: "stale"})
			call := api.ToolCall{ID: "call", Name: "state_start"}
			got := loop.Batch.executeOneToolCall(ctx, sess, sess.ID, "", nil, call, tc, nil, "assistant", api.CoordinatorRunContext{}, false)
			result := got.toolMsg.ToolResult
			if result == nil || result.Outcome != api.ToolResultOutcomeRejected || !slices.Equal(result.Codes, []string{code.String()}) {
				t.Fatalf("refusal not delivered %+v", result)
			}
			if !slices.Equal(probe.profiles, []string{test.want}) || !slices.Equal(probe.roles, []string{oar.SessionRoleFor(test.parent != "")}) {
				t.Fatalf("profiles %q roles %q", probe.profiles, probe.roles)
			}
		})
	}
}
