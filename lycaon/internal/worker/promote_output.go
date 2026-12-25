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
		p = strings.TrimSpace(p)
		if p != "" {
			appliedSet[p] = struct{}{}
		}
	}
	droppedSet := map[string]struct{}{}
	for _, p := range dropped {
		p = strings.TrimSpace(p)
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
		s.reviews.replace(update.JobID, nil)
	}
	s.clearReconcilePaths(sessionID)
	if err := s.teardownBranch(ctx, task); err != nil {
		slog.WarnContext(ctx, "rejected overlay cleanup deferred", "overlay_id", overlayID, "err", err)
	} else if s.Store != nil {
		cleanupCtx, cancel := promoteCleanupContext(ctx)
		err := s.Store.ClearWorkerWorkspace(cleanupCtx, overlayID)
		cancel()
		if err != nil {
			slog.WarnContext(ctx, "rejected overlay metadata cleanup deferred", "overlay_id", overlayID, "err", err)
		}
	}
	if s.Coord != nil {
		_ = s.Coord.ReleaseReservations(ctx, sessionID, overlayID)
		for _, childID := range out.Orphaned {
			_ = s.Coord.ReleaseReservations(ctx, sessionID, childID)
		}
	}
	sort.Strings(out.Orphaned)
	if s.Accounted != nil {
		s.Accounted(sessionID, []string{overlayID})
	}
	return out, nil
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
			return nil, nil, aerr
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
	lease, err := s.holdBranch(ctx, child.ID)
	if err != nil {
		return PromoteAssessment{}, err
	}
	defer lease.Release()
	paths := s.jobPromotePaths(ctx, &child, "")
	return s.assessMerge(ctx, sessionID, &child, paths, "", nil)
}

func (s *MergeService) childOverlaysOf(ctx context.Context, sessionID, parentOverlayID string) ([]api.WorkerTask, error) {
	if s == nil || s.Sessions == nil || s.Lanes == nil || s.Lanes.Records == nil {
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
