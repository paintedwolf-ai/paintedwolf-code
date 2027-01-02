package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/idset"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/scan/obligation"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/pkg/api"
)

func (s *MergeService) registerReconcilePaths(sessionID string, task *api.WorkerTask, roots []projectroot.RootRef, assessment PromoteAssessment) {
	if s == nil || s.Reconcile == nil || task == nil {
		return
	}
	promote := PromoteRootsForTask(task, roots)
	var paths []sandbox.ReconcilePath
	for _, c := range assessment.Conflicts {
		id, err := promote.locateIdentity(task, c.Path)
		if err == nil && id.RootID != "" {
			paths = append(paths, sandbox.ReconcilePath{Root: id.Root.Path, Rel: id.ScopeRel})
		}
	}
	s.Reconcile.SetMergeReconcilePaths(sessionID, task.ID, paths)
}

func prepareMergeMutations(assessment PromoteAssessment) ([]promoteMutation, error) {
	byPath := map[string]PromoteMergeResult{}
	for _, mr := range assessment.MergeResults {
		byPath[mr.Path] = mr
	}
	deleted := map[string]struct{}{}
	for _, path := range assessment.DeletedPaths {
		deleted[path] = struct{}{}
	}
	plans := make([]promoteMutation, 0, len(assessment.CleanPaths))
	for _, path := range assessment.CleanPaths {
		snapshot, ok := assessment.primary[path]
		if !ok {
			return nil, fmt.Errorf("promote assessment has no primary snapshot for %q", path)
		}
		plan := promoteMutation{
			path: path, live: assessment.live[path], original: snapshot.content,
			originalExists: snapshot.exists, originalMode: snapshot.mode,
		}
		if _, drop := deleted[path]; drop {
			plans = append(plans, plan)
			continue
		}
		result, ok := byPath[path]
		if !ok {
			if plan.live != nil {
				plan.noop = !plan.live.createsDirectory()
				plans = append(plans, plan)
			}
			continue
		}
		plan.target = result.Content
		plan.targetExists = true
		plans = append(plans, plan)
	}
	return plans, nil
}

// notifyMergeWorktreeChanged invalidates each root changed by promotion.
func notifyMergeWorktreeChanged(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef) {
	dirs := make([]string, 0, len(roots)+1)
	seen := map[string]struct{}{}
	add := func(p string) {
		if p == "" {
			return
		}
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		if _, ok := seen[p]; ok {
			return
		}
		seen[p] = struct{}{}
		dirs = append(dirs, p)
	}
	for _, r := range roots {
		add(r.Path)
	}
	if len(dirs) == 0 && task != nil {
		add(task.WorkspacePath)
	}
	for _, dir := range dirs {
		repochange.Notify(ctx, repochange.Event{
			ProjectDir: dir,
			Kind:       repochange.WorktreeChanged,
			Source:     repochange.SourceGitHost,
		})
	}
}

func (s *MergeService) rejectConflict(ctx context.Context, jobID string, assessment PromoteAssessment, out *api.WorkerMergeResult) error {
	var overlap []string
	conflictPaths := make([]string, 0, len(assessment.Conflicts))
	for _, c := range assessment.Conflicts {
		conflictPaths = append(conflictPaths, c.Path)
		overlap = append(overlap, c.OverlapOverlayIDs...)
	}
	sample, omitted := BoundRejectPathList(conflictPaths)
	data := map[string]any{
		"job_id":         jobID,
		"conflict_count": len(assessment.Conflicts),
		"paths":          sample,
		"paths_omitted":  omitted,
	}
	sharedPaths := sharedConflictPaths(assessment.Conflicts)
	if shared, sharedOmitted := BoundRejectPathList(sharedPaths); len(shared) > 0 {
		data["shared_file_paths"], data["shared_file_paths_omitted"] = shared, sharedOmitted
	}
	data["content_conflict_count"] = len(assessment.Conflicts) - len(sharedPaths)
	if spillPath := strings.TrimSpace(out.SpillPath); spillPath != "" {
		data["spill_path"] = spillPath
	}
	if len(overlap) > 0 {
		capped, _ := capHandleList(idset.UnionSorted(overlap))
		data["overlap_overlay_ids"] = capped
	}
	return s.reject(ctx, policycode.OverlayPromoteConflict, data)
}

type promoteFinishInput struct {
	roots         []projectroot.RootRef
	tx            *promoteTransaction
	bound         *boundCheckpointPlan
	chat          ChatResults
	carried       []string
	lease         *BranchLease
	sessionID     string
	task          *api.WorkerTask
	checkpointID  string
	jobID         string
	out           *api.WorkerMergeResult
	resolved      []string
	dropped       []string
	landed        []string
	detail        string
	claim         *mergeApplyClaim
	facts         promotionSourceFacts
	children      []api.WorkerTask
	siblings      PromoteAssessment
	plans         []promoteMutation
	expectedPaths []string
}

func (s *MergeService) finishPromoteState(ctx context.Context, in promoteFinishInput) error {
	if s.beforeSettle != nil {
		s.beforeSettle(ctx)
	}
	roots := s.taskRootRefs(ctx, in.task)
	fullPaths := in.expectedPaths
	if in.checkpointID == "" {
		var err error
		fullPaths, err = session.InspectOverlayChanges(ctx, in.task, roots, in.checkpointID)
		if err != nil {
			return err
		}
	}
	settled := unionPromotePaths(in.resolved, in.dropped)
	if in.checkpointID == "" && len(settled) == 0 && len(fullPaths) > 0 && len(in.expectedPaths) == 0 {
		// An empty result gained changes while it was being settled.
		pending, err := s.assessMerge(ctx, in.chat, in.task, fullPaths, in.checkpointID, nil)
		if err != nil {
			return err
		}
		if err := fillMergeResult(ctx, in.out, pending, promoteOutputOpts{Detail: in.detail}); err != nil {
			return err
		}
		s.registerReconcilePaths(in.sessionID, in.task, roots, pending)
		in.out.Status = api.WorkerMergeStatusPending
		return nil
	}
	done := map[string]bool{}
	for _, path := range settled {
		done[path] = true
	}
	var left []string
	for _, path := range fullPaths {
		if !done[path] {
			left = append(left, path)
		}
	}
	if len(left) > 0 {
		return fmt.Errorf("promote plan incomplete after apply: %q", left)
	}
	in.out.Applied = append([]string(nil), in.resolved...)
	if err := fillMergeResult(ctx, in.out, in.siblings, promoteOutputOpts{Detail: in.detail, Dropped: in.dropped}); err != nil {
		return err
	}
	return s.commitCompletedPromotion(ctx, in)
}

func (s *MergeService) commitCompletedPromotion(ctx context.Context, in promoteFinishInput) error {
	plan := obligation.Plan{}
	if s.Scans != nil && in.task != nil {
		var planErr error
		plan, planErr = s.Scans.PrepareOverlayPromotion(ctx, *in.task, in.landed, deletedPromotionPaths(in.facts.changes))
		if planErr != nil {
			return fmt.Errorf("prepare landed change: %w", planErr)
		}
	}
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	if err := in.verifyLanding(ctx, s.taskRootRefs(ctx, in.task)); err != nil {
		return err
	}
	// Children must see the final project permissions, including closed directories.
	var heldRoot string
	if in.lease != nil {
		heldRoot = in.lease.Root
	}
	rebased, statuses, err := s.assessChildRebases(ctx, in.chat, append([]string{in.jobID}, in.carried...), heldRoot)
	if err != nil {
		return err
	}
	in.out.Rebased = rebased
	in.facts.stageDocuments(ctx)
	in.claim.stop()
	commit := PromotionCommit{
		Plan: plan, Recorder: s.SourceLedger, Documents: in.facts.documentWriter(),
		Records: in.facts.records, Changes: in.facts.changes, ChildStatuses: statuses,
		Carried: in.carried,
	}
	commitCtx, cancel := promoteCleanupContext(ctx)
	err = s.Store.CommitPromotion(commitCtx, in.jobID, in.claim.token, commit)
	cancel()
	if err != nil {
		err = confirmPromotion(ctx, s.Queue, s.Store, in, commit, err)
	}
	if err != nil {
		return fmt.Errorf("commit merged overlay: %w", err)
	}
	postCtx := context.WithoutCancel(ctx)
	if len(in.carried) > 0 {
		in.out.CarriedJobIDs = in.carried
		in.out.CarriedResults = overlayHandles(postCtx, s.Names, in.carried)
	}
	in.facts.documents.release(postCtx, true)
	if s.Reconcile != nil {
		s.Reconcile.SetMergeReconcilePaths(in.sessionID, in.jobID, nil)
	}
	in.lease.Release()
	s.finalizeMergedOverlay(postCtx, in.task, in.jobID, plan)
	for _, carried := range in.carried {
		s.reviews.replace(carried, nil, nil)
		if s.Reconcile != nil {
			s.Reconcile.SetMergeReconcilePaths(in.sessionID, carried, nil)
		}
		if s.Coord != nil {
			_ = s.Coord.ReleaseReservations(postCtx, in.sessionID, carried)
		}
		_ = s.teardownBranch(postCtx, carried)
	}
	if _, refreshErr := s.Lanes.Refresh(postCtx, in.task, s.taskRootRefs(postCtx, in.task)); refreshErr != nil {
		slog.WarnContext(postCtx, "lane refresh after promotion deferred", "job_id", in.jobID, "err", refreshErr)
		in.out.Error = refreshErr.Error()
	}
	in.out.Status = api.WorkerMergeStatusMerged
	observeCommittedPromotionWEA(in)
	return nil
}

func (s *MergeService) finalizeMergedOverlay(ctx context.Context, task *api.WorkerTask, jobID string, plan obligation.Plan) {
	if s.Scans != nil && !plan.Empty() {
		if err := s.Scans.PublishObligation(ctx, plan); err != nil {
			slog.WarnContext(ctx, "scan obligation publication deferred", "landed_change_id", plan.ID, "scan_id", plan.ScanID, "err", err)
		}
	}
	if s.Coord != nil && task != nil {
		_ = s.Coord.ReleaseReservations(ctx, task.ParentSessionID, jobID)
	}
	if s.OnPromoted != nil && task != nil {
		s.OnPromoted(ctx, *task)
	}
	_ = s.teardownBranch(ctx, jobID)
}

func deletedPromotionPaths(changes []sourcefeed.Change) []string {
	deleted := make([]string, 0)
	for _, change := range changes {
		if change.Op == api.SourceChangeOpDelete {
			deleted = append(deleted, change.Path)
		}
	}
	return deleted
}

func promoteCleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
}

// boundCheckpointPlan carries the single preview (and stacked plan, if stacked) from assessment to apply.
type boundCheckpointPlan struct {
	preview     *checkpoint.PromotionPreview
	stacked     *recovery.StackedPromotionPlan
	coordinator *recovery.Coordinator
	promoter    *checkpoint.Promoter
	store       *checkpoint.Store
	manifest    checkpoint.Manifest
}

func (b *boundCheckpointPlan) effectiveManifest() checkpoint.Manifest {
	if b == nil {
		return checkpoint.Manifest{}
	}
	if b.stacked != nil {
		return b.stacked.EffectiveManifest
	}
	return b.manifest
}

func (b *boundCheckpointPlan) includedAncestorJobIDs() map[string]bool {
	if b == nil || b.stacked == nil || len(b.stacked.IncludedAncestorIDs) == 0 {
		return nil
	}
	out := make(map[string]bool, len(b.stacked.IncludedAncestorIDs))
	for _, id := range b.stacked.IncludedAncestorIDs {
		out[id] = true
	}
	return out
}

func (s *MergeService) inspectPromotePlan(ctx context.Context, chat ChatResults, task *api.WorkerTask, roots []projectroot.RootRef, checkpointID string, resolutions []api.WorkerPromoteResolution) ([]workercompletion.ChangedEntry, *boundCheckpointPlan, error) {
	if checkpointID != "" {
		bound, ok, err := s.buildBoundCheckpointPlan(ctx, chat, task, roots, checkpointID, nil)
		if err != nil && errors.Is(err, layeredfs.ErrInvalidRoot) && len(resolutions) > 0 {
			if entries, fallback, recovered, fbErr := inspectPromotePlanWithDrops(s, ctx, chat, task, roots, checkpointID, resolutions); recovered {
				return entries, fallback, fbErr
			}
		}
		if err != nil {
			return nil, nil, err
		}
		if ok {
			entries, err := session.InspectManifestChangedEntries(ctx, task, roots, bound.store, bound.effectiveManifest())
			return entries, bound, err
		}
	}
	entries, err := session.InspectOverlayChangedEntries(ctx, task, roots, checkpointID)
	return entries, nil, err
}

func inspectPromotePlanWithDrops(s *MergeService, ctx context.Context, chat ChatResults, task *api.WorkerTask, roots []projectroot.RootRef, checkpointID string, resolutions []api.WorkerPromoteResolution) ([]workercompletion.ChangedEntry, *boundCheckpointPlan, bool, error) {
	dropChoices := map[string]checkpoint.ConflictResolution{}
	addDroppedChoices(dropChoices, resolutions)
	if len(dropChoices) > 0 {
		bound, ok, err := s.buildBoundCheckpointPlan(ctx, chat, task, roots, checkpointID, dropChoices)
		if err == nil && ok {
			entries, entryErr := session.InspectManifestChangedEntries(ctx, task, roots, bound.store, bound.effectiveManifest())
			return entries, bound, true, entryErr
		}
		if err != nil && !errors.Is(err, layeredfs.ErrInvalidRoot) {
			return nil, nil, true, err
		}
	}
	return inspectCheckpointManifestEntries(ctx, task, roots, checkpointID)
}

func inspectCheckpointManifestEntries(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef, checkpointID string) ([]workercompletion.ChangedEntry, *boundCheckpointPlan, bool, error) {
	store, manifest, promoter, opened, err := session.NewTaskCheckpointPromoter(ctx, task, roots, checkpointID)
	if err != nil || !opened {
		return nil, nil, false, err
	}
	entries, err := session.InspectManifestChangedEntries(ctx, task, roots, store, manifest)
	return entries, &boundCheckpointPlan{store: store, manifest: manifest, promoter: promoter}, true, err
}

func (s *MergeService) buildBoundCheckpointPlan(ctx context.Context, chat ChatResults, task *api.WorkerTask, roots []projectroot.RootRef, checkpointID string, choices map[string]checkpoint.ConflictResolution) (*boundCheckpointPlan, bool, error) {
	store, manifest, promoter, ok, err := session.NewTaskCheckpointPromoter(ctx, task, roots, checkpointID)
	if err != nil || !ok {
		return nil, ok, err
	}
	bound := &boundCheckpointPlan{store: store, manifest: manifest, promoter: promoter}
	if s != nil && s.Workspace != nil {
		coordinator, err := s.Workspace.CheckpointCoordinator()
		if err != nil {
			return nil, true, err
		}
		bound.coordinator = coordinator
	}
	if len(manifest.ParentCheckpoints) > 0 {
		plan, coordinator, err := s.stackedPromotionPlan(ctx, chat, task, roots, manifest, promoter, choices)
		if err != nil {
			return nil, true, err
		}
		bound.preview, bound.stacked, bound.coordinator = plan.Preview, plan, coordinator
		return bound, true, nil
	}
	preview, err := promoter.Preview(ctx, checkpoint.PreviewRequest{
		CheckpointID: manifest.CheckpointID, ExpectedWorkerID: manifest.WorkerID, ExpectedProjectID: task.ProjectID,
		Resolutions: session.CheckpointResolutions(task, manifest, roots, choices),
	})
	if err != nil {
		return nil, true, err
	}
	bound.preview = preview
	return bound, true, nil
}

func assessCheckpointTask(ctx context.Context, svc *MergeService, chat ChatResults, task *api.WorkerTask, mergePaths []string, checkpointID string, choices map[string]checkpoint.ConflictResolution) (PromoteAssessment, bool, error) {
	var roots []projectroot.RootRef
	if svc != nil {
		roots = svc.taskRootRefs(ctx, task)
	}
	bound, ok, err := svc.buildBoundCheckpointPlan(ctx, chat, task, roots, checkpointID, choices)
	if err != nil || !ok {
		return PromoteAssessment{}, ok, err
	}
	out, err := assessBoundCheckpointTask(ctx, svc, chat.SessionID, task, mergePaths, bound)
	return out, true, err
}

func assessBoundCheckpointTask(ctx context.Context, svc *MergeService, sessionID string, task *api.WorkerTask, mergePaths []string, bound *boundCheckpointPlan) (PromoteAssessment, error) {
	var roots []projectroot.RootRef
	if svc != nil {
		roots = svc.taskRootRefs(ctx, task)
	}
	store, cpPreview := bound.store, bound.preview

	wanted := make(map[string]struct{}, len(mergePaths))
	for _, p := range mergePaths {
		wanted[p] = struct{}{}
	}
	promote := PromoteRootsForTask(task, roots)
	out := PromoteAssessment{
		checkpointID:      bound.manifest.CheckpointID,
		checkpointPreview: cpPreview,
		bound:             bound,
		primary:           make(map[string]promotePrimarySnapshot, len(mergePaths)),
	}
	for _, rel := range mergePaths {
		out.primary[rel] = readPromotePrimary(promote, task, rel)
	}
	planned := make(map[layeredfs.QualifiedPath]checkpoint.Content, len(cpPreview.PlannedChanges))
	for _, ch := range cpPreview.PlannedChanges {
		if ch.Action == checkpoint.ActionWriteRegular || ch.Action == checkpoint.ActionReplaceDirWithRegular {
			content := checkpoint.Content{Body: ch.MergedBytes, SHA256: ch.MergedSHA256, Large: ch.Source != nil, Source: ch.Source}
			if ch.MergedBytes == nil && ch.Source == nil {
				var err error
				if content, err = store.Content(ch.MergedSHA256, promoteConflictMaxFileBytes); err != nil {
					return PromoteAssessment{}, err
				}
			}
			planned[ch.Path] = content
		}
	}
	seen := make(map[string]bool, len(mergePaths))
	for _, ch := range cpPreview.PlannedChanges {
		rel := session.QualifyCheckpointPath(ch.Path, roots)
		if rel == "" {
			continue
		}
		if len(wanted) > 0 {
			if _, match := wanted[rel]; !match {
				continue
			}
		}
		seen[rel] = true
		out.CleanPaths = append(out.CleanPaths, rel)
		switch ch.Action {
		case checkpoint.ActionDelete:
			out.DeletedPaths = append(out.DeletedPaths, rel)
		case checkpoint.ActionWriteRegular, checkpoint.ActionReplaceDirWithRegular:
			out.MergeResults = append(out.MergeResults, PromoteMergeResult{Path: rel, Content: planned[ch.Path]})
		case checkpoint.ActionHardLink:
			if ch.HardLinkSource != nil {
				if content, has := planned[*ch.HardLinkSource]; has {
					out.MergeResults = append(out.MergeResults, PromoteMergeResult{Path: rel, Content: content})
				}
			}
		case checkpoint.ActionNoop, checkpoint.ActionMkdir, checkpoint.ActionReplaceWithDirectory, checkpoint.ActionSymlink:
		default:
			return PromoteAssessment{}, fmt.Errorf("promote preview: unknown checkpoint action %q for %s", ch.Action, rel)
		}
	}
	for _, conf := range cpPreview.Conflicts {
		rel := session.QualifyCheckpointPath(conf.Path, roots)
		if rel == "" {
			continue
		}
		if len(wanted) > 0 {
			if _, match := wanted[rel]; !match {
				continue
			}
		}
		seen[rel] = true
		primary, asked := out.primary[rel]
		if !asked {
			primary = readPromotePrimary(promote, task, rel)
			out.primary[rel] = primary
		}
		other := session.QualifyCheckpointPath(conf.Other, roots)
		if other == "" {
			other = conf.Other.Rel
		}
		out.Conflicts = append(out.Conflicts, convertCheckpointConflict(store, primary, conf, rel, other))
	}
	for _, rel := range mergePaths {
		if rel != "" && !seen[rel] {
			seen[rel] = true
			out.CleanPaths = append(out.CleanPaths, rel)
		}
	}
	if err := assessOverlaps(svc, ctx, sessionID, task, promote, &out, bound.includedAncestorJobIDs()); err != nil {
		return PromoteAssessment{}, err
	}
	return out, nil
}

func convertCheckpointConflict(store *checkpoint.Store, prim promotePrimarySnapshot, conf checkpoint.PromotionConflict, rel, other string) PromoteConflict {
	out := PromoteConflict{
		Path: rel, Reason: api.WorkerPromoteReasonThreeWayUnresolved,
		why: []conflictWhy{{Cause: conf.Cause, Other: other}},
	}
	if conf.AttributesOverlap {
		out.why = append(out.why, conflictWhy{Cause: checkpoint.CauseAttributesOverlap})
	}
	if conf.Kind == checkpoint.ConflictSharedTarget {
		out.Reason = api.WorkerPromoteReasonSharedTarget
	}
	// A deleted path, a folder and a link have no content digest.
	stored := func(sha string) sideVersion {
		if sha == "" {
			return sideVersion{}
		}
		content, err := store.Content(sha, promoteConflictMaxFileBytes)
		if err != nil {
			return sideVersion{exists: true}
		}
		return versionOf(content)
	}
	var base, project sideVersion
	if conf.TargetObservation.Kind == layeredfs.EntryRegular {
		project = sideVersion{exists: true}
		if !prim.unread {
			project = versionOf(prim.content)
		}
	}
	switch {
	case conf.Base.Kind == layeredfs.EntryRegular && conf.Base.SHA256 != "":
		base = stored(conf.Base.SHA256)
	case conf.Base.Kind != layeredfs.EntryAbsent:
		out.baseUnknown = true
	}
	out.show(base, project, stored(conf.WorkerFinal.SHA256))
	// The section of two added files is their whole text, so it is shown only where the text is.
	if out.Reason == api.WorkerPromoteReasonThreeWayUnresolved && (conf.Cause != checkpoint.CauseBothAdded || out.Primary != "") {
		out.Hunks = conflictSectionsToHunks(conf.Sections)
	}
	return out
}

func (s *MergeService) stackedPromotionRequest(chat ChatResults, task *api.WorkerTask, roots []projectroot.RootRef, manifest checkpoint.Manifest, promoter *checkpoint.Promoter, choices map[string]checkpoint.ConflictResolution) (*recovery.Coordinator, recovery.StackedPromotionRequest, error) {
	if s == nil || s.Workspace == nil {
		return nil, recovery.StackedPromotionRequest{}, fmt.Errorf("stacked promotion requires the recovery coordinator")
	}
	line, err := chat.Of(task.ID)
	if err != nil {
		return nil, recovery.StackedPromotionRequest{}, err
	}
	coordinator, err := s.Workspace.CheckpointCoordinator()
	if err != nil {
		return nil, recovery.StackedPromotionRequest{}, err
	}
	targetRoots, _, err := session.TargetRootsForTaskCheckpoint(task, roots, manifest)
	if err != nil {
		return nil, recovery.StackedPromotionRequest{}, err
	}
	return coordinator, recovery.StackedPromotionRequest{
		ChildCheckpointID: manifest.CheckpointID,
		TargetRoots:       targetRoots,
		Promoter:          promoter,
		Resolutions:       session.CheckpointResolutions(task, manifest, roots, choices),
		ImportGitRefs:     true,
		Unlanded:          line.Checkpoints,
	}, nil
}

func (s *MergeService) stackedPromotionPlan(ctx context.Context, chat ChatResults, task *api.WorkerTask, roots []projectroot.RootRef, manifest checkpoint.Manifest, promoter *checkpoint.Promoter, choices map[string]checkpoint.ConflictResolution) (*recovery.StackedPromotionPlan, *recovery.Coordinator, error) {
	coordinator, request, err := s.stackedPromotionRequest(chat, task, roots, manifest, promoter, choices)
	if err != nil {
		return nil, nil, err
	}
	plan, err := coordinator.ResolveStackedPromotionPlan(ctx, request)
	return plan, coordinator, err
}

// applyTaskCheckpoint joins a bound checkpoint preview (stacked or not) to its promotion transaction.
// It computes no new preview or stacked composition.
func applyTaskCheckpoint(ctx context.Context, tx *promoteTransaction, task *api.WorkerTask, roots []projectroot.RootRef, bound *boundCheckpointPlan) error {
	if task == nil {
		return nil
	}
	if bound == nil || bound.preview == nil {
		return errors.Join(checkpoint.ErrStalePreviewCheckpointChanged, tx.txn.Rollback(context.WithoutCancel(ctx)))
	}
	if bound.stacked == nil {
		targetRoots, _, err := session.TargetRootsForTaskCheckpoint(task, roots, bound.manifest)
		if err != nil {
			return errors.Join(err, tx.txn.Rollback(context.WithoutCancel(ctx)))
		}
		record, err := session.ApplyTaskCheckpoint(ctx, tx.txn, task, roots, bound.preview)
		if err != nil {
			return err
		}
		return tx.keepRepositories(ctx, bound, task, targetRoots, record)
	}
	if err := session.RevalidateTaskCheckpointPreview(ctx, task, roots, bound.preview); err != nil {
		return errors.Join(err, tx.txn.Rollback(context.WithoutCancel(ctx)))
	}
	targetRoots, _, err := session.TargetRootsForTaskCheckpoint(task, roots, bound.manifest)
	if err != nil {
		return errors.Join(err, tx.txn.Rollback(context.WithoutCancel(ctx)))
	}
	request := recovery.StackedPromotionRequest{
		ChildCheckpointID: bound.stacked.ChildCheckpointID,
		TargetRoots:       targetRoots,
		Promoter:          bound.promoter,
		Transaction:       tx.txn,
		Plan:              bound.stacked,
		ImportGitRefs:     true,
	}
	record, err := bound.coordinator.PromoteStackedCheckpoint(ctx, request)
	if err != nil {
		return err
	}
	tx.afterCommit = func() error { return bound.coordinator.SettleStackedPromotion(bound.stacked.ChildCheckpointID) }
	return tx.keepRepositories(ctx, bound, task, targetRoots, record)
}
