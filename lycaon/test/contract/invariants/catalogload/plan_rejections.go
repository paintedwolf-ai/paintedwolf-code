package catalogload

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/paintedwolf-ai/snib"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

var planRejections = []invariants.Invariant{{
	// The rules of a phase decide together. Every call that a phase's surface
	// offers is followed the way a refusal says: the plan gains what the text
	// names, or the milestone it names completes. Work that was asked for ends in
	// an accepted call, and an agent the phase itself asks for is accepted at once.
	Name:    "plan-rejections-lead-to-an-accepted-call",
	Claim:   "Required workers can start and each recoverable refusal leads to an allowed call.",
	Anchors: []invariants.Anchor{invariants.Func("internal/rules", "NewPostureRuleEngine"), invariants.Func("internal/conditions", "RenderPlanCopy")},
	Check: func(r *invariants.Run) {
		workflows := declarations(r)
		followed, asked := 0, 0
		for key, m := range workflows.resolved(r) {
			if m.InitialPosture == "" {
				continue
			}
			w := newPlanWalk(r, m)
			for _, start := range w.phaseStarts() {
				for _, call := range w.calls(start) {
					if call.asked {
						asked++
					}
					steps, problem := w.follow(start, call)
					followed += steps
					if problem != "" {
						site := workflows.site(r, key)
						r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key + ":" + start.phase.ID + ":" + call.String()}, "%s phase %s, %s, plan %q: %s", key, start.phase.ID, call, start.plan.elements, problem)
					}
				}
			}
		}
		r.Expect(asked, "calls that a phase asks for")
		r.Expect(followed, "refusals that work lifts")
	},
}, {
	// Conditions over one plan that exclude each other leave a rule that never
	// decides and a text no agent is shown.
	Name:    "plan-rules-match-some-plan",
	Claim:   "A bundled rule that reads a plan has a reachable combination of plan conditions.",
	Anchors: []invariants.Anchor{invariants.Func("internal/rules", "CanonicalWhenLeaves"), invariants.Func("internal/rules", "MatchWhen")},
	Check: func(r *invariants.Run) {
		plans, read := samplePlans(r), 0
		eachPlanRule(r, plans, func(site snib.InputSite, rule rules.RuleEntry, matches func(string) bool) {
			read++
			if !slices.ContainsFunc(plans, func(p samplePlan) bool { return matches(p.text) }) {
				r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s rule %s matches no plan", site.File, rule.ID)
			}
		})
		r.Expect(read, "posture rules that read the plan")
	},
}}

// samplePlan is a plan and the elements it carries.
type samplePlan struct {
	elements []string
	text     string
}

// planElements is everything the host reads from a plan, as copy names it.
func planElements() []string { return conditions.PlanStubRequiredLabels() }

func planFields(r *invariants.Run) []conditions.PlanField {
	fields, err := conditions.PlanBlueprintFields()
	r.Must(err)
	return fields
}

// planWith writes a plan that carries elements, each field at its first value.
func planWith(r *invariants.Run, elements []string) samplePlan {
	values := map[string]string{}
	for _, field := range planFields(r) {
		values[field.Key] = field.ValueIDs()[0]
	}
	return planWithValues(r, elements, values)
}

func planWithValues(r *invariants.Run, elements []string, values map[string]string) samplePlan {
	var front, body strings.Builder
	for _, element := range elements {
		switch {
		case strings.HasPrefix(element, "## "):
			body.WriteString(element + "\n\ntext\n\n")
		case element == conditions.PlanStubTitleLabel():
			front.WriteString("title: Ship it\n")
		default:
			i := slices.IndexFunc(planFields(r), func(f conditions.PlanField) bool { return f.Prompt() == element })
			if i < 0 {
				r.Fatalf("plan element %q is neither a section, the title nor a field", element)
			}
			key := planFields(r)[i].Key
			front.WriteString(key + ": " + values[key] + "\n")
		}
	}
	return samplePlan{elements, "---\n" + front.String() + "---\n" + body.String()}
}

// samplePlans is an empty plan, a complete one for each value a field can take,
// and one lacking each element.
func samplePlans(r *invariants.Run) []samplePlan {
	all := planElements()
	plans := []samplePlan{planWith(r, nil)}
	for _, field := range planFields(r) {
		for _, value := range field.ValueIDs() {
			plans = append(plans, planWithValues(r, all, map[string]string{field.Key: value}))
		}
	}
	for i := range all {
		plans = append(plans, planWith(r, slices.Delete(slices.Clone(all), i, i+1)))
	}
	return plans
}

// eachPlanRule visits every bundled rule with a condition whose answer differs
// between plans. matches decides on those conditions alone and takes the rest,
// such as the tool and the posture, to hold.
func eachPlanRule(r *invariants.Run, plans []samplePlan, visit func(site snib.InputSite, rule rules.RuleEntry, matches func(plan string) bool)) {
	reg := ruleConditions(r)
	answer := func(leaf, plan string) bool {
		ok, err := reg.Evaluate(leaf, conditions.EvalContext{PlanContent: plan})
		return err == nil && ok
	}
	for name, cfg := range postureRules(r) {
		for i, rule := range cfg.Rules {
			leaves, err := rules.CanonicalWhenLeaves(rule.When)
			r.Must(err)
			leaves = slices.DeleteFunc(leaves, func(leaf rules.WhenLeaf) bool {
				first := answer(leaf.Name, plans[0].text)
				return !slices.ContainsFunc(plans, func(p samplePlan) bool { return answer(leaf.Name, p.text) != first })
			})
			if len(leaves) == 0 {
				continue
			}
			visit(postureSite(r, name, i, rule.ID), rule, func(plan string) bool {
				return !slices.ContainsFunc(leaves, func(leaf rules.WhenLeaf) bool { return answer(leaf.Name, plan) == leaf.Negated })
			})
		}
	}
}
