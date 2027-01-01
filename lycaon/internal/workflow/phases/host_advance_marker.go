package phases

import (
	"strings"

	"github.com/lycaon/lycaon/internal/workflow/runstate"
)

// HostAutoAdvancedFromKey is set when the host auto-advances a workflow phase.
const HostAutoAdvancedFromKey = "host_auto_advanced_from"

func hostAutoAdvancedFromPhase(vars map[string]any) (string, bool) {
	if vars == nil {
		return "", false
	}
	raw, ok := vars[HostAutoAdvancedFromKey]
	if !ok {
		return "", false
	}
	phase, _ := raw.(string)
	phase = strings.TrimSpace(phase)
	if phase == "" {
		return "", false
	}
	return phase, true
}

func clearHostAutoAdvancedMarker(vars map[string]any) map[string]any {
	vars = runstate.CloneVars(vars)
	delete(vars, HostAutoAdvancedFromKey)
	return vars
}

func stampHostAutoAdvancedFrom(vars map[string]any, fromPhase string) map[string]any {
	fromPhase = strings.TrimSpace(fromPhase)
	if fromPhase == "" {
		return vars
	}
	return runstate.SetHostVar(vars, HostAutoAdvancedFromKey, fromPhase)
}
