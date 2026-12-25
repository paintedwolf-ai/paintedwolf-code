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
	"github.com/lycaon/lycaon/internal/scan/obligation"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/pkg/api"
)

func (s *MergeService) registerReconcilePaths(sessionID string, assessment PromoteAssessment) {
	if s == nil || s.Reconcile == nil {
		return
	}
	var paths []string
	for _, c := range assessment.Conflicts {
		paths = append(paths, c.Path)
	}
	if len(paths) > 0 {
		s.Reconcile.SetMergeReconcilePaths(sessionID, paths)
	}
}

func (s *MergeService) recordPromoteOutput(sessionID, jobID string, out *api.WorkerMergeResult) {
	if s == nil || out == nil {
		return
	}
	if out.Status.IsAvailable() {
		s.reviews.replace(jobID, nil)
	}
	if s.Reconcile == nil {
		return
	}
	if rows := promotionstate.NormalizePromotePathStatusRows(out.PathStatus); len(rows) > 0 {
		s.Reconcile.RecordPromotePathStatus(sessionID, jobID, rows)
	}
	s.Reconcile.RecordOverlayPreviewSummary(sessionID, jobID, out)
	if out.Status.IsAvailable() {
		s.Reconcile.ClearPromotePathStatus(sessionID, jobID)
	}
}

func (s *MergeService) clearReconcilePaths(sessionID string) {
	if s == nil || s.Reconcile == nil {
		return
	}
	s.Reconcile.ClearMergeReconcilePaths(sessionID)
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
			path: path, original: append([]byte(nil), snapshot.content...),
			originalExists: snapshot.exists, originalMode: snapshot.mode,
		}
		if _, drop := deleted[path]; drop {
			plans = append(plans, plan)
			continue
		}
		result, ok := byPath[path]
		if !ok {
			continue
		}
		// A checkpoint holds the merged bytes themselves.
		target := []byte(result.Content)
		if assessment.checkpointID == "" {
			var err error
			if target, err = textfile.EncodeBounded(result.Content, result.Encoding, textfile.LimitsForRaw(promoteConflictMaxFileBytes)); err != nil {
				return nil, err
			}
		}
		plan.target = target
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
		p = strings.TrimSpace(p)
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

func (s *MergeService) rejectConflict(ctx context.Context, jobID string, assessment PromoteAssessment, spillPath string) error {
	conflictPaths := make([]string, 0, len(assessment.Conflicts))
	for _, c := range assessment.Conflicts {
		conflictPaths = append(conflictPaths, c.Path)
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
	if spillPath = strings.TrimSpace(spillPath); spillPath != "" {
		data["spill_path"] = spillPath
	}
	if overlap := overlayHandles(ctx, s.Names, allOverlapJobIDs(assessment)); len(overlap) > 0 {
		capped, _ := capHandleList(overlap)
		data["overlap_overlay_ids"] = capped
	}
	return s.reject(ctx, policycode.OverlayPromoteConflict, data)
}

type promoteFinishInput struct {
	sessionID    string
	task         *api.WorkerTask
	checkpointID string
	jobID        string
	out          *api.WorkerMergeResult
	// paths are what the landing was planned from. Applying records its earlier rounds as landed,
	// so composing the result again would name different ones.
	paths         []string
	resolved      []string
	dropped       []string
	landed        []string
	detail        string
	claim         *mergeApplyClaim
	facts         promotionSourceFacts
	childStatuses []MergeStatusUpdate
	// lease is given back once the promotion is committed, because the branch goes then.
	lease *BranchLease
}

func (s *MergeService) finishPromoteState(ctx context.Context, in promoteFinishInput) error {
	var fullAssessment PromoteAssessment
	if len(in.paths) > 0 {
		var err error
		if fullAssessment, err = s.assessMerge(ctx, in.sessionID, in.task, in.paths, in.checkpointID, nil); err != nil {
			return err
		}
	}
	remaining := remainingPromoteWork(fullAssessment, unionPromotePaths(in.resolved, in.dropped))
	in.out.Applied = append([]string(nil), in.resolved...)
	if err := fillMergeResult(ctx, in.out, remaining, promoteOutputOpts{Detail: in.detail, Dropped: in.dropped}); err != nil {
		return err
	}
	if mergeComplete(remaining) {
		return s.commitCompletedPromotion(ctx, in)
	}
	s.registerReconcilePaths(in.sessionID, remaining)
	if err := s.releaseMergeClaim(ctx, in.claim); err != nil {
		return fmt.Errorf("persist pending overlay: %w", err)
	}
	in.out.Status = api.WorkerMergeStatusPending
	return nil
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
	in.facts.stageDocuments(ctx)
	in.claim.stop()
	var carriedJobs []string
	commitCtx, cancel := promoteCleanupContext(ctx)
	err := s.Store.CommitPromotion(commitCtx, in.jobID, in.claim.token, PromotionCommit{
		Plan: plan, Recorder: s.SourceLedger, Documents: in.facts.documentWriter(),
		Records: in.facts.records, Changes: in.facts.changes, ChildStatuses: in.childStatuses,
		CarriedJobs: &carriedJobs,
	})
	cancel()
	if err != nil {
		return fmt.Errorf("commit merged overlay: %w", err)
	}
	postCtx := context.WithoutCancel(ctx)
	if len(carriedJobs) > 0 {
		in.out.CarriedJobIDs = carriedJobs
		in.out.CarriedResults = overlayHandles(postCtx, s.Names, carriedJobs)
	}
	in.facts.documents.release(postCtx, true)
	s.clearReconcilePaths(in.sessionID)
	in.lease.Release()
	s.finalizeMergedOverlay(postCtx, in.task, in.jobID, in.checkpointID, plan)
	if _, refreshErr := s.Lanes.Refresh(postCtx, in.task, s.taskRootRefs(postCtx, in.task)); refreshErr != nil {
		slog.WarnContext(postCtx, "lane refresh after promotion deferred", "job_id", in.jobID, "err", refreshErr)
		in.out.Error = refreshErr.Error()
	}
	in.out.Status = api.WorkerMergeStatusMerged
	observeCommittedPromotionWEA(in)
	return nil
}

func (s *MergeService) finalizeMergedOverlay(ctx context.Context, task *api.WorkerTask, jobID, checkpointID string, plan obligation.Plan) {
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
	if err := s.teardownBranch(ctx, task, checkpointID); err != nil {
		slog.WarnContext(ctx, "merged overlay cleanup deferred", "job_id", jobID, "err", err)
		return
	}
	cleanupCtx, cancel := promoteCleanupContext(ctx)
	err := s.Store.ClearWorkerWorkspace(cleanupCtx, jobID)
	cancel()
	if err != nil {
		slog.WarnContext(ctx, "merged overlay metadata cleanup deferred", "job_id", jobID, "err", err)
	}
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

func assessCheckpointTask(ctx context.Context, svc *MergeService, sessionID string, task *api.WorkerTask, mergePaths []string, checkpointID string, choices map[string]checkpoint.ConflictResolution) (PromoteAssessment, bool, error) {
	var roots []projectroot.RootRef
	if svc != nil {
		roots = svc.taskRootRefs(ctx, task)
	}
	store, manifest, promoter, ok, err := session.NewTaskCheckpointPromoter(task, roots, checkpointID)
	if err != nil || !ok {
		return PromoteAssessment{}, ok, err
	}
	cpPreview, err := taskCheckpointPreview(ctx, svc, task, roots, manifest, promoter, choices)
	if err != nil {
		return PromoteAssessment{}, true, err
	}

	wanted := make(map[string]struct{}, len(mergePaths))
	for _, p := range mergePaths {
		wanted[filepath.ToSlash(filepath.Clean(strings.TrimSpace(p)))] = struct{}{}
	}
	promote := PromoteRootsForTask(task, roots)
	out := PromoteAssessment{checkpointID: manifest.CheckpointID, checkpointPreview: cpPreview, primary: make(map[string]promotePrimarySnapshot, len(mergePaths))}
	for _, rel := range mergePaths {
		out.primary[rel] = readPromotePrimary(promote, task, rel)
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
			out.MergeResults = append(out.MergeResults, PromoteMergeResult{Path: rel, Content: string(ch.MergedBytes), Encoding: textfile.UTF8})
		case checkpoint.ActionNoop, checkpoint.ActionMkdir, checkpoint.ActionReplaceWithDirectory, checkpoint.ActionSymlink, checkpoint.ActionHardLink:
		default:
			return PromoteAssessment{}, false, fmt.Errorf("promote preview: unknown checkpoint action %q for %s", ch.Action, rel)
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
		}
		pc := convertCheckpointConflict(store, primary, conf, rel)
		if svc != nil {
			pc.OverlapJobIDs = svc.overlapJobsForPath(ctx, sessionID, rel, task.ID)
			out.OverlapJobIDs = idset.UnionSorted(out.OverlapJobIDs, pc.OverlapJobIDs)
		}
		out.Conflicts = append(out.Conflicts, pc)
	}
	for _, raw := range mergePaths {
		rel := filepath.ToSlash(filepath.Clean(strings.TrimSpace(raw)))
		if rel != "" && !seen[rel] {
			seen[rel] = true
			out.CleanPaths = append(out.CleanPaths, rel)
		}
	}
	enrichAssessmentPromoteOrders(ctx, svc, sessionID, task, &out)
	return out, true, nil
}

func convertCheckpointConflict(store *checkpoint.Store, prim promotePrimarySnapshot, conf checkpoint.PromotionConflict, rel string) PromoteConflict {
	out := PromoteConflict{
		Path: rel, Reason: api.WorkerPromoteReasonThreeWayUnresolved,
		Summary: []string{fmt.Sprintf("%s: %s", conf.Kind, conf.Message)},
	}
	shared := conf.Kind == checkpoint.ConflictSharedTarget
	if shared {
		out.Reason = api.WorkerPromoteReasonSharedTarget
	}
	var unread, tooLarge []string
	text := func(side string, body []byte, read bool) string {
		switch {
		case !read:
			unread = append(unread, side)
		case len(body) > promoteConflictMaxFileBytes:
			tooLarge = append(tooLarge, side)
		}
		return string(body)
	}
	stored := func(side, sha string) string {
		body, err := store.ReadBlob(sha)
		return text(side, body, err == nil)
	}
	project := conf.TargetObservation.Kind == layeredfs.EntryRegular
	if project {
		out.Primary = text("project", prim.content, !prim.unread)
	}
	// A deleted path, a folder and a link have no content digest.
	worker := conf.WorkerFinal.SHA256 != ""
	if worker {
		out.Branch = stored("worker", conf.WorkerFinal.SHA256)
	}
	switch {
	case conf.Base.Kind == layeredfs.EntryRegular && conf.Base.SHA256 != "":
		out.Base = stored("base", conf.Base.SHA256)
	case conf.Base.Kind != layeredfs.EntryAbsent:
		out.baseUnknown = true
	}
	if len(unread) > 0 {
		if !shared {
			out.Reason = promoteReasonUnreadable
		}
		out.Summary = append(out.Summary, "could not read: "+strings.Join(unread, ", "))
	}
	if len(tooLarge) > 0 {
		out.Summary = append(out.Summary, "too large to show: "+strings.Join(tooLarge, ", "))
	}
	if len(unread)+len(tooLarge) > 0 {
		out.Base, out.Primary, out.Branch = "", "", ""
		return out
	}
	out.comparable = project && worker && !out.baseUnknown && !shared
	return out
}

// taskCheckpointPreview previews what promoting a task's checkpoint with these choices would do. A
// stacked checkpoint is previewed as its composed chain: its own bases are its parent's content,
// not the target's.
func taskCheckpointPreview(ctx context.Context, svc *MergeService, task *api.WorkerTask, roots []projectroot.RootRef, manifest checkpoint.Manifest, promoter *checkpoint.Promoter, choices map[string]checkpoint.ConflictResolution) (*checkpoint.PromotionPreview, error) {
	if len(manifest.ParentCheckpoints) > 0 {
		plan, _, err := svc.stackedPromotionPlan(ctx, task, roots, manifest, promoter, choices)
		if err != nil {
			return nil, err
		}
		if plan.Preview != nil {
			plan.Preview.CheckpointID = manifest.CheckpointID
		}
		return plan.Preview, nil
	}
	preview, err := promoter.Preview(ctx, checkpoint.PreviewRequest{
		CheckpointID: manifest.CheckpointID, ExpectedWorkerID: manifest.WorkerID, ExpectedProjectID: task.ProjectID,
		Resolutions: session.CheckpointResolutions(task, manifest, roots, choices),
	})
	if err != nil {
		return nil, err
	}
	return preview, nil
}

func (s *MergeService) stackedPromotionRequest(task *api.WorkerTask, roots []projectroot.RootRef, manifest checkpoint.Manifest, promoter *checkpoint.Promoter, choices map[string]checkpoint.ConflictResolution) (*recovery.Coordinator, recovery.StackedPromotionRequest, error) {
	if s == nil || s.Workspace == nil {
		return nil, recovery.StackedPromotionRequest{}, fmt.Errorf("stacked promotion requires the recovery coordinator")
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
		CheckAncestorRejected: func(ctx context.Context, ancestor checkpoint.Manifest) error {
			return s.checkRejectedAncestor(ctx, task, ancestor)
		},
	}, nil
}

func (s *MergeService) checkRejectedAncestor(ctx context.Context, task *api.WorkerTask, ancestor checkpoint.Manifest) error {
	if s == nil || task == nil {
		return nil
	}
	if s.Store != nil {
		if ancJobID, rejected, err := s.Store.RejectedCheckpointAncestor(ctx, task.ParentSessionID, ancestor.CheckpointID); err != nil {
			return err
		} else if rejected {
			return s.rejectForParent(ctx, task.ID, ancJobID)
		}
	}
	if s.Queue != nil && strings.TrimSpace(ancestor.TaskID) != "" {
		if ancTask, ok := s.Queue.Get(ancestor.TaskID); ok && ancTask != nil {
			if ancTask.MergeStatus.IsRefused() {
				return s.rejectForParent(ctx, task.ID, ancTask.ID)
			}
		}
	}
	return nil
}

// rejectForParent names both results by handle, the form other calls accept.
func (s *MergeService) rejectForParent(ctx context.Context, jobID, parentJobID string) error {
	data := map[string]any{"job_id": jobID}
	if parent := overlayHandles(ctx, s.Names, []string{parentJobID}); len(parent) > 0 {
		data["base_overlay_id"] = parent[0]
	}
	return s.reject(ctx, policycode.OverlayPromoteParentRejected, data)
}

func (s *MergeService) stackedPromotionPlan(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef, manifest checkpoint.Manifest, promoter *checkpoint.Promoter, choices map[string]checkpoint.ConflictResolution) (*recovery.StackedPromotionPlan, *recovery.Coordinator, error) {
	coordinator, request, err := s.stackedPromotionRequest(task, roots, manifest, promoter, choices)
	if err != nil {
		return nil, nil, err
	}
	plan, err := coordinator.ResolveStackedPromotionPlan(ctx, request)
	return plan, coordinator, err
}

// applyTaskCheckpoint joins a task's checkpoint effects to its promotion transaction, stacked or not.
func applyTaskCheckpoint(ctx context.Context, s *MergeService, tx *promoteTransaction, task *api.WorkerTask, checkpointID string, choices map[string]checkpoint.ConflictResolution) error {
	if task == nil {
		return nil
	}
	var roots []projectroot.RootRef
	if s != nil {
		roots = s.taskRootRefs(ctx, task)
	}
	_, manifest, promoter, ok, err := session.NewTaskCheckpointPromoter(task, roots, checkpointID)
	if err != nil {
		return errors.Join(err, tx.txn.Rollback(context.WithoutCancel(ctx)))
	}
	if !ok || len(manifest.ParentCheckpoints) == 0 {
		return session.ApplyTaskCheckpoint(ctx, tx.txn, task, roots, checkpointID, choices)
	}
	coordinator, request, err := s.stackedPromotionRequest(task, roots, manifest, promoter, choices)
	if err != nil {
		return errors.Join(err, tx.txn.Rollback(context.WithoutCancel(ctx)))
	}
	request.Transaction = tx.txn
	if _, err := coordinator.PromoteStackedCheckpoint(ctx, request); err != nil {
		return err
	}
	tx.afterCommit = func() error { return coordinator.SettleStackedPromotion(manifest.CheckpointID) }
	return nil
}
