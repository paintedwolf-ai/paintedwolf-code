package guidance

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/pongoplain"
)

// PlanMilestone is one plan milestone a workflow manifest declares; its index
// in the declaration is its phase number. SkippedBy names the workflow phase
// whose phase_skipped marker checks it off. Next and SkippedNext are copy
// templates over the host values in planCopyValues.
type PlanMilestone struct {
	ID          string
	Label       string
	SkippedBy   string
	Next        string
	SkippedNext string
}

// PlanMilestones is a workflow's declared milestone sequence.
type PlanMilestones []PlanMilestone

// SkippedPhases is the set of declared skip phases whose phase_skipped marker is set.
type SkippedPhases map[string]bool

func (s SkippedPhases) has(phase string) bool {
	return phase != "" && s[phase]
}

type planMilestoneInput struct {
	text    string
	skipped bool
	snap    DispatchSnapshot
}

// planMilestoneComplete binds each declarable milestone id to the host fact
// that completes it. skipped is the milestone's own skip marker; each predicate
// decides whether that skip completes it. Expand is complete with the stub
// because plan_stub_valid requires ## Approach; handoff, the closing
// milestone, is reached once every earlier one completes.
var planMilestoneComplete = map[string]func(planMilestoneInput) bool{
	"infer":        func(in planMilestoneInput) bool { return !scopeOrBreakingMissing(in.text) },
	"stub":         func(in planMilestoneInput) bool { return conditions.PlanStubValidText(in.text) },
	"research":     researchMilestoneComplete,
	"expand":       func(planMilestoneInput) bool { return true },
	"review_depth": func(in planMilestoneInput) bool { return !conditions.PlanSectionMissing(in.text, "## Plan review depth") },
	"critics":      func(in planMilestoneInput) bool { return in.skipped || in.snap.CriticDispatches >= 2 },
	"handoff":      func(planMilestoneInput) bool { return true },
}

func researchMilestoneComplete(in planMilestoneInput) bool {
	return in.skipped || !conditions.ResearchRequiredText(in.text) || in.snap.ResearchDispatches > 0
}

// planCopyValues are the host values milestone copy may render.
func planCopyValues() map[string]any {
	return map[string]any{
		"required_stub_labels": strings.Join(conditions.PlanStubRequiredLabels(), ", "),
	}
}

// SkippedPhases reads phase_skipped.<phase> from workflow host vars for each
// declared skip phase.
func (d PlanMilestones) SkippedPhases(vars map[string]any) SkippedPhases {
	out := SkippedPhases{}
	for _, m := range d {
		if m.SkippedBy != "" && conditions.DotPathTruthy(vars, "phase_skipped."+m.SkippedBy) {
			out[m.SkippedBy] = true
		}
	}
	return out
}

// ValidatePlanMilestones refuses a declaration whose ids and the host
// completion predicates disagree in either direction, or whose copy names a
// value the host does not supply.
func ValidatePlanMilestones(milestones PlanMilestones) error {
	declared := make(map[string]bool, len(milestones))
	for _, m := range milestones {
		if m.ID == "" || m.Label == "" || m.Next == "" {
			return fmt.Errorf("milestone %q: id, label and next are required", m.ID)
		}
		if declared[m.ID] {
			return fmt.Errorf("milestone %q is declared twice", m.ID)
		}
		declared[m.ID] = true
		if _, ok := planMilestoneComplete[m.ID]; !ok {
			return fmt.Errorf("milestone %q has no host completion predicate", m.ID)
		}
		if m.SkippedNext != "" && m.SkippedBy == "" {
			return fmt.Errorf("milestone %q: skipped_next requires skipped_by", m.ID)
		}
		for _, text := range []string{m.Next, m.SkippedNext} {
			if err := validatePlanCopy(text); err != nil {
				return fmt.Errorf("milestone %q: %w", m.ID, err)
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(planMilestoneComplete)) {
		if !declared[id] {
			return fmt.Errorf("host completion predicate %q has no declared milestone", id)
		}
	}
	return nil
}

func validatePlanCopy(text string) error {
	if text == "" {
		return nil
	}
	if _, err := pongoplain.Compile(text); err != nil {
		return err
	}
	values := planCopyValues()
	for _, ref := range pongoplain.VariableReferences(text) {
		if _, ok := values[ref]; !ok {
			return fmt.Errorf("copy names unknown host value %q", ref)
		}
	}
	return nil
}

func renderPlanCopy(text string) (string, error) {
	tpl, err := pongoplain.Compile(text)
	if err != nil {
		return "", err
	}
	return pongoplain.ExecuteDetached(tpl, planCopyValues())
}
