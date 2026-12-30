// Package workerplan seeds planned workers from approved Blueprints, enforces
// plan and overlap gates at round admission, evaluates typed criteria on round
// delivery, and checks plan settlement before closeout.
package workerplan

import (
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/plantasks"
	"github.com/lycaon/lycaon/pkg/api"
)

// ParseBlueprintLegs extracts and validates the task graph embedded in plan.
// A Blueprint with no task block produces one default implementation leg. A
// malformed block, a cycle, an unknown dependency or unordered tasks that
// write the same paths return a plantasks.GraphError.
func ParseBlueprintLegs(plan *api.Blueprint) ([]plantasks.LegSpec, error) {
	return plantasks.ParseBlueprintLegs(plan, guidance.StripHostBlocks)
}

// ParseBlueprintLegsApproved parses an already-approved blueprint without
// rejecting unknown JSON fields so plans under way continue uninterrupted.
func ParseBlueprintLegsApproved(plan *api.Blueprint) ([]plantasks.LegSpec, error) {
	return plantasks.ParseBlueprintLegsApproved(plan, guidance.StripHostBlocks)
}

// PopulateBlueprintTasks fills ContentDigest, DisplayContent, and either Tasks
// or TasksError on bp using ParseBlueprintLegs over bp.Content so every API
// answer, preview, and approval digest come from the exact same bytes.
func PopulateBlueprintTasks(bp *api.Blueprint) {
	plantasks.PopulateBlueprintTasks(bp, guidance.StripHostBlocks)
}

func cleanPaths(in []string) []string {
	return plantasks.CleanPaths(in)
}
