package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/pkg/api"
)

// RejectOverlay closes an overlay for its chat and orphans its stacked children.
func (s *MergeService) RejectOverlay(ctx context.Context, sessionID, overlayID, reason string) (api.OverlayRejectOutcome, error) {
	return s.withLockedOverlay(ctx, overlayID, func(ctx context.Context, task *api.WorkerTask) (api.OverlayRejectOutcome, error) {
		if strings.TrimSpace(task.ParentSessionID) != sessionID {
			return api.OverlayRejectOutcome{}, s.reject(ctx, policycode.OverlayPromoteSessionMismatch, map[string]any{"job_id": task.ID})
		}
		if !task.MergeStatus.IsUnclaimed() {
			return api.OverlayRejectOutcome{}, s.rejectNotPending(ctx, task)
		}
		return s.closeOverlay(ctx, task, reason, "")
	})
}

// GiveUpOverlay closes an open overlay because its folder or project goes,
// whether or not its chat still exists. A merge that a crash interrupted is
// rolled back first. Where that is refused its files stay as they are, and the
// outcome names them, also next to an error; leaves gets them before the change
// is closed, and its error keeps the change. Only a merge that still runs is
// refused.
func (s *MergeService) GiveUpOverlay(ctx context.Context, overlayID, reason string, leaves func([]string) error) (api.OverlayRejectOutcome, error) {
	return s.withLockedOverlay(ctx, overlayID, func(ctx context.Context, task *api.WorkerTask) (api.OverlayRejectOutcome, error) {
		if task.MergeStatus.IsUnclaimed() {
			return s.closeOverlay(ctx, task, reason, "")
		}
		if task.MergeStatus != api.WorkerMergeStatusApplying || s.Store == nil {
			return api.OverlayRejectOutcome{}, s.rejectNotPending(ctx, task)
		}
		claim, lapsed, err := s.Store.ReclaimExpiredMergeApply(ctx, task.ID)
		if err != nil {
			return api.OverlayRejectOutcome{}, err
		}
		if !lapsed {
			return api.OverlayRejectOutcome{}, s.rejectNotPending(ctx, task)
		}
		restored, merged, err := s.endInterruptedMerge(ctx, task)
		if err != nil {
			return api.OverlayRejectOutcome{}, err
		}
		if err := leaves(merged); err != nil {
			return api.OverlayRejectOutcome{MergedFiles: merged}, err
		}
		out, err := s.closeOverlay(ctx, task, reason, claim)
		if err != nil {
			if restored {
				err = errors.Join(err, s.reopenRestoredMerge(ctx, task.ID, claim))
			}
			return api.OverlayRejectOutcome{MergedFiles: merged}, err
		}
		out.MergedFiles = merged
		if err := removePromoteRecords(s.hostDataDirFor(task), task.ID); err != nil {
			slog.WarnContext(ctx, "merge journal of a given up change kept", "job_id", task.ID, "err", err)
		}
		return out, nil
	})
}

// endInterruptedMerge restores the files of a merge whose claim the caller took
// over. Where it cannot, it names the ones it left changed, as far as the record
// of the merge can still be read.
func (s *MergeService) endInterruptedMerge(ctx context.Context, task *api.WorkerTask) (restored bool, left []string, err error) {
	roots := s.taskRootRefs(ctx, task)
	promote, dir := PromoteRootsForTask(task, roots), s.hostDataDirFor(task)
	if _, err := recoverPromoteTransaction(ctx, dir, task.ID, promote, task); err != nil {
		if ctx.Err() != nil {
			return false, nil, context.Cause(ctx)
		}
		slog.WarnContext(ctx, "interrupted merge cannot be rolled back; its files stay as they are", "job_id", task.ID, "err", err)
		return false, displayPaths(roots, inspectPromoteTransaction(dir, task.ID, promote, task).Changed), nil
	}
	return true, nil, nil
}

// reopenRestoredMerge ends the claim on a change that could not be closed, so
// that the next attempt need not wait for it to lapse. A merge that was not
// restored stays an interrupted one, so that the next attempt treats it as such.
func (s *MergeService) reopenRestoredMerge(ctx context.Context, jobID, claim string) error {
	cleanupCtx, cancel := promoteCleanupContext(ctx)
	defer cancel()
	return s.Store.ReleaseMergeApply(cleanupCtx, jobID, claim)
}

// LeftByInterruptedMerge names the files that a crash during this overlay's
// merge left changed and that cannot be restored. It changes nothing.
func (s *MergeService) LeftByInterruptedMerge(ctx context.Context, overlayID string) ([]string, error) {
	if s == nil || s.Queue == nil || s.Store == nil {
		return nil, fmt.Errorf("merge service not configured")
	}
	task, ok := s.Queue.Get(strings.TrimSpace(overlayID))
	if !ok || task == nil || task.MergeStatus != api.WorkerMergeStatusApplying {
		return nil, nil
	}
	lapsed, err := s.Store.MergeApplyLapsed(ctx, task.ID)
	if err != nil || !lapsed {
		return nil, err
	}
	roots := s.taskRootRefs(ctx, task)
	remains := inspectPromoteTransaction(s.hostDataDirFor(task), task.ID, PromoteRootsForTask(task, roots), task)
	if remains.Blocked == nil {
		return nil, nil
	}
	return displayPaths(roots, remains.Changed), nil
}

// displayPaths states files by their folder, whose label leads where the
// project has several.
func displayPaths(roots []projectroot.RootRef, paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, path := range paths {
		if root, rel, ok := projectroot.MatchRoot(roots, path); ok {
			path = rel
			if len(roots) > 1 {
				path = filepath.Join(root.Label, rel)
			}
		}
		out = append(out, filepath.ToSlash(path))
	}
	return out
}

func (s *MergeService) rejectNotPending(ctx context.Context, task *api.WorkerTask) error {
	return s.reject(ctx, policycode.OverlayPromoteNotPending, map[string]any{
		"job_id": task.ID, "merge_status": string(task.MergeStatus),
	})
}

// withLockedOverlay hands over the overlay as it is once no merge of its
// project runs in this process.
func (s *MergeService) withLockedOverlay(ctx context.Context, overlayID string, act func(context.Context, *api.WorkerTask) (api.OverlayRejectOutcome, error)) (api.OverlayRejectOutcome, error) {
	if s == nil || s.Queue == nil {
		return api.OverlayRejectOutcome{}, fmt.Errorf("merge service not configured")
	}
	ctx = gitexec.WithHostPurpose(ctx, mergeHostPurpose)
	overlayID = strings.TrimSpace(overlayID)
	notFound := func() (api.OverlayRejectOutcome, error) {
		return api.OverlayRejectOutcome{}, s.reject(ctx, policycode.OverlayPromoteNotFound, map[string]any{"job_id": overlayID})
	}
	if overlayID == "" {
		return notFound()
	}
	task, ok := s.Queue.Get(overlayID)
	if !ok || task == nil {
		return notFound()
	}
	lock, err := acquirePromoteFileLock(ctx, s.hostDataDirFor(task))
	if err != nil {
		return api.OverlayRejectOutcome{}, fmt.Errorf("acquire promote lock: %w", err)
	}
	defer lock.release()
	task, ok = s.Queue.Get(overlayID)
	if !ok || task == nil {
		return notFound()
	}
	return act(ctx, task)
}

// closeOverlay rejects an overlay with the later rounds that carry its changes
// and orphans the ones stacked on it. claim ends the merge that holds it.
func (s *MergeService) closeOverlay(ctx context.Context, task *api.WorkerTask, reason, claim string) (api.OverlayRejectOutcome, error) {
	overlayID, sessionID := task.ID, strings.TrimSpace(task.ParentSessionID)
	var later []string
	if s.Store != nil {
		pending, working, err := s.Store.LaterRounds(ctx, overlayID)
		if err != nil {
			return api.OverlayRejectOutcome{}, err
		}
		if working {
			return api.OverlayRejectOutcome{}, s.reject(ctx, policycode.OverlayRejectWorkerWorking, map[string]any{"job_id": overlayID})
		}
		later = pending
	}
	out := api.OverlayRejectOutcome{
		OverlayID: overlayID,
		Reason:    strings.TrimSpace(reason),
	}
	children, err := s.childOverlaysOf(ctx, sessionID, overlayID)
	if err != nil {
		return api.OverlayRejectOutcome{}, err
	}
	updates := []MergeStatusUpdate{{JobID: overlayID, Status: api.WorkerMergeStatusRejected, ClaimToken: claim}}
	seen := map[string]bool{overlayID: true}
	// Later rounds of the worker carried these changes in its lane.
	for _, id := range later {
		seen[id] = true
		updates = append(updates, MergeStatusUpdate{JobID: id, Status: api.WorkerMergeStatusRejected})
		out.Later = append(out.Later, id)
	}
	for _, child := range children {
		if seen[child.ID] {
			continue
		}
		seen[child.ID] = true
		updates = append(updates, MergeStatusUpdate{JobID: child.ID, Status: api.WorkerMergeStatusOrphaned})
		out.Orphaned = append(out.Orphaned, child.ID)
	}
	if s.Store != nil {
		commitCtx, cancel := promoteCleanupContext(ctx)
		err := s.Store.SetMergeStatuses(commitCtx, updates)
		cancel()
		if err != nil {
			return api.OverlayRejectOutcome{}, fmt.Errorf("persist rejected overlay tree: %w", err)
		}
	}
	for _, update := range updates {
		s.reviews.replace(update.JobID, nil, nil)
	}
	for _, update := range updates {
		if err := s.teardownBranch(context.WithoutCancel(ctx), update.JobID); err != nil {
			out.CleanupPending = true
			slog.WarnContext(ctx, "rejected overlay cleanup deferred", "overlay_id", update.JobID, "err", err)
		}
	}
	sort.Strings(out.Orphaned)
	if sessionID != "" {
		var accounted []string
		for _, update := range updates {
			if update.Status == api.WorkerMergeStatusRejected {
				accounted = append(accounted, update.JobID)
			}
		}
		s.settleRejectionInChat(ctx, sessionID, overlayID, accounted, out.Orphaned)
	}
	return out, nil
}

func (s *MergeService) settleRejectionInChat(ctx context.Context, sessionID, overlayID string, accounted, orphaned []string) {
	s.clearReconcilePaths(sessionID)
	if s.Coord != nil {
		_ = s.Coord.ReleaseReservations(ctx, sessionID, overlayID)
		for _, childID := range orphaned {
			_ = s.Coord.ReleaseReservations(ctx, sessionID, childID)
		}
	}
	if s.Accounted != nil && len(accounted) > 0 {
		s.Accounted(sessionID, accounted)
	}
}
