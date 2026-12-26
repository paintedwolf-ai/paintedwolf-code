package guard

import (
	"strings"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/pkg/api"
)

// ObserveProgressReconciliationBeforeDispatch publishes progress-closure facts.
func ObserveProgressReconciliationBeforeDispatch(
	sess *api.Session,
	openSteps int,
	tool string,
	reconciliation *progress.Reconciliation,
	gc *oar.GuardContext,
) {
	if gc == nil || sess == nil || sess.IsWorkerChild() {
		return
	}
	armed := reconciliation != nil && len(reconciliation.Jobs) > 0
	gc.Progress.ProgressClosureArmed = armed
	gc.Invocation.Tool = strings.TrimSpace(tool)
	gc.DeriveToolClassFacts()
	gc.Progress.ProgressGatedTool = progress.IsProgressGatedTool(tool)
	if !armed || !gc.Progress.ProgressGatedTool {
		return
	}
	settled := make([]string, 0, len(reconciliation.Settled))
	for _, entry := range reconciliation.Settled {
		if entry != "" {
			settled = append(settled, entry)
		}
	}
	handles := make([]string, 0, len(reconciliation.Unaccounted))
	for _, u := range reconciliation.Unaccounted {
		if u.Handle != "" {
			handles = append(handles, u.Handle)
		}
	}
	gc.Progress.ProgressOpenItems = int64(openSteps)
	gc.PutRejectData(policycode.ProgressReconciliationRequired.String(), map[string]any{
		"tool":                strings.TrimSpace(tool),
		"pending":             openSteps,
		"settled_work":        settled,
		"unaccounted_handles": handles,
	})
}
