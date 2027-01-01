package contract

import (
	"maps"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/rules/rulestest"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/workflowfixture"
)

const (
	unfinishedPlan = "---\nresearch_depth: light\n---\n## Goal\n\nx\n"
	// This plan still owes the research that it declares.
	writtenPlan = "---\ntitle: Ship it\nresearch_depth: light\n---\n## Goal\n\nx\n\n## Assumptions\n\nx\n\n## Approach\n\nx\n\n## Plan implementation scope\n\n**Size:** small\n\n## Plan breaking changes\n\nnone\n\n" +
		"<!-- lycaon:tasks [\n  {\"id\":\"first\",\"title\":\"Edit the notes\",\"files\":[\"notes.txt\"]}\n] -->\n"
)

// remedies do what the refusal with that code asks for. A phase that is skipped
// wants no worker at all, so its refusal ends the matter.
var remedies = map[policycode.Code]func(*rules.EvalContext){
	policycode.SpecPostureStubRequired:        func(e *rules.EvalContext) { e.PlanContent = writtenPlan },
	policycode.SpecPostureResearchRequired:    func(e *rules.EvalContext) { passGate(e, "research_satisfied") },
	policycode.SpecPostureNotApproved:         approve,
	policycode.SpecPostureImplementForbidden:  handOff,
	policycode.SpecPostureDelegationForbidden: handOff,
}

func passGate(e *rules.EvalContext, gate string) {
	gates, _ := e.Vars["gates"].(map[string]any)
	gates = maps.Clone(gates)
	if gates == nil {
		gates = map[string]any{}
	}
	gates[gate] = true
	e.Vars = maps.Clone(e.Vars)
	e.Vars["gates"] = gates
}

// approve is the person's Yes on the plan.
func approve(e *rules.EvalContext) {
	passGate(e, "human_approval")
	delete(e.Vars, "human_approval")
}

// handOff builds the approved plan.
func handOff(e *rules.EvalContext) {
	e.PlanContent, e.SessionPosture = writtenPlan, api.SessionPostureBuild
	e.PostureRules, e.ManifestRules = nil, nil
	approve(e)
}

// In every phase of the shipped workflows, whatever the plan is at, doing what a
// refusal asks leads each agent of the workflow to work after finitely many
// steps. One that gathers facts for a phase never waits for the plan. A worker of
// any agent that still works can be directed, whatever the phase lists.
func TestDoingWhatARefusalAsksLeadsToWork(t *testing.T) {
	engine := rulestest.BundledEngine(t, ruleConditionRegistry(t))
	manifests, err := workflowfixture.LoadMergedWorkflowCatalog(t)
	contractcheck.FailErr(t, "load workflows", err)
	agents, err := agentdef.LoadEffective()
	contractcheck.FailErr(t, "load agents", err)
	starts := []struct {
		name, plan string
		vars       map[string]any
	}{
		{"no plan", "", map[string]any{}},
		{"unfinished plan", unfinishedPlan, map[string]any{}},
		{"written plan", writtenPlan, map[string]any{}},
		{"plan awaits approval", writtenPlan, map[string]any{"human_approval": map[string]any{"active": true}}},
		{"research skipped", writtenPlan, map[string]any{"phase_skipped": map[string]any{"research": true}}},
		{"review skipped", writtenPlan, map[string]any{"phase_skipped": map[string]any{"review": true}}},
	}
	for id, m := range manifests {
		if m.Retired || m.InitialPosture == "" {
			continue
		}
		for _, phase := range m.PhaseDefs {
			for _, start := range starts {
				judge := func(act, agent string) rules.EvalContext {
					return rules.EvalContext{ManifestRules: slices.Clone(m.Rules), EvalContext: conditions.EvalContext{
						Ctx: t.Context(), SessionID: "chat", SessionPosture: api.SessionPosture(m.InitialPosture), WorkflowID: m.ID, Phase: phase.ID,
						PhaseDeclaresHumanApproval: phase.HumanApproval != nil, ReviewLoopActive: phase.ReviewLoop != nil,
						PlanContent: start.plan, Vars: start.vars, AllowedAgents: m.AllowedAgents,
						ToolName: act, ToolArgs: map[string]any{"agent_type": agent},
					}}
				}
				where := id + "/" + phase.ID + ", " + start.name + ": "
				for _, agent := range agents {
					if asked := remediesAsked(t, engine, judge("instructions.insert", agent.ID)); asked != nil {
						t.Errorf("%sa working %s can not be directed: %v", where, agent.ID, asked)
					}
				}
				for _, agent := range m.AllowedAgents {
					asked := remediesAsked(t, engine, judge("workers.insert", agent))
					if asked == nil {
						continue
					}
					last := asked[len(asked)-1]
					if last != policycode.SpecPosturePhaseSkipped && (remedies[last] == nil || slices.Contains(asked[:len(asked)-1], last)) {
						t.Errorf("%sa start of %s ends in the refusals %v", where, agent, asked)
					}
					if start.name == "no plan" && agentdef.DeclaresAny(agent, agentdef.DiscoveryCapabilities()...) {
						t.Errorf("%sa start of %s waits for %v", where, agent, asked)
					}
				}
			}
		}
	}
}

// remediesAsked does what each refusal asks until the row is allowed, no remedy
// is known, or a refusal comes back, and returns the codes in their order.
func remediesAsked(t *testing.T, engine *rules.PostureRuleEngine, eval rules.EvalContext) (asked []policycode.Code) {
	t.Helper()
	for {
		out, err := engine.Evaluate(t.Context(), eval)
		contractcheck.FailErr(t, "judge the row", err)
		if out.Allowed {
			return asked
		}
		repeated := slices.Contains(asked, out.Code)
		asked = append(asked, out.Code)
		remedy := remedies[out.Code]
		if remedy == nil || repeated {
			return asked
		}
		remedy(&eval)
	}
}
