package phases

import (
	"strings"

	"github.com/lycaon/lycaon/internal/workflow/runstate"
)

func hostAutoAdvancedFromPhase(vars map[string]any) (string, bool) {
	if vars == nil {
		return "", false
	}
	raw, ok := vars[runstate.HostAutoAdvancedFromKey]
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

func stampHostAutoAdvancedFrom(vars map[string]any, fromPhase string) map[string]any {
	fromPhase = strings.TrimSpace(fromPhase)
	if fromPhase == "" {
		return vars
	}
	return runstate.SetHostVar(vars, runstate.HostAutoAdvancedFromKey, fromPhase)
}
