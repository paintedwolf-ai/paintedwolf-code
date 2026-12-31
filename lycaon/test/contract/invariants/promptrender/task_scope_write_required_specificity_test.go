package promptrender

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

// TestTaskScopeWriteRequiredNextStepsSpecificity verifies Decisions 128 and 135
// render-time specificity on TASK_SCOPE_WRITE_REQUIRED across adjacent
// recipient tool-availability states through the real OAR next-steps renderer.
func TestTaskScopeWriteRequiredNextStepsSpecificity(t *testing.T) {
	t.Parallel()
	s, err := LoadStock(t.Context())
	if err != nil {
		t.Fatalf("LoadStock: %v", err)
	}
	bundle, err := loadEffectiveOARNextStepsBundle(s)
	if err != nil {
		t.Fatalf("loadEffectiveOARNextStepsBundle: %v", err)
	}
	var rule *oar.Rule
	for _, r := range bundle.nextStepRules {
		if r.ID == "TASK_SCOPE_WRITE_REQUIRED" {
			rule = r
			break
		}
	}
	if rule == nil {
		t.Fatal("TASK_SCOPE_WRITE_REQUIRED rule not found in effective OAR bundle")
	}

	cases := []struct {
		name      string
		request   toolreach.Request
		wantCalls []string
		wantSub   []string
		forbidSub []string
		wantEmpty bool
	}{
		{
			name:      "task_and_instruct_worker_active",
			request:   toolreach.Offered([]string{"task", "instruct_worker"}),
			wantCalls: []string{"task", "task", "instruct_worker"},
			wantSub: []string{
				`task(scope.mode="read"`,
				`task(agent_type="implementer", scope.mode="write"`,
				"eligible worker to a mutation-capable profile between rounds",
				`instruct_worker(agent_type="implementer"`,
				"scope follows the agent",
			},
			forbidSub: []string{toolreach.LoaderTool},
		},
		{
			name: "task_active_instruct_worker_deferred",
			request: toolreach.Freeze(
				[]string{"task", toolreach.LoaderTool},
				toolsurface.Compile(nil, []string{"instruct_worker"}),
			),
			wantCalls: []string{"task", "task", toolreach.LoaderTool},
			wantSub: []string{
				`task(scope.mode="read"`,
				`task(agent_type="implementer", scope.mode="write"`,
				"eligible worker to a mutation-capable profile between rounds",
				`request_tools(need="instruct_worker")`,
				"scope follows the agent",
			},
			forbidSub: []string{"`instruct_worker("},
		},
		{
			name:      "task_only_no_instruct_worker",
			request:   toolreach.Offered([]string{"task"}),
			wantCalls: []string{"task", "task"},
			wantSub: []string{
				`task(scope.mode="read"`,
				`task(agent_type="implementer", scope.mode="write"`,
			},
			forbidSub: []string{
				"instruct_worker",
				"switching",
				"between rounds",
				"eligible worker",
				"existing worker",
				"scope follows the agent",
			},
		},
		{
			name:      "instruct_worker_only_no_task",
			request:   toolreach.Offered([]string{"instruct_worker"}),
			wantCalls: []string{"instruct_worker"},
			wantSub: []string{
				"eligible worker to a mutation-capable profile between rounds",
				`instruct_worker(agent_type="implementer"`,
				"scope follows the agent",
			},
			forbidSub: []string{
				"`task(",
				"scope.mode: write",
				"read-only survey",
				"starting",
				"Optional paths",
			},
		},
		{
			name:      "neither_tool_available",
			request:   toolreach.Request{},
			wantCalls: nil,
			wantEmpty: true,
			forbidSub: []string{
				"task",
				"instruct_worker",
				"scope.mode: write",
				"switching",
				"starting",
				"between rounds",
				"agent_type",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gc := oar.NewGuardContext()
			gc.Reach = tc.request
			gc.ObservationData = map[string]any{
				"agent_type": "implementer",
				"scope_mode": "read",
				"tool":       "task",
			}
			gc.ObserveToolCall("task", map[string]any{
				"agent_type": "implementer",
			})
			got := oar.ResolveNextSteps(t.Context(), rule, gc)
			if got.Err != nil {
				t.Fatalf("ResolveNextSteps(%s) unexpected error: %v", tc.name, got.Err)
			}
			t.Logf("PAIRED_OUTPUT[%s]: %q", tc.name, got.Text)

			var calls []string
			for _, c := range got.Calls {
				calls = append(calls, c.Tool)
			}
			if !slices.Equal(calls, tc.wantCalls) {
				t.Fatalf("calls = %v, want %v (text=%q)", calls, tc.wantCalls, got.Text)
			}
			if tc.wantEmpty && got.Text != "" {
				t.Fatalf("expected empty next_steps when neither tool is available, got %q", got.Text)
			}
			for _, sub := range tc.wantSub {
				if !strings.Contains(got.Text, sub) {
					t.Errorf("missing %q in rendered text: %q", sub, got.Text)
				}
			}
			for _, sub := range tc.forbidSub {
				if strings.Contains(got.Text, sub) {
					t.Errorf("unexpected %q in rendered text: %q", sub, got.Text)
				}
			}

			facts := oarcopy.FactsFromData(gc.ObservationData)
			facts[oar.NextStepsFact] = got.Text
			renderedFix := strings.TrimSpace(oarcore.RenderCopy(rule.Copy.Fix, facts))
			if renderedFix == "" {
				t.Fatalf("rule.Copy.Fix rendered empty for %s", tc.name)
			}
			if tc.wantEmpty {
				if !strings.Contains(renderedFix, "read-only profile") || !strings.Contains(renderedFix, "write-workspace authority") {
					t.Errorf("unexpected empty-reach fix fallback: %q", renderedFix)
				}
			} else if renderedFix != strings.TrimSpace(got.Text) {
				t.Errorf("rule.Copy.Fix = %q, want %q when next_steps is non-empty", renderedFix, got.Text)
			}
			for _, sub := range tc.forbidSub {
				if strings.Contains(renderedFix, sub) {
					t.Errorf("unexpected %q in rendered fix: %q", sub, renderedFix)
				}
			}
		})
	}

	t.Run("failing_condition_reports_error", func(t *testing.T) {
		t.Parallel()
		badRule := *rule
		badRule.NextSteps = &oar.NextSteps{
			Steps: []oar.NextStep{{
				When: "invalid ===",
				Tool: "task",
				Say:  "Use {{ call }}.",
			}},
		}
		gc := oar.NewGuardContext()
		gc.Reach = toolreach.Offered([]string{"task"})
		got := oar.ResolveNextSteps(t.Context(), &badRule, gc)
		if got.Err == nil {
			t.Fatalf("expected error from invalid step condition, got nil (text=%q)", got.Text)
		}
	})
}
