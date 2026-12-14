package guidance

// PlanPhaseNames returns the spec-posture milestone labels (plan gate phases 0–6).
func PlanPhaseNames() []string {
	out := make([]string, 0, len(planMilestones))
	for _, m := range planMilestones {
		out = append(out, m.name)
	}
	return out
}

// PlanMilestoneSkippers returns, per milestone, the workflow phase whose skip
// marker completes it ("" when none does).
func PlanMilestoneSkippers() []string {
	out := make([]string, 0, len(planMilestones))
	for _, m := range planMilestones {
		out = append(out, m.skippedBy)
	}
	return out
}
