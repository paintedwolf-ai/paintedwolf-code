package definition

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
)

// PlanMilestones is the plan pack's milestone declaration for m.ID when it
// applies to this manifest: every skip phase it names is one of m's phases.
// An overlay that drops a declared skip phase gets none, like an undeclared
// workflow, so the declaration never refuses a person's workflow.
func (m Manifest) PlanMilestones() (guidance.PlanMilestones, error) {
	declared, err := guidance.PlanMilestonesFor(m.ID)
	if err != nil {
		return nil, fmt.Errorf("workflow manifest %s: %w", m.ID, err)
	}
	if _, unknown := unknownSkipPhase(m, declared); unknown {
		return nil, nil
	}
	return declared, nil
}

// validateShippedPlanMilestones requires every bundled and sealed version of a
// declared workflow to define each skip phase, so a shipped inconsistency
// fails the catalog load instead of silently dropping plan progress.
func validateShippedPlanMilestones(entries map[string]Manifest, sources map[string]ManifestSource) error {
	for key, source := range sources {
		if source.Origin != OriginBundled && source.Origin != OriginArchive {
			continue
		}
		if !shippedChain(entries[key], entries, sources) {
			continue
		}
		eff, err := ResolveManifestChain(entries[key], entries)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		declared, err := guidance.PlanMilestonesFor(eff.ID)
		if err != nil {
			return fmt.Errorf("workflow manifest %s: %w", eff.ID, err)
		}
		if err := checkPlanMilestoneSkips(eff, declared); err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
	}
	return nil
}

// shippedChain reports whether m and every manifest it extends are shipped.
func shippedChain(m Manifest, entries map[string]Manifest, sources map[string]ManifestSource) bool {
	seen := map[string]bool{}
	for parent := strings.TrimSpace(m.Extends); parent != "" && !seen[parent]; {
		seen[parent] = true
		source, ok := sources[parent]
		if !ok || (source.Origin != OriginBundled && source.Origin != OriginArchive) {
			return false
		}
		parent = strings.TrimSpace(entries[parent].Extends)
	}
	return true
}

func checkPlanMilestoneSkips(m Manifest, milestones guidance.PlanMilestones) error {
	if milestone, unknown := unknownSkipPhase(m, milestones); unknown {
		return fmt.Errorf("workflow manifest %s@%s: plan milestone %q skipped_by names unknown phase %q", m.ID, m.Version, milestone.ID, milestone.SkippedBy)
	}
	return nil
}

// unknownSkipPhase returns the first milestone whose skip phase m does not define.
func unknownSkipPhase(m Manifest, milestones guidance.PlanMilestones) (guidance.PlanMilestone, bool) {
	for _, milestone := range milestones {
		if milestone.SkippedBy == "" {
			continue
		}
		if _, ok := m.PhaseByID(milestone.SkippedBy); !ok {
			return milestone, true
		}
	}
	return guidance.PlanMilestone{}, false
}
