package prompts_test

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Every exit kind is rendered here. A kind with no matching template branch
// emits a workflow block that says nothing about how the phase ends.
func renderActiveWorkflow(t *testing.T, phaseExit map[string]any) string {
	t.Helper()
	vars := map[string]any{
		"workflow_id":   "demo",
		"phases":        []map[string]any{{"id": "one", "is_current": true}},
		"current_phase": "one",
		"phase_exit":    phaseExit,
	}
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
		name  string
		exit  map[string]any
		want  []string
		avoid []string
	}{
		{
			name: "terminal",
			exit: map[string]any{"kind": "terminal"},
			// Terminal phases have no advance to talk about either way.
			avoid: []string{"workflow_advance"},
		},
		{
			name: "review_loop with owed reviewers",
			exit: map[string]any{
				"kind": "review_loop", "review_agents": []string{"skeptic", "web-researcher"},
				"review_loop_key": "survey_challenged", "review_loop_cap": 1,
				"verdict_outline": "{challenges: [{cited_evidence?: [], id, statement, status}], verdict: CHALLENGED|NEEDS_INVESTIGATION}", "coordinator_advances": true,
			},
			want: []string{"`skeptic`", "`web-researcher`",
				"submit_verdict", "CHALLENGED", "evidence_passed:survey_challenged"},
		},
		{
			name: "review_loop with structured coverage and set-asides",
			exit: map[string]any{
				"kind":            "review_loop",
				"verdict_outline": "{coverage: {assessments: [{disposition, id, reason}], revision}, set_asides: [{reason, scan_group_ids?}], verdict: CHALLENGED}",
			},
			want: []string{"coverage: {assessments: [", "set_asides: ["},
		},
		{
			name: "review_loop with no reviewers still names the verdict channel",
			exit: map[string]any{"kind": "review_loop", "review_loop_key": "claims"},
			want: []string{"submit_verdict", "evidence_passed:claims"},
		},
		{
			name:  "human_approval",
			exit:  map[string]any{"kind": "human_approval", "human_approval": true},
			avoid: []string{"review bar"},
		},
		{
			name: "invoke",
			exit: map[string]any{"kind": "invoke", "invoke_workflow_id": "child-flow"},
			want: []string{"`child-flow`", "child_run_complete"},
		},
		{
			name: "proof with open gates",
			exit: map[string]any{
				"kind": "proof", "open_gates": []string{"fanout_planned"},
				"coordinator_advances": true, "advances_on_gates": true,
			},
			want: []string{"`fanout_planned`", "workflow_advance"},
		},
		{
			name: "proof with dormant gates",
			exit: map[string]any{
				"kind": "proof", "dormant_gates": []string{"obligation_settled:scan"},
				"advances_on_gates": true,
			},
			want: []string{"`obligation_settled:scan`"},
		},
		{
			name: "proof with unread gates",
			exit: map[string]any{
				"kind": "proof", "unread_gates": []string{"worker_cycle_ready"},
				"advances_on_gates": true,
			},
			want: []string{"`worker_cycle_ready`"},
		},
		{
			name: "proof with complete_when",
			exit: map[string]any{"kind": "proof", "complete_when": "child_run_complete"},
			want: []string{"child_run_complete"},
		},
		{
			name: "proof with everything satisfied",
			exit: map[string]any{"kind": "proof", "coordinator_advances": true},
		},
		{
			name: "choice transitions split by actor",
			exit: map[string]any{
				"kind": "proof",
				"choice_transitions": []map[string]any{
					{"id": "deepen", "label": "Go deeper", "coordinator_may_fire": true},
					{"id": "approve", "label": "Accept", "actors": []string{"human"},
						"coordinator_may_fire": false},
				},
			},
			want:  []string{`workflow_transition(transition_id="deepen")`},
			avoid: []string{`workflow_transition(transition_id="approve")`},
		},
	}

	baseline := renderActiveWorkflow(t, nil)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := renderActiveWorkflow(t, tc.exit)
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
