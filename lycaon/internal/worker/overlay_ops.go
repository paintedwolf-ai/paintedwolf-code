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
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/sourceworkspace"
	"github.com/lycaon/lycaon/internal/tools"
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
	Before tools.FileBefore
	After  []byte
}

// PromoteReviewer decides on authored resolutions before they reach the project.
type PromoteReviewer func(ctx context.Context, resolutions []AuthoredResolution) error

// PromoteReviewedOverlay lands an overlay's changes once review admits the
// content its resolutions supply. A nil review is a person acting directly.
func (s *MergeService) PromoteReviewedOverlay(ctx context.Context, sessionID, overlayID string, in api.PromoteOverlayInput, review PromoteReviewer) (api.WorkerMergeResult, error) {
	ctx = gitexec.WithHostPurpose(ctx, mergeHostPurpose)
	reviewed := false
	var admitted []AuthoredResolution
	for {
		out, err := s.promoteOverlay(ctx, sessionID, overlayID, in, func(authored []AuthoredResolution) error {
			if review == nil || (reviewed && reflect.DeepEqual(authored, admitted)) {
				return nil
			}
			return &promoteReviewPending{authored: authored}
		})
		var pending *promoteReviewPending
		if !errors.As(err, &pending) {
			err = s.refuseUnreadableResult(ctx, overlayID, err)
			return out, translateCheckpointError(ctx, s, overlayID, err)
		}
		// The review may wait for a person, so it runs without the promote lock.
		// Content that moved meanwhile is reviewed again.
		if err := review(ctx, pending.authored); err != nil {
			return api.WorkerMergeResult{}, err
		}
		reviewed = true
		admitted = pending.authored
	}
}

// AuthoredResolutions are the files that a landing would write with content that
// its caller supplies. Nothing lands.
func (s *MergeService) AuthoredResolutions(ctx context.Context, sessionID, overlayID string, in api.PromoteOverlayInput) ([]AuthoredResolution, error) {
	_, err := s.promoteOverlay(gitexec.WithHostPurpose(ctx, mergeHostPurpose), sessionID, overlayID, in, func(authored []AuthoredResolution) error {
		return &promoteReviewPending{authored: authored}
	})
	var pending *promoteReviewPending
	if errors.As(err, &pending) {
		return pending.authored, nil
	}
	return nil, err
}

type promoteReviewPending struct{ authored []AuthoredResolution }

func (*promoteReviewPending) Error() string { return "promotion waits for review" }

func (s *MergeService) promoteOverlay(ctx context.Context, sessionID, overlayID string, in api.PromoteOverlayInput, admit func([]AuthoredResolution) error) (result api.WorkerMergeResult, resultErr error) {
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
	lock, err := s.lockPromotion(ctx, lockTask)
	if err != nil {
		return api.WorkerMergeResult{}, fmt.Errorf("acquire promote lock: %w", err)
	}
	defer lock.release()
	work, err := s.resolvePromoteWork(ctx, sessionID, overlayID, hasHunkResolutions(in.Resolutions))
	if err != nil {
		return api.WorkerMergeResult{}, err
	}
	defer work.lease.Release()

	work.hostDir = lock.dir
	plans, applied, conflictOut, err := s.preparePromoteOverlayPlans(ctx, work, in)
	if err != nil {
		return conflictOut, err
	}
	authored, err := authoredResolutions(work, plans.all)
	if err != nil {
		return api.WorkerMergeResult{}, err
	}
	if err := admit(authored); err != nil {
		return api.WorkerMergeResult{}, err
	}
	targets, err := promotionTargets(work.task, work.roots, work.paths)
	if err != nil {
		return api.WorkerMergeResult{}, err
	}
	work.targets = targets
	if len(applied) == 0 && len(plans.dropped) == 0 {
		if len(work.paths) > 0 {
			sample, _ := BoundRejectPathList(work.paths)
			return api.WorkerMergeResult{}, s.reject(ctx, policycode.OverlayPromoteNoPaths, map[string]any{"job_id": overlayID, "remaining_overlay_paths": sample})
		}
		return s.finalizeEmptyPromote(ctx, work, plans.bound, in.Detail)
	}
	return s.applyPromoteOverlayPlans(ctx, work, in, plans, applied)
}

// promotePlans are the file effects a promotion validates. A checkpoint lands them itself, so its
// transaction is given only the bound preview, and one plan orders everything that is written.
type promotePlans struct {
	siblings PromoteAssessment
	all      []promoteMutation
	// dropped are the paths resolved with drop; they are never applied.
	dropped []string
	// bound holds the single validated preview (and stacked plan, if stacked) for checkpoint landings.
	bound *boundCheckpointPlan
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
	callerResolutions, err := closeDroppedDirectories(ctx, work, in.Resolutions, expanded, allowed)
	if err != nil {
		return promotePlans{}, nil, api.WorkerMergeResult{}, err
	}
	if work.checkpointID != "" {
		return s.prepareCheckpointPromotePlans(ctx, work, in, callerResolutions, allowed)
	}
	assessment, scope, err := s.assessPromoteOverlay(ctx, work, callerResolutions, nil)
	if err != nil {
		return promotePlans{}, nil, api.WorkerMergeResult{}, err
	}
	resolutions := callerResolutions
	resolutionByPath := make(map[string]api.WorkerPromoteResolution, len(resolutions))
	for _, resolution := range resolutions {
		if path := resolution.Path; path != "" {
			resolutionByPath[path] = resolution
		}
	}
	for _, conflict := range assessment.Conflicts {
		if _, resolved := resolutionByPath[conflict.Path]; resolved {
			continue
		}
		out, err := s.refusePromoteConflicts(ctx, work, in.Detail, assessment, scope)
		return promotePlans{}, nil, out, err
	}
	plans, applied, out, err := s.buildValidatedPromotePlans(ctx, work, assessment, resolutions, resolutionByPath)
	if err != nil {
		if errors.Is(err, errHunkConflictReopen) {
			fresh, assessErr := s.assessMerge(ctx, work.chat, work.task, work.paths, work.checkpointID, nil)
			if assessErr != nil {
				return promotePlans{}, nil, api.WorkerMergeResult{}, assessErr
			}
			work.review = nil
			out, rejErr := reopenStaleLiveReview(ctx, s, work, in.Detail, fresh)
			return promotePlans{}, nil, out, rejErr
		}
		return promotePlans{}, nil, out, err
	}
	left, err := conflictsAfterResolutions(work, plans)
	if err != nil {
		return promotePlans{}, nil, api.WorkerMergeResult{}, err
	}
	if len(left) > 0 {
		assessment.Conflicts = nil
		assessment.refuse(left)
		out, err := s.refusePromoteConflicts(ctx, work, in.Detail, assessment, scope)
		return promotePlans{}, nil, out, err
	}
	return plans, applied, out, nil
}

// prepareCheckpointPromotePlans computes exactly one preview with the final choices.
// Conflicts, displayed text, document/history plans, and the write all come from it.
func (s *MergeService) prepareCheckpointPromotePlans(
	ctx context.Context,
	work promoteWork,
	in api.PromoteOverlayInput,
	callerResolutions []api.WorkerPromoteResolution,
	allowed map[string]struct{},
) (promotePlans, []string, api.WorkerMergeResult, error) {
	resolutionByPath := make(map[string]api.WorkerPromoteResolution, len(callerResolutions))
	for _, resolution := range callerResolutions {
		if path := resolution.Path; path != "" {
			resolutionByPath[path] = resolution
		}
	}
	validated, err := validatePromoteResolutionPaths(work.task, work.roots, work.paths, callerResolutions)
	if err != nil {
		return promotePlans{}, nil, api.WorkerMergeResult{}, err
	}
	resolutionPlans, err := preparePromoteResolutions(ctx, work, validated, resolutionByPath)
	if err != nil {
		if errors.Is(err, errCheckpointStoreRead) {
			return promotePlans{}, nil, api.WorkerMergeResult{}, err
		}
		if errors.Is(err, errHunkConflictReopen) {
			fresh, assessErr := s.assessMerge(ctx, work.chat, work.task, work.paths, work.checkpointID, nil)
			if assessErr != nil {
				return promotePlans{}, nil, api.WorkerMergeResult{}, assessErr
			}
			work.review = nil
			out, rejErr := reopenStaleLiveReview(ctx, s, work, in.Detail, fresh)
			return promotePlans{}, nil, out, rejErr
		}
		return promotePlans{}, nil, api.WorkerMergeResult{}, s.reject(ctx, policycode.OverlayPromoteResolutionsRequired, map[string]any{
			"job_id": work.overlayID,
			"reason": err.Error(),
		})
	}
	var choices map[string]checkpoint.ConflictResolution
	if len(validated) > 0 || len(in.Resolutions) > 0 {
		choices = checkpointChoices(validated, resolutionByPath, resolutionPlans)
		addDroppedChoices(choices, in.Resolutions)
	}
	scope := wholeResult
	if len(callerResolutions) > 0 {
		scope = fileSelection
	}
	var assessment PromoteAssessment
	var ok bool
	if len(choices) == 0 && work.bound != nil {
		assessment, err = assessBoundCheckpointTask(ctx, s, work.sessionID, work.task, work.paths, work.bound)
		ok = true
	} else {
		assessment, ok, err = assessCheckpointTask(ctx, s, work.chat, work.task, work.paths, work.checkpointID, choices)
	}
	if err != nil {
		return promotePlans{}, nil, api.WorkerMergeResult{}, err
	}
	if !ok || assessment.bound == nil || assessment.bound.preview == nil {
		return promotePlans{}, nil, api.WorkerMergeResult{}, checkpoint.ErrStalePreviewCheckpointChanged
	}
	for _, kept := range assessment.bound.preview.Kept {
		path := session.QualifyCheckpointPath(kept, work.roots)
		if _, changed := allowed[path]; !changed {
			continue
		}
		if _, exists := resolutionByPath[path]; !exists {
			resolutionByPath[path] = api.WorkerPromoteResolution{Path: path, Action: api.WorkerPromoteResolutionActionDrop}
			validated = append(validated, path)
		}
	}
	if len(assessment.Conflicts) > 0 {
		if scope == fileSelection && len(resolutionByPath) > 0 {
			filterUnchosenAssessment(&assessment, resolutionByPath)
		}
		out, err := s.refusePromoteConflicts(ctx, work, in.Detail, assessment, scope)
		return promotePlans{}, nil, out, err
	}
	mergePlans, err := prepareMergeMutations(assessment)
	if err != nil {
		return promotePlans{}, nil, api.WorkerMergeResult{}, err
	}
	markAuthored(mergePlans, resolutionPlans)
	appliedValidated, droppedValidated := partitionPromoteResolutions(validated, resolutionByPath)
	droppedSet := make(map[string]struct{}, len(droppedValidated))
	for _, p := range droppedValidated {
		droppedSet[p] = struct{}{}
	}
	cleanApplied := make([]string, 0, len(assessment.CleanPaths))
	for _, p := range assessment.CleanPaths {
		if _, dropped := droppedSet[p]; !dropped {
			cleanApplied = append(cleanApplied, p)
		}
	}
	out := promotePlans{
		siblings: PromoteAssessment{UnknownOverlap: assessment.UnknownOverlap, overlaps: assessment.overlaps},
		all:      mergePlans,
		dropped:  droppedValidated,
		bound:    assessment.bound,
	}
	return out, unionPromotePaths(cleanApplied, appliedValidated), api.WorkerMergeResult{}, nil
}

func filterUnchosenAssessment(a *PromoteAssessment, chosen map[string]api.WorkerPromoteResolution) {
	keep := func(path string) bool {
		_, ok := chosen[path]
		return !ok
	}
	var clean []string
	for _, p := range a.CleanPaths {
		if keep(p) {
			clean = append(clean, p)
		}
	}
	a.CleanPaths = clean
	var deleted []string
	for _, p := range a.DeletedPaths {
		if keep(p) {
			deleted = append(deleted, p)
		}
	}
	a.DeletedPaths = deleted
	var merged []PromoteMergeResult
	for _, mr := range a.MergeResults {
		if keep(mr.Path) {
			merged = append(merged, mr)
		}
	}
	a.MergeResults = merged
	for path := range a.overlaps {
		if !keep(path) {
			delete(a.overlaps, path)
		}
	}
}

// refusePromoteConflicts reports an assessment whose conflicts stop the promotion.
func (s *MergeService) refusePromoteConflicts(ctx context.Context, work promoteWork, detail string, assessment PromoteAssessment, scope promoteScope) (api.WorkerMergeResult, error) {
	out, err := recordPendingReviewAssessment(ctx, s, work, detail, assessment, scope)
	if err != nil {
		return out, err
	}
	err = s.rejectConflict(ctx, work.overlayID, assessment, &out)
	return out, err
}

// reopenStaleLiveReview refreshes the stored review after a concurrent target or worker change.
// When the fresh assessment still has conflicts it rejects with them; when it is now clean it
// returns the fresh pending review with ErrStalePreviewTargetChanged instead of a zero-conflict rejection.
func reopenStaleLiveReview(ctx context.Context, s *MergeService, work promoteWork, detail string, fresh PromoteAssessment) (api.WorkerMergeResult, error) {
	out, err := recordPendingReviewAssessment(ctx, s, work, detail, fresh, wholeResult)
	if err != nil {
		return out, err
	}
	if len(fresh.Conflicts) > 0 {
		err = s.rejectConflict(ctx, work.overlayID, fresh, &out)
		return out, err
	}
	out.Status = api.WorkerMergeStatusPending
	return out, checkpoint.ErrStalePreviewTargetChanged
}

func recordPendingReviewAssessment(ctx context.Context, s *MergeService, work promoteWork, detail string, assessment PromoteAssessment, scope promoteScope) (api.WorkerMergeResult, error) {
	out := api.WorkerMergeResult{
		JobID:          work.overlayID,
		Mode:           "merge",
		AgentType:      work.task.AgentType,
		Paths:          work.paths,
		SpillHostDir:   work.hostDir,
		SuggestedPaths: workercompletion.SuggestedPaths(work.task),
	}
	attachOverlayChangedEntries(&out, work.entries, work.paths)
	if err := fillMergeResult(ctx, &out, assessment, promoteOutputOpts{Detail: detail}); err != nil {
		return out, err
	}
	s.registerReconcilePaths(work.sessionID, work.task, work.roots, assessment)
	if work.review == nil {
		if scope == wholeResult {
			s.reviews.replace(work.overlayID, assessment.checkpointPreview, assessment.shownFiles())
		} else {
			s.reviews.mergeShown(work.overlayID, assessment.checkpointPreview, assessment.shownFiles())
		}
	}
	attachPromoteSpill(out.SpillHostDir, work.overlayID, &out, assessment)
	return out, nil
}

// markAuthored carries over to the plans of a checkpoint's own merge which
// paths hold content that the caller supplied.
func markAuthored(plans, resolutions []promoteMutation) {
	authored := make(map[string]bool, len(resolutions))
	for _, resolution := range resolutions {
		authored[resolution.path] = resolution.authored
	}
	for i := range plans {
		plans[i].authored = authored[plans[i].path]
	}
}

func authoredResolutions(work promoteWork, plans []promoteMutation) ([]AuthoredResolution, error) {
	var out []AuthoredResolution
	for _, plan := range plans {
		if !plan.authored {
			continue
		}
		identity, err := PromoteRootsForTask(work.task, work.roots).locateIdentity(work.task, plan.path)
		if err != nil {
			return nil, err
		}
		before, err := replacedFile(plan)
		if err != nil {
			return nil, err
		}
		out = append(out, AuthoredResolution{Path: identity.Primary, Before: before, After: plan.target.Body})
	}
	return out, nil
}

// replacedFile is the project file that plan replaces. A file too large to hold
// has its size and hash alone.
func replacedFile(plan promoteMutation) (tools.FileBefore, error) {
	if !plan.original.Large {
		return tools.FileBeforeBytes(plan.original.Body, plan.originalExists), nil
	}
	var size byteCount
	if err := plan.original.Source(&size); err != nil {
		return tools.FileBefore{}, err
	}
	return tools.FileBefore{Exists: true, Size: int64(size), SHA256: plan.original.SHA256}, nil
}

type byteCount int64

func (c *byteCount) Write(p []byte) (int, error) {
	*c += byteCount(len(p))
	return len(p), nil
}

func (s *MergeService) assessPromoteOverlay(
	ctx context.Context,
	work promoteWork,
	callerResolutions []api.WorkerPromoteResolution,
	choices map[string]checkpoint.ConflictResolution,
) (PromoteAssessment, promoteScope, error) {
	callerPaths := map[string]struct{}{}
	for _, r := range callerResolutions {
		if p := r.Path; p != "" {
			callerPaths[p] = struct{}{}
		}
	}
	var mergePaths []string
	for _, p := range work.paths {
		if _, ok := callerPaths[p]; !ok {
			mergePaths = append(mergePaths, p)
		}
	}
	scope := scopeOfPaths(work.paths, mergePaths)
	if len(mergePaths) == 0 {
		return PromoteAssessment{}, scope, nil
	}
	assessment, err := s.assessMerge(ctx, work.chat, work.task, mergePaths, work.checkpointID, choices)
	return assessment, scope, err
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
	resolutionPlans, err := preparePromoteResolutions(ctx, work, validated, resolutionByPath)
	if err != nil {
		if errors.Is(err, errHunkConflictReopen) {
			return promotePlans{}, nil, api.WorkerMergeResult{}, err
		}
		return promotePlans{}, nil, api.WorkerMergeResult{}, s.reject(ctx, policycode.OverlayPromoteResolutionsRequired, map[string]any{
			"job_id": work.overlayID,
			"reason": err.Error(),
		})
	}
	mergePlans, err := prepareMergeMutations(assessment)
	if err != nil {
		return promotePlans{}, nil, api.WorkerMergeResult{}, err
	}
	if work.checkpointID == "" && len(work.shownFiles) > 0 {
		for _, plan := range mergePlans {
			if plan.noop {
				continue
			}
			if err := verifyReviewedLivePath(work.shownFiles, plan.path, assessment.primary[plan.path], assessment.live[plan.path]); err != nil {
				return promotePlans{}, nil, api.WorkerMergeResult{}, err
			}
		}
	}
	plans := append(append([]promoteMutation(nil), mergePlans...), resolutionPlans...)
	appliedValidated, droppedValidated := partitionPromoteResolutions(validated, resolutionByPath)
	out := promotePlans{siblings: PromoteAssessment{UnknownOverlap: assessment.UnknownOverlap, overlaps: assessment.overlaps}, all: plans, dropped: droppedValidated}
	return out, unionPromotePaths(assessment.CleanPaths, appliedValidated), api.WorkerMergeResult{}, nil
}

func (s *MergeService) applyPromoteOverlayPlans(ctx context.Context, work promoteWork, in api.PromoteOverlayInput, plans promotePlans, applied []string) (api.WorkerMergeResult, error) {
	// The hold outlives any rollback of landed bytes, so observation never sees them first.
	documents, err := s.holdPromotedDocuments(ctx, work.task, work.targets, applied)
	if err != nil {
		return api.WorkerMergeResult{}, err
	}
	defer documents.release(ctx, false)
	claim, claimCtx, err := s.beginMergeClaim(ctx, work.overlayID)
	if err != nil {
		return api.WorkerMergeResult{}, err
	}
	defer claim.stop()
	revertPending := func() error { return claim.release(ctx) }
	approved := approvedLandingWritePaths(s, work.sessionID, work.task)
	if work.checkpointID != "" {
		var preview *checkpoint.PromotionPreview
		if plans.bound != nil {
			preview = plans.bound.preview
		}
		if err := session.RevalidateTaskCheckpointPreview(claimCtx, work.task, work.roots, preview, approved...); err != nil {
			return api.WorkerMergeResult{}, errors.Join(err, revertPending())
		}
	}
	if s.Captures != nil {
		s.Captures.RecordPromotedPrimaryPaths(ctx, work.sessionID, promoteMutationIdentities(plans.all))
	}
	promote := PromoteRootsForTask(work.task, work.roots)
	direct := plans.all
	if work.checkpointID != "" {
		direct = nil
	}
	facts := promotionSourceFacts{documents: documents}
	tx, err := beginPromoteTransactionWith(work.hostDir, work.overlayID, direct, checkpoint.TransactionConfig{
		AuthorizedRootGitDirs: authorizedPromoteGitDirs(work.task, work.roots),
		ApprovedWritePaths:    approved,
		DeferPermissions:      true,
		ReadLanded: func(landed map[string]checkpoint.LandedChange) error {
			var readErr error
			facts, readErr = promotedSourceFacts(claimCtx, s.SourceHistory, s.SourceLedger != nil, work.sessionID, in.ToolCallID, sourceworkspace.ID(work.task.ProjectID, work.roots), in.UserTurn, work.task, work.targets, applied, documents, landed)
			return readErr
		},
	})
	if err != nil {
		return api.WorkerMergeResult{}, s.failedTransactionStart(ctx, claim, err)
	}
	if err := applyPromoteEffects(claimCtx, tx, promote, work, plans, approved); err != nil {
		return api.WorkerMergeResult{}, failPromoteTransaction(ctx, tx, revertPending, err)
	}
	if len(promoteMutationPaths(plans.all)) > 0 {
		notifyMergeWorktreeChanged(ctx, work.task, work.roots)
	}

	out := api.WorkerMergeResult{
		JobID:          work.overlayID,
		Mode:           "merge",
		AgentType:      work.task.AgentType,
		Paths:          work.paths,
		SpillHostDir:   work.hostDir,
		SuggestedPaths: workercompletion.SuggestedPaths(work.task),
	}
	attachOverlayChangedEntries(&out, work.entries, work.paths)
	finishIn := promoteFinishInput{roots: work.roots, tx: tx, bound: plans.bound, chat: work.chat, carried: work.carried, lease: work.lease, siblings: plans.siblings, sessionID: work.sessionID, task: work.task, checkpointID: work.checkpointID, jobID: work.overlayID, out: &out, resolved: applied, dropped: plans.dropped, landed: promoteMutationPaths(plans.all), plans: plans.all, expectedPaths: work.paths, detail: in.Detail, claim: claim, facts: facts}
	if err := s.finishPromoteState(claimCtx, finishIn); err != nil {
		return api.WorkerMergeResult{}, failPromoteTransaction(ctx, tx, revertPending, err)
	}
	closeCommittedPromoteTransaction(ctx, tx, work.overlayID)
	out.OverlayPromotion = facts.overlayPromotion()
	out.LandedPaths = facts.landed
	sayRepositories(ctx, &out, tx)
	out.LandedTexts = landedTexts(plans.all)
	s.reviews.replace(work.overlayID, nil, nil)
	nameRebasedChildren(s, ctx, &out)
	return out, nil
}

type promoteWork struct {
	hostDir      string
	chat         ChatResults
	carried      []string
	sessionID    string
	overlayID    string
	task         *api.WorkerTask
	checkpointID string
	bound        *boundCheckpointPlan
	review       *checkpoint.PromotionPreview
	shownFiles   map[string]reviewedFileObservations
	roots        []projectroot.RootRef
	entries      []workercompletion.ChangedEntry
	paths        []string
	targets      map[string]promoteTarget
	// lease keeps the branch tree on disk until the promote is over.
	lease *BranchLease
}

func hasHunkResolutions(resolutions []api.WorkerPromoteResolution) bool {
	for _, r := range resolutions {
		if len(r.Hunks) > 0 {
			return true
		}
	}
	return false
}

func (s *MergeService) resolvePromoteWork(ctx context.Context, sessionID, overlayID string, hasHunks bool) (work promoteWork, err error) {
	defer func() { err = s.refuseUnreadableResult(ctx, overlayID, err) }()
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
	if !task.MergeStatus.IsUnclaimed() {
		return promoteWork{}, s.reject(ctx, policycode.OverlayPromoteNotPending, map[string]any{
			"job_id": overlayID, "merge_status": string(task.MergeStatus),
		})
	}
	chat, err := s.landableResults(ctx, task)
	if err != nil {
		return promoteWork{}, err
	}
	lease, err := s.holdBranch(ctx, chat, task)
	if err != nil {
		return promoteWork{}, err
	}
	roots := s.taskRootRefs(ctx, task)
	review := s.reviews.get(overlayID)
	shownFiles := s.reviews.shownFiles(overlayID)
	if review != nil {
		if err := session.RevalidateTaskCheckpointPreview(ctx, task, roots, review, approvedLandingWritePaths(s, sessionID, task)...); err != nil {
			if hasHunks && errors.Is(err, checkpoint.ErrStalePreviewTargetChanged) {
				review = nil
				shownFiles = nil
				s.reviews.replace(overlayID, nil, nil)
			} else {
				err = s.goneTarget(ctx, chat, task, roots, err)
				lease.Release()
				return promoteWork{}, err
			}
		}
	}
	checkpointID, err := promotionCheckpointID(ctx, task, review)
	if err != nil {
		lease.Release()
		return promoteWork{}, err
	}
	entries, bound, err := s.inspectPromotePlan(ctx, chat, task, roots, checkpointID)
	if err != nil {
		err = s.goneTarget(ctx, chat, task, roots, err)
		lease.Release()
		return promoteWork{}, err
	}
	var carried []string
	if bound != nil {
		line, err := chat.Of(task.ID)
		if err != nil {
			lease.Release()
			return promoteWork{}, err
		}
		for _, result := range line.Unlanded {
			carried = append(carried, result.JobID)
		}
	}
	work = promoteWork{
		sessionID: sessionID, overlayID: overlayID, chat: chat, carried: carried,
		task: task, roots: roots, checkpointID: checkpointID, bound: bound, review: review, shownFiles: shownFiles, entries: entries, paths: workercompletion.EntryPaths(entries), lease: lease,
	}
	if err := s.validatePromoteTargets(ctx, overlayID, task, roots, bound.effectiveManifest(), bound != nil, work.paths); err != nil {
		lease.Release()
		return promoteWork{}, err
	}
	return work, nil
}

// finalizeEmptyPromote closes an overlay with no changes.
func (s *MergeService) finalizeEmptyPromote(ctx context.Context, work promoteWork, bound *boundCheckpointPlan, detail string) (api.WorkerMergeResult, error) {
	out := api.WorkerMergeResult{JobID: work.overlayID, Mode: "merge", AgentType: work.task.AgentType}
	claim, claimCtx, err := s.beginMergeClaim(ctx, work.overlayID)
	if err != nil {
		return out, err
	}
	defer claim.stop()

	approved := approvedLandingWritePaths(s, work.sessionID, work.task)
	if work.checkpointID != "" {
		if bound == nil || bound.preview == nil {
			return out, errors.Join(checkpoint.ErrStalePreviewCheckpointChanged, claim.release(ctx))
		}
		if err := session.RevalidateTaskCheckpointPreview(claimCtx, work.task, work.roots, bound.preview, approved...); err != nil {
			return out, errors.Join(err, claim.release(ctx))
		}
	}
	zeroTx, err := beginPromoteTransactionWith(work.hostDir, work.overlayID, nil, checkpoint.TransactionConfig{
		AuthorizedRootGitDirs: authorizedPromoteGitDirs(work.task, work.roots),
		ApprovedWritePaths:    approved,
		DeferPermissions:      true,
	})
	if err != nil {
		return out, s.failedTransactionStart(ctx, claim, err)
	}
	revertPending := func() error { return claim.release(ctx) }
	if work.checkpointID != "" {
		if err := applyTaskCheckpoint(claimCtx, zeroTx, work.task, work.roots, bound, approved...); err != nil {
			return out, failPromoteTransaction(ctx, zeroTx, revertPending, err)
		}
	}
	if err := s.finishPromoteState(claimCtx, promoteFinishInput{
		sessionID: work.sessionID, chat: work.chat, carried: work.carried, lease: work.lease, task: work.task, checkpointID: work.checkpointID, jobID: work.overlayID, out: &out,
		roots: work.roots, tx: zeroTx, bound: bound, expectedPaths: work.paths, detail: detail, claim: claim,
	}); err != nil {
		return out, failPromoteTransaction(ctx, zeroTx, revertPending, err)
	}
	if out.Status == api.WorkerMergeStatusPending {
		return out, failPromoteTransaction(ctx, zeroTx, revertPending, nil)
	}
	closeCommittedPromoteTransaction(ctx, zeroTx, work.overlayID)
	sayRepositories(ctx, &out, zeroTx)
	s.reviews.replace(work.overlayID, nil, nil)
	nameRebasedChildren(s, ctx, &out)
	return out, nil
}

// applyPromoteEffects lands a checkpoint from its bound preview, or the plans of a task without one.
func applyPromoteEffects(ctx context.Context, tx *promoteTransaction, promote PromoteRoots, work promoteWork, plans promotePlans, approvedWritePaths []string) error {
	if work.checkpointID == "" {
		return tx.apply(ctx, promote, work.task)
	}
	return applyTaskCheckpoint(ctx, tx, work.task, work.roots, plans.bound, approvedWritePaths...)
}
