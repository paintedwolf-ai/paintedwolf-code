package definition

import (
	"fmt"

	"github.com/lycaon/lycaon/internal/guidance"
)

// validatePlanMilestoneSkips checks the plan pack's milestone declaration for
// m.ID against this version's effective phase graph, so every catalogued
// version of the workflow, sealed ones included, must define each skip phase.
func validatePlanMilestoneSkips(m Manifest) error {
	milestones, err := guidance.PlanMilestonesFor(m.ID)
	if err != nil {
		return fmt.Errorf("workflow manifest %s: %w", m.ID, err)
	}
	return checkPlanMilestoneSkips(m, milestones)
}

func checkPlanMilestoneSkips(m Manifest, milestones guidance.PlanMilestones) error {
	for _, milestone := range milestones {
		if milestone.SkippedBy == "" {
			continue
		}
		if _, ok := m.PhaseByID(milestone.SkippedBy); !ok {
			return fmt.Errorf("workflow manifest %s@%s: plan milestone %q skipped_by names unknown phase %q", m.ID, m.Version, milestone.ID, milestone.SkippedBy)
		}
	}
	return nil
}
