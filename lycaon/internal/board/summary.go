package board

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/packboard"
	"github.com/lycaon/lycaon/pkg/api"
)

// BuildBoardSummary renders a one-line coordination headline for pack_board output.
func BuildBoardSummary(snap api.BoardSnapshot) string {
	tasks := packboard.WorkerTasksFromSnapshot(snap)
	promotePaths := packboard.PromotePathsFromSnapshot(snap)

	outcomes := packboard.CountWorkerOutcomes(tasks)
	inFlight := len(tasks) - outcomes.Total()
	merges := packboard.CountOverlayMerges(tasks)
	var conflicts int

	for _, job := range promotePaths {
		for _, p := range job.Paths {
			if p.Status == api.WorkerPromotePathOutcomeConflict {
				conflicts++
			}
		}
	}

	var parts []string
	switch {
	case inFlight > 0:
		parts = append(parts, fmt.Sprintf("%d worker(s) in flight", inFlight))
	case len(tasks) == 0:
		parts = append(parts, "No workers")
	case outcomes["complete"] == len(tasks):
		parts = append(parts, "All workers complete")
	default:
		parts = append(parts, "Workers returned")
	}
	parts = append(parts, outcomes.Labels()...)
	if merged := merges[api.WorkerMergeStatusMerged]; merged > 0 {
		parts = append(parts, fmt.Sprintf("%d overlay(s) merged", merged))
	}
	for _, status := range api.WorkerMergeStatusByBoardOrder() {
		if status == api.WorkerMergeStatusMerged || merges[status] == 0 {
			continue
		}
		label := string(status)
		if status == api.WorkerMergeStatusPending {
			label = "pending merge"
		}
		parts = append(parts, fmt.Sprintf("%d overlay(s) %s", merges[status], label))
	}
	if conflicts > 0 {
		parts = append(parts, fmt.Sprintf("%d path(s) in conflict (preview)", conflicts))
	} else if merges[api.WorkerMergeStatusPending] > 0 || merges[api.WorkerMergeStatusRebasing] > 0 {
		if len(promotePaths) > 0 {
			parts = append(parts, "no preview conflicts cached")
		} else {
			parts = append(parts, "promote or reject pending overlays")
		}
	}
	return strings.Join(parts, ". ") + "."
}
