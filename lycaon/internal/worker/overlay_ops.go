package worker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/sourceworkspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// PromoteOverlay lands an overlay's changes.
func (s *MergeService) PromoteOverlay(ctx context.Context, sessionID, overlayID string, in api.PromoteOverlayInput) (api.WorkerMergeResult, error) {
	ctx = gitexec.WithHostPurpose(ctx, mergeHostPurpose)
	out, err := s.promoteOverlay(ctx, sessionID, overlayID, in)
	s.nameOverlaps(ctx, &out)
	return out, err
}

func (s *MergeService) promoteOverlay(ctx context.Context, sessionID, overlayID string, in api.PromoteOverlayInput) (api.WorkerMergeResult, error) {
	overlayID = strings.TrimSpace(overlayID)
	sessionID = strings.TrimSpace(sessionID)
	if s == nil || s.Queue == nil {
		return api.WorkerMergeResult{}, fmt.Errorf("overlay promote service not configured")
	}
	if overlayID == "" {
		return api.WorkerMergeResult{}, s.reject(ctx, policycode.OverlayPromoteNotFound, map[string]any{"job_id": overlayID})
	}
	lockTask, ok := s.Queue.Get(overlayID)
	if !ok || lockTask == nil {
		return api.WorkerMergeResult{}, s.reject(ctx, policycode.OverlayPromoteNotFound, map[string]any{"job_id": overlayID})
	}
	lock, err := acquirePromoteFileLock(ctx, s.hostDataDirFor(lockTask))
	if err != nil {
		return api.WorkerMergeResult{}, fmt.Errorf("acquire promote lock: %w", err)
	}
	defer lock.release()
	work, err := s.resolvePromoteWork(ctx, sessionID, overlayID)
	if err != nil {
		return api.WorkerMergeResult{}, err
	}
	defer work.lease.Release()

	in.Resolutions = slices.Clone(in.Resolutions)
	for i, r := range in.Resolutions {
		path := normalizeAllowedPromotePath(work.roots, r.Path)
		if path == "" {
			return api.WorkerMergeResult{}, fmt.Errorf("invalid worker resolution path %q", r.Path)
		}
		in.Resolutions[i].Path = path
	}
	plans, applied, conflictOut, err := s.preparePromoteOverlayPlans(ctx, work, in)
	if err != nil {
		return conflictOut, err
	}
	targets, err := snapshotPromoteTargets(work.task, work.roots, plans.primary)
	if err != nil {
		return api.WorkerMergeResult{}, err
	}
	work.targets = targets
	if len(applied) == 0 && len(plans.dropped) == 0 {
		inspection, err := session.InspectOverlayChanges(ctx, work.task, work.roots, work.inspection.CheckpointID)
		if err != nil {
			return api.WorkerMergeResult{}, err
		}
		if len(inspection.Paths) > 0 {
			sample, _ := BoundRejectPathList(inspection.Paths)
			return api.WorkerMergeResult{}, s.reject(ctx, policycode.OverlayPromoteNoPaths, map[string]any{"job_id": overlayID, "remaining_overlay_paths": sample})
		}
		return s.finalizeEmptyPromote(ctx, work, in.Detail)
	}
	return s.applyPromoteOverlayPlans(ctx, work, in, plans, applied)
}

// promotePlans are the file effects a promotion validates. A checkpoint lands them itself, so its
// transaction is given only the choices, and one plan orders everything that is written.
type promotePlans struct {
	worker  map[string]promotionVersion
	all     []promoteMutation
	primary map[string]promotePrimarySnapshot
	preview *checkpoint.PromotionPreview
	// choices are the resolutions as a checkpoint takes them.
	choices map[string]checkpoint.ConflictResolution
	// dropped are the paths resolved with drop; they are never applied.
	dropped []string
}

func (s *MergeService) preparePromoteOverlayPlans(
	ctx context.Context,
	work promoteWork,
	in api.PromoteOverlayInput,
) (promotePlans, []string, api.WorkerMergeResult, error) {
	allowed, err := allowedPromotePathSet(work.task, work.roots, work.inspection.Paths)
	if err != nil {
		return promotePlans{}, nil, api.WorkerMergeResult{}, err
	}
	expanded := expandResolutionDropFolders(in.Resolutions, allowed)
	choices, kept, preview, err := s.keptWithResolutions(ctx, work, in.Resolutions, expanded, allowed)
	if err != nil {
		return promotePlans{}, nil, api.WorkerMergeResult{}, err
	}
	expanded = append(expanded, kept...)
	callerResolutions, err := closeDroppedDirectories(work, in.Resolutions, expanded, allowed)
	if err != nil {
		return promotePlans{}, nil, api.WorkerMergeResult{}, err
	}
	assessment, err := s.assessPromoteOverlay(ctx, work, callerResolutions, choices)
	if err != nil {
		return promotePlans{}, nil, api.WorkerMergeResult{}, err
	}
	if assessment.checkpointPreview == nil {
		assessment.checkpointPreview = preview
		assessment.checkpointID = work.inspection.CheckpointID
	}
	autoResolutions := automaticResolutions(assessment.Conflicts)
	resolutions := unionPromoteResolutions(autoResolutions, callerResolutions)
	resolutionByPath := make(map[string]api.WorkerPromoteResolution, len(resolutions))
	for _, resolution := range resolutions {
		if path := strings.TrimSpace(resolution.Path); path != "" {
			resolutionByPath[path] = resolution
		}
	}
	for _, conflict := range assessment.Conflicts {
		if _, resolved := resolutionByPath[conflict.Path]; resolved {
			continue
		}
		out, err := s.refusePromoteConflicts(ctx, work, in.Detail, assessment)
		return promotePlans{}, nil, out, err
	}
	plans, applied, out, err := s.buildValidatedPromotePlans(ctx, work, assessment, resolutions, resolutionByPath)
	if err != nil {
		return promotePlans{}, nil, out, err
	}
	if work.inspection.CheckpointID != "" {
		addDroppedChoices(plans.choices, in.Resolutions)
	}
	left, err := s.conflictsAfterResolutions(ctx, work, &plans)
	if err != nil {
		return promotePlans{}, nil, api.WorkerMergeResult{}, err
	}
	if len(left) > 0 {
		assessment.Conflicts = nil
		assessment.refuse(left)
		out, err := s.refusePromoteConflicts(ctx, work, in.Detail, assessment)
		return promotePlans{}, nil, out, err
	}
	return plans, applied, out, nil
}

// refusePromoteConflicts reports an assessment whose conflicts stop the promotion.
func (s *MergeService) refusePromoteConflicts(ctx context.Context, work promoteWork, detail string, assessment PromoteAssessment) (api.WorkerMergeResult, error) {
	out := api.WorkerMergeResult{
		JobID:          work.overlayID,
		Mode:           "merge",
		AgentType:      work.task.AgentType,
		Paths:          work.inspection.Paths,
		SpillHostDir:   s.hostDataDirFor(work.task),
		SuggestedPaths: taskSuggestedPaths(work.task),
	}
	attachOverlayChangedEntries(&out, work.inspection.Entries, work.inspection.Paths)
	if err := fillMergeResult(ctx, &out, assessment, promoteOutputOpts{Detail: detail}); err != nil {
		return out, err
	}
	s.attachPromoteSpill(out.SpillHostDir, work.overlayID, &out, assessment)
	s.registerReconcilePaths(work.sessionID, assessment)
	if work.review == nil {
		s.reviews.replace(work.overlayID, assessment.review())
	}
	s.recordPromoteOutput(work.sessionID, work.overlayID, &out)
	return out, s.rejectConflict(ctx, work.overlayID, assessment, out.SpillPath)
}

func (s *MergeService) assessPromoteOverlay(
	ctx context.Context,
	work promoteWork,
	callerResolutions []api.WorkerPromoteResolution,
	choices map[string]checkpoint.ConflictResolution,
) (PromoteAssessment, error) {
	callerPaths := map[string]struct{}{}
	for _, r := range callerResolutions {
		if p := strings.TrimSpace(r.Path); p != "" {
			callerPaths[p] = struct{}{}
		}
	}
	var mergePaths []string
	for _, p := range work.inspection.Paths {
		if _, ok := callerPaths[p]; !ok {
			mergePaths = append(mergePaths, p)
		}
	}
	if len(mergePaths) == 0 {
		return PromoteAssessment{}, nil
	}
	return s.assessMerge(ctx, work.sessionID, work.task, work.roots, mergePaths, work.inspection.CheckpointID, choices)
}

func (s *MergeService) buildValidatedPromotePlans(
	ctx context.Context,
	work promoteWork,
	assessment PromoteAssessment,
	resolutions []api.WorkerPromoteResolution,
	resolutionByPath map[string]api.WorkerPromoteResolution,
) (promotePlans, []string, api.WorkerMergeResult, error) {
	validated, err := validatePromoteResolutionPaths(work.task, work.roots, work.inspection.Paths, resolutions)
	if err != nil {
		return promotePlans{}, nil, api.WorkerMergeResult{}, err
	}
	if assessment.worker == nil && work.inspection.CheckpointID == "" {
		assessment.worker = make(map[string]promotionVersion)
	}
	if assessment.primary == nil {
		assessment.primary = make(map[string]promotePrimarySnapshot)
	}
	resolutionPlans, err := preparePromoteResolutions(work, &assessment, validated, resolutionByPath)
	if err != nil {
		return promotePlans{}, nil, api.WorkerMergeResult{}, s.reject(ctx, policycode.OverlayPromoteResolutionsRequired, map[string]any{
			"job_id": work.overlayID,
			"reason": err.Error(),
		})
	}
	mergePlans, err := prepareMergeMutations(assessment)
	if err != nil {
		return promotePlans{}, nil, api.WorkerMergeResult{}, err
	}
	plans := append(append([]promoteMutation(nil), mergePlans...), resolutionPlans...)
	var scopePaths []string
	if work.task != nil {
		scopePaths = work.task.EffectiveScope().Paths
	}
	if issue := validatePromoteSyntax(ctx, plans, scopePaths); issue != nil {
		return promotePlans{}, nil, api.WorkerMergeResult{}, s.reject(ctx, policycode.OverlayPromoteSyntaxUnhealthy, issue.rejectData(work.overlayID))
	}
	appliedValidated, droppedValidated := partitionPromoteResolutions(validated, resolutionByPath)
	out := promotePlans{worker: assessment.worker, all: plans, primary: assessment.primary, preview: assessment.checkpointPreview, dropped: droppedValidated}
	if work.inspection.CheckpointID != "" {
		out.choices = checkpointChoices(validated, resolutionByPath, resolutionPlans)
	}
	return out, unionPromotePaths(assessment.CleanPaths, appliedValidated), api.WorkerMergeResult{}, nil
}

func (s *MergeService) applyPromoteOverlayPlans(ctx context.Context, work promoteWork, in api.PromoteOverlayInput, plans promotePlans, applied []string) (api.WorkerMergeResult, error) {
	// The hold outlives any rollback of landed bytes, so observation never sees them first.
	documents, err := s.holdPromotedDocuments(ctx, work.task, work.targets, applied)
	if err != nil {
		return api.WorkerMergeResult{}, err
	}
	defer documents.release(ctx, false)
	if err := session.RevalidateTaskCheckpointPreview(ctx, work.task, work.roots, work.review); err != nil {
		return api.WorkerMergeResult{}, err
	}
	claim, claimCtx, err := s.beginMergeClaim(ctx, work.overlayID)
	if err != nil {
		return api.WorkerMergeResult{}, err
	}
	defer claim.stop()
	revertPending := func() error { return s.releaseMergeClaim(ctx, claim) }
	if s.Captures != nil {
		s.Captures.RecordPromotedPrimaryPaths(ctx, work.sessionID, promoteMutationIdentities(plans.all))
	}
	promote := PromoteRootsForTask(work.task, work.roots)
	direct := plans.all
	if work.inspection.CheckpointID != "" {
		direct = nil
	}
	tx, err := beginPromoteTransactionWith(s.hostDataDirFor(work.task), work.overlayID, direct, checkpoint.TransactionConfig{
		AuthorizedRootGitDirs: authorizedPromoteGitDirs(work.task, work.roots),
	})
	if err != nil {
		return api.WorkerMergeResult{}, errors.Join(err, revertPending())
	}
	if err := s.applyPromoteEffects(claimCtx, tx, promote, work, plans); err != nil {
		return api.WorkerMergeResult{}, failPromoteTransaction(ctx, tx, revertPending, err)
	}
	if len(plans.all) > 0 {
		notifyMergeWorktreeChanged(ctx, work.task, work.roots)
	}
	facts, err := s.promotedSourceFacts(claimCtx, work.sessionID, in.ToolCallID, sourceworkspace.ID(work.task.ProjectID, work.roots), in.UserTurn, work.task, work.targets, applied, documents)
	if err != nil {
		return api.WorkerMergeResult{}, failPromoteTransaction(ctx, tx, revertPending, err)
	}
	rebased, childStatuses, err := s.assessChildRebases(claimCtx, work.sessionID, work.overlayID)
	if err != nil {
		return api.WorkerMergeResult{}, failPromoteTransaction(ctx, tx, revertPending, err)
	}
	out := api.WorkerMergeResult{
		JobID:          work.overlayID,
		Mode:           "merge",
		AgentType:      work.task.AgentType,
		Paths:          work.inspection.Paths,
		Rebased:        rebased,
		SpillHostDir:   s.hostDataDirFor(work.task),
		SuggestedPaths: taskSuggestedPaths(work.task),
	}
	attachOverlayChangedEntries(&out, work.inspection.Entries, work.inspection.Paths)
	finishIn := promoteFinishInput{tx: tx, worker: plans.worker, sessionID: work.sessionID, task: work.task, roots: work.roots, inspection: work.inspection, jobID: work.overlayID, out: &out, resolved: applied, dropped: plans.dropped, landed: promoteMutationPaths(plans.all), detail: in.Detail, claim: claim, facts: facts, childStatuses: childStatuses}
	if err := s.finishPromoteState(claimCtx, finishIn); err != nil {
		return api.WorkerMergeResult{}, failPromoteTransaction(ctx, tx, revertPending, err)
	}
	closeCommittedPromoteTransaction(ctx, tx, work.overlayID)
	out.OverlayPromotion = facts.overlayPromotion()
	s.recordPromoteOutput(work.sessionID, work.overlayID, &out)
	return out, nil
}

type promoteWork struct {
	sessionID  string
	overlayID  string
	task       *api.WorkerTask
	review     *session.TaskCheckpointReview
	roots      []projectroot.RootRef
	inspection session.OverlayInspection
	targets    map[string]promoteTarget
	// lease keeps the branch tree on disk until the promote is over.
	lease *BranchLease
}

func (s *MergeService) resolvePromoteWork(ctx context.Context, sessionID, overlayID string) (promoteWork, error) {
	task, ok := s.Queue.Get(overlayID)
	if !ok || task == nil {
		return promoteWork{}, s.reject(ctx, policycode.OverlayPromoteNotFound, map[string]any{"job_id": overlayID})
	}
	if strings.TrimSpace(task.ParentSessionID) != sessionID {
		return promoteWork{}, s.reject(ctx, policycode.OverlayPromoteSessionMismatch, map[string]any{"job_id": overlayID})
	}
	if task.MergeStatus == api.WorkerMergeStatusApplying {
		if err := s.recoverInterruptedPromote(ctx, task, overlayID); err != nil {
			return promoteWork{}, err
		}
		task.MergeStatus = api.WorkerMergeStatusPending
	}
	if task.MergeStatus != api.WorkerMergeStatusPending {
		return promoteWork{}, s.reject(ctx, policycode.OverlayPromoteNotPending, map[string]any{
			"job_id": overlayID, "merge_status": string(task.MergeStatus),
		})
	}
	if s.Store != nil {
		if _, working, err := s.Store.LaterRounds(ctx, overlayID); err != nil {
			return promoteWork{}, err
		} else if working {
			return promoteWork{}, s.reject(ctx, policycode.OverlayPromoteNotPending, map[string]any{
				"job_id": overlayID, "merge_status": "worker_working",
			})
		}
	}
	lease, roots, err := s.holdBranch(ctx, task)
	if err != nil {
		return promoteWork{}, err
	}

	review := s.reviews.get(overlayID)
	if err := session.RevalidateTaskCheckpointPreview(ctx, task, roots, review); err != nil {
		lease.Release()
		return promoteWork{}, err
	}
	var reviewedID string
	if review != nil {
		reviewedID = review.CheckpointID
	}
	inspection, err := session.InspectOverlayChanges(ctx, task, roots, reviewedID)
	if err != nil {
		lease.Release()
		return promoteWork{}, err
	}
	inspection.Paths = unionPromotePaths(inspection.Paths)
	return promoteWork{
		sessionID: sessionID, overlayID: overlayID,
		task: task, roots: roots, review: review, inspection: inspection, lease: lease,
	}, nil
}

// finalizeEmptyPromote closes an overlay with no changes.
func (s *MergeService) finalizeEmptyPromote(ctx context.Context, work promoteWork, detail string) (api.WorkerMergeResult, error) {
	out := api.WorkerMergeResult{JobID: work.overlayID, Mode: "merge", AgentType: work.task.AgentType}
	claim, claimCtx, err := s.beginMergeClaim(ctx, work.overlayID)
	if err != nil {
		return out, err
	}
	defer claim.stop()
	rebased, childStatuses, err := s.assessChildRebases(claimCtx, work.sessionID, work.overlayID)
	if err != nil {
		return out, errors.Join(err, s.releaseMergeClaim(ctx, claim))
	}
	out.Rebased = rebased
	if err := session.RevalidateTaskCheckpointPreview(claimCtx, work.task, work.roots, work.review); err != nil {
		return out, errors.Join(err, s.releaseMergeClaim(ctx, claim))
	}
	zeroTx, err := beginPromoteTransactionWith(s.hostDataDirFor(work.task), work.overlayID, nil, checkpoint.TransactionConfig{
		AuthorizedRootGitDirs: authorizedPromoteGitDirs(work.task, work.roots),
	})
	if err != nil {
		return out, errors.Join(err, s.releaseMergeClaim(ctx, claim))
	}
	revertPending := func() error { return s.releaseMergeClaim(ctx, claim) }
	if err := applyTaskCheckpoint(claimCtx, s, zeroTx, work.task, work.roots, work.inspection.CheckpointID, nil); err != nil {
		return out, failPromoteTransaction(ctx, zeroTx, revertPending, err)
	}
	if err := s.finishPromoteState(claimCtx, promoteFinishInput{
		tx: zeroTx, sessionID: work.sessionID, task: work.task, roots: work.roots, inspection: work.inspection, jobID: work.overlayID, out: &out,
		detail: detail, claim: claim, childStatuses: childStatuses,
	}); err != nil {
		return out, failPromoteTransaction(ctx, zeroTx, revertPending, err)
	}
	closeCommittedPromoteTransaction(ctx, zeroTx, work.overlayID)
	s.recordPromoteOutput(work.sessionID, work.overlayID, &out)
	return out, nil
}

func enrichMergeChangedPaths(out *api.WorkerMergeResult, task api.WorkerTask, deps ChangeReportDeps, ctx context.Context) {
	if out == nil {
		return
	}
	report := BuildChangeReport(ctx, task, deps)
	if len(report.ChangedPaths) > 0 {
		out.ChangedPaths = append([]string(nil), report.ChangedPaths...)
	}
}

// applyPromoteEffects lands a checkpoint with the choices made for it, or the plans of a task
// without one.
func (s *MergeService) applyPromoteEffects(ctx context.Context, tx *promoteTransaction, promote PromoteRoots, work promoteWork, plans promotePlans) error {
	tx.kept, tx.preview = plans.primary, plans.preview
	if work.inspection.CheckpointID == "" {
		for _, plan := range tx.plans {
			delete(tx.kept, plan.path)
		}
		return tx.apply(ctx, promote, work.task)
	}
	if err := verifyPromoteOriginals(ctx, promote, work.task, tx.kept); err != nil {
		return errors.Join(err, tx.rollback(context.WithoutCancel(ctx)))
	}
	if plans.preview != nil {
		if err := session.RevalidateTaskCheckpointPreview(ctx, work.task, work.roots, &session.TaskCheckpointReview{CheckpointID: work.inspection.CheckpointID, Preview: plans.preview}); err != nil {
			return errors.Join(err, tx.rollback(context.WithoutCancel(ctx)))
		}
	}
	return applyTaskCheckpoint(ctx, s, tx, work.task, work.roots, work.inspection.CheckpointID, plans.choices)
}
