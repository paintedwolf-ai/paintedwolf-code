package guard

import (
	"strings"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/pkg/api"
)

// ObserveProgressReconciliationBeforeDispatch publishes the worker results the
// checklist waits for; nil is none.
func ObserveProgressReconciliationBeforeDispatch(
	sess *api.Session,
	openSteps int,
	tool string,
	waiting *progress.Reconciliation,
	gc *oar.GuardContext,
) {
	if gc == nil || sess == nil || sess.IsWorkerChild() {
		return
	}
	armed := waiting != nil
	gc.Progress.ProgressClosureArmed = armed
	gc.Invocation.Tool = strings.TrimSpace(tool)
	gc.DeriveToolClassFacts()
	gc.Progress.ProgressGatedTool = progress.IsProgressGatedTool(tool)
	if !armed || !gc.Progress.ProgressGatedTool {
		return
	}
	gc.Progress.ProgressOpenItems = int64(openSteps)
	handles := make([]string, len(waiting.Unaccounted))
	for i, result := range waiting.Unaccounted {
		handles[i] = result.Handle
	}
	gc.PutRejectData(policycode.ProgressReconciliationRequired.String(), map[string]any{
		"tool":                strings.TrimSpace(tool),
		"pending":             openSteps,
		"settled_work":        waiting.Settled,
		"unaccounted_handles": handles,
	})
}
