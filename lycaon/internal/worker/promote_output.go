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
	"github.com/lycaon/lycaon/internal/idset"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	PromoteDetailHunks = "hunks"
	PromoteDetailFull  = "full"
)

func normalizePromoteDetail(detail string) string {
	switch strings.TrimSpace(strings.ToLower(detail)) {
	case PromoteDetailFull:
		return PromoteDetailFull
	default:
		return PromoteDetailHunks
	}
}

type promoteOutputOpts struct {
	Detail  string
	Dropped []string
}

func projectConflictForOutput(c PromoteConflict, detail string) api.WorkerMergeConflict {
	out := api.WorkerMergeConflict{
		Path:             c.Path,
		Reason:           c.Reason,
		Summary:          append([]string(nil), c.Summary...),
		Hunks:            append([]api.WorkerMergeHunk(nil), c.Hunks...),
		OverlapWorkerIDs: append([]string(nil), c.OverlapJobIDs...),
		BranchDelta:      BranchDelta(c.Primary, c.Branch),
		BaseDelta:        c.baseDelta(),
		ConflictTier:     ClassifyConflictTier(c),
	}
	if normalizePromoteDetail(detail) == PromoteDetailFull {
		out.Base = truncateMergeText(c.Base)
		out.Primary = truncateMergeText(c.Primary)
		out.Branch = truncateMergeText(c.Branch)
	}
	return out
}

func buildPathStatus(assessment PromoteAssessment, applied []string, dropped []string) []api.WorkerPromotePathStatus {
	appliedSet := map[string]struct{}{}
	for _, p := range applied {
		if p != "" {
			appliedSet[p] = struct{}{}
		}
	}
	droppedSet := map[string]struct{}{}
	for _, p := range dropped {
		if p != "" {
			droppedSet[p] = struct{}{}
		}
	}
	orders := pathOrderByPath(assessment.PathOrders)
	byPath := map[string]api.WorkerPromotePathStatus{}
	for _, p := range assessment.CleanPaths {
		if _, ok := droppedSet[p]; ok {
			byPath[p] = applyPathOrderToStatus(api.WorkerPromotePathStatus{Path: p, Status: api.WorkerPromotePathOutcomeDropped}, orders[p])
			continue
		}
		if _, ok := appliedSet[p]; ok {
			byPath[p] = applyPathOrderToStatus(api.WorkerPromotePathStatus{Path: p, Status: api.WorkerPromotePathOutcomeApplied}, orders[p])
			continue
		}
		byPath[p] = applyPathOrderToStatus(api.WorkerPromotePathStatus{Path: p, Status: api.WorkerPromotePathOutcomeClean}, orders[p])
	}
	// path_status includes unchanged, applied, dropped, and conflicting paths.
	for _, c := range assessment.Conflicts {
		if _, ok := droppedSet[c.Path]; ok {
			byPath[c.Path] = applyPathOrderToStatus(api.WorkerPromotePathStatus{Path: c.Path, Status: api.WorkerPromotePathOutcomeDropped}, orders[c.Path])
			continue
		}
		if _, ok := appliedSet[c.Path]; ok {
			byPath[c.Path] = applyPathOrderToStatus(api.WorkerPromotePathStatus{Path: c.Path, Status: api.WorkerPromotePathOutcomeApplied}, orders[c.Path])
			continue
		}
		byPath[c.Path] = applyPathOrderToStatus(api.WorkerPromotePathStatus{
			Path:         c.Path,
			Status:       api.WorkerPromotePathOutcomeConflict,
			HunkCount:    len(c.Hunks),
			ConflictTier: ClassifyConflictTier(c),
		}, orders[c.Path])
	}
	for p := range appliedSet {
		if _, ok := byPath[p]; !ok {
			byPath[p] = api.WorkerPromotePathStatus{Path: p, Status: api.WorkerPromotePathOutcomeApplied}
		}
	}
	for p := range droppedSet {
		if _, ok := byPath[p]; !ok {
			byPath[p] = api.WorkerPromotePathStatus{Path: p, Status: api.WorkerPromotePathOutcomeDropped}
		}
	}
	out := make([]api.WorkerPromotePathStatus, 0, len(byPath))
	for _, row := range byPath {
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func unionOverlapJobIDs(conflicts []PromoteConflict) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, c := range conflicts {
		for _, id := range c.OverlapJobIDs {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

func allOverlapJobIDs(assessment PromoteAssessment) []string {
	return idset.UnionSorted(unionOverlapJobIDs(assessment.Conflicts), assessment.OverlapJobIDs)
}

// RebaseChildren assesses stacked children against the promoted primary.
func (s *MergeService) RebaseChildren(ctx context.Context, sessionID, parentOverlayID string) ([]api.OverlayRebaseOutcome, error) {
	ctx = gitexec.WithHostPurpose(ctx, mergeHostPurpose)
	if s == nil || s.Queue == nil {
		return nil, fmt.Errorf("merge service not configured")
	}
	parent, ok := s.Queue.Get(parentOverlayID)
	if !ok || parent == nil {
		return nil, s.reject(ctx, policycode.OverlayPromoteNotFound, map[string]any{"job_id": parentOverlayID})
	}
	lock, err := acquirePromoteFileLock(ctx, s.hostDataDirFor(parent))
	if err != nil {
		return nil, fmt.Errorf("acquire promote lock: %w", err)
	}
	defer lock.release()
	parent, ok = s.Queue.Get(parentOverlayID)
	if !ok || parent == nil {
		return nil, s.reject(ctx, policycode.OverlayPromoteNotFound, map[string]any{"job_id": parentOverlayID})
	}
	if strings.TrimSpace(parent.ParentSessionID) != strings.TrimSpace(sessionID) {
		return nil, s.reject(ctx, policycode.OverlayPromoteSessionMismatch, map[string]any{"job_id": parentOverlayID})
	}
	outs, updates, err := assessChildRebases(s, ctx, sessionID, parentOverlayID)
	if err != nil || len(updates) == 0 || s.Store == nil {
		return outs, err
	}
	if err := s.Store.SetMergeStatuses(ctx, updates); err != nil {
		return nil, fmt.Errorf("persist child rebase statuses: %w", err)
	}
	return outs, nil
}

func assessChildRebases(s *MergeService, ctx context.Context, sessionID, parentOverlayID string) ([]api.OverlayRebaseOutcome, []MergeStatusUpdate, error) {
	if s == nil || s.Queue == nil {
		return nil, nil, nil
	}
	children, err := childOverlaysOf(s, ctx, sessionID, parentOverlayID)
	if err != nil {
		return nil, nil, err
	}
	var outs []api.OverlayRebaseOutcome
	var updates []MergeStatusUpdate
	for _, child := range children {
		outcome := api.OverlayRebaseOutcome{
			OverlayID: child.ID,
		}
		assessment, aerr := assessChildRebase(s, ctx, sessionID, child)
		if aerr != nil {
			return nil, nil, fmt.Errorf("assess child %s: %w", child.ID, aerr)
		}
		if len(assessment.Conflicts) > 0 {
			outcome.Status = api.WorkerMergeStatusRebasing
			for _, c := range assessment.Conflicts {
				outcome.Conflicts = append(outcome.Conflicts, c.Path)
			}
		} else {
			outcome.Status = api.WorkerMergeStatusPending
		}
		updates = append(updates, MergeStatusUpdate{JobID: child.ID, Status: outcome.Status})
		outs = append(outs, outcome)
	}
	sort.Slice(outs, func(i, j int) bool { return outs[i].OverlayID < outs[j].OverlayID })
	sort.Slice(updates, func(i, j int) bool { return updates[i].JobID < updates[j].JobID })
	return outs, updates, nil
}

// assessChildRebase re-reads one stacked child against the moved primary,
// holding its branch for the read.
func assessChildRebase(s *MergeService, ctx context.Context, sessionID string, child api.WorkerTask) (PromoteAssessment, error) {
	lease, err := s.holdBranch(ctx, &child)
	if err != nil {
		return PromoteAssessment{}, err
	}
	defer lease.Release()
	paths, err := session.InspectOverlayChanges(ctx, &child, s.taskRootRefs(ctx, &child), "")
	if err != nil {
		return PromoteAssessment{}, err
	}
	return s.assessMerge(ctx, sessionID, &child, paths, "", nil)
}

func childOverlaysOf(s *MergeService, ctx context.Context, sessionID, parentOverlayID string) ([]api.WorkerTask, error) {
	// The changes of a deleted chat have no list; each of them is closed by itself.
	if s == nil || s.Sessions == nil || sessionID == "" || s.Lanes == nil || s.Lanes.Records == nil {
		return nil, nil
	}
	all, err := s.Sessions.ListLiveOverlaysForSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	parentOverlayID = strings.TrimSpace(parentOverlayID)
	names, ok, err := s.Lanes.Records.NamesByJob(ctx, parentOverlayID)
	if err != nil || !ok || strings.TrimSpace(names.Handle) == "" {
		return nil, err
	}
	parentResultID := strings.TrimSpace(names.Handle)
	var out []api.WorkerTask
	for _, t := range all {
		baseRes, err := s.Lanes.Records.BaseResultByJob(ctx, t.ID)
		if err != nil {
			return nil, err
		}
		if baseRes == parentResultID {
			out = append(out, t)
		}
	}
	return out, nil
}

// RejectOverlay closes an overlay for its chat and orphans its stacked children.
func (s *MergeService) RejectOverlay(ctx context.Context, sessionID, overlayID, reason string) (api.OverlayRejectOutcome, error) {
	return withLockedOverlay(s, ctx, overlayID, func(ctx context.Context, task *api.WorkerTask) (api.OverlayRejectOutcome, error) {
		if strings.TrimSpace(task.ParentSessionID) != sessionID {
			return api.OverlayRejectOutcome{}, s.reject(ctx, policycode.OverlayPromoteSessionMismatch, map[string]any{"job_id": task.ID})
		}
		if !task.MergeStatus.IsUnclaimed() {
			return api.OverlayRejectOutcome{}, rejectNotPending(s, ctx, task)
		}
		return closeOverlay(s, ctx, task, reason, "")
	})
}

// GiveUpOverlay closes an open overlay because its folder or project goes,
// whether or not its chat still exists. A merge that a crash interrupted is
// rolled back first. Where that is refused its files stay as they are, and the
// outcome names them, also next to an error; leaves gets them before the change
// is closed, and its error keeps the change. Only a merge that still runs is
// refused.
func (s *MergeService) GiveUpOverlay(ctx context.Context, overlayID, reason string, leaves func([]string) error) (api.OverlayRejectOutcome, error) {
	return withLockedOverlay(s, ctx, overlayID, func(ctx context.Context, task *api.WorkerTask) (api.OverlayRejectOutcome, error) {
		if task.MergeStatus.IsUnclaimed() {
			return closeOverlay(s, ctx, task, reason, "")
		}
		if task.MergeStatus != api.WorkerMergeStatusApplying || s.Store == nil {
			return api.OverlayRejectOutcome{}, rejectNotPending(s, ctx, task)
		}
		claim, lapsed, err := s.Store.ReclaimExpiredMergeApply(ctx, task.ID)
		if err != nil {
			return api.OverlayRejectOutcome{}, err
		}
		if !lapsed {
			return api.OverlayRejectOutcome{}, rejectNotPending(s, ctx, task)
		}
		restored, merged, err := endInterruptedMerge(s, ctx, task)
		if err != nil {
			return api.OverlayRejectOutcome{}, err
		}
		if err := leaves(merged); err != nil {
			return api.OverlayRejectOutcome{MergedFiles: merged}, err
		}
		out, err := closeOverlay(s, ctx, task, reason, claim)
		if err != nil {
			if restored {
				err = errors.Join(err, reopenRestoredMerge(s, ctx, task.ID, claim))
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
func endInterruptedMerge(s *MergeService, ctx context.Context, task *api.WorkerTask) (restored bool, left []string, err error) {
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
func reopenRestoredMerge(s *MergeService, ctx context.Context, jobID, claim string) error {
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

func rejectNotPending(s *MergeService, ctx context.Context, task *api.WorkerTask) error {
	return s.reject(ctx, policycode.OverlayPromoteNotPending, map[string]any{
		"job_id": task.ID, "merge_status": string(task.MergeStatus),
	})
}

// withLockedOverlay hands over the overlay as it is once no merge of its
// project runs in this process.
func withLockedOverlay(s *MergeService, ctx context.Context, overlayID string, act func(context.Context, *api.WorkerTask) (api.OverlayRejectOutcome, error)) (api.OverlayRejectOutcome, error) {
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
func closeOverlay(s *MergeService, ctx context.Context, task *api.WorkerTask, reason, claim string) (api.OverlayRejectOutcome, error) {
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
	children, err := childOverlaysOf(s, ctx, sessionID, overlayID)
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
		settleRejectionInChat(s, ctx, sessionID, overlayID, accounted, out.Orphaned)
	}
	return out, nil
}

func settleRejectionInChat(s *MergeService, ctx context.Context, sessionID, overlayID string, accounted, orphaned []string) {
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
