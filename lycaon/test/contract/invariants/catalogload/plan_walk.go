package catalogload

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/session/profiles"
	"github.com/lycaon/lycaon/internal/toolcontract"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

// planWalk follows the calls of one workflow through the bundled rules.
type planWalk struct {
	run        *invariants.Run
	manifest   workflowdef.Manifest
	conditions *conditions.ConditionRegistry
	engine     *rules.PostureRuleEngine
	surfaces   surfacecatalog.Catalog
	milestones guidance.PlanMilestones
}

// planState is what the rules read of a run: its phase, posture, plan, the
// gates it passed and the phases its depths skip.
type planState struct {
	phase   workflowdef.PhaseDef
	posture api.SessionPosture
	mode    api.SessionMode
	plan    samplePlan
	gates   map[string]any
	skipped map[string]any
}

// planCall is one call of a phase. asked reports that the phase's own work
// needs it.
type planCall struct {
	tool, agent string
	asked       bool
}

func (c planCall) String() string { return strings.TrimSpace(c.tool + " " + c.agent) }

func (c planCall) args() map[string]any {
	if c.agent == "" {
		return nil
	}
	return map[string]any{"agent_type": c.agent}
}

func newPlanWalk(r *invariants.Run, m workflowdef.Manifest) planWalk {
	postures, err := profiles.LoadPostureRegistry()
	r.Must(err)
	packs, err := rules.LoadBundledRules()
	r.Must(err)
	reg := ruleConditions(r)
	engine, err := rules.NewPostureRuleEngine(postures, packs, reg)
	r.Must(err)
	surfaces, err := surfacecatalog.Load()
	r.Must(err)
	milestones, err := m.PlanMilestones()
	r.Must(err)
	return planWalk{run: r, manifest: m, conditions: reg, engine: engine, surfaces: surfaces, milestones: milestones}
}

// phaseStarts returns the states in which each phase can begin, for every
// choice of skipped phases, session mode and plan. A phase left along next
// passed its gates; one left along a transition did not.
func (w planWalk) phaseStarts() []planState {
	skips := []map[string]any{{}}
	for _, def := range w.manifest.PhaseDefs {
		if def.DepthParam == "" {
			continue
		}
		for _, chosen := range slices.Clone(skips) {
			with := maps.Clone(chosen)
			with[def.ID] = true
			skips = append(skips, with)
		}
	}
	var out []planState
	for _, skipped := range skips {
		begin := planState{posture: api.SessionPosture(w.manifest.InitialPosture), gates: map[string]any{}, skipped: skipped}
		seen := map[string]bool{}
		w.enter(begin, w.manifest.PhaseDefs[0].ID, seen, func(state planState) {
			for _, plan := range w.plansAt(state) {
				for _, mode := range []api.SessionMode{api.SessionModeAgent, api.SessionModeAsk} {
					state.plan, state.mode = plan, mode
					out = append(out, state)
				}
			}
		})
	}
	return out
}

func (w planWalk) enter(state planState, phaseID string, seen map[string]bool, visit func(planState)) {
	def, ok := w.manifest.PhaseByID(phaseID)
	if !ok || seen[phaseID] {
		return
	}
	seen[phaseID] = true
	state.phase = def
	if posture := def.OnEnter.SetPosture; posture != "" {
		state.posture = api.SessionPosture(posture)
	}
	if state.skipped[phaseID] == nil {
		visit(state)
		for _, edge := range def.Transitions {
			w.enter(state, edge.To, seen, visit)
		}
		state.gates = maps.Clone(state.gates)
		for _, gate := range def.Gates {
			state.gates[gate] = true
		}
	}
	w.enter(state, def.Next, seen, visit)
}

// plansAt is every sample plan, or only the complete ones once the run passed
// the gate that asks for them.
func (w planWalk) plansAt(state planState) []samplePlan {
	plans := samplePlans(w.run)
	if state.gates["plan_stub_valid"] == true {
		plans = slices.DeleteFunc(plans, func(p samplePlan) bool { return !conditions.PlanStubValidText(p.text) })
	}
	return plans
}

// calls is every tool the phase's surface offers, task once for each agent of
// the roster and once unnamed, as the tool list evaluates it.
func (w planWalk) calls(state planState) []planCall {
	binding, err := workflowdef.ResolveSurfaceBinding(w.manifest, state.phase.ID, w.manifest.ID)
	w.run.Must(err)
	if binding.CoordinatorSurface == "" {
		return nil
	}
	surface, err := w.surfaces.Surface(binding.CoordinatorSurface)
	w.run.Must(err)
	var out []planCall
	for _, tool := range slices.Concat(surface.FloorTools(), surface.LoadableTools()) {
		if tool != toolcontract.ToolTask {
			out = append(out, planCall{tool: tool})
			continue
		}
		anyAsked := false
		for _, agent := range w.manifest.AllowedAgents {
			call := planCall{tool: tool, agent: agent}
			call.asked = w.asks(state, call)
			anyAsked = anyAsked || call.asked
			out = append(out, call)
		}
		out = append(out, planCall{tool: tool, asked: anyAsked})
	}
	return out
}

// asks reports that the phase's own work needs the agent: research its scouts,
// a review loop its critics.
func (w planWalk) asks(state planState, call planCall) bool {
	is := func(condition string) bool {
		ok, err := w.conditions.Evaluate(condition, w.eval(state, call).EvalContext)
		w.run.Must(err)
		return ok
	}
	return slices.Contains(state.phase.Gates, "research_satisfied") && is("research_task") ||
		state.phase.ReviewLoop != nil && is("critic_task")
}

func (w planWalk) eval(state planState, call planCall) rules.EvalContext {
	return rules.EvalContext{
		EvalContext: conditions.EvalContext{
			SessionPosture: state.posture, SessionMode: state.mode, Phase: state.phase.ID,
			ToolName: call.tool, ToolArgs: call.args(), PlanContent: state.plan.text, AllowedAgents: w.manifest.AllowedAgents,
			ReviewLoopActive:           state.phase.ReviewLoop != nil,
			PhaseDeclaresHumanApproval: state.phase.HumanApproval != nil,
			Vars: map[string]any{
				"phase_skipped": state.skipped, "gates": state.gates,
				"human_approval": map[string]any{"active": state.phase.HumanApproval != nil},
			},
		},
		ManifestRules: w.manifest.Rules,
	}
}

// follow does what each refusal of call names until the call is accepted. It
// returns the refusals it lifted and what is wrong with where they lead. A
// refusal that no work of the agent lifts may stand, but only as the first
// answer to a call that the phase does not ask for.
func (w planWalk) follow(state planState, call planCall) (int, string) {
	for steps := 0; ; steps++ {
		out, err := w.engine.Evaluate(context.Background(), w.eval(state, call))
		w.run.Must(err)
		if out.Allowed {
			return steps, ""
		}
		if call.asked {
			return steps, fmt.Sprintf("the phase asks for this call and %s refuses it: %q", out.Code, out.Message)
		}
		next, lifted, final := w.remedy(state, out)
		switch {
		case final && steps == 0:
			return steps, ""
		case final:
			return steps, fmt.Sprintf("%s refuses it after the work that the refusal before it asked for: %q", out.Code, out.Message)
		case !lifted:
			return steps, fmt.Sprintf("%s still refuses it once its text is followed: %q", out.Code, out.Message)
		}
		state = next
	}
}

// remedy is the state once the agent did what out names. final reports that out
// names a phase that this run skips, the handoff that closes the plan, or none.
func (w planWalk) remedy(state planState, out *rules.RuleOutcome) (next planState, lifted, final bool) {
	carried := slices.Clone(state.plan.elements)
	for _, element := range planElements() {
		if strings.Contains(out.Message+"\n"+out.MinRequired, element) && !slices.Contains(carried, element) {
			carried = append(carried, element)
		}
	}
	if len(carried) > len(state.plan.elements) {
		state.plan = planWith(w.run, carried)
		return state, true, false
	}
	at, err := strconv.Atoi(out.PhaseRequired)
	if err != nil || at < 0 || at >= len(w.milestones)-1 || state.skipped[w.milestones[at].SkippedBy] != nil {
		return state, false, true
	}
	if w.milestones[at].ID == "research" && state.gates["research_satisfied"] == nil {
		state.gates = maps.Clone(state.gates)
		state.gates["research_satisfied"] = true
		return state, true, false
	}
	return state, false, false
}
