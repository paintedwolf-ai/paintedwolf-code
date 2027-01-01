package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workerrecords"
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
		Path:              c.Path,
		Reason:            c.Reason,
		Summary:           append([]string(nil), c.Summary...),
		Hunks:             append([]api.WorkerMergeHunk(nil), c.Hunks...),
		OverlapOverlayIDs: append([]string(nil), c.OverlapOverlayIDs...),
		BranchDelta:       BranchDelta(c.Primary, c.Branch),
		BaseDelta:         c.baseDelta(),
		ConflictTier:      ClassifyConflictTier(c),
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
	byPath := map[string]api.WorkerPromotePathStatus{}
	for _, p := range assessment.CleanPaths {
		if _, ok := droppedSet[p]; ok {
			byPath[p] = api.WorkerPromotePathStatus{Path: p, Status: api.WorkerPromotePathOutcomeDropped}
			continue
		}
		if _, ok := appliedSet[p]; ok {
			byPath[p] = api.WorkerPromotePathStatus{Path: p, Status: api.WorkerPromotePathOutcomeApplied}
			continue
		}
		byPath[p] = api.WorkerPromotePathStatus{Path: p, Status: api.WorkerPromotePathOutcomeClean}
	}
	// path_status includes unchanged, applied, dropped, and conflicting paths.
	for _, c := range assessment.Conflicts {
		if _, ok := droppedSet[c.Path]; ok {
			byPath[c.Path] = api.WorkerPromotePathStatus{Path: c.Path, Status: api.WorkerPromotePathOutcomeDropped}
			continue
		}
		if _, ok := appliedSet[c.Path]; ok {
			byPath[c.Path] = api.WorkerPromotePathStatus{Path: c.Path, Status: api.WorkerPromotePathOutcomeApplied}
			continue
		}
		byPath[c.Path] = api.WorkerPromotePathStatus{
			Path:         c.Path,
			Status:       api.WorkerPromotePathOutcomeConflict,
			HunkCount:    len(c.Hunks),
			ConflictTier: ClassifyConflictTier(c),
		}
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
		row.OverlapOverlayIDs = assessment.overlaps[row.Path]
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// RejectOverlay closes an overlay for its chat and orphans its stacked children.
func (s *MergeService) RejectOverlay(ctx context.Context, sessionID, overlayID, reason string) (api.OverlayRejectOutcome, error) {
	return withLockedOverlay(s, ctx, overlayID, func(ctx context.Context, task *api.WorkerTask) (api.OverlayRejectOutcome, error) {
		if strings.TrimSpace(task.ParentSessionID) != sessionID {
			return api.OverlayRejectOutcome{}, s.reject(ctx, policycode.OverlayPromoteSessionMismatch, map[string]any{"job_id": task.ID})
		}
		if task.MergeStatus == api.WorkerMergeStatusApplying {
			if err := s.recoverInterruptedPromote(ctx, task, task.ID); err != nil {
				return api.OverlayRejectOutcome{}, err
			}
			task.MergeStatus = api.WorkerMergeStatusPending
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
		if err := s.removeLandingRecord(ctx, task); err != nil {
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
	if err := s.recoverLanding(ctx, task, task.ID); err != nil {
		if ctx.Err() != nil {
			return false, nil, context.Cause(ctx)
		}
		slog.WarnContext(ctx, "interrupted merge cannot be rolled back; its files stay as they are", "job_id", task.ID, "err", err)
		return false, projectroot.DisplayMergedFiles(roots, s.inspectLanding(ctx, task, roots).Changed), nil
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
	remains := s.inspectLanding(ctx, task, roots)
	if remains.Blocked == nil {
		return nil, nil
	}
	return projectroot.DisplayMergedFiles(roots, remains.Changed), nil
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
	lock, err := s.lockPromotion(ctx, task)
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
	if s.Store != nil {
		busy, err := s.Store.WorkerBusy(ctx, overlayID)
		if err != nil {
			return api.OverlayRejectOutcome{}, err
		}
		if busy {
			return api.OverlayRejectOutcome{}, s.reject(ctx, policycode.OverlayRejectWorkerWorking, map[string]any{"job_id": overlayID})
		}
	}
	chat, err := s.readResults(ctx, task)
	if err != nil {
		return api.OverlayRejectOutcome{}, err
	}
	out := api.OverlayRejectOutcome{
		OverlayID: overlayID,
		Reason:    strings.TrimSpace(reason),
	}
	updates := []MergeStatusUpdate{{JobID: overlayID, Status: api.WorkerMergeStatusRejected, ClaimToken: claim}}
	carriers, unread := chat.CarriedBy(overlayID)
	if len(unread) > 0 {
		// None of them can land either: a landing reads the same lineage first.
		slog.WarnContext(ctx, "results left open by a rejection have no readable lineage", "overlay_id", overlayID, "job_ids", unread)
		sort.Strings(unread)
		out.Unchecked = unread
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
		updates = append(updates, MergeStatusUpdate{JobID: carrier.JobID, Status: status})
	}
	if s.Store != nil {
		commitCtx, cancel := promoteCleanupContext(ctx)
		err := s.Store.SetMergeStatuses(commitCtx, updates)
		cancel()
		if err != nil {
			return api.OverlayRejectOutcome{}, fmt.Errorf("persist rejected overlay tree: %w", err)
		}
	}
	postCtx, cancel := promoteCleanupContext(ctx)
	defer cancel()
	for _, update := range updates {
		s.forgetOpenChange(postCtx, sessionID, update.JobID)
	}
	for _, update := range updates {
		if err := s.teardownBranch(context.WithoutCancel(ctx), update.JobID); err != nil {
			out.CleanupPending = true
		}
	}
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

// forgetOpenChange drops what is kept for a change while it is open.
func (s *MergeService) forgetOpenChange(ctx context.Context, sessionID, jobID string) {
	s.reviews.replace(jobID, nil, nil)
	if s.Reconcile != nil {
		s.Reconcile.SetMergeReconcilePaths(sessionID, jobID, nil)
	}
	if s.Coord != nil {
		_ = s.Coord.ReleaseReservations(ctx, sessionID, jobID)
	}
}

// DiscardUnreadable gives up the changes of an ended job that cannot be read,
// once a person confirmed that they are lost with their folder. A landing that a
// crash interrupted is rolled back first; files it cannot put back stay as they are.
func (s *MergeService) DiscardUnreadable(ctx context.Context, sessionID, jobID string) error {
	if s == nil || s.Store == nil {
		return errors.New("merge service not configured")
	}
	ctx = gitexec.WithHostPurpose(ctx, mergeHostPurpose)
	task, err := s.Store.ReadableJob(ctx, jobID)
	if err != nil {
		return err
	}
	lock, err := s.lockPromotion(ctx, task)
	if err != nil {
		return fmt.Errorf("acquire promote lock: %w", err)
	}
	defer lock.release()
	if task, err = s.Store.ReadableJob(ctx, jobID); err != nil {
		return err
	}
	kept := false
	if task.MergeStatus == api.WorkerMergeStatusApplying {
		reclaimed, err := s.reclaimOrphanedApply(ctx, task, jobID)
		switch {
		case !reclaimed && err != nil:
			return err
		case !reclaimed:
			return s.applyingElsewhere(ctx, jobID)
		case err != nil:
			kept = true
			slog.WarnContext(ctx, "interrupted landing given up with its project files as they are", "job_id", jobID, "err", err)
		}
	}
	commitCtx, cancel := promoteCleanupContext(ctx)
	defer cancel()
	if err := s.Store.DiscardUnreadable(commitCtx, jobID); err != nil {
		return err
	}
	if kept {
		if err := s.removeLandingRecord(commitCtx, task); err != nil {
			slog.WarnContext(ctx, "merge journal of a given up change kept", "job_id", jobID, "err", err)
		}
	}
	s.forgetOpenChange(commitCtx, sessionID, jobID)
	// A folder that cannot be released now is retained and logged there.
	_ = s.teardownBranch(context.WithoutCancel(ctx), jobID)
	return nil
}

// assessChildRebases re-reads every open result that carries one of the landed
// jobs, as it stands once they are in the project. heldBranchRoot, when non-empty,
// is the lane root already held by the active promotion so later rounds on the
// same lane do not re-acquire the same branch address lock.
func (s *MergeService) assessChildRebases(ctx context.Context, chat ChatResults, landed []string, heldBranchRoot string) ([]api.OverlayRebaseOutcome, []MergeStatusUpdate, error) {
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
		task, ok := s.Queue.Get(carrier.JobID)
		if !ok || task == nil {
			return nil, nil, fmt.Errorf("read carrying result %s before rebase", carrier.JobID)
		}
		children = append(children, *task)
	}
	var outs []api.OverlayRebaseOutcome
	var updates []MergeStatusUpdate
	for _, child := range children {
		outcome := api.OverlayRebaseOutcome{
			OverlayID: child.ID,
		}
		assessment, aerr := s.assessChildRebase(ctx, after, child, heldBranchRoot)
		if aerr != nil {
			return nil, nil, fmt.Errorf("rebase carrying result %s: %w", child.ID, aerr)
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

// assessChildRebase re-reads one carrying result against the moved project,
// holding its branch for the read unless the promotion already holds it.
func (s *MergeService) assessChildRebase(ctx context.Context, chat ChatResults, child api.WorkerTask, heldBranchRoot string) (PromoteAssessment, error) {
	alreadyHeld := heldBranchRoot != "" && child.WorkspaceRoot != "" &&
		filepath.Clean(child.WorkspaceRoot) == filepath.Clean(heldBranchRoot)
	if alreadyHeld {
		if err := publishHeldOverlayCapture(ctx, chat, &child, s.Workspace); err != nil {
			return PromoteAssessment{}, err
		}
	} else {
		lease, err := s.holdBranch(ctx, chat, &child)
		if err != nil {
			return PromoteAssessment{}, err
		}
		defer lease.Release()
	}
	paths, err := s.jobPromotePaths(ctx, chat, &child, "")
	if err != nil {
		return PromoteAssessment{}, err
	}
	return s.assessMerge(ctx, chat, &child, paths, "", nil)
}

// JobNamer names the worker and result a job belongs to.
type JobNamer interface {
	NamesByJob(ctx context.Context, jobID string) (workerrecords.JobNames, bool, error)
}

// withResultRef replaces the refusal's job with its worker and result handle,
// the names a coordinator addresses them by.
func withResultRef(ctx context.Context, refs JobNamer, data map[string]any) map[string]any {
	if data == nil {
		return nil
	}
	jobID, _ := data["job_id"].(string)
	delete(data, "job_id")
	if refs == nil || strings.TrimSpace(jobID) == "" {
		return data
	}
	ref, ok, err := refs.NamesByJob(ctx, jobID)
	if err != nil {
		slog.WarnContext(ctx, "name the worker of a refused job", "job_id", jobID, "error", err)
		return data
	}
	if !ok {
		return data
	}
	data["worker"] = ref.Worker
	if ref.Handle != "" {
		data["overlay_id"] = ref.Handle
	}
	return data
}

// overlayHandles maps jobs to their result handles; a job without a settled
// worker result has none and is left out.
func overlayHandles(ctx context.Context, refs JobNamer, jobIDs []string) []string {
	if refs == nil {
		return nil
	}
	var out []string
	for _, id := range jobIDs {
		names, ok, err := refs.NamesByJob(ctx, id)
		if err != nil {
			slog.WarnContext(ctx, "name an overlapping job", "job_id", id, "error", err)
			continue
		}
		if ok && names.Handle != "" {
			out = append(out, names.Handle)
		}
	}
	return out
}

func nameRebasedChildren(s *MergeService, ctx context.Context, out *api.WorkerMergeResult) {
	if s == nil || out == nil {
		return
	}
	out.Rebased = slices.Clone(out.Rebased)
	for i := range out.Rebased {
		if handles := overlayHandles(ctx, s.Names, []string{out.Rebased[i].OverlayID}); len(handles) == 1 {
			out.Rebased[i].OverlayID = handles[0]
		}
	}
}
