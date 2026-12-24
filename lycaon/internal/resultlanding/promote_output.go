package resultlanding

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/idset"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/worker"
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
		BranchDelta:      c.branchDelta(),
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

// RejectOverlay closes an overlay and every open result that carries its changes.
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
	if s.Store != nil {
		busy, err := s.Store.WorkerBusy(ctx, overlayID)
		if err != nil {
			return api.OverlayRejectOutcome{}, err
		}
		if busy {
			return api.OverlayRejectOutcome{}, s.reject(ctx, policycode.OverlayRejectWorkerWorking, map[string]any{"job_id": overlayID})
		}
	}
	chat, err := s.settledResults(ctx, task)
	if err != nil {
		return api.OverlayRejectOutcome{}, err
	}
	out := api.OverlayRejectOutcome{
		OverlayID: overlayID,
		Reason:    strings.TrimSpace(reason),
	}
	updates := []worker.MergeStatusUpdate{{JobID: overlayID, Status: api.WorkerMergeStatusRejected}}
	carriers, unread := chat.CarriedBy(overlayID)
	if len(unread) > 0 {
		// None of them can land either: a landing reads the same lineage first.
		slog.WarnContext(ctx, "results left open by a rejection have no readable lineage", "overlay_id", overlayID, "job_ids", unread)
	}
	rejected, _ := chat.Result(overlayID)
	for _, carrier := range carriers {
		status := api.WorkerMergeStatusOrphaned
		if rejected.WorkerID != "" && carrier.WorkerID == rejected.WorkerID {
			status = api.WorkerMergeStatusRejected
			out.Later = append(out.Later, carrier.JobID)
		} else {
			out.Orphaned = append(out.Orphaned, carrier.JobID)
		}
		updates = append(updates, worker.MergeStatusUpdate{JobID: carrier.JobID, Status: status})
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

// RebaseChildren assesses the open results that carry a landed one against the project.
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
	chat, err := s.settledResults(ctx, parent)
	if err != nil {
		return nil, err
	}
	outs, updates, err := s.assessChildRebases(ctx, chat, []string{parentOverlayID})
	if err != nil || len(updates) == 0 || s.Store == nil {
		return outs, err
	}
	if err := s.Store.SetMergeStatuses(ctx, updates); err != nil {
		return nil, fmt.Errorf("persist child rebase statuses: %w", err)
	}
	return outs, nil
}

// assessChildRebases re-reads every open result that carries one of the landed
// jobs, as it stands once they are in the project.
func (s *MergeService) assessChildRebases(ctx context.Context, chat ChatResults, landed []string) ([]api.OverlayRebaseOutcome, []worker.MergeStatusUpdate, error) {
	carriers, unread := chat.CarriedBy(landed...)
	if len(unread) > 0 {
		slog.WarnContext(ctx, "results not checked against a landing have no readable lineage", "job_ids", unread)
	}
	after := chat.landed(landed...)
	var children []api.WorkerTask
	for _, carrier := range carriers {
		if !carrier.Status.IsUnclaimed() {
			continue
		}
		if line, err := after.Of(carrier.JobID); err != nil || line.Obstacle != nil {
			// It could not land whatever the comparison said.
			continue
		}
		if task, ok := s.Queue.Get(carrier.JobID); ok && task != nil {
			children = append(children, *task)
		}
	}
	children = slices.DeleteFunc(children, func(child api.WorkerTask) bool { return slices.Contains(landed, child.ID) })
	var outs []api.OverlayRebaseOutcome
	var updates []worker.MergeStatusUpdate
	for _, child := range children {
		outcome := api.OverlayRebaseOutcome{
			OverlayID: child.ID,
		}
		assessment, aerr := s.assessChildRebase(ctx, after, child)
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
		updates = append(updates, worker.MergeStatusUpdate{JobID: child.ID, Status: outcome.Status})
		outs = append(outs, outcome)
	}
	sort.Slice(outs, func(i, j int) bool { return outs[i].OverlayID < outs[j].OverlayID })
	sort.Slice(updates, func(i, j int) bool { return updates[i].JobID < updates[j].JobID })
	return outs, updates, nil
}

// assessChildRebase re-reads one carrying result against the moved project,
// holding its branch for the read.
func (s *MergeService) assessChildRebase(ctx context.Context, chat ChatResults, child api.WorkerTask) (PromoteAssessment, error) {
	lease, err := s.holdBranch(ctx, child.ID)
	if err != nil {
		return PromoteAssessment{}, err
	}
	defer lease.Release()
	paths, err := s.reader().jobPromotePaths(ctx, chat, &child, "")
	if err != nil {
		return PromoteAssessment{}, err
	}
	return s.reader().assessMerge(ctx, chat, &child, paths, "")
}
