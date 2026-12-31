package prompts_test

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/presentation"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every exit kind is projected through ProjectPhaseExit and rendered here. A
// kind with no matching template branch emits a workflow block that says
// nothing about how the phase ends.
func renderActiveWorkflow(t *testing.T, phaseExit *inject.PhaseExitView) string {
	t.Helper()
	vars := inject.ActiveWorkflowInjectToMap(inject.ActiveWorkflowInjectData{
		WorkflowID:   "demo",
		CurrentPhase: "one",
		Phases:       []inject.ActiveWorkflowPhaseView{{ID: "one", IsCurrent: true}},
		PhaseExit:    phaseExit,
	}, nil, nil)
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	out, err := engine.Render(context.Background(), "guidance/active-workflow.md", vars)
	testutil.FailErr(t, "render active-workflow guidance", err)
	if strings.Contains(out, "{%") || strings.Contains(out, "{{") {
		t.Fatalf("unrendered template syntax in output: %q", out)
	}
	return out
}

func TestPhaseExitRendersEveryKind(t *testing.T) {
	cases := []struct {
		name           string
		phase          workflowdef.PhaseDef
		gates          []presentation.PhaseGateSnapshot
		reviewAgents   []string
		verdictOutline string
		want           []string
		avoid          []string
	}{
		{
			name:  "terminal",
			phase: workflowdef.PhaseDef{ID: "one", Terminal: true},
			want:  []string{"This is the last phase.", "no further advance"},
			avoid: []string{"workflow_advance", "Every gate for this phase is satisfied"},
		},
		{
			name: "review_loop with owed reviewers",
			phase: workflowdef.PhaseDef{
				ID:                 "one",
				AdvanceWhenGateMet: api.AdvanceWhenGateMetCoordinator,
				ReviewLoop: &workflowdef.ReviewLoopDef{
					EvidenceKey:  "survey_challenged",
					IterationCap: 1,
				},
			},
			reviewAgents:   []string{"skeptic", "web-researcher"},
			verdictOutline: "{challenges: [{cited_evidence?: [], id, statement, status}], verdict: CHALLENGED|NEEDS_INVESTIGATION}",
			want: []string{
				"`skeptic`", "`web-researcher`",
				"submit_verdict", "CHALLENGED", "evidence_passed:survey_challenged", "workflow_advance",
			},
		},
		{
			name: "review_loop with structured coverage and set-asides",
			phase: workflowdef.PhaseDef{
				ID: "one",
				ReviewLoop: &workflowdef.ReviewLoopDef{
					EvidenceKey:  "coverage",
					IterationCap: 1,
				},
			},
			verdictOutline: "{coverage: {assessments: [{disposition, id, reason}], revision}, set_asides: [{reason, scan_group_ids?}], verdict: CHALLENGED}",
			want:           []string{"coverage: {assessments: [", "set_asides: ["},
		},
		{
			name: "review_loop with no reviewers still names the verdict channel",
			phase: workflowdef.PhaseDef{
				ID: "one",
				ReviewLoop: &workflowdef.ReviewLoopDef{
					EvidenceKey:  "claims",
					IterationCap: 1,
				},
			},
			want: []string{"submit_verdict", "evidence_passed:claims"},
		},
		{
			name: "human_approval",
			phase: workflowdef.PhaseDef{
				ID:            "one",
				HumanApproval: &workflowdef.HumanApprovalConfig{Blueprint: "plan"},
			},
			want:  []string{"approves the bound document", "chat prose is not approval"},
			avoid: []string{"review bar", "Every gate for this phase is satisfied"},
		},
		{
			name: "invoke",
			phase: workflowdef.PhaseDef{
				ID:             "one",
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{WorkflowID: "child-flow"},
			},
			want: []string{"`child-flow`", "child_run_complete"},
		},
		{
			name: "proof with open gates",
			phase: workflowdef.PhaseDef{
				ID:                 "one",
				Gates:              []string{"fanout_planned"},
				AdvanceWhenGateMet: api.AdvanceWhenGateMetCoordinator,
			},
			gates: []presentation.PhaseGateSnapshot{{ID: "fanout_planned"}},
			want:  []string{"`fanout_planned`", "has not passed yet", "workflow_advance"},
		},
		{
			name: "proof with dormant gates",
			phase: workflowdef.PhaseDef{
				ID:                 "one",
				Gates:              []string{"obligation_settled:scan"},
				AdvanceWhenGateMet: api.AdvanceWhenGateMetAuto,
			},
			gates: []presentation.PhaseGateSnapshot{{ID: "obligation_settled:scan", Dormant: true}},
			want:  []string{"`obligation_settled:scan`", "has not been activated yet", "The host advances on its own"},
		},
		{
			name: "proof with unread gates",
			phase: workflowdef.PhaseDef{
				ID:                 "one",
				Gates:              []string{"blueprint_present"},
				AdvanceWhenGateMet: api.AdvanceWhenGateMetAuto,
			},
			gates: []presentation.PhaseGateSnapshot{{ID: "blueprint_present", Unread: true}},
			want:  []string{"`blueprint_present`", "could not be read just now", "neither passed nor failed"},
		},
		{
			name: "proof with complete_when",
			phase: workflowdef.PhaseDef{
				ID:                 "one",
				CompleteWhen:       "child_run_complete",
				AdvanceWhenGateMet: api.AdvanceWhenGateMetAuto,
			},
			want: []string{"This phase completes on `child_run_complete`"},
		},
		{
			name: "proof with everything satisfied coordinator advances",
			phase: workflowdef.PhaseDef{
				ID:                 "one",
				Gates:              []string{"fanout_planned"},
				AdvanceWhenGateMet: api.AdvanceWhenGateMetCoordinator,
			},
			gates: []presentation.PhaseGateSnapshot{{ID: "fanout_planned", Satisfied: true}},
			want:  []string{"Every gate for this phase is satisfied.", "call `workflow_advance`"},
		},
		{
			name: "proof with everything satisfied host advances",
			phase: workflowdef.PhaseDef{
				ID:                 "one",
				Gates:              []string{"fanout_planned"},
				AdvanceWhenGateMet: api.AdvanceWhenGateMetAuto,
			},
			gates: []presentation.PhaseGateSnapshot{{ID: "fanout_planned", Satisfied: true}},
			want:  []string{"Every gate for this phase is satisfied.", "The host advances on its own once the gates pass."},
			avoid: []string{"workflow_advance"},
		},
		{
			name: "choice transitions split by actor",
			phase: workflowdef.PhaseDef{
				ID: "one",
				Transitions: []workflowdef.PhaseTransitionDef{
					{ID: "deepen", Label: "Go deeper", Actors: []string{workflowdef.TransitionActorCoordinator}},
					{ID: "approve", Label: "Accept", Actors: []string{"human"}},
				},
			},
			want:  []string{`workflow_transition(transition_id="deepen")`, "human takes this one"},
			avoid: []string{`workflow_transition(transition_id="approve")`},
		},
	}

	baseline := renderActiveWorkflow(t, nil)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			view := presentation.ProjectPhaseExit(workflowdef.Manifest{}, tc.phase, tc.gates, tc.reviewAgents).InjectView()
			view.VerdictOutline = tc.verdictOutline
			out := renderActiveWorkflow(t, view)
			if out == baseline {
				t.Fatal("phase exit had no effect on the workflow")
			}
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Errorf("phase exit %q missing %q in:\n%s", tc.name, want, out)
				}
			}
			for _, avoid := range tc.avoid {
				if strings.Contains(out, avoid) {
					t.Errorf("phase exit %q must not contain %q in:\n%s", tc.name, avoid, out)
				}
			}
		})
	}
}
