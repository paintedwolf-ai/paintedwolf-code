package guard

import (
	"strings"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

const ProgressSynthesisReconcileOnlyCode = "PROGRESS_SYNTHESIS_RECONCILE_ONLY"

// ObserveProgressReconcileOnSynthesis publishes synthesis progress-update facts.
func ObserveProgressReconcileOnSynthesis(
	surfaceID string,
	current progress.Snapshot,
	args map[string]any,
	gc *oar.GuardContext,
) {
	if gc == nil || gc.Invocation.Tool != toolcontract.ToolUpdateProgress {
		return
	}
	gc.Session.Surface = strings.TrimSpace(surfaceID)
	if gc.Session.Surface != spawn.SurfaceImplementSynthesis {
		return
	}
	mutation, err := progress.PrepareMutation(args)
	if err != nil {
		return
	}
	gc.Progress.ProgressReconcileNeeded = !mutation.IsSynthesisReconcileOnly(current)
}
