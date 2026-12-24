package worker

import (
	"context"
	"errors"
	"fmt"
	"reflect"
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
	return s.PromoteReviewedOverlay(ctx, sessionID, overlayID, in, nil)
}

// AuthoredResolution is file content a caller supplied for one conflict. The
// worker's own changes were reviewed where the worker made them; this was not.
type AuthoredResolution struct {
	Path   string
	Before []byte
	// Exists tells an empty file from an absent one.
	Exists bool
	After  []byte
}

// PromoteReviewer decides on authored resolutions before they reach the project.
type PromoteReviewer func(ctx context.Context, resolutions []AuthoredResolution) error

// PromoteReviewedOverlay lands an overlay's changes once review admits the
// content its resolutions supply. A nil review is a person acting directly.
func (s *MergeService) PromoteReviewedOverlay(ctx context.Context, sessionID, overlayID string, in api.PromoteOverlayInput, review PromoteReviewer) (api.WorkerMergeResult, error) {
	ctx = gitexec.WithHostPurpose(ctx, mergeHostPurpose)
	var admitted []AuthoredResolution
	for {
		out, err := s.promoteOverlay(ctx, sessionID, overlayID, in, func(authored []AuthoredResolution) error {
			if review == nil || len(authored) == 0 || reflect.DeepEqual(authored, admitted) {
				return nil
			}
			return &promoteReviewPending{authored: authored}
		})
		var pending *promoteReviewPending
		if !errors.As(err, &pending) {
			s.nameOverlaps(ctx, &out)
			return out, err
		}
		// The review may wait for a person, so it runs without the promote lock.
		// Content that moved meanwhile is reviewed again.
		if err := review(ctx, pending.authored); err != nil {
			return api.WorkerMergeResult{}, err
		}
		admitted = pending.authored
	}
}

type promoteReviewPending struct{ authored []AuthoredResolution }

func (*promoteReviewPending) Error() string { return "promotion waits for review" }

func (s *MergeService) promoteOverlay(ctx context.Context, sessionID, overlayID string, in api.PromoteOverlayInput, admit func([]AuthoredResolution) error) (api.WorkerMergeResult, error) {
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

	plans, applied, conflictOut, err := s.preparePromoteOverlayPlans(ctx, work, in)
	if err != nil {
		return conflictOut, err
	}
	if err := admit(plans.authored); err != nil {
		return api.WorkerMergeResult{}, err
	}
	targets, err := s.snapshotPromoteTargets(work.task, work.roots, work.paths)
	if err != nil {
		return api.WorkerMergeResult{}, err
	}
	work.targets = targets
	if len(applied) == 0 && len(plans.dropped) == 0 {
		changed, err := session.InspectOverlayChanges(ctx, work.task, work.roots, work.checkpointID)
		if err != nil {
			return api.WorkerMergeResult{}, err
		}
		if len(changed) > 0 {
			sample, _ := BoundRejectPathList(changed)
			return api.WorkerMergeResult{}, s.reject(ctx, policycode.OverlayPromoteNoPaths, map[string]any{"job_id": overlayID, "remaining_overlay_paths": sample})
		}
		return s.finalizeEmptyPromote(ctx, work, in.Detail)
	}
	return s.applyPromoteOverlayPlans(ctx, work, in, plans, applied)
}

// promotePlans are the file effects a promotion validates and the ones its transaction writes
// itself. A checkpoint writes its own merged files, so only resolutions are written directly.
type promotePlans struct {
	all    []promoteMutation
	direct []promoteMutation
	// resolved are the paths a resolution decided (applied or dropped), which the checkpoint leaves to it.
	resolved []string
	// dropped are the paths resolved with drop; they are never applied.
	dropped []string
	// authored are the resolutions whose content the caller supplied.
	authored []AuthoredResolution
}

func (s *MergeService) preparePromoteOverlayPlans(
	ctx context.Context,
	work promoteWork,
	in api.PromoteOverlayInput,
) (promotePlans, []string, api.WorkerMergeResult, error) {
	allowed, err := allowedPromotePathSet(work.task, work.roots, work.paths)
	if err != nil {
		return promotePlans{}, nil, api.WorkerMergeResult{}, err
	}
	expanded := expandResolutionDropFolders(in.Resolutions, allowed)
	callerResolutions := closeDroppedDirectories(work, in.Resolutions, expanded, allowed)
	assessment, err := s.assessPromoteOverlay(ctx, work, callerResolutions)
	if err != nil {
		return promotePlans{}, nil, api.WorkerMergeResult{}, err
	}
	autoResolutions := readyResolutionsToPromote(buildReadyResolutions(assessment), true)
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
		out := api.WorkerMergeResult{
			JobID:          work.overlayID,
			Mode:           "merge",
			AgentType:      work.task.AgentType,
			Paths:          work.paths,
			SpillHostDir:   s.hostDataDirFor(work.task),
			SuggestedPaths: taskSuggestedPaths(work.task),
		}
		if entries, entriesErr := session.InspectOverlayChangedEntries(ctx, work.task, work.roots, work.checkpointID); entriesErr == nil {
			attachOverlayChangedEntries(&out, entries, work.paths)
		}
		fillMergeResult(&out, assessment, promoteOutputOpts{Detail: in.Detail})
		s.attachPromoteSpill(out.SpillHostDir, work.overlayID, &out, assessment)
		s.registerReconcilePaths(work.sessionID, assessment)
		if work.review == nil {
			s.reviews.replace(work.overlayID, assessment.checkpointPreview)
		}
		s.recordPromoteOutput(work.sessionID, work.overlayID, &out)
		return promotePlans{}, nil, out, s.rejectConflict(ctx, work.overlayID, assessment, out.SpillPath)
	}
	plans, applied, out, err := s.buildValidatedPromotePlans(ctx, work, assessment, resolutions, resolutionByPath)
	if err == nil {
		plans.authored, err = authoredResolutions(work, callerResolutions, plans.all)
	}
	return plans, applied, out, err
}

func authoredResolutions(work promoteWork, caller []api.WorkerPromoteResolution, plans []promoteMutation) ([]AuthoredResolution, error) {
	supplied := map[string]bool{}
	for _, resolution := range caller {
		if len(resolution.Hunks) > 0 || strings.TrimSpace(resolution.Content) != "" {
			supplied[strings.TrimSpace(resolution.Path)] = true
		}
	}
	var out []AuthoredResolution
	for _, plan := range plans {
		if !supplied[plan.path] {
			continue
		}
		identity, err := PromoteRootsForTask(work.task, work.roots).locateIdentity(work.task, plan.path)
		if err != nil {
			return nil, err
		}
		out = append(out, AuthoredResolution{Path: identity.Primary, Before: plan.original, Exists: plan.originalExists, After: plan.target})
	}
	return out, nil
}

func (s *MergeService) assessPromoteOverlay(
	ctx context.Context,
	work promoteWork,
	callerResolutions []api.WorkerPromoteResolution,
) (PromoteAssessment, error) {
	callerPaths := map[string]struct{}{}
	for _, r := range callerResolutions {
		if p := strings.TrimSpace(r.Path); p != "" {
			callerPaths[p] = struct{}{}
		}
	}
	var mergePaths []string
	for _, p := range work.paths {
		if _, ok := callerPaths[p]; !ok {
			mergePaths = append(mergePaths, p)
		}
	}
	if len(mergePaths) == 0 {
		return PromoteAssessment{}, nil
	}
	return s.assessMerge(ctx, work.sessionID, work.task, mergePaths, work.checkpointID)
}

func (s *MergeService) buildValidatedPromotePlans(
	ctx context.Context,
	work promoteWork,
	assessment PromoteAssessment,
	resolutions []api.WorkerPromoteResolution,
	resolutionByPath map[string]api.WorkerPromoteResolution,
) (promotePlans, []string, api.WorkerMergeResult, error) {
	validated, err := validatePromoteResolutionPaths(work.task, work.roots, work.paths, resolutions)
	if err != nil {
		return promotePlans{}, nil, api.WorkerMergeResult{}, err
	}
	resolutionPlans, err := preparePromoteResolutions(work.task, work.roots, validated, resolutionByPath)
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
	out := promotePlans{all: plans, direct: plans, resolved: validated, dropped: droppedValidated}
	if assessment.checkpointID != "" {
		out.direct = resolutionPlans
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
	defer claim.stopOnPanic()
	revertPending := func() error { return s.releaseMergeClaim(ctx, claim) }
	if s.Captures != nil {
		s.Captures.RecordPromotedPrimaryPaths(ctx, work.sessionID, promoteMutationIdentities(plans.all))
	}
	promote := PromoteRootsForTask(work.task, work.roots)
	tx, err := beginPromoteTransactionWith(s.hostDataDirFor(work.task), work.overlayID, plans.direct, checkpoint.TransactionConfig{
		AuthorizedRootGitDirs: authorizedPromoteGitDirs(work.task, work.roots),
	})
	if err != nil {
		return api.WorkerMergeResult{}, errors.Join(err, revertPending())
	}
	if err := s.applyPromoteEffects(claimCtx, tx, promote, work.task, work.checkpointID, plans.resolved); err != nil {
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
		Paths:          work.paths,
		Rebased:        rebased,
		SpillHostDir:   s.hostDataDirFor(work.task),
		SuggestedPaths: taskSuggestedPaths(work.task),
	}
	if entries, entriesErr := session.InspectOverlayChangedEntries(claimCtx, work.task, work.roots, work.checkpointID); entriesErr == nil {
		attachOverlayChangedEntries(&out, entries, work.paths)
	}
	finishIn := promoteFinishInput{sessionID: work.sessionID, task: work.task, checkpointID: work.checkpointID, jobID: work.overlayID, out: &out, resolved: applied, dropped: plans.dropped, landed: promoteMutationPaths(plans.all), detail: in.Detail, claim: claim, facts: facts, childStatuses: childStatuses}
	if err := s.finishPromoteState(claimCtx, finishIn); err != nil {
		return api.WorkerMergeResult{}, failPromoteTransaction(ctx, tx, revertPending, err)
	}
	if out.Status != api.WorkerMergeStatusMerged {
		return api.WorkerMergeResult{}, failPromoteTransaction(ctx, tx, revertPending, fmt.Errorf("promote plan incomplete after apply"))
	}
	closeCommittedPromoteTransaction(ctx, tx, work.overlayID)
	out.OverlayPromotion = facts.overlayPromotion()
	s.recordPromoteOutput(work.sessionID, work.overlayID, &out)
	return out, nil
}

type promoteWork struct {
	sessionID    string
	overlayID    string
	task         *api.WorkerTask
	checkpointID string
	review       *checkpoint.PromotionPreview
	roots        []projectroot.RootRef
	paths        []string
	targets      map[string]promoteTarget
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
	lease, err := s.holdBranch(ctx, overlayID)
	if err != nil {
		return promoteWork{}, err
	}
	roots := s.taskRootRefs(ctx, task)
	review := s.reviews.get(overlayID)
	if err := session.RevalidateTaskCheckpointPreview(ctx, task, roots, review); err != nil {
		lease.Release()
		return promoteWork{}, err
	}
	checkpointID, err := promotionCheckpointID(task, review)
	if err != nil {
		lease.Release()
		return promoteWork{}, err
	}
	return promoteWork{
		sessionID: sessionID, overlayID: overlayID,
		task: task, roots: roots, checkpointID: checkpointID, review: review, paths: s.jobPromotePaths(ctx, task, checkpointID), lease: lease,
	}, nil
}

// finalizeEmptyPromote closes an overlay with no changes.
func (s *MergeService) finalizeEmptyPromote(ctx context.Context, work promoteWork, detail string) (api.WorkerMergeResult, error) {
	out := api.WorkerMergeResult{JobID: work.overlayID, Mode: "merge", AgentType: work.task.AgentType}
	claim, claimCtx, err := s.beginMergeClaim(ctx, work.overlayID)
	if err != nil {
		return out, err
	}
	defer claim.stopOnPanic()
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
	if err := applyTaskCheckpoint(claimCtx, s, zeroTx, work.task, work.checkpointID, nil); err != nil {
		return out, failPromoteTransaction(ctx, zeroTx, revertPending, err)
	}
	if err := s.finishPromoteState(claimCtx, promoteFinishInput{
		sessionID: work.sessionID, task: work.task, checkpointID: work.checkpointID, jobID: work.overlayID, out: &out,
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

// applyPromoteEffects applies file effects, then commits checkpoint effects to the same promotion.
func (s *MergeService) applyPromoteEffects(ctx context.Context, tx *promoteTransaction, promote PromoteRoots, task *api.WorkerTask, checkpointID string, resolvedPaths []string) error {
	if err := tx.apply(ctx, promote, task); err != nil {
		return err
	}
	return applyTaskCheckpoint(ctx, s, tx, task, checkpointID, resolvedPaths)
}
