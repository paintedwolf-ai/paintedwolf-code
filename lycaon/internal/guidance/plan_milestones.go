package guidance

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/pongoplain"
)

// PlanMilestone is one plan milestone the plan pack declares for a workflow;
// its index in the declaration is its phase number. SkippedBy names the
// workflow phase whose phase_skipped marker checks it off. Next and
// SkippedNext are copy templates over the host values in planCopyValues.
type PlanMilestone struct {
	ID          string
	Label       string
	SkippedBy   string
	Next        string
	SkippedNext string
}

type planMilestoneFile struct {
	Workflows map[string][]planMilestoneYAML `yaml:"workflows"`
}

type planMilestoneYAML struct {
	ID          string `yaml:"id"`
	Label       string `yaml:"label"`
	SkippedBy   string `yaml:"skipped_by"`
	Next        string `yaml:"next"`
	SkippedNext string `yaml:"skipped_next"`
}

var loadPlanMilestones = sync.OnceValues(func() (map[string]PlanMilestones, error) {
	data, err := config.Read(config.PlanMilestones)
	if err != nil {
		return nil, fmt.Errorf("read plan milestones: %w", err)
	}
	return parsePlanMilestoneDeclarations(data)
})

// parsePlanMilestoneDeclarations decodes and validates the plan milestone
// declarations, keyed by workflow id.
func parsePlanMilestoneDeclarations(data []byte) (map[string]PlanMilestones, error) {
	var file planMilestoneFile
	if err := config.DecodeYAML(data, &file); err != nil {
		return nil, fmt.Errorf("parse plan milestones: %w", err)
	}
	out := make(map[string]PlanMilestones, len(file.Workflows))
	for workflowID, raw := range file.Workflows {
		milestones := make(PlanMilestones, 0, len(raw))
		for _, m := range raw {
			milestones = append(milestones, PlanMilestone{
				ID:          strings.TrimSpace(m.ID),
				Label:       strings.TrimSpace(m.Label),
				SkippedBy:   strings.TrimSpace(m.SkippedBy),
				Next:        strings.TrimSpace(m.Next),
				SkippedNext: strings.TrimSpace(m.SkippedNext),
			})
		}
		if err := ValidatePlanMilestones(milestones); err != nil {
			return nil, fmt.Errorf("plan milestones for workflow %q: %w", workflowID, err)
		}
		out[workflowID] = milestones
	}
	return out, nil
}

// PlanMilestonesFor returns the plan milestones declared for workflowID. Every
// version of the workflow shares them; an undeclared workflow has none.
func PlanMilestonesFor(workflowID string) (PlanMilestones, error) {
	declared, err := loadPlanMilestones()
	if err != nil {
		return nil, err
	}
	return slices.Clone(declared[workflowID]), nil
}

// PlanMilestones is a workflow's declared milestone sequence.
type PlanMilestones []PlanMilestone

// SkippedPhases is the set of declared skip phases whose phase_skipped marker is set.
type SkippedPhases map[string]bool

func (s SkippedPhases) has(phase string) bool {
	return phase != "" && s[phase]
}

type planMilestoneInput struct {
	text string
	snap DispatchSnapshot
}

// skippablePlanMilestones lists the only milestones a declaration may mark
// skipped_by; required milestones (infer, stub, expand, handoff) cannot be
// bypassed by phase_skipped markers.
var skippablePlanMilestones = map[string]bool{
	"research":     true,
	"review_depth": true,
	"critics":      true,
}

// planMilestoneComplete binds each declarable milestone id to the host fact
// that completes it when not skipped. Expand is complete with the stub
// because plan_stub_valid requires ## Approach; handoff, the closing
// milestone, is reached once every earlier one completes.
var planMilestoneComplete = map[string]func(planMilestoneInput) bool{
	"infer":    func(in planMilestoneInput) bool { return !scopeOrBreakingMissing(in.text) },
	"stub":     func(in planMilestoneInput) bool { return conditions.PlanStubValidText(in.text) },
	"research": researchMilestoneComplete,
	"expand":   func(planMilestoneInput) bool { return true },
	"review_depth": func(in planMilestoneInput) bool {
		return !conditions.PlanSectionMissing(in.text, "## Plan review depth")
	},
	"critics": func(in planMilestoneInput) bool { return in.snap.CriticDispatches >= 2 },
	"handoff": func(planMilestoneInput) bool { return true },
}

func researchMilestoneComplete(in planMilestoneInput) bool {
	return !conditions.ResearchRequiredText(in.text) || in.snap.ResearchDispatches > 0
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
		if m.SkippedBy != "" && !skippablePlanMilestones[m.ID] {
			return fmt.Errorf("milestone %q is required and cannot declare skipped_by", m.ID)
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

func renderPlanCopy(ctx context.Context, text string) (string, error) {
	tpl, err := pongoplain.Compile(text)
	if err != nil {
		return "", err
	}
	return pongoplain.Execute(ctx, tpl, planCopyValues())
}
