package overlayplan

import (
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// lineage is one result's stacked ancestry, nearest first.
type lineage struct {
	unlanded []string
	cycle    []string
	refusal  Reason
}

// expand walks the results task builds on. A landed ancestor ends the walk:
// the project already holds it and everything before it.
func expand(task api.WorkerTask, lookup func(string) (api.WorkerTask, bool), accepts func(api.WorkerTask) bool) lineage {
	var line lineage
	if accepts != nil && !accepts(task) {
		line.refusal = ReasonUnreadable
	}
	seen := map[string]int{task.ID: 0}
	chain := []string{task.ID}
	for next := baseJob(task); next != ""; {
		if at, ok := seen[next]; ok {
			line.cycle, line.refusal = chain[at:], ReasonCycle
			return line
		}
		parent, ok := lookup(next)
		if ok && parent.MergeStatus == api.WorkerMergeStatusMerged {
			return line
		}
		if !ok || !unlanded(parent.MergeStatus) {
			line.refusal = ReasonParent
			return line
		}
		if line.refusal == "" && accepts != nil && !accepts(parent) {
			line.refusal = ReasonIncompatible
		}
		seen[next] = len(chain)
		chain = append(chain, next)
		line.unlanded = append(line.unlanded, next)
		next = baseJob(parent)
	}
	return line
}

// unlanded reports changes that may still land.
func unlanded(status api.WorkerMergeStatus) bool {
	switch status {
	case api.WorkerMergeStatusPending, api.WorkerMergeStatusApplying, api.WorkerMergeStatusRebasing:
		return true
	case api.WorkerMergeStatusMerged, api.WorkerMergeStatusRejected, api.WorkerMergeStatusOrphaned, api.WorkerMergeStatusAborted:
	}
	return false
}

func baseJob(task api.WorkerTask) string {
	return strings.TrimSpace(task.EffectiveScope().BaseOverlayID)
}
