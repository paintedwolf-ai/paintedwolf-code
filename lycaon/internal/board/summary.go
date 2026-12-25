package board

import (
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/packboard"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// BuildBoardSummary renders a one-line coordination headline for pack_board output.
func BuildBoardSummary(snap api.BoardSnapshot) string {
	tasks := packboard.WorkerTasksFromSnapshot(snap)

	outcomes := packboard.CountWorkerOutcomes(tasks)
	inFlight := len(tasks) - outcomes.Total()
	if named := packboard.NamedWorkersFromSnapshot(snap); len(named) > 0 {
		inFlight = 0
		linkedJobs := make(map[string]struct{}, len(named))
		for _, w := range named {
			if id := strings.TrimSpace(w.LatestJobID); id != "" {
				linkedJobs[id] = struct{}{}
			}
			switch workerstate.State(w.State) {
			case workerstate.Working, workerstate.Asking:
				inFlight++
			case workerstate.Planned, workerstate.Waiting, workerstate.Delivered, workerstate.Idle, workerstate.Failed, workerstate.Recovering, workerstate.Closed:
			}
		}
		for _, t := range tasks {
			if t.Status.IsTerminal() {
				continue
			}
			if _, linked := linkedJobs[strings.TrimSpace(t.ID)]; linked {
				continue
			}
			inFlight++
		}
	}
	merges := packboard.CountOverlayMerges(tasks)
	var conflicts int
	if plan := packboard.OverlayMergePlanFromSnapshot(snap); plan != nil {
		for _, entry := range plan.Entries {
			conflicts += len(entry.ConflictPaths)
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
		parts = append(parts, fmt.Sprintf("%d path(s) in conflict", conflicts))
	} else if slices.ContainsFunc(api.AllWorkerMergeStatusValues(), func(s api.WorkerMergeStatus) bool { return s.IsUnclaimed() && merges[s] > 0 }) {
		parts = append(parts, "promote or reject pending overlays")
	}
	return strings.Join(parts, ". ") + "."
}
