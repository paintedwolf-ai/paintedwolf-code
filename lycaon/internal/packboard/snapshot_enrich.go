package packboard

import (
	"context"

	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerTasksFromSnapshot returns worker tasks embedded in a board snapshot.
func WorkerTasksFromSnapshot(snap api.BoardSnapshot) []api.WorkerTask {
	if snap.Workers == nil {
		return nil
	}
	raw, _ := (*snap.Workers)["tasks"].([]api.WorkerTask)
	return raw
}

// NamedWorkersFromSnapshot returns the per-worker rows embedded in a board
// snapshot.
func NamedWorkersFromSnapshot(snap api.BoardSnapshot) []api.BoardWorker {
	if snap.Workers == nil {
		return nil
	}
	raw, _ := (*snap.Workers)["workers"].([]api.BoardWorker)
	return raw
}

// OverlayMergePlanFromSnapshot returns session overlay merge planning from a board snapshot.
func OverlayMergePlanFromSnapshot(snap api.BoardSnapshot) *api.OverlayMergePlan {
	if snap.Workers == nil {
		return nil
	}
	raw, _ := (*snap.Workers)["overlay_merge_plan"].(*api.OverlayMergePlan)
	return raw
}

// EnrichSnapshotOverlayMergePlan attaches session-level overlay merge planning for orientation lines.
func EnrichSnapshotOverlayMergePlan(snap *api.BoardSnapshot, plan *api.OverlayMergePlan) {
	if snap == nil || plan == nil || plan.PendingCount == 0 {
		return
	}
	if snap.Workers == nil {
		snap.Workers = &api.BoardWorkersSlice{}
	}
	(*snap.Workers)["overlay_merge_plan"] = plan
}

// EnrichSnapshotOverlay plans the landing of the snapshot's results and attaches the plan.
func EnrichSnapshotOverlay(
	ctx context.Context,
	sessionID string,
	snap *api.BoardSnapshot,
	planFn func(context.Context, string, []api.WorkerTask) *api.OverlayMergePlan,
) {
	if snap == nil {
		return
	}
	if planFn != nil {
		tasks := WorkerTasksFromSnapshot(*snap)
		EnrichSnapshotOverlayMergePlan(snap, planFn(ctx, sessionID, tasks))
	}
}

// ChangedSummariesFromSnapshot returns stored changed-path summaries keyed by job ID.
func ChangedSummariesFromSnapshot(snap api.BoardSnapshot) map[string]api.ChangedPathSummary {
	if snap.Workers == nil {
		return nil
	}
	raw, _ := (*snap.Workers)["changed_summaries"].(map[string]api.ChangedPathSummary)
	return raw
}

// EnrichSnapshotChangedSummaries attaches stored changed-path summaries for board rendering.
func EnrichSnapshotChangedSummaries(snap *api.BoardSnapshot, lookup func(jobID string) (*api.ChangedPathSummary, bool)) {
	if snap == nil || lookup == nil {
		return
	}
	workers := NamedWorkersFromSnapshot(*snap)
	if len(workers) == 0 {
		return
	}
	summaries := make(map[string]api.ChangedPathSummary)
	for _, w := range workers {
		if w.LatestJobID == "" {
			continue
		}
		if s, ok := lookup(w.LatestJobID); ok && s != nil && !s.Empty() {
			summaries[w.LatestJobID] = *s.Clone()
		}
	}
	if len(summaries) == 0 {
		return
	}
	if snap.Workers == nil {
		snap.Workers = &api.BoardWorkersSlice{}
	}
	(*snap.Workers)["changed_summaries"] = summaries
}

// EnrichSnapshotReservationsForSession loads active handoff reservations onto a board snapshot.
func EnrichSnapshotReservationsForSession(
	sessionID string,
	snap *api.BoardSnapshot,
	listFn func(string) []api.BoardReservationEntry,
) {
	if snap == nil || listFn == nil {
		return
	}
	EnrichSnapshotReservations(snap, listFn(sessionID))
}
