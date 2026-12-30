package conditions_test

import (
	"context"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The plan_stub_valid gate and the rules engine's stub validator answer the
// same fixed verdict for each plan body.
func TestPlanStubValid(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"valid stub", conditionstest.PlanWithTasks, true},
		{"missing title", "---\nresearch_depth: none\n---\n## Goal\n\nx\n\n## Assumptions\n\nx\n\n## Plan implementation scope\n\n**Size:** small\n\n## Plan breaking changes\n\nnone\n\n## Approach\n\nship it\n", false},
		{"missing research depth", "## Goal\n\nx\n\n## Assumptions\n\nx\n", false},
		{"missing scope", "---\nresearch_depth: none\n---\n## Goal\n\nx\n\n## Assumptions\n\nx\n\n## Plan breaking changes\n\nnone\n", false},
		{"empty", "", false},
		{"approach only", "## Approach\n\nship it\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{
				BlueprintContent: func(context.Context, string, string) (string, error) {
					return tc.body, nil
				},
			})
			testutil.FailErr(t, "build conditions registry", err)
			gate, err := reg.Evaluate("plan_stub_valid", conditions.EvalContext{Ctx: t.Context(), BlueprintPath: "p1", ProjectDir: "project"})
			testutil.FailErr(t, "evaluate plan_stub_valid", err)
			if gate != tc.want {
				t.Errorf("plan_stub_valid = %v, want %v", gate, tc.want)
			}
		})
	}
}

func TestResearchSatisfiedSkipAndDepth(t *testing.T) {
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
	testutil.FailErr(t, "build conditions registry", err)
	vars := map[string]any{"phase_skipped": map[string]any{"research": true}}
	ok, err := reg.Evaluate("research_satisfied", conditions.EvalContext{Vars: vars})
	if err != nil || !ok {
		t.Fatalf("skip: ok=%v err=%v", ok, err)
	}
	ok, err = reg.Evaluate("research_satisfied", conditions.EvalContext{Vars: map[string]any{}})
	if err != nil || !ok {
		t.Fatalf("no blueprint body: ok=%v err=%v", ok, err)
	}
	deps := conditions.RegistryDeps{
		BlueprintContent: func(context.Context, string, string) (string, error) {
			return conditionstest.PlanWithTasks, nil
		},
	}
	reg, err = conditions.NewDefaultRegistry(deps)
	testutil.FailErr(t, "build conditions registry", err)
	ok, err = reg.Evaluate("research_satisfied", conditions.EvalContext{BlueprintPath: "p1", ProjectDir: "project", Vars: map[string]any{}})
	if err != nil || !ok {
		t.Fatalf("depth none: ok=%v err=%v", ok, err)
	}
}

func TestReviewLoopActiveLeaf(t *testing.T) {
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
	testutil.FailErr(t, "build conditions registry", err)
	ok, err := reg.Evaluate("review_loop_active", conditions.EvalContext{ReviewLoopActive: true})
	if err != nil || !ok {
		t.Fatalf("active: ok=%v err=%v", ok, err)
	}
	ok, err = reg.Evaluate("review_loop_active", conditions.EvalContext{})
	if err != nil || ok {
		t.Fatalf("inactive: ok=%v err=%v want false", ok, err)
	}
}

func TestResearchSatisfiedDurableAfterStamp(t *testing.T) {
	body := "---\ntitle: Ship it\nresearch_depth: light\n---\n## Goal\n\nx\n\n## Assumptions\n\nx\n\n## Plan implementation scope\n\n**Size:** s\n\n## Plan breaking changes\n\nnone\n\n## Approach\n\nship it\n"
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{
		BlueprintContent: func(context.Context, string, string) (string, error) {
			return body, nil
		},
	})
	testutil.FailErr(t, "build conditions registry", err)
	ok, err := reg.Evaluate("research_satisfied", conditions.EvalContext{BlueprintPath: "p1", ProjectDir: "project", Vars: map[string]any{}})
	if err != nil || ok {
		t.Fatalf("before stamp: ok=%v err=%v want false", ok, err)
	}
	vars := map[string]any{"gates": map[string]any{"research_satisfied": true}}
	ok, err = reg.Evaluate("research_satisfied", conditions.EvalContext{BlueprintPath: "p1", ProjectDir: "project", Vars: vars})
	if err != nil || !ok {
		t.Fatalf("after stamp: ok=%v err=%v", ok, err)
	}
}

func TestImplementWorkflowReadyRequiresTasks(t *testing.T) {
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{
		BlueprintContent: func(context.Context, string, string) (string, error) {
			return "---\nresearch_depth: none\n---\n## Goal\n\n## Assumptions\n", nil
		},
	})
	testutil.FailErr(t, "build conditions registry", err)
	ok, err := reg.Evaluate("implement_workflow_ready", conditions.EvalContext{
		BlueprintPath: "p1",
		ProjectDir:    "project",
		Vars:          map[string]any{"gates": map[string]any{"human_approval": true}},
	})
	if err != nil || ok {
		t.Fatalf("expected not ready without tasks ok=%v err=%v", ok, err)
	}
	reg, err = conditions.NewDefaultRegistry(conditions.RegistryDeps{
		BlueprintContent: func(context.Context, string, string) (string, error) {
			return conditionstest.PlanWithTasks, nil
		},
	})
	testutil.FailErr(t, "build conditions registry", err)
	ok, err = reg.Evaluate("implement_workflow_ready", conditions.EvalContext{
		BlueprintPath: "p1",
		ProjectDir:    "project",
		Vars:          map[string]any{"gates": map[string]any{"human_approval": true}},
	})
	if err != nil || !ok {
		t.Fatalf("expected ready ok=%v err=%v", ok, err)
	}
	// A refused task graph (e.g. dependency cycle) must also fail implement_workflow_ready.
	reg, err = conditions.NewDefaultRegistry(conditions.RegistryDeps{
		BlueprintContent: func(context.Context, string, string) (string, error) {
			return "---\nresearch_depth: none\n---\n## Goal\n\nX\n\n## Assumptions\n\nY\n\n" +
				`<!-- lycaon:tasks [{"id":"a","title":"A","files":["a.go"],"depends_on":["b"]},{"id":"b","title":"B","files":["b.go"],"depends_on":["a"]}] -->` + "\n", nil
		},
	})
	testutil.FailErr(t, "build conditions registry", err)
	ok, err = reg.Evaluate("implement_workflow_ready", conditions.EvalContext{
		BlueprintPath: "p1",
		ProjectDir:    "project",
		Vars:          map[string]any{"gates": map[string]any{"human_approval": true}},
	})
	if err != nil || ok {
		t.Fatalf("expected refused task graph not ready ok=%v err=%v", ok, err)
	}
	// A task whose title consists only of a stripped host block must fail implement_workflow_ready
	// when StripTitle is supplied, matching workerplan.ParseBlueprintLegs.
	reg, err = conditions.NewDefaultRegistry(conditions.RegistryDeps{
		BlueprintContent: func(context.Context, string, string) (string, error) {
			return "---\nresearch_depth: none\n---\n## Goal\n\nX\n\n## Assumptions\n\nY\n\n" +
				`<!-- lycaon:tasks [{"id":"a","title":"[HOST_ONLY_BLOCK]","files":["a.go"]}] -->` + "\n", nil
		},
		StripTitle: func(s string) string {
			if s == "[HOST_ONLY_BLOCK]" {
				return ""
			}
			return s
		},
	})
	testutil.FailErr(t, "build conditions registry", err)
	ok, err = reg.Evaluate("implement_workflow_ready", conditions.EvalContext{
		BlueprintPath: "p1",
		ProjectDir:    "project",
		Vars:          map[string]any{"gates": map[string]any{"human_approval": true}},
	})
	if err != nil || ok {
		t.Fatalf("expected host-block-only title not ready ok=%v err=%v", ok, err)
	}
}

func TestPlanAwaitingApproval(t *testing.T) {
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{
		BlueprintContent: func(context.Context, string, string) (string, error) {
			return conditionstest.PlanWithTasks, nil
		},
	})
	testutil.FailErr(t, "build conditions registry", err)
	ok, err := reg.Evaluate("plan_awaiting_approval", conditions.EvalContext{
		BlueprintPath:              "p1",
		Phase:                      "approve",
		PhaseDeclaresHumanApproval: true,
		Vars: map[string]any{
			"human_approval": map[string]any{"active": true},
		},
	})
	if err != nil || !ok {
		t.Fatalf("plan_awaiting_approval = %v err=%v", ok, err)
	}
}

func TestPlanAwaitingApprovalWithoutTasksMarker(t *testing.T) {
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{
		BlueprintContent: func(context.Context, string, string) (string, error) {
			return conditionstest.PlanStub, nil
		},
	})
	testutil.FailErr(t, "build conditions registry", err)
	ok, err := reg.Evaluate("plan_awaiting_approval", conditions.EvalContext{
		BlueprintPath:              "p1",
		Phase:                      "approve",
		PhaseDeclaresHumanApproval: true,
		Vars: map[string]any{
			"human_approval": map[string]any{"active": true},
		},
	})
	if err != nil || !ok {
		t.Fatalf("plan_awaiting_approval stub-only = %v err=%v", ok, err)
	}
}

// The approval belongs to whichever phase the run's manifest declares it on:
// a run saved while waiting needs no record of that phase, and the same vars
// on a phase without a human_approval declaration are not awaiting.
func TestPlanAwaitingApprovalFollowsThePhaseDeclaration(t *testing.T) {
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{})
	testutil.FailErr(t, "build conditions registry", err)
	vars := map[string]any{"human_approval": map[string]any{"active": true, "blueprint_path": "p1"}}
	for _, declares := range []bool{true, false} {
		ok, err := reg.Evaluate("plan_awaiting_approval", conditions.EvalContext{
			BlueprintPath:              "p1",
			Phase:                      "sign_off",
			PhaseDeclaresHumanApproval: declares,
			Vars:                       vars,
		})
		testutil.FailErr(t, "evaluate plan_awaiting_approval", err)
		if ok != declares {
			t.Fatalf("phase declares human_approval=%v: plan_awaiting_approval=%v", declares, ok)
		}
	}
}

func TestPlanSectionParsingRequiresWholeHeadingsAndNonEmptyBodies(t *testing.T) {
	if got := conditions.PlanSectionContent("### Goal\nnot an h2\n", "## Goal"); got != "" {
		t.Fatalf("H3 heading matched H2 Goal: %q", got)
	}
	if got := conditions.PlanSectionContent("## Goalpost\nnot goal\n", "## Goal"); got != "" {
		t.Fatalf("prefix heading matched Goal: %q", got)
	}
	if !conditions.PlanSectionMissing("## Goal\n## Assumptions\nfilled\n", "## Goal") {
		t.Fatal("empty ## Goal followed immediately by ## Assumptions must be missing")
	}
	if conditions.PlanSectionMissing("## Scope\nbounded change\n", "## Plan implementation scope", "## Scope") {
		t.Fatal("accepted alias ## Scope with body must satisfy section")
	}
	if !conditions.PlanSectionMissing("### Goal\nbody\n## Goalpost\nbody\n", "## Goal") {
		t.Fatal("neither ### Goal nor ## Goalpost may satisfy ## Goal")
	}

	// Indented code comments (4+ spaces or leading tab) must stay inside the section body.
	indentedBody := "## Goal\n    # run the tests\n\t## tabbed comment\n## Assumptions\nnext\n"
	if got := conditions.PlanSectionContent(indentedBody, "## Goal"); got != "# run the tests\n\t## tabbed comment" {
		t.Fatalf("indented comment broke section body: got %q", got)
	}
	if conditions.PlanSectionMissing(indentedBody, "## Goal") {
		t.Fatal("section starting with indented code comment must not be missing")
	}

	// Headings inside fenced code blocks (backticks or tildes) must be ignored.
	fencedBody := "## Goal\n```sh\n# comment\n## Fake heading\n```\nstill goal\n## Assumptions\n~~~sh\n## Goal\n~~~\n"
	if got := conditions.PlanSectionContent(fencedBody, "## Goal"); got != "```sh\n# comment\n## Fake heading\n```\nstill goal" {
		t.Fatalf("fenced comment broke section body: got %q", got)
	}
	if got := conditions.PlanSectionContent(fencedBody, "## Fake heading"); got != "" {
		t.Fatalf("heading inside fenced code block matched: %q", got)
	}
}
