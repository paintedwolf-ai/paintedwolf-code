package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"time"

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
	"github.com/lycaon/lycaon/internal/workspace"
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
	if out.Status == api.WorkerMergeStatusMerged || out.Status == api.WorkerMergeStatusAborted {
		s.reviews.replace(jobID, nil)
	}
	if s.Reconcile == nil {
		return
	}
	if rows := promotionstate.NormalizePromotePathStatusRows(out.PathStatus); len(rows) > 0 {
		s.Reconcile.RecordPromotePathStatus(sessionID, jobID, rows)
	}
	s.Reconcile.RecordOverlayPreviewSummary(sessionID, jobID, out)
	if out.Status == api.WorkerMergeStatusMerged || out.Status == api.WorkerMergeStatusAborted {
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
		if version := assessment.worker[path]; version.mode.IsDir() {
			if !snapshot.exists {
				plan.mkdir = version.mode
				plans = append(plans, plan)
			}
			continue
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
	tx            *promoteTransaction
	worker        map[string]promotionVersion
	roots         []projectroot.RootRef
	sessionID     string
	task          *api.WorkerTask
	inspection    session.OverlayInspection
	jobID         string
	out           *api.WorkerMergeResult
	resolved      []string
	dropped       []string
	landed        []string
	detail        string
	claim         *mergeApplyClaim
	facts         promotionSourceFacts
	childStatuses []MergeStatusUpdate
}

func (s *MergeService) finishPromoteState(ctx context.Context, in promoteFinishInput) error {
	roots, err := workspace.LoadBranchRoots(in.task.WorkspaceRoot)
	if err != nil {
		return err
	}
	if !slices.Equal(roots, in.roots) {
		return fmt.Errorf("worker %s project roots changed during promotion", in.jobID)
	}
	inspection, err := session.InspectOverlayChanges(ctx, in.task, roots, "")
	if err != nil {
		return err
	}
	if !inspection.SameCheckpoint(in.inspection) {
		return checkpoint.ErrStalePreviewCheckpointChanged
	}
	fullAssessment, err := s.assessMerge(ctx, in.sessionID, in.task, roots, inspection.Paths, inspection.CheckpointID, nil)
	if err != nil {
		return err
	}
	done := unionPromotePaths(in.resolved, in.dropped)
	if fullAssessment.checkpointID != inspection.CheckpointID {
		return checkpoint.ErrStalePreviewCheckpointChanged
	}
	if inspection.CheckpointID == "" {
		for _, path := range done {
			planned, known := in.worker[path]
			actual, present := fullAssessment.worker[path]
			if !known || !present || planned != actual {
				return fmt.Errorf("worker changed while promoting %q", path)
			}
		}
	}
	remaining := remainingPromoteWork(fullAssessment, done)
	in.out.Applied = append([]string(nil), in.resolved...)
	if err := fillMergeResult(ctx, in.out, remaining, promoteOutputOpts{Detail: in.detail, Dropped: in.dropped}); err != nil {
		return err
	}
	if mergeComplete(remaining) {
		return s.commitCompletedPromotion(ctx, in)
	}
	// The caller still owns the journal and the claim until rollback succeeds.
	return fmt.Errorf("promote plan incomplete after apply")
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
	for path, entry := range in.tx.kept {
		if in.tx.txn.HasPostimage(entry.place) {
			delete(in.tx.kept, path)
		}
	}
	if err := verifyPromoteOriginals(ctx, PromoteRootsForTask(in.task, in.roots), in.task, in.tx.kept); err != nil {
		return err
	}
	if err := in.tx.txn.VerifyPostimages(ctx, in.tx.preview); err != nil {
		return err
	}
	in.facts.stageDocuments(ctx)
	in.claim.stop()
	commitCtx, cancel := promoteCleanupContext(ctx)
	err := s.Store.CommitPromotion(commitCtx, in.jobID, in.claim.token, PromotionCommit{
		Plan: plan, Recorder: s.SourceLedger, Documents: in.facts.documentWriter(),
		Records: in.facts.records, Changes: in.facts.changes, ChildStatuses: in.childStatuses,
	})
	cancel()
	if err != nil {
		return fmt.Errorf("commit merged overlay: %w", err)
	}
	postCtx := context.WithoutCancel(ctx)
	in.facts.documents.release(postCtx, true)
	s.clearReconcilePaths(in.sessionID)
	s.finalizeMergedOverlay(postCtx, in.task, in.jobID, plan)
	if _, refreshErr := s.Lanes.Refresh(postCtx, in.task, in.roots); refreshErr != nil {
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
	if err := s.teardownBranch(ctx, task); err != nil {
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

func assessCheckpointTask(ctx context.Context, svc *MergeService, sessionID string, task *api.WorkerTask, roots []projectroot.RootRef, mergePaths []string, checkpointID string, choices map[string]checkpoint.ConflictResolution) (PromoteAssessment, bool, error) {

	store, manifest, promoter, ok, err := session.NewTaskCheckpointPromoter(task, roots, checkpointID)
	if err != nil || !ok {
		return PromoteAssessment{}, ok, err
	}
	cpPreview, err := taskCheckpointPreview(ctx, svc, task, roots, manifest, promoter, choices)
	if err != nil {
		return PromoteAssessment{}, true, err
	}

	promote := PromoteRootsForTask(task, roots)
	wanted := make(map[layeredfs.QualifiedPath]string, len(mergePaths))
	out := PromoteAssessment{checkpointID: manifest.CheckpointID, checkpointPreview: cpPreview, primary: make(map[string]promotePrimarySnapshot, len(mergePaths))}
	for _, rel := range mergePaths {
		id, err := promote.locateIdentity(task, rel)
		if err != nil {
			return PromoteAssessment{}, true, err
		}
		wanted[layeredfs.QualifiedPath{RootID: id.RootID, Rel: id.ScopeRel}] = rel
		out.primary[rel] = out.projectEntry(promote, task, id)
	}
	selected := func(q layeredfs.QualifiedPath) string {
		if len(wanted) == 0 {
			return session.QualifyCheckpointPath(q, roots)
		}
		return wanted[q]
	}
	seen := make(map[string]bool, len(mergePaths))
	for _, ch := range cpPreview.PlannedChanges {
		rel := selected(ch.Path)
		if rel == "" {
			continue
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
		rel := selected(conf.Path)
		if rel == "" {
			continue
		}
		seen[rel] = true
		primary, asked := out.primary[rel]
		if !asked {
			primary = readPromotePrimary(promote, task, rel)
		}
		pc := convertCheckpointConflict(store, primary, conf, rel)
		out.Conflicts = append(out.Conflicts, pc)
	}
	for _, rel := range mergePaths {
		if rel != "" && !seen[rel] {
			seen[rel] = true
			out.CleanPaths = append(out.CleanPaths, rel)
		}
	}
	if err := enrichAssessmentPromoteOrders(ctx, svc, sessionID, task, promote, &out, nil, nil); err != nil {
		return PromoteAssessment{}, true, err
	}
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
	}, nil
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
func applyTaskCheckpoint(ctx context.Context, s *MergeService, tx *promoteTransaction, task *api.WorkerTask, roots []projectroot.RootRef, checkpointID string, choices map[string]checkpoint.ConflictResolution) error {
	if task == nil {
		return nil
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
