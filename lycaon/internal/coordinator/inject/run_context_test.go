package inject

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func renderTestActiveWorkflow(t *testing.T, runCtx api.CoordinatorRunContext, snap WorkflowRuntimeSnapshot, hints *guidance.HintConfig, codes []string) string {
	t.Helper()
	renderer := testInjectRenderer(t)
	block, err := RenderActiveWorkflowInject(context.Background(), renderer, testCoordReader(t), "sess-inject-test", CoordinatorTurnFrame{RunContext: runCtx, Runtime: snap}, hints, codes, nil)
	testutil.FailErr(t, "RenderActiveWorkflowInject failed", err)
	return block
}

func TestActiveWorkflowInjectIncludesWorkflowID(t *testing.T) {
	ctx := api.CoordinatorRunContext{WorkflowID: "wf-1", RunID: "run-1", CoordinatorBrief: "brief"}
	block := renderTestActiveWorkflow(t, ctx, WorkflowRuntimeSnapshot{}, nil, nil)
	if !strings.Contains(block, "wf-1") {
		t.Fatalf("block = %q", block)
	}
}

func TestActiveWorkflowInjectMakesInheritedApprovalAuthoritative(t *testing.T) {
	block := renderTestActiveWorkflow(t, api.CoordinatorRunContext{WorkflowID: "implement"}, WorkflowRuntimeSnapshot{
		BlueprintApproval: &BlueprintApprovalView{
			Status: "approved", Origin: "inherited", ParentRunID: "parent-1",
		},
	}, nil, nil)
	for _, want := range []string{"blueprint_approval", "`approved`", "inherited from parent run `parent-1`"} {
		if !strings.Contains(block, want) {
			t.Fatalf("missing %q in:\n%s", want, block)
		}
	}
}

func TestActiveWorkflowInjectIncludesComposeBrief(t *testing.T) {
	ctx := api.CoordinatorRunContext{WorkflowID: "wf-1", CoordinatorBrief: "Use pack topology."}
	block := renderTestActiveWorkflow(t, ctx, WorkflowRuntimeSnapshot{}, nil, nil)
	if !strings.Contains(block, "Use pack topology.") {
		t.Fatalf("block = %q", block)
	}
}

func TestActiveWorkflowInjectFreeChatOmitsWorkflow(t *testing.T) {
	block := renderTestActiveWorkflow(t, api.CoordinatorRunContext{}, WorkflowRuntimeSnapshot{}, nil, nil)
	if strings.Contains(block, "**workflow**") {
		t.Fatalf("unexpected workflow line in %q", block)
	}
}

func TestActiveWorkflowInjectIncludesGateHint(t *testing.T) {
	ctx := api.CoordinatorRunContext{WorkflowID: "wf-1", FailedLeaves: []string{"human_approval"}}
	cfg := &guidance.HintConfig{HintCodes: map[string]guidance.HintEntry{
		"WORKFLOW_GATE_UNMET": {Message: "gate blocked", Fix: "fix gates"},
	}}
	block := renderTestActiveWorkflow(t, ctx, WorkflowRuntimeSnapshot{}, cfg, []string{"WORKFLOW_GATE_UNMET"})
	if !strings.Contains(block, "WORKFLOW_GATE_UNMET") || !strings.Contains(block, "failed_leaves") {
		t.Fatalf("block = %q", block)
	}
}

func TestActiveWorkflowInjectIncludesRuntimeSections(t *testing.T) {
	runCtx := api.CoordinatorRunContext{
		WorkflowID: "default-pipeline", CurrentPhase: "research", RunStatus: "running",
	}
	snap := WorkflowRuntimeSnapshot{
		Topology: "default-pipeline",
		Phases:   []WorkflowPhaseRow{{ID: "research", CompleteWhen: "topology_stage_complete", BindTopologyStage: "research"}},
	}
	block := renderTestActiveWorkflow(t, runCtx, snap, nil, nil)
	for _, want := range []string{"topology_phase_id", "(current)"} {
		if !strings.Contains(block, want) {
			t.Fatalf("missing %q in:\n%s", want, block)
		}
	}
}

func TestActiveWorkflowInjectRendersFlowBrief(t *testing.T) {
	runCtx := api.CoordinatorRunContext{WorkflowID: "plan", CurrentPhase: "review", RunStatus: "running"}
	snap := WorkflowRuntimeSnapshot{
		Phases: []WorkflowPhaseRow{
			{ID: "research", Next: "review"},
			{ID: "review", CompleteWhen: "gates_satisfied", Next: "approve",
				Gates: []WorkflowGateState{{ID: "evidence_passed:plan_review", Satisfied: false}}},
			{ID: "approve", Terminal: true},
		},
		PhaseExit: &PhaseExitView{
			Kind:                "proof",
			CoordinatorAdvances: true,
			AdvancesOnGates:     true,
			OpenGates:           []string{"evidence_passed:plan_review"},
		},
	}
	block := renderTestActiveWorkflow(t, runCtx, snap, nil, nil)
	for _, want := range []string{
		"phase 2/3 — review",
		"· terminal",
		"Gates:",
		"[ ] `evidence_passed:plan_review`",
		"### Phase exit",
		"INSERT INTO phase_exits(transition_id) VALUES ('next')",
		"Next: approve",
	} {
		if !strings.Contains(block, want) {
			t.Fatalf("missing %q in:\n%s", want, block)
		}
	}
}

func TestActiveWorkflowInjectAutoAdvancePhaseOmitsAdvanceCall(t *testing.T) {
	runCtx := api.CoordinatorRunContext{WorkflowID: "wf", CurrentPhase: "build"}
	snap := WorkflowRuntimeSnapshot{
		Phases: []WorkflowPhaseRow{
			{ID: "build", Gates: []WorkflowGateState{{ID: "child_run_complete", Satisfied: false}}},
		},
		PhaseExit: &PhaseExitView{
			Kind:            "invoke",
			AdvancesOnGates: true,
		},
	}
	block := renderTestActiveWorkflow(t, runCtx, snap, nil, nil)
	if !strings.Contains(block, "### Phase exit") {
		t.Fatalf("missing Phase exit in:\n%s", block)
	}
	if strings.Contains(block, "Advance: call") {
		t.Fatalf("must not use standalone Advance one-liner:\n%s", block)
	}
}

func TestActiveWorkflowInjectMakesStampedFanoutActionable(t *testing.T) {
	runCtx := api.CoordinatorRunContext{WorkflowID: "recon-pack", CurrentPhase: "execute"}
	snap := WorkflowRuntimeSnapshot{
		FanoutPlan: "1. **scout** — Inspect the workflow runtime",
		Phases: []WorkflowPhaseRow{{
			ID:    "execute",
			Gates: []WorkflowGateState{{ID: "phase_list_dormant_gate", Dormant: true}},
		}},
		PhaseExit: &PhaseExitView{
			Kind:            "proof",
			AdvancesOnGates: true,
			DormantGates:    []string{"exit_dormant_gate"},
		},
	}
	data := BuildActiveWorkflowInjectData(CoordinatorTurnFrame{RunContext: runCtx, Runtime: snap})
	if data.FanoutPlan != snap.FanoutPlan {
		t.Fatalf("FanoutPlan = %q, want %q", data.FanoutPlan, snap.FanoutPlan)
	}
	if data.PhaseExit == nil || data.PhaseExit.Kind != "proof" {
		t.Fatalf("PhaseExit = %+v, want kind=proof", data.PhaseExit)
	}
	if !slices.Equal(data.PhaseExit.DormantGates, []string{"exit_dormant_gate"}) || len(data.PhaseExit.OpenGates) != 0 {
		t.Fatalf("PhaseExit gates = dormant:%v open:%v, want dormant:[exit_dormant_gate] open:[]", data.PhaseExit.DormantGates, data.PhaseExit.OpenGates)
	}
	if len(data.UnsatisfiedGateLeaves) != 0 {
		t.Fatalf("UnsatisfiedGateLeaves = %v, want empty for dormant phase gate", data.UnsatisfiedGateLeaves)
	}

	withExit := renderTestActiveWorkflow(t, runCtx, snap, nil, nil)
	for _, want := range []string{"workflow_work_id", "Inspect the workflow runtime", "exit_dormant_gate"} {
		if !strings.Contains(withExit, want) {
			t.Fatalf("missing %q in:\n%s", want, withExit)
		}
	}
	if strings.Contains(withExit, "phase_list_dormant_gate") {
		t.Fatalf("unexpected phase_list_dormant_gate in:\n%s", withExit)
	}

	snapWithoutExit := snap
	snapWithoutExit.PhaseExit = &PhaseExitView{Kind: "proof"}
	withoutExit := renderTestActiveWorkflow(t, runCtx, snapWithoutExit, nil, nil)
	if strings.Contains(withoutExit, "phase_list_dormant_gate") {
		t.Fatalf("unexpected phase_list_dormant_gate without dormant exit:\n%s", withoutExit)
	}
	if strings.Contains(withoutExit, "exit_dormant_gate") {
		t.Fatalf("unexpected exit_dormant_gate without dormant exit:\n%s", withoutExit)
	}
}

func TestActiveWorkflowInjectIncludesFeedbackPhases(t *testing.T) {
	ctx := api.CoordinatorRunContext{
		FeedbackPhases: []api.ComposeFeedbackPhase{{ID: "clarify", Prompt: "pick db"}},
	}
	block := renderTestActiveWorkflow(t, ctx, WorkflowRuntimeSnapshot{}, nil, nil)
	if !strings.Contains(block, "feedback_phases") || !strings.Contains(block, "clarify") {
		t.Fatalf("block = %q", block)
	}
}

func TestActiveWorkflowInjectListsChoiceTransitions(t *testing.T) {
	runCtx := api.CoordinatorRunContext{WorkflowID: "choice", CurrentPhase: "decide", RunStatus: "running"}
	snap := WorkflowRuntimeSnapshot{
		Phases: []WorkflowPhaseRow{{ID: "decide"}},
		PhaseExit: &PhaseExitView{
			Kind:          "human_approval",
			HumanApproval: true,
			ChoiceTransitions: []PhaseExitChoiceArm{
				{ID: "deepen", Label: "Deepen research", Actors: []string{"human", "coordinator"}, CoordinatorMayFire: true},
				{ID: "critique", Label: "Run critique", Actors: []string{"human", "coordinator"}, CoordinatorMayFire: true},
			},
		},
	}
	block := renderTestActiveWorkflow(t, runCtx, snap, nil, nil)
	for _, want := range []string{"VALUES ('deepen')", "VALUES ('critique')"} {
		if !strings.Contains(block, want) {
			t.Fatalf("missing %q in:\n%s", want, block)
		}
	}
}

func TestRenderActiveWorkflowInject_NilRenderer(t *testing.T) {
	_, err := RenderActiveWorkflowInject(context.Background(), nil, testCoordReader(t), "sess-inject-test", CoordinatorTurnFrame{}, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("err = %v", err)
	}
}

func TestRenderActiveWorkflowInject_MissingSentinel(t *testing.T) {
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	if err := engine.Register("inject/active-workflow.md", "## broken"); err != nil {
		testutil.FailErr(t, "engine.Register failed", err)
	}
	renderer := prompts.NewInjectRenderer(engine)
	_, err := RenderActiveWorkflowInject(context.Background(), renderer, testCoordReader(t), "sess-inject-test", CoordinatorTurnFrame{RunContext: api.CoordinatorRunContext{WorkflowID: "wf"}}, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), ActiveWorkflowInjectSentinel) {
		t.Fatalf("err = %v", err)
	}
}

func TestWorkflowInjectNeverAdvertisesExcludedAgents(t *testing.T) {
	declared := spawn.AmbientAllowedAgents()
	roster := ResolveAgentRoster("implement_investigate", declared, 1, true, true)
	if len(roster.Excluded) == 0 {
		t.Fatal("fixture must exclude at least one agent on an empty repo")
	}
	frame := CoordinatorTurnFrame{Roster: &roster}
	frame.RunContext.WorkflowID = "wf-1"
	frame.RunContext.RunID = "run-1"
	frame.RunContext.AllowedAgents = declared
	renderer := testInjectRenderer(t)
	block, err := RenderActiveWorkflowInject(context.Background(), renderer, testCoordReader(t), "sess-inject-test", frame, nil, nil, nil)
	testutil.FailErr(t, "RenderActiveWorkflowInject failed", err)

	var allowedLine, unavailableLine, filesOnlyLine string
	for _, line := range strings.Split(block, "\n") {
		if strings.Contains(line, "**allowed_agents**") {
			allowedLine = line
		}
		if strings.Contains(line, "**unavailable this turn**") {
			unavailableLine = line
		}
		if strings.Contains(line, "**only with `files` this turn**") {
			filesOnlyLine = line
		}
	}
	if allowedLine == "" {
		t.Fatalf("allowed_agents line missing in:\n%s", block)
	}
	for _, ex := range roster.Excluded {
		if strings.Contains(allowedLine, "`"+ex.Name+"`") {
			t.Fatalf("excluded agent %q advertised as allowed: %s", ex.Name, allowedLine)
		}
		if ex.Code == policycode.RepoEmptyReadOnlyWorker {
			if !strings.Contains(filesOnlyLine, "`"+ex.Name+"`") {
				t.Fatalf("files-only agent %q not disclosed in only-with-files line:\n%s", ex.Name, block)
			}
			if strings.Contains(unavailableLine, "`"+ex.Name+"`") {
				t.Fatalf("files-only agent %q should not be in unavailable line:\n%s", ex.Name, block)
			}
			if strings.Contains(filesOnlyLine, ex.Code.String()) {
				t.Fatalf("only-with-files line exposed internal code %q:\n%s", ex.Code, filesOnlyLine)
			}
			continue
		}
		if !strings.Contains(unavailableLine, "`"+ex.Name+"` (") {
			t.Fatalf("excluded agent %q not disclosed in unavailable line:\n%s", ex.Name, block)
		}
		if strings.Contains(unavailableLine, ex.Code.String()) {
			t.Fatalf("unavailable line exposed internal code %q:\n%s", ex.Code, unavailableLine)
		}
	}
}

func testSynthesisSpawnReader(t *testing.T) prompts.Reader {
	t.Helper()
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	plan, err := prompts.CompileSurfacePlan(spawn.SurfaceImplementSynthesis, 1)
	testutil.FailErr(t, "CompileSurfacePlan", err)
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:       profiles,
		RootCount:      1,
		WebSearch:      true,
		SpawnAllowlist: spawn.AmbientAllowedAgents(),
		SessionMode:    "agent",
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: spawn.SurfaceImplementSynthesis,
		Plan:      plan,
		Offered:   (plan).ImmediateNames(),
	})
	testutil.FailErr(t, "NewReader", err)
	return reader
}

func renderTestImplementSpawn(t *testing.T, allowedAgents []string) string {
	t.Helper()
	renderer := testInjectRenderer(t)
	block, err := RenderImplementSpawnInject(context.Background(), renderer, "sess-inject-test", allowedAgents, spawn.MaxInFlightTaskWorkers, testSynthesisSpawnReader(t), false)
	testutil.FailErr(t, "RenderImplementSpawnInject failed", err)
	return block
}

func TestImplementSpawnInjectIncludesSpawnMatrix(t *testing.T) {
	block := renderTestImplementSpawn(t, spawn.AmbientAllowedAgents())
	for _, want := range []string{ImplementSpawnInjectSentinel, "`implementer`", "`repo-researcher`", "`path-explorer`", "`code-reviewer`", "DISALLOWED_AGENT", "plan-writer", fmt.Sprintf("**%d** in-flight", spawn.MaxInFlightTaskWorkers)} {
		if !strings.Contains(block, want) {
			t.Fatalf("missing %q in:\n%s", want, block)
		}
	}
}

func TestRenderImplementSpawnInject_NilRenderer(t *testing.T) {
	_, err := RenderImplementSpawnInject(context.Background(), nil, "sess-inject-test", nil, 0, prompts.Reader{}, false)
	if err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("err = %v", err)
	}
}

func TestRenderImplementSpawnInject_MissingSentinel(t *testing.T) {
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	if err := engine.Register("inject/implement-spawn.md", "## broken"); err != nil {
		testutil.FailErr(t, "engine.Register failed", err)
	}
	renderer := prompts.NewInjectRenderer(engine)
	_, err := RenderImplementSpawnInject(context.Background(), renderer, "sess-inject-test", spawn.AmbientAllowedAgents(), spawn.MaxInFlightTaskWorkers, testSynthesisSpawnReader(t), false)
	if err == nil || !strings.Contains(err.Error(), ImplementSpawnInjectSentinel) {
		t.Fatalf("err = %v", err)
	}
}

func TestReportDocumentInstructionsOnlyInEnabledPhase(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		block := renderTestActiveWorkflow(t, api.CoordinatorRunContext{WorkflowID: "fixture", RunID: "run-1"}, WorkflowRuntimeSnapshot{ReportDocumentEnabled: enabled}, nil, nil)
		for _, field := range []string{`"headline"`, `"findings"`, `"limits"`} {
			if strings.Contains(block, field) != enabled {
				t.Fatalf("document field %s shown=%v, want shown only in an enabled report phase (enabled=%v)", field, !enabled, enabled)
			}
		}
	}
}
