package validation_test

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/toolcontract"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowvalidation "github.com/lycaon/lycaon/internal/workflow/validation"
	"github.com/lycaon/lycaon/internal/workflowdiag"
)

func TestPhaseImpliesHITLToolsFromGateFacts(t *testing.T) {
	if !workflowvalidation.PhaseImpliesHITLTools(workflowdef.PhaseDef{
		ID:    "intake",
		Gates: []string{"hitl_consulted:intake"},
	}) {
		t.Fatal("hitl_consulted gate should imply HITL tools")
	}
	if !workflowvalidation.PhaseImpliesHITLTools(workflowdef.PhaseDef{
		ID:     "q",
		Intake: []string{"size"},
	}) {
		t.Fatal("intake: should imply HITL tools")
	}
	if workflowvalidation.PhaseImpliesHITLTools(workflowdef.PhaseDef{
		ID:           "done",
		CompleteWhen: "orchestration_complete",
		Terminal:     true,
	}) {
		t.Fatal("terminal stamp phase should not imply HITL tools")
	}
}

// Each way out of a phase needs the coordinator's right to its own row. One
// right does not stand for another.
func TestAPhaseNeedsTheRowThatLeavesIt(t *testing.T) {
	const exits, verdicts, questions = "phase_exits.insert", "verdicts.insert", "user_questions.insert"
	for name, c := range map[string]struct {
		phase     workflowdef.PhaseDef
		operation string
		code      string
	}{
		"coordinator advances": {workflowdef.PhaseDef{AdvanceWhenGateMet: api.AdvanceWhenGateMetCoordinator}, exits, "missing_tool_for_advance_policy"},
		"review":               {workflowdef.PhaseDef{ReviewLoop: &workflowdef.ReviewLoopDef{EvidenceKey: "judge"}}, verdicts, "missing_review_verdict_tool"},
		"question":             {workflowdef.PhaseDef{Gates: []string{"hitl_consulted:intake"}}, questions, "missing_hitl_tools"},
		"gated closeout":       {workflowdef.PhaseDef{Closeout: workflowdef.CloseoutGated}, questions, "missing_gated_closeout_ask"},
	} {
		t.Run(name, func(t *testing.T) {
			c.phase.ID = "work"
			all := map[string]bool{exits: true, verdicts: true, questions: true}
			if diags := workflowvalidation.ValidateSurfaceExit(workflowdef.Manifest{ID: "x"}, c.phase, "any_surface", all); len(diags) != 0 {
				t.Fatalf("with every row: %v", diags)
			}
			delete(all, c.operation)
			diags := workflowvalidation.ValidateSurfaceExit(workflowdef.Manifest{ID: "x"}, c.phase, "any_surface", all)
			if len(diags) != 1 || diags[0].Code != c.code {
				t.Fatalf("without %s: %v, want %s", c.operation, diags, c.code)
			}
			// An unresolved surface is judged when the turn begins.
			if diags := workflowvalidation.ValidateSurfaceExit(workflowdef.Manifest{ID: "x"}, c.phase, "", nil); len(diags) != 0 {
				t.Fatalf("without a surface: %v", diags)
			}
		})
	}
}

func TestValidateBlueprintWritePhasesRejectsReadOnlySurface(t *testing.T) {
	m := workflowdef.Manifest{
		ID: "decision", Version: "1.0.0",
		Blueprint: &workflowdef.BlueprintDef{ID: "selection"},
		PhaseDefs: []workflowdef.PhaseDef{{
			ID: "judge", CoordinatorSurface: "review_adjudicate", BlueprintWrite: true,
		}},
	}
	diags := workflowvalidation.ValidateBlueprintWritePhases(m)
	if len(diags) != 1 || diags[0].Code != string(workflowdiag.MustCode("blueprint_writer_surface_read_only")) {
		t.Fatalf("read-only Blueprint writer diagnostics = %#v", diags)
	}

	m.PhaseDefs[0].CoordinatorSurface = "decision_adjudicate"
	if diags = workflowvalidation.ValidateBlueprintWritePhases(m); len(diags) != 0 {
		t.Fatalf("writable Blueprint phase diagnostics = %#v", diags)
	}
}

func TestValidateBlueprintWritePhasesRequiresDeclaredWriter(t *testing.T) {
	m := workflowdef.Manifest{
		ID: "decision", Blueprint: &workflowdef.BlueprintDef{ID: "selection"},
		PhaseDefs: []workflowdef.PhaseDef{{ID: "approve", HumanApproval: &workflowdef.HumanApprovalConfig{}}},
	}
	diags := workflowvalidation.ValidateBlueprintWritePhases(m)
	if len(diags) != 1 || diags[0].Code != string(workflowdiag.MustCode("blueprint_writer_required")) {
		t.Fatalf("missing Blueprint writer diagnostics = %#v", diags)
	}
}

func TestGatedWithoutPlanUsesHostSSOT(t *testing.T) {
	if !progress.GatedWithoutPlan([]string{"write", "read"}) {
		t.Fatal("write is progress-gated; a missing command should fail")
	}
	if progress.GatedWithoutPlan([]string{"write", toolcontract.ToolCommand}) {
		t.Fatal("command present should pass")
	}
	if progress.GatedWithoutPlan([]string{"read", "wait"}) {
		t.Fatal("no gated tools should pass")
	}
}
