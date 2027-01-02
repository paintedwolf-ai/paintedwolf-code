package worker

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/idset"
	"github.com/lycaon/lycaon/internal/policycode"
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

// RejectOverlay closes an overlay and orphans its stacked children.
func (s *MergeService) RejectOverlay(ctx context.Context, sessionID, overlayID, reason string) (api.OverlayRejectOutcome, error) {
	ctx = gitexec.WithHostPurpose(ctx, mergeHostPurpose)
	overlayID = strings.TrimSpace(overlayID)
	if overlayID == "" {
		return api.OverlayRejectOutcome{}, s.reject(ctx, policycode.OverlayPromoteNotFound, map[string]any{"job_id": overlayID})
	}
	if s == nil || s.Queue == nil {
		return api.OverlayRejectOutcome{}, fmt.Errorf("merge service not configured")
	}
	task, ok := s.Queue.Get(overlayID)
	if !ok || task == nil {
		return api.OverlayRejectOutcome{}, s.reject(ctx, policycode.OverlayPromoteNotFound, map[string]any{"job_id": overlayID})
	}
	lock, err := acquirePromoteFileLock(ctx, s.hostDataDirFor(task))
	if err != nil {
		return api.OverlayRejectOutcome{}, fmt.Errorf("acquire promote lock: %w", err)
	}
	defer lock.release()
	task, ok = s.Queue.Get(overlayID)
	if !ok || task == nil {
		return api.OverlayRejectOutcome{}, s.reject(ctx, policycode.OverlayPromoteNotFound, map[string]any{"job_id": overlayID})
	}
	if strings.TrimSpace(task.ParentSessionID) != sessionID {
		return api.OverlayRejectOutcome{}, s.reject(ctx, policycode.OverlayPromoteSessionMismatch, map[string]any{"job_id": overlayID})
	}
	if task.MergeStatus == api.WorkerMergeStatusApplying {
		if err := s.recoverInterruptedPromote(ctx, task, overlayID); err != nil {
			return api.OverlayRejectOutcome{}, err
		}
		task.MergeStatus = api.WorkerMergeStatusPending
	}
	if !task.MergeStatus.IsUnclaimed() {
		return api.OverlayRejectOutcome{}, s.reject(ctx, policycode.OverlayPromoteNotPending, map[string]any{
			"job_id": overlayID, "merge_status": string(task.MergeStatus),
		})
	}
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
		return out, err
	}
	updates := []MergeStatusUpdate{{JobID: overlayID, Status: api.WorkerMergeStatusRejected}}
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
	s.clearReconcilePaths(sessionID)
	for _, update := range updates {
		if err := s.teardownBranch(context.WithoutCancel(ctx), update.JobID); err != nil {
			out.CleanupPending = true
		}
	}
	releaseReservations(ctx, s.Coord, sessionID, append([]string{overlayID}, out.Orphaned...)...)
	sort.Strings(out.Orphaned)
	if s.Accounted != nil {
		var accounted []string
		for _, update := range updates {
			if update.Status == api.WorkerMergeStatusRejected {
				accounted = append(accounted, update.JobID)
			}
		}
		if len(accounted) > 0 {
			s.Accounted(sessionID, accounted)
		}
	}
	return out, nil
}

func releaseReservations(ctx context.Context, coord WorkerCoordinationCleanup, sessionID string, jobIDs ...string) {
	if coord == nil {
		return
	}
	for _, jobID := range jobIDs {
		_ = coord.ReleaseReservations(ctx, sessionID, jobID)
	}
}

// GiveUpChanges gives up changes that cannot be read or whose landing was
// interrupted, once a person confirmed that they are lost with their folder.
// Project files that an interrupted landing cannot put back stay as they are.
func (s *MergeService) GiveUpChanges(ctx context.Context, sessionID, jobID string) error {
	if s == nil || s.Store == nil {
		return fmt.Errorf("merge service not configured")
	}
	ctx = gitexec.WithHostPurpose(ctx, mergeHostPurpose)
	task, err := s.Store.ReadableJob(ctx, jobID)
	if err != nil {
		return err
	}
	lock, err := acquirePromoteFileLock(ctx, s.hostDataDirFor(task))
	if err != nil {
		return fmt.Errorf("acquire promote lock: %w", err)
	}
	defer lock.release()
	if task, err = s.Store.ReadableJob(ctx, jobID); err != nil {
		return err
	}
	if task.MergeStatus == api.WorkerMergeStatusApplying {
		reclaimed, err := s.reclaimOrphanedApply(ctx, task, jobID)
		switch {
		case !reclaimed && err != nil:
			return err
		case !reclaimed:
			return s.applyingElsewhere(ctx, jobID)
		case err != nil:
			slog.WarnContext(ctx, "interrupted landing given up with its project files as they are", "job_id", jobID, "err", err)
		}
	}
	commitCtx, cancel := promoteCleanupContext(ctx)
	defer cancel()
	if err := s.Store.GiveUpChanges(commitCtx, jobID); err != nil {
		return err
	}
	s.reviews.replace(jobID, nil, nil)
	s.clearReconcilePaths(sessionID)
	releaseReservations(ctx, s.Coord, sessionID, jobID)
	// A folder that cannot be released now stays where it is.
	_ = s.teardownBranch(context.WithoutCancel(ctx), jobID)
	return nil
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
	outs, updates, err := s.assessChildRebases(ctx, sessionID, parentOverlayID)
	if err != nil || len(updates) == 0 || s.Store == nil {
		return outs, err
	}
	if err := s.Store.SetMergeStatuses(ctx, updates); err != nil {
		return nil, fmt.Errorf("persist child rebase statuses: %w", err)
	}
	return outs, nil
}

func (s *MergeService) assessChildRebases(ctx context.Context, sessionID, parentOverlayID string) ([]api.OverlayRebaseOutcome, []MergeStatusUpdate, error) {
	if s == nil || s.Queue == nil {
		return nil, nil, nil
	}
	children, err := s.childOverlaysOf(ctx, sessionID, parentOverlayID)
	if err != nil {
		return nil, nil, err
	}
	var outs []api.OverlayRebaseOutcome
	var updates []MergeStatusUpdate
	for _, child := range children {
		outcome := api.OverlayRebaseOutcome{
			OverlayID: child.ID,
		}
		assessment, aerr := s.assessChildRebase(ctx, sessionID, child)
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
func (s *MergeService) assessChildRebase(ctx context.Context, sessionID string, child api.WorkerTask) (PromoteAssessment, error) {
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

func (s *MergeService) childOverlaysOf(ctx context.Context, sessionID, parentOverlayID string) ([]api.WorkerTask, error) {
	if s == nil || s.Sessions == nil {
		return nil, nil
	}
	all, err := s.Sessions.ListLiveOverlaysForSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	var out []api.WorkerTask
	for _, t := range all {
		if t.Scope == nil {
			continue
		}
		if strings.TrimSpace(t.Scope.BaseOverlayID) == parentOverlayID {
			out = append(out, t)
		}
	}
	return out, nil
}
