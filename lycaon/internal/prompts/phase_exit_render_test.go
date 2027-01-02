package prompts_test

import (
	"context"
	"fmt"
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
	vars["can_write"] = map[string]bool{"phase_exits_insert": true, "verdicts_insert": true}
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
			avoid: []string{"phase_exits"},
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
				"INSERT INTO verdicts(", "CHALLENGED", "evidence_passed:survey_challenged", "INSERT INTO phase_exits(",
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
			want: []string{"INSERT INTO verdicts(", "evidence_passed:claims"},
		},
		{
			name: "human_approval",
			phase: workflowdef.PhaseDef{
				ID:            "one",
				HumanApproval: &workflowdef.HumanApprovalConfig{Blueprint: "plan"},
			},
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
			want:  []string{"`fanout_planned`", "VALUES ('next')"},
		},
		{
			name: "proof with dormant gates",
			phase: workflowdef.PhaseDef{
				ID:                 "one",
				Gates:              []string{"obligation_settled:scan"},
				AdvanceWhenGateMet: api.AdvanceWhenGateMetAuto,
			},
			gates: []presentation.PhaseGateSnapshot{{ID: "obligation_settled:scan", Dormant: true}},
			want:  []string{"`obligation_settled:scan`"},
		},
		{
			name: "proof with unread gates",
			phase: workflowdef.PhaseDef{
				ID:                 "one",
				Gates:              []string{"blueprint_present"},
				AdvanceWhenGateMet: api.AdvanceWhenGateMetAuto,
			},
			gates: []presentation.PhaseGateSnapshot{{ID: "blueprint_present", Unread: true}},
			want:  []string{"`blueprint_present`"},
		},
		{
			name: "proof with complete_when",
			phase: workflowdef.PhaseDef{
				ID:                 "one",
				CompleteWhen:       "child_run_complete",
				AdvanceWhenGateMet: api.AdvanceWhenGateMetAuto,
			},
			want: []string{"`child_run_complete`"},
		},
		{
			name: "proof with everything satisfied coordinator advances",
			phase: workflowdef.PhaseDef{
				ID:                 "one",
				Gates:              []string{"fanout_planned"},
				AdvanceWhenGateMet: api.AdvanceWhenGateMetCoordinator,
			},
			gates: []presentation.PhaseGateSnapshot{{ID: "fanout_planned", Satisfied: true}},
			want:  []string{"VALUES ('next')"},
		},
		{
			name: "proof with everything satisfied host advances",
			phase: workflowdef.PhaseDef{
				ID:                 "one",
				Gates:              []string{"fanout_planned"},
				AdvanceWhenGateMet: api.AdvanceWhenGateMetAuto,
			},
			gates: []presentation.PhaseGateSnapshot{{ID: "fanout_planned", Satisfied: true}},
			avoid: []string{"phase_exits"},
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
			want:  []string{"VALUES ('deepen')", "Accept"},
			avoid: []string{"VALUES ('approve')"},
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

// Each state of one gate reads differently, and so does who advances.
func TestPhaseExitDistinguishesGateStates(t *testing.T) {
	seen := map[string]string{}
	for _, advance := range []api.AdvanceWhenGateMet{api.AdvanceWhenGateMetCoordinator, api.AdvanceWhenGateMetAuto} {
		for _, gate := range []presentation.PhaseGateSnapshot{{}, {Satisfied: true}, {Dormant: true}, {Unread: true}} {
			gate.ID = "fanout_planned"
			phase := workflowdef.PhaseDef{ID: "one", Gates: []string{gate.ID}, AdvanceWhenGateMet: advance}
			state := fmt.Sprintf("%s %+v", advance, gate)
			out := renderActiveWorkflow(t, presentation.ProjectPhaseExit(workflowdef.Manifest{}, phase, []presentation.PhaseGateSnapshot{gate}, nil).InjectView())
			if other, ok := seen[out]; ok {
				t.Errorf("%s reads like %s:\n%s", state, other, out)
			}
			seen[out] = state
		}
	}
}
