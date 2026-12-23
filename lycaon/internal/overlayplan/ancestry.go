package overlayplan

import (
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// Refusal is why a stacked result's ancestry cannot be planned.
type Refusal string

const (
	RefusedCycle        Refusal = "ancestry_cycle"
	RefusedParent       Refusal = "ancestor_unavailable"
	RefusedIncompatible Refusal = "ancestor_incompatible"
)

// lineage is one result's stacked ancestry, nearest first.
type lineage struct {
	unlanded []string
	cycle    []string
	refusal  Refusal
}

// expand walks the results task builds on. A landed ancestor ends the walk:
// the project already holds it and everything before it.
func expand(task api.WorkerTask, lookup func(string) (api.WorkerTask, bool), accepts func(api.WorkerTask) bool) lineage {
	var line lineage
	seen := map[string]int{task.ID: 0}
	chain := []string{task.ID}
	next := baseJob(task)
	if next != "" && accepts != nil && !accepts(task) {
		line.refusal = RefusedIncompatible
	}
	for next != "" {
		if at, ok := seen[next]; ok {
			line.cycle, line.refusal = chain[at:], RefusedCycle
			return line
		}
		parent, ok := lookup(next)
		if !ok || abandoned(parent.MergeStatus) {
			line.refusal = RefusedParent
			return line
		}
		if parent.MergeStatus == api.WorkerMergeStatusMerged {
			return line
		}
		if accepts != nil && !accepts(parent) {
			line.refusal = RefusedIncompatible
		}
		seen[next] = len(chain)
		chain = append(chain, next)
		line.unlanded = append(line.unlanded, next)
		next = baseJob(parent)
	}
	return line
}

func abandoned(status api.WorkerMergeStatus) bool {
	switch status {
	case api.WorkerMergeStatusRejected, api.WorkerMergeStatusOrphaned, api.WorkerMergeStatusAborted:
		return true
	case api.WorkerMergeStatusPending, api.WorkerMergeStatusApplying, api.WorkerMergeStatusRebasing, api.WorkerMergeStatusMerged:
	}
	return false
}

func baseJob(task api.WorkerTask) string {
	return strings.TrimSpace(task.EffectiveScope().BaseOverlayID)
}
