package definition

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
)

func parsePlanMilestones(raw []planMilestoneYAML) guidance.PlanMilestones {
	if len(raw) == 0 {
		return nil
	}
	out := make(guidance.PlanMilestones, 0, len(raw))
	for _, m := range raw {
		out = append(out, guidance.PlanMilestone{
			ID:          strings.TrimSpace(m.ID),
			Label:       strings.TrimSpace(m.Label),
			SkippedBy:   strings.TrimSpace(m.SkippedBy),
			Next:        strings.TrimSpace(m.Next),
			SkippedNext: strings.TrimSpace(m.SkippedNext),
		})
	}
	return out
}

func planMilestonesYAML(milestones guidance.PlanMilestones) []planMilestoneYAML {
	if len(milestones) == 0 {
		return nil
	}
	out := make([]planMilestoneYAML, 0, len(milestones))
	for _, m := range milestones {
		out = append(out, planMilestoneYAML(m))
	}
	return out
}

func validatePlanMilestones(m Manifest) error {
	if len(m.PlanMilestones) == 0 {
		return nil
	}
	if err := guidance.ValidatePlanMilestones(m.PlanMilestones); err != nil {
		return fmt.Errorf("workflow manifest %s: plan_milestones: %w", m.ID, err)
	}
	return nil
}

// validatePlanMilestoneSkips checks skip phases against the effective phase
// graph, so an inherited phase counts.
func validatePlanMilestoneSkips(m Manifest) error {
	for _, milestone := range m.PlanMilestones {
		if milestone.SkippedBy == "" {
			continue
		}
		if _, ok := m.PhaseByID(milestone.SkippedBy); !ok {
			return fmt.Errorf("workflow manifest %s: plan milestone %q skipped_by names unknown phase %q", m.ID, milestone.ID, milestone.SkippedBy)
		}
	}
	return nil
}
