package packboard

import (
	"context"
	"log/slog"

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

// PromotePathsFromSnapshot returns cached promote path_status rows from a board snapshot.
func PromotePathsFromSnapshot(snap api.BoardSnapshot) []api.WorkerPromoteJobPathStatus {
	if snap.Workers == nil {
		return nil
	}
	raw, _ := (*snap.Workers)["promote_paths"].([]api.WorkerPromoteJobPathStatus)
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

// OverlayMergePlanUnread reports that the board could not read the overlay merge plan.
func OverlayMergePlanUnread(snap api.BoardSnapshot) bool {
	if snap.Workers == nil {
		return false
	}
	unread, _ := (*snap.Workers)["overlay_merge_plan_unread"].(bool)
	return unread
}

// EnrichSnapshotPromotePaths attaches cached promote path_status rows to a board snapshot.
func EnrichSnapshotPromotePaths(snap *api.BoardSnapshot, rows []api.WorkerPromoteJobPathStatus) {
	if snap == nil || len(rows) == 0 {
		return
	}
	if snap.Workers == nil {
		snap.Workers = &api.BoardWorkersSlice{}
	}
	(*snap.Workers)["promote_paths"] = rows
}

// EnrichSnapshotOverlayMergePlan attaches session-level overlay merge planning for orientation lines.
func EnrichSnapshotOverlayMergePlan(snap *api.BoardSnapshot, plan *api.OverlayMergePlan) {
	if snap == nil || plan == nil || plan.PendingCount == 0 {
		return
	}
	if snap.Workers == nil {
		snap.Workers = &api.BoardWorkersSlice{}
	}
	delete(*snap.Workers, "overlay_merge_plan_unread")
	(*snap.Workers)["overlay_merge_plan"] = plan
}

// EnrichSnapshotOverlayMergePlanUnread records whether the board failed to read
// the session overlay merge plan, distinguishing unreadable state from no plan.
func EnrichSnapshotOverlayMergePlanUnread(snap *api.BoardSnapshot, unread bool) {
	if snap == nil {
		return
	}
	if !unread {
		if snap.Workers != nil {
			delete(*snap.Workers, "overlay_merge_plan_unread")
		}
		return
	}
	if snap.Workers == nil {
		snap.Workers = &api.BoardWorkersSlice{}
	}
	delete(*snap.Workers, "overlay_merge_plan")
	(*snap.Workers)["overlay_merge_plan_unread"] = true
}

// EnrichSnapshotOverlay attaches cached promote path rows and overlay merge plan to a board snapshot.
func EnrichSnapshotOverlay(
	ctx context.Context,
	sessionID string,
	snap *api.BoardSnapshot,
	promoteFn func(string) []api.WorkerPromoteJobPathStatus,
	planFn func(context.Context, string, []api.WorkerTask) (*api.OverlayMergePlan, error),
) error {
	if snap == nil {
		return nil
	}
	if promoteFn != nil {
		EnrichSnapshotPromotePaths(snap, promoteFn(sessionID))
	}
	if planFn != nil {
		tasks := WorkerTasksFromSnapshot(*snap)
		plan, err := planFn(ctx, sessionID, tasks)
		if err != nil {
			slog.WarnContext(ctx, "board: overlay merge plan unread", "session_id", sessionID, "error", err)
			EnrichSnapshotOverlayMergePlanUnread(snap, true)
			return err
		}
		EnrichSnapshotOverlayMergePlanUnread(snap, false)
		EnrichSnapshotOverlayMergePlan(snap, plan)
	}
	return nil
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

// EnrichSnapshotReservationsForSession loads active handoff reservations onto a
// board snapshot, or notes there that they could not be read.
func EnrichSnapshotReservationsForSession(
	ctx context.Context,
	sessionID string,
	snap *api.BoardSnapshot,
	listFn func(context.Context, string) ([]api.BoardReservationEntry, error),
) {
	if snap == nil || listFn == nil {
		return
	}
	rows, err := listFn(ctx, sessionID)
	if err != nil {
		slog.WarnContext(ctx, "board: path reservations unread", "session_id", sessionID, "error", err)
	}
	EnrichSnapshotReservations(snap, rows, err != nil)
}
