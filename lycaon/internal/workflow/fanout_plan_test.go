package workflow

import (
	"context"
	"strings"
	"testing"

	runstate "github.com/lycaon/lycaon/internal/workflow/runstate"
	workflowruntime "github.com/lycaon/lycaon/internal/workflow/runtime"

	"slices"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolrejection"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/pkg/api"
)

// A refused plan names the leg and column at fault, and what would be accepted.
func TestAPlanIsRefusedByItsFirstFault(t *testing.T) {
	leg := func(change func(*runstate.FanoutPlanLeg)) []runstate.FanoutPlanLeg {
		out := []runstate.FanoutPlanLeg{{AgentType: "path-explorer", Subject: "Layout", Prompt: "Map the source"}, {AgentType: "path-explorer", Subject: "Entry", Prompt: "Find the entry points"}}
		if change != nil {
			change(&out[1])
		}
		return out
	}
	limits := legLimits{allowed: []string{"coordinator", "path-explorer", "skeptic"}, reviewers: []string{"skeptic"}, max: 2}
	for _, tt := range []struct {
		name          string
		legs          []runstate.FanoutPlanLeg
		limits        func(*legLimits)
		leg           any
		field, reason string
	}{
		{name: "accepted", legs: leg(nil)},
		{name: "no prompt", legs: leg(func(l *runstate.FanoutPlanLeg) { l.Prompt = " " }), leg: 2, field: "prompt", reason: "required"},
		{name: "long subject", legs: leg(func(l *runstate.FanoutPlanLeg) { l.Subject = strings.Repeat("s", maxLegSubjectRunes+1) }), leg: 2, field: "subject", reason: "too_long"},
		{name: "many criteria", legs: leg(func(l *runstate.FanoutPlanLeg) {
			l.DoneWhen = slices.Repeat([]string{"c"}, spawn.MaxTaskCharterItems+1)
		}), leg: 2, field: "done_when", reason: "too_many"},
		{name: "writing leg", legs: leg(func(l *runstate.FanoutPlanLeg) { l.Scope = &api.TaskScope{Mode: api.TaskScopeModeWrite} }), leg: 2, field: "scope", reason: "read_only"},
		{name: "reviewer", legs: leg(func(l *runstate.FanoutPlanLeg) { l.AgentType = "skeptic" }), leg: 2, field: "agent_type", reason: "reviewer"},
		{name: "coordinator", legs: leg(func(l *runstate.FanoutPlanLeg) { l.AgentType = "coordinator" }), leg: 2, field: "agent_type", reason: "not_allowed"},
		{name: "too many legs", legs: leg(nil), limits: func(l *legLimits) { l.max = 1 }, field: "", reason: "too_many_legs"},
		{name: "no threat model", legs: leg(nil), limits: func(l *legLimits) { l.threatModel = true }, field: "threat_model", reason: "required"},
		{name: "no criteria", legs: leg(nil), limits: func(l *legLimits) { l.doneWhen = true }, leg: 1, field: "done_when", reason: "required"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			limits := limits
			if tt.limits != nil {
				tt.limits(&limits)
			}
			plan, err := runstate.FanoutPlan{Legs: tt.legs}, error(nil)
			for i := range plan.Legs {
				if err == nil {
					plan.Legs[i], err = completeLeg(i, plan.Legs[i])
				}
			}
			if err == nil {
				err = limits.check(plan)
			}
			reject := toolrejection.AsToolReject(err)
			if tt.reason == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if reject == nil || reject.Code != policycode.WorkflowFanoutInvalid || reject.Data["leg"] != tt.leg || reject.Data["field"] != tt.field || reject.Data["reason"] != tt.reason {
				t.Fatalf("refusal = %+v, want leg %v field %q reason %q", reject, tt.leg, tt.field, tt.reason)
			}
		})
	}
}

func TestFanoutPlanRoundTrip(t *testing.T) {
	vars := runstate.StampFanoutPlan(nil, runstate.FanoutPlan{
		Phase:       "execute",
		Legs:        []runstate.FanoutPlanLeg{{AgentType: "security-reviewer", Prompt: "Survey auth"}},
		Rationale:   "focused survey",
		ThreatModel: "library; caller process; no network listener",
	})
	plan, ok := runstate.FanoutPlanForPhase(vars, workflowdef.PhaseDef{ID: "execute", Gates: []string{"worker_cycle_ready"}})
	if !ok || len(plan.Legs) != 1 || plan.Legs[0].AgentType != "security-reviewer" {
		t.Fatalf("plan = %+v ok=%v", plan, ok)
	}
	if plan.ThreatModel != "library; caller process; no network listener" {
		t.Fatalf("threat_model = %q", plan.ThreatModel)
	}
}

func TestFormatFanoutPlanLeadsWithThreatModel(t *testing.T) {
	got := runstate.FormatFanoutPlan(runstate.FanoutPlan{
		ThreatModel: "CLI; local user; no auth",
		Legs: []runstate.FanoutPlanLeg{{
			AgentType: "security-reviewer",
			Prompt:    "Map stdin parsers",
			Scope:     &api.TaskScope{Mode: api.TaskScopeModeRead, Paths: []string{"internal/parse"}},
		}},
		Rationale: "one surface",
	})
	if !strings.HasPrefix(got, "Threat model: CLI; local user; no auth") {
		t.Fatalf("plan text = %q", got)
	}
	if !strings.Contains(got, "security-reviewer") || !strings.Contains(got, "Rationale: one surface") {
		t.Fatalf("plan text missing leg or rationale: %q", got)
	}
	if !strings.Contains(got, "focus: internal/parse") {
		t.Fatalf("plan text missing focus label: %q", got)
	}
}

func TestFanoutPlanMaxLegsForPhase(t *testing.T) {
	m := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID: "x", Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "plan", Next: "execute"},
			{ID: "execute", ParallelTask: &workflowdef.ParallelTask{MaxWorkers: 4}},
		},
	})
	def, _ := m.PhaseByID("plan")
	if got := FanoutPlanMaxLegsForPhase(m, def); got != 4 {
		t.Fatalf("max legs = %d want 4", got)
	}
}

func TestWorkflowRuntimeSnapshotProjectsPlanOnlyForWorkerPhase(t *testing.T) {
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID: "recon", Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "plan", Gates: []string{"fanout_planned"}, Next: "execute"},
			{ID: "execute", Gates: []string{"worker_cycle_ready"}},
		},
	})
	vars := runstate.StampFanoutPlan(nil, runstate.FanoutPlan{
		Phase: "execute",
		Legs:  []runstate.FanoutPlanLeg{{AgentType: "path-explorer", Prompt: "Map the runtime"}},
	})
	snapshots := &workflowruntime.Snapshots{Checks: &workflowphases.Service{}}
	run := &api.WorkflowRun{CurrentPhase: "execute"}
	snap := snapshots.Project(context.Background(), run, manifest, vars)
	if !strings.Contains(snap.FanoutPlan, "Map the runtime") {
		t.Fatalf("execute fanout plan = %q", snap.FanoutPlan)
	}
	vars = runstate.SetHostVar(vars, "fanout_coverage", []runstate.FanoutLegCoverage{{ID: "leg-1", Status: "partial"}})
	snap = snapshots.Project(context.Background(), run, manifest, vars)
	if !strings.Contains(snap.FanoutPlan, `"status":"partial"`) {
		t.Fatalf("execute snapshot omitted recorded coverage: %q", snap.FanoutPlan)
	}

	run.CurrentPhase = "plan"
	snap = snapshots.Project(context.Background(), run, manifest, vars)
	if snap.FanoutPlan != "" {
		t.Fatalf("plan phase should not dispatch stamped fanout: %q", snap.FanoutPlan)
	}
}

func TestFanoutPlanForPhaseDoesNotLeakIntoLaterPhases(t *testing.T) {
	vars := runstate.StampFanoutPlan(nil, runstate.FanoutPlan{
		Phase: "execute",
		Legs:  []runstate.FanoutPlanLeg{{AgentType: "path-explorer", Prompt: "Map the runtime"}},
	})
	if _, ok := runstate.FanoutPlanForPhase(vars, workflowdef.PhaseDef{ID: "execute", Gates: []string{"worker_cycle_ready"}}); !ok {
		t.Fatal("execute phase did not receive its stamped fanout")
	}
	if plan, ok := runstate.FanoutPlanForPhase(vars, workflowdef.PhaseDef{ID: "review", Gates: []string{"evidence_passed:review"}}); ok {
		t.Fatalf("review phase received stale fanout: %+v", plan)
	}
	if _, ok := runstate.FanoutPlanForPhase(vars, workflowdef.PhaseDef{ID: "drill", Gates: []string{"worker_cycle_ready"}}); ok {
		t.Fatal("later wave received another phase's plan")
	}
	vars = runstate.SetHostVar(vars, "fanout_coverage", []runstate.FanoutLegCoverage{{ID: "leg-1", Status: "complete", Settled: true}})
	vars = runstate.SetHostVar(vars, "fanout_settled", true)
	vars = runstate.StampFanoutPlan(vars, runstate.FanoutPlan{Phase: "drill", Legs: []runstate.FanoutPlanLeg{{ID: "leg-1", AgentType: "path-explorer", Prompt: "Drill"}}})
	if _, ok := vars["fanout_coverage"]; ok {
		t.Fatal("new wave retained previous wave's active coverage")
	}
	if settled, _ := vars["fanout_settled"].(bool); settled {
		t.Fatal("new wave inherited previous wave's settled state")
	}
	execute, _ := runstate.FanoutPlanForPhase(vars, workflowdef.PhaseDef{ID: "execute", Gates: []string{"worker_cycle_ready"}})
	drill, _ := runstate.FanoutPlanForPhase(vars, workflowdef.PhaseDef{ID: "drill", Gates: []string{"worker_cycle_ready"}})
	if execute.Legs[0].Prompt != "Map the runtime" || drill.Legs[0].Prompt != "Drill" {
		t.Fatal("later planning erased earlier coverage provenance")
	}
}
