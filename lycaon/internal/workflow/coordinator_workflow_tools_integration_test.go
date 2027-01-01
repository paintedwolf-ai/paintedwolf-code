//go:build integration

package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/vocabulary"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/inputs"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	workflowstatetools "github.com/lycaon/lycaon/internal/workflow/statetools"
	"github.com/lycaon/lycaon/pkg/api"
)

type unwritableProposals struct{ runstate.ScaffoldRepository }

func (unwritableProposals) UpsertVars(context.Context, string, map[string]any) error {
	return errors.New("disk full")
}

func TestStateStartReportsAProposalItCouldNotStore(t *testing.T) {
	mgr, _, _, projectDir := testManagerWithRegistry(t)
	for name, tc := range map[string]struct {
		store     runstate.ScaffoldRepository
		notStored bool
	}{
		"stored":     {store: mgr.Blueprints.Scaffold.Store},
		"not stored": {store: unwritableProposals{mgr.Blueprints.Scaffold.Store}, notStored: true},
	} {
		t.Run(name, func(t *testing.T) {
			reg := tools.NewDefaultRegistry()
			testutil.FailErr(t, "register state tools", workflowstatetools.RegisterStateTools(reg, workflowstatetools.StateToolDeps{
				Resolver: &mgr.Resolver, Starts: mgr.Starts, Scaffold: &inputs.Scaffold{Store: tc.store}, Sessions: mgr.Policy.Sessions,
			}))
			_, err := reg.Run(t.Context(), "state_start", map[string]any{
				"workflow_id": "plan", "workflow_version": "1.0.1",
			}, toolContext("coordinator", "sess-1", projectDir))
			reject := toolrejection.AsToolReject(err)
			if reject == nil || reject.Code != policycode.WorkflowStartRequiresHumanApproval {
				t.Fatalf("state_start err = %v", err)
			}
			if notStored, _ := reject.Data["proposal_not_stored"].(bool); notStored != tc.notStored {
				t.Fatalf("proposal_not_stored = %v, want %v", notStored, tc.notStored)
			}
		})
	}
}

func TestComposeProposalHumanStartAdvanceToolPath(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	mgr, _, blueprintMgr, projectDir := testManagerWithRegistry(t)
	reg := tools.NewDefaultRegistry()
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load hint config", err)
	if err := workflowstatetools.RegisterStateTools(reg, workflowstatetools.StateToolDeps{Resolver: &mgr.Resolver, Starts: mgr.Starts, Scaffold: mgr.Blueprints.Scaffold, Sessions: mgr.Policy.Sessions}); err != nil {
		testutil.FailErr(t, "RegisterStateTools failed", err)
	}
	if err := workflowphases.RegisterAdvanceTool(reg, mgr.Phases); err != nil {
		testutil.FailErr(t, "workflowphases.RegisterAdvanceTool failed", err)
	}
	ctx := context.Background()
	tctx := toolContext("coordinator", "sess-1", projectDir)

	_, err = reg.Run(ctx, "state_start", map[string]any{
		"workflow_id": "plan", "workflow_version": "1.0.1",
	}, tctx)
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.WorkflowStartRequiresHumanApproval {
		t.Fatalf("state_start err = %v, want WORKFLOW_START_REQUIRES_HUMAN_APPROVAL reject", err)
	}
	rendered := toolrejection.RenderReject(&toolrejection.ToolReject{Code: reject.Code, Data: map[string]any{"tool": "state_start"}}, guidance.NewStaticRejectFormatter(hints))
	for _, want := range []string{"Rejected:", "Code: WORKFLOW_START_REQUIRES_HUMAN_APPROVAL"} {
		if !strings.Contains(rendered.Error(), want) {
			t.Fatalf("rendered reject missing %q:\n%s", want, rendered)
		}
	}
	_, err = mgr.Starts.StartHuman(ctx, "sess-1", api.StartWorkflowRunRequest{
		WorkflowID: "plan", WorkflowVersion: "1.0.1",
	})
	testutil.FailErr(t, "StartHuman", err)

	run, err := mgr.Store.Runs.ActiveBySession(ctx, "sess-1")
	if err != nil || run == nil {
		t.Fatal("expected active run")
	}
	run = completePlanIntakeT(ctx, t, mgr, run)
	seedValidPlanContent(t, blueprintMgr, run.BlueprintPath)

	advanced, err := mgr.Phases.TryAutoAdvance(ctx, run.ID)
	testutil.FailErr(t, "mgr.Phases.TryAutoAdvance failed", err)
	if advanced.CurrentPhase != "research" {
		t.Fatalf("phase = %q want research", advanced.CurrentPhase)
	}
}

func TestAdvanceToolMatchesHTTPGateShape(t *testing.T) {
	mgr, _, _, projectDir := testManagerWithRegistry(t)
	reg := tools.NewDefaultRegistry()
	if err := workflowstatetools.RegisterStateTools(reg, workflowstatetools.StateToolDeps{Resolver: &mgr.Resolver, Starts: mgr.Starts, Scaffold: mgr.Blueprints.Scaffold, Sessions: mgr.Policy.Sessions}); err != nil {
		testutil.FailErr(t, "RegisterStateTools failed", err)
	}
	if err := workflowphases.RegisterAdvanceTool(reg, mgr.Phases); err != nil {
		testutil.FailErr(t, "workflowphases.RegisterAdvanceTool failed", err)
	}
	ctx := context.Background()
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:      "gate-shape",
		Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{{
			ID:                 "stub",
			CompleteWhen:       vocabulary.CompleteWhenGatesSatisfied,
			Gates:              []string{"plan_stub_valid"},
			Next:               "next",
			AdvanceWhenGateMet: api.AdvanceWhenGateMetCoordinator,
		}, {ID: "next"}},
	})
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"gate-shape@1.0.0": manifest})
	if _, err := startRun(ctx, mgr, "sess-1", "gate-shape", "1.0.0"); err != nil {
		testutil.FailErr(t, "startRun failed", err)
	}
	tctx := toolContext("coordinator", "sess-1", projectDir)

	out, err := reg.Run(ctx, "workflow_advance", map[string]any{}, tctx)
	testutil.FailErr(t, "reg.Run failed", err)
	var toolResult workflowphases.AdvanceToolResult
	if err := json.Unmarshal([]byte(out), &toolResult); err != nil {
		testutil.FailErr(t, "unmarshal JSON document", err)
	}
	run, err := mgr.Store.Runs.ActiveBySession(ctx, "sess-1")
	testutil.FailErr(t, "read the session's active run", err)
	if run == nil {
		t.Fatal("session has no active run")
	}
	_, httpErr := mgr.Phases.Advance(ctx, run.ID)
	gateErr, ok := runstate.IsPhaseGateUnmet(httpErr)
	if !ok {
		t.Fatalf("http err = %v", httpErr)
	}
	if toolResult.Error != "phase_gate_unmet" {
		t.Fatalf("tool error = %q", toolResult.Error)
	}
	if toolResult.Phase != gateErr.Phase {
		t.Fatalf("tool phase %q http phase %q", toolResult.Phase, gateErr.Phase)
	}
	if len(toolResult.FailedLeaves) == 0 || len(toolResult.FailedLeaves) != len(gateErr.FailedLeaves) {
		t.Fatalf("tool leaves %v http leaves %v (must be non-empty and match)", toolResult.FailedLeaves, gateErr.FailedLeaves)
	}
	for i := range gateErr.FailedLeaves {
		if toolResult.FailedLeaves[i] != gateErr.FailedLeaves[i] {
			t.Fatalf("failed leaf[%d] mismatch: tool=%+v http=%+v", i, toolResult.FailedLeaves[i], gateErr.FailedLeaves[i])
		}
	}
}
