package resultlanding

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/idset"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/sourceworkspace"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

// PromoteOverlay lands an overlay's changes.
func (s *MergeService) PromoteOverlay(ctx context.Context, sessionID, overlayID string, in api.PromoteOverlayInput) (api.WorkerMergeResult, error) {
	out, err := s.Land(ctx, sessionID, overlayID, in)
	return s.Explain(ctx, out, err)
}

// landingConflictError is a landing that files in conflict kept from being made.
type landingConflictError struct {
	sessionID, jobID, detail string
	assessment               PromoteAssessment
}

func (e *landingConflictError) Error() string {
	return fmt.Sprintf("job %s conflicts on %d files", e.jobID, len(e.assessment.Conflicts))
}

// Explain completes what Land gave. For a conflict it tries the other open
// results, so the caller no longer holds the worker of the result.
func (s *MergeService) Explain(ctx context.Context, out api.WorkerMergeResult, err error) (api.WorkerMergeResult, error) {
	ctx = gitexec.WithHostPurpose(ctx, mergeHostPurpose)
	if held := (*landingConflictError)(nil); errors.As(err, &held) {
		if err := s.orderAmongOthers(ctx, held.sessionID, held.jobID, &held.assessment); err != nil {
			return api.WorkerMergeResult{}, err
		}
		if err := fillMergeResult(ctx, &out, held.assessment, promoteOutputOpts{Detail: held.detail}); err != nil {
			return api.WorkerMergeResult{}, err
		}
		s.attachPromoteSpill(out.SpillHostDir, held.jobID, &out, held.assessment)
		err = s.rejectConflict(ctx, held.jobID, held.assessment, out.SpillPath)
	}
	s.nameOverlaps(ctx, &out)
	return out, err
}

// Land lands an overlay's changes. Explain says why it did not.
func (s *MergeService) Land(ctx context.Context, sessionID, overlayID string, in api.PromoteOverlayInput) (api.WorkerMergeResult, error) {
	ctx = gitexec.WithHostPurpose(ctx, mergeHostPurpose)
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
	targets, err := snapshotPromoteTargets(work.task, work.roots, work.paths)
	if err != nil {
		return api.WorkerMergeResult{}, err
	}
	work.targets = targets
	if len(applied) == 0 && len(plans.dropped) == 0 {
		changed := work.paths
		if work.effectiveManifest == nil {
			var cErr error
			changed, cErr = session.InspectOverlayChanges(ctx, work.task, work.roots, work.checkpointID)
			if cErr != nil {
				return api.WorkerMergeResult{}, cErr
			}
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
}

func (s *MergeService) preparePromoteOverlayPlans(
	ctx context.Context,
	work promoteWork,
	in api.PromoteOverlayInput,
) (promotePlans, []string, api.WorkerMergeResult, error) {

	merge, err := s.reader().mergeToLand(ctx, work, in.Resolutions)
	if unresolved := (*unresolvedError)(nil); errors.As(err, &unresolved) {
		err = s.reject(ctx, policycode.OverlayPromoteResolutionsRequired, map[string]any{"job_id": work.overlayID, "reason": unresolved.Error()})
	}
	if err != nil {
		return promotePlans{}, nil, api.WorkerMergeResult{}, err
	}
	switch merge.needs {
	case overlayplan.NeedsPreview:
		return promotePlans{}, nil, api.WorkerMergeResult{}, merge.stale
	case overlayplan.NeedsResolution:
		out := api.WorkerMergeResult{
			JobID:          work.overlayID,
			Mode:           "merge",
			AgentType:      work.task.AgentType,
			Paths:          work.paths,
			SpillHostDir:   s.hostDataDirFor(work.task),
			SuggestedPaths: taskSuggestedPaths(work.task),
		}
		if work.effectiveManifest != nil {
			attachOverlayChangedEntries(&out, work.changedEntries, work.paths)
		} else if entries, entriesErr := session.InspectOverlayChangedEntries(ctx, work.task, work.roots, work.checkpointID); entriesErr == nil {
			attachOverlayChangedEntries(&out, entries, work.paths)
		}
		if work.review == nil {
			s.reviews.replace(work.overlayID, merge.assessment.checkpointPreview)
		}
		return promotePlans{}, nil, out, &landingConflictError{sessionID: work.task.ParentSessionID, jobID: work.overlayID, detail: in.Detail, assessment: merge.assessment}
	case overlayplan.NeedsValidSyntax, overlayplan.NeedsSyntaxCheck:
		return promotePlans{}, nil, api.WorkerMergeResult{}, s.reject(ctx, policycode.OverlayPromoteSyntaxUnhealthy, merge.syntax.rejectData(work.overlayID))
	case "":
		return merge.plans, merge.applied, api.WorkerMergeResult{}, nil
	default:
		return promotePlans{}, nil, api.WorkerMergeResult{}, fmt.Errorf("landing of job %s needs %q first", work.overlayID, merge.needs)
	}
}

// landingMerge is what a landing with some resolutions would write.
type landingMerge struct {
	assessment PromoteAssessment
	plans      promotePlans
	applied    []string
	landingVerdict
	// stale is how the project or the result left the preview that was held.
	stale error
}

// landingVerdict is whether a merged result can be written to the project.
type landingVerdict struct {
	// needs is what the landing wants first. It is empty when the result lands.
	needs overlayplan.Reason
	// files are the ones that keep it from landing.
	files  []string
	syntax *promoteSyntaxIssue
}

// decideLanding is the rule for a landing, for one that is only tried, and for
// the order of landings: no file in conflict is left, and what is written parses.
func decideLanding(ctx context.Context, conflicts []string, writes []promoteMutation, scopePaths []string) landingVerdict {
	out := landingVerdict{files: conflicts, syntax: validatePromoteSyntax(ctx, writes, scopePaths)}
	if out.syntax != nil {
		out.needs, out.files = overlayplan.NeedsValidSyntax, idset.UnionSorted(conflicts, out.syntax.broken, out.syntax.unchecked)
		if len(out.syntax.unchecked) > 0 {
			out.needs = overlayplan.NeedsSyntaxCheck
		}
	}
	if len(conflicts) > 0 {
		out.needs = overlayplan.NeedsResolution
	}
	return out
}

// mergeToLand merges a result as a landing with these resolutions does. A
// landing applies what it returns, and whether a result can land is asked here too.
func (r resultReader) mergeToLand(ctx context.Context, work promoteWork, given []api.WorkerPromoteResolution) (landingMerge, error) {
	stale := session.RevalidateTaskCheckpointPreview(ctx, work.task, work.roots, work.review, work.chat.checkpointOf(work.task))
	moved := errors.Is(stale, checkpoint.ErrStalePreviewTargetChanged) || errors.Is(stale, checkpoint.ErrStalePreviewCheckpointChanged)
	if stale != nil && !moved {
		return landingMerge{}, stale
	}
	allowed, err := allowedPromotePathSet(work.task, work.roots, work.paths)
	if err != nil {
		return landingMerge{}, err
	}
	resolutions := closeDroppedDirectories(work, given, expandResolutionDropFolders(given, allowed), allowed)
	assessment, err := r.assessPromoteOverlay(ctx, work, resolutions)
	if err != nil {
		return landingMerge{}, err
	}
	if moved {
		return landingMerge{assessment: assessment, landingVerdict: landingVerdict{needs: overlayplan.NeedsPreview}, stale: stale}, nil
	}
	resolutionByPath := make(map[string]api.WorkerPromoteResolution, len(resolutions))
	for _, resolution := range resolutions {
		if path := strings.TrimSpace(resolution.Path); path != "" {
			resolutionByPath[path] = resolution
		}
	}
	open := slices.DeleteFunc(conflictPaths(assessment), func(path string) bool { _, resolved := resolutionByPath[path]; return resolved })
	if verdict := decideLanding(ctx, open, nil, nil); verdict.needs != "" {
		return landingMerge{assessment: assessment, landingVerdict: verdict}, nil
	}
	return r.planLanding(ctx, work, assessment, resolutions, resolutionByPath)
}

func (r resultReader) assessPromoteOverlay(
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
	return r.assessMerge(ctx, work.chat, work.task, mergePaths, work.checkpointID)
}

// unresolvedError is a resolution that does not settle its file.
type unresolvedError struct{ error }

func (e *unresolvedError) Unwrap() error { return e.error }

func (r resultReader) planLanding(
	ctx context.Context,
	work promoteWork,
	assessment PromoteAssessment,
	resolutions []api.WorkerPromoteResolution,
	resolutionByPath map[string]api.WorkerPromoteResolution,
) (landingMerge, error) {

	validated, err := validatePromoteResolutionPaths(work.task, work.roots, work.paths, resolutions)
	if err != nil {
		return landingMerge{}, err
	}
	resolutionPlans, err := preparePromoteResolutions(work.task, work.roots, work.checkpointID, validated, resolutionByPath,
		func(rel string) (base, left checkpoint.FileVersion, err error) {
			files, done, err := r.openResultFiles(ctx, work.chat, work.task, work.checkpointID)
			if err != nil {
				return base, left, err
			}
			defer done()
			return files.versions(ctx, rel)
		})
	if err != nil {
		return landingMerge{}, &unresolvedError{err}
	}
	mergePlans, err := prepareMergeMutations(assessment)
	if err != nil {
		return landingMerge{}, err
	}
	plans := append(append([]promoteMutation(nil), mergePlans...), resolutionPlans...)
	var scopePaths []string
	if work.task != nil {
		scopePaths = work.task.EffectiveScope().Paths
	}
	if verdict := decideLanding(ctx, nil, plans, scopePaths); verdict.needs != "" {
		return landingMerge{assessment: assessment, landingVerdict: verdict}, nil
	}
	appliedValidated, droppedValidated := partitionPromoteResolutions(validated, resolutionByPath)
	out := promotePlans{all: plans, direct: plans, resolved: validated, dropped: droppedValidated}
	if assessment.checkpointID != "" {
		out.direct = resolutionPlans
	}
	return landingMerge{assessment: assessment, plans: out, applied: unionPromotePaths(assessment.CleanPaths, appliedValidated)}, nil
}

func (s *MergeService) applyPromoteOverlayPlans(ctx context.Context, work promoteWork, in api.PromoteOverlayInput, plans promotePlans, applied []string) (api.WorkerMergeResult, error) {
	// The hold outlives any rollback of landed bytes, so observation never sees them first.
	documents, err := s.Sources.holdDocuments(ctx, s.Projects, work.task, work.targets, applied)
	if err != nil {
		return api.WorkerMergeResult{}, err
	}
	defer documents.release(ctx, false)
	if err := session.RevalidateTaskCheckpointPreview(ctx, work.task, work.roots, work.review, work.chat.checkpointOf(work.task)); err != nil {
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
	if err := s.applyPromoteEffects(claimCtx, work.chat, tx, promote, work.task, work.checkpointID, plans.resolved); err != nil {
		return api.WorkerMergeResult{}, failPromoteTransaction(ctx, tx, revertPending, err)
	}
	if len(plans.all) > 0 {
		notifyMergeWorktreeChanged(ctx, work.task, work.roots)
	}
	facts, err := s.Sources.facts(claimCtx, work.sessionID, in.ToolCallID, sourceworkspace.ID(work.task.ProjectID, work.roots), in.UserTurn, work.task, work.targets, applied, documents)
	if err != nil {
		return api.WorkerMergeResult{}, failPromoteTransaction(ctx, tx, revertPending, err)
	}
	rebased, childStatuses, err := s.assessChildRebases(claimCtx, work.chat, append([]string{work.overlayID}, work.carried...))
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
	if work.effectiveManifest != nil {
		attachOverlayChangedEntries(&out, work.changedEntries, work.paths)
	} else if entries, entriesErr := session.InspectOverlayChangedEntries(claimCtx, work.task, work.roots, work.checkpointID); entriesErr == nil {
		attachOverlayChangedEntries(&out, entries, work.paths)
	}
	finishIn := promoteFinishInput{sessionID: work.sessionID, chat: work.chat, carried: work.carried, task: work.task, checkpointID: work.checkpointID, jobID: work.overlayID, out: &out, paths: work.paths, resolved: applied, dropped: plans.dropped, landed: promoteMutationPaths(plans.all), detail: in.Detail, claim: claim, facts: facts, childStatuses: childStatuses}
	if err := s.finishPromoteState(claimCtx, finishIn); err != nil {
		return api.WorkerMergeResult{}, failPromoteTransaction(ctx, tx, revertPending, err)
	}
	if out.Status != api.WorkerMergeStatusMerged {
		return api.WorkerMergeResult{}, failPromoteTransaction(ctx, tx, revertPending, fmt.Errorf("promote plan incomplete after apply: %s", strings.Join(unlandedPromotePaths(out), ", ")))
	}
	closeCommittedPromoteTransaction(ctx, tx, work.overlayID)
	out.OverlayPromotion = facts.overlayPromotion()
	s.reviews.replace(work.overlayID, nil)
	return out, nil
}

type promoteWork struct {
	sessionID string
	chat      ChatResults
	// carried names the results whose changes land with this one.
	carried           []string
	overlayID         string
	task              *api.WorkerTask
	checkpointID      string
	effectiveManifest *checkpoint.Manifest
	changedEntries    []workercompletion.ChangedEntry
	review            *checkpoint.PromotionPreview
	roots             []projectroot.RootRef
	paths             []string
	targets           map[string]promoteTarget
	// lease keeps the branch tree on disk until the promote is over.
	lease *worker.BranchLease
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
	chat, err := s.landableResults(ctx, task)
	if err != nil {
		return promoteWork{}, err
	}
	lease, err := s.holdBranch(ctx, overlayID)
	if err != nil {
		return promoteWork{}, err
	}
	roots := s.reader().taskRootRefs(ctx, task)
	review := s.reviews.get(overlayID)
	checkpointID, err := promotionCheckpointID(task, review)
	if err != nil {
		lease.Release()
		return promoteWork{}, err
	}
	composed, err := s.reader().resolveComposedResult(ctx, chat, task, roots, checkpointID)
	if err != nil {
		lease.Release()
		return promoteWork{}, err
	}
	work := promoteWork{
		sessionID: sessionID, overlayID: overlayID, chat: chat,
		task: task, roots: roots, checkpointID: checkpointID, review: review, lease: lease,
	}
	if composed.hasCheckpoint {
		manifest := composed.manifest
		work.effectiveManifest = &manifest
		work.changedEntries = composed.entries
		work.paths = composed.paths
		work.carried = composed.carried
	} else {
		work.paths = normalizeMergePaths(ctx, nil, *task, roots, checkpointID)
	}
	return work, nil
}

// finalizeEmptyPromote closes an overlay with no changes.
func (s *MergeService) finalizeEmptyPromote(ctx context.Context, work promoteWork, detail string) (api.WorkerMergeResult, error) {
	out := api.WorkerMergeResult{JobID: work.overlayID, Mode: "merge", AgentType: work.task.AgentType}
	claim, claimCtx, err := s.beginMergeClaim(ctx, work.overlayID)
	if err != nil {
		return out, err
	}
	defer claim.stopOnPanic()
	rebased, childStatuses, err := s.assessChildRebases(claimCtx, work.chat, append([]string{work.overlayID}, work.carried...))
	if err != nil {
		return out, errors.Join(err, s.releaseMergeClaim(ctx, claim))
	}
	out.Rebased = rebased
	if err := session.RevalidateTaskCheckpointPreview(claimCtx, work.task, work.roots, work.review, work.chat.checkpointOf(work.task)); err != nil {
		return out, errors.Join(err, s.releaseMergeClaim(ctx, claim))
	}
	zeroTx, err := beginPromoteTransactionWith(s.hostDataDirFor(work.task), work.overlayID, nil, checkpoint.TransactionConfig{
		AuthorizedRootGitDirs: authorizedPromoteGitDirs(work.task, work.roots),
	})
	if err != nil {
		return out, errors.Join(err, s.releaseMergeClaim(ctx, claim))
	}
	revertPending := func() error { return s.releaseMergeClaim(ctx, claim) }
	if err := applyTaskCheckpoint(claimCtx, s, work.chat, zeroTx, work.task, work.checkpointID, nil); err != nil {
		return out, failPromoteTransaction(ctx, zeroTx, revertPending, err)
	}
	if err := s.finishPromoteState(claimCtx, promoteFinishInput{
		sessionID: work.sessionID, chat: work.chat, carried: work.carried, task: work.task, checkpointID: work.checkpointID, jobID: work.overlayID, out: &out,
		paths: work.paths, detail: detail, claim: claim, childStatuses: childStatuses,
	}); err != nil {
		return out, failPromoteTransaction(ctx, zeroTx, revertPending, err)
	}
	closeCommittedPromoteTransaction(ctx, zeroTx, work.overlayID)
	s.reviews.replace(work.overlayID, nil)
	return out, nil
}

func enrichMergeChangedPaths(out *api.WorkerMergeResult, task api.WorkerTask, deps worker.ChangeReportDeps, ctx context.Context) {
	if out == nil {
		return
	}
	report := worker.BuildChangeReport(ctx, task, deps)
	if len(report.ChangedPaths) > 0 {
		out.ChangedPaths = append([]string(nil), report.ChangedPaths...)
	}
}

// applyPromoteEffects applies file effects, then commits checkpoint effects to the same promotion.
func (s *MergeService) applyPromoteEffects(ctx context.Context, chat ChatResults, tx *promoteTransaction, promote PromoteRoots, task *api.WorkerTask, checkpointID string, resolvedPaths []string) error {
	if err := tx.apply(ctx, promote, task); err != nil {
		return err
	}
	return applyTaskCheckpoint(ctx, s, chat, tx, task, checkpointID, resolvedPaths)
}
