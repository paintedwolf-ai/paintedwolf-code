package surface

import (
	"github.com/lycaon/lycaon/internal/settings"
)

// EffectivePromptLoopIterations returns the per-turn tool iteration cap for a coordinator surface.
func EffectivePromptLoopIterations(lim settings.SessionLimits, surfaceID string) int {
	max := lim.MaxIterations
	if !IsOverlayAdjudication(surfaceID) {
		return max
	}
	promote := settings.NormalizeSessionLimits(lim).OverlayPromoteMaxIterations
	if promote > max {
		return promote
	}
	return max
}
