package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

	plans, applied, conflictOut, err := s.preparePromoteOverlayPlans(ctx, work, in)
	if err != nil {
		return conflictOut, err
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

// promotePlans are the file effects a promotion validates. A checkpoint lands them itself, so its
// transaction is given only the choices, and one plan orders everything that is written.
type promotePlans struct {
	all []promoteMutation
	// chosen are the effects that resolutions decide.
	chosen []promoteMutation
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
	allowed, err := allowedPromotePathSet(work.task, work.roots, work.paths)
	if err != nil {
		return promotePlans{}, nil, api.WorkerMergeResult{}, err
	}
	expanded := expandResolutionDropFolders(in.Resolutions, allowed)
	choices, kept, err := s.keptWithResolutions(ctx, work, in.Resolutions, expanded, allowed)
	if err != nil {
		return promotePlans{}, nil, api.WorkerMergeResult{}, err
	}
	expanded = append(expanded, kept...)
	callerResolutions := closeDroppedDirectories(work, in.Resolutions, expanded, allowed)
	assessment, err := s.assessPromoteOverlay(ctx, work, callerResolutions, choices)
	if err != nil {
		return promotePlans{}, nil, api.WorkerMergeResult{}, err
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
	if work.checkpointID != "" {
		addDroppedChoices(plans.choices, in.Resolutions)
	}
	left, err := s.conflictsAfterResolutions(ctx, work, plans)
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
		Paths:          work.paths,
		SpillHostDir:   s.hostDataDirFor(work.task),
		SuggestedPaths: taskSuggestedPaths(work.task),
	}
	if entries, entriesErr := session.InspectOverlayChangedEntries(ctx, work.task, work.roots, work.checkpointID); entriesErr == nil {
		attachOverlayChangedEntries(&out, entries, work.paths)
	}
	if err := fillMergeResult(ctx, &out, assessment, promoteOutputOpts{Detail: detail}); err != nil {
		return out, err
	}
	s.attachPromoteSpill(out.SpillHostDir, work.overlayID, &out, assessment)
	s.registerReconcilePaths(work.sessionID, assessment)
	if work.review == nil {
		s.reviews.replace(work.overlayID, assessment.checkpointPreview)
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
	for _, p := range work.paths {
		if _, ok := callerPaths[p]; !ok {
			mergePaths = append(mergePaths, p)
		}
	}
	if len(mergePaths) == 0 {
		return PromoteAssessment{}, nil
	}
	return s.assessMerge(ctx, work.sessionID, work.task, mergePaths, work.checkpointID, choices)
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
	out := promotePlans{all: plans, chosen: resolutionPlans, dropped: droppedValidated}
	if work.checkpointID != "" {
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
	defer claim.stopOnPanic()
	revertPending := func() error { return s.releaseMergeClaim(ctx, claim) }
	if s.Captures != nil {
		s.Captures.RecordPromotedPrimaryPaths(ctx, work.sessionID, promoteMutationIdentities(plans.all))
	}
	promote := PromoteRootsForTask(work.task, work.roots)
	direct := plans.all
	if work.checkpointID != "" {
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
	if err := s.validatePromoteTargets(ctx, task, roots); err != nil {
		lease.Release()
		return promoteWork{}, err
	}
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

// ErrPromoteTargetUnavailable is returned when a worker result's recorded target
// folder (such as a chat worktree) has been removed before promotion.
var ErrPromoteTargetUnavailable = errors.New("promotion target folder is missing or unavailable; worker result kept")

// ErrPromoteTargetMismatch is returned when a finished pre-existing job without
// recorded job roots targets a different folder than its chat's current roots.
var ErrPromoteTargetMismatch = errors.New("promotion target folder does not match this chat's workspace; worker result kept")

func (s *MergeService) validatePromoteTargets(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef) error {
	for _, r := range roots {
		if r.Outside {
			continue
		}
		target := strings.TrimSpace(r.Path)
		if target == "" {
			continue
		}
		st, err := os.Stat(target)
		if err != nil || !st.IsDir() {
			return fmt.Errorf("%w: target folder %q is no longer present", ErrPromoteTargetUnavailable, target)
		}
	}
	if task == nil || len(task.WorkspaceRoots) > 0 || strings.TrimSpace(task.ParentSessionID) == "" || s.SessionRoots == nil {
		return nil
	}
	chatRoots, err := s.SessionRoots(ctx, task.ParentSessionID)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPromoteTargetUnavailable, err)
	}
	if len(chatRoots) == 0 {
		return fmt.Errorf("%w: chat %q has no resolved workspace roots", ErrPromoteTargetUnavailable, task.ParentSessionID)
	}
	if !samePromoteRootPaths(roots, chatRoots) {
		recorded := firstNonOutsideRootPath(roots)
		current := firstNonOutsideRootPath(chatRoots)
		return fmt.Errorf("%w: result would land in %q instead of chat folder %q", ErrPromoteTargetMismatch, recorded, current)
	}
	return nil
}

func firstNonOutsideRootPath(roots []projectroot.RootRef) string {
	for _, r := range roots {
		if !r.Outside && strings.TrimSpace(r.Path) != "" {
			return filepath.Clean(r.Path)
		}
	}
	return ""
}

func samePromoteRootPaths(a, b []projectroot.RootRef) bool {
	byID := make(map[string]string, len(b))
	for _, r := range b {
		if !r.Outside && strings.TrimSpace(r.ID) != "" && strings.TrimSpace(r.Path) != "" {
			byID[r.ID] = canonicalPromotePath(r.Path)
		}
	}
	for _, r := range a {
		if r.Outside || strings.TrimSpace(r.ID) == "" || strings.TrimSpace(r.Path) == "" {
			continue
		}
		want, ok := byID[r.ID]
		if !ok || canonicalPromotePath(r.Path) != want {
			return false
		}
	}
	return true
}

func canonicalPromotePath(p string) string {
	clean := filepath.Clean(strings.TrimSpace(p))
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	return clean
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

// applyPromoteEffects lands a checkpoint with the choices made for it, or the plans of a task
// without one.
func (s *MergeService) applyPromoteEffects(ctx context.Context, tx *promoteTransaction, promote PromoteRoots, work promoteWork, plans promotePlans) error {
	if work.checkpointID == "" {
		return tx.apply(ctx, promote, work.task)
	}
	if err := verifyPromoteOriginals(ctx, promote, work.task, plans.chosen); err != nil {
		return errors.Join(err, tx.rollback(context.WithoutCancel(ctx)))
	}
	return applyTaskCheckpoint(ctx, s, tx, work.task, work.checkpointID, plans.choices)
}
