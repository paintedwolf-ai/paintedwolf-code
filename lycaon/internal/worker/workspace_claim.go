package worker

import (
	"context"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/workerops"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

const workspacePreparationEmitInterval = 500 * time.Millisecond

// ErrWorkerBranchClaimFailed is returned when a write worker cannot get an isolated sandbox.
var ErrWorkerBranchClaimFailed = fmt.Errorf("worker branch claim failed")

var workerWorkspaceLog = observability.LazyComponent("worker_workspace")

// WorkerWorkspaceManager provisions isolated sandbox copies for write workers.
type WorkerWorkspaceManager interface {
	CreateWorkerBranch(ctx context.Context, roots []projectroot.RootRef, activeRootID, jobID string) (*workspace.Binding, workspace.SandboxLayout, error)
	CreateStackedWorkerBranch(ctx context.Context, roots []projectroot.RootRef, activeRootID, jobID, parentCheckpointID string) (*workspace.Binding, workspace.SandboxLayout, error)
	PublishSealedOverlayCheckpoint(ctx context.Context, sealed workspace.SealedOverlay) (string, error)
	CheckpointCoordinator() (*recovery.Coordinator, error)
	RebuildWorkerWorkspace(ctx context.Context, branchRoot string, restore func(ctx context.Context, layout workspace.SandboxLayout, branchRoot string) error) (workspace.SandboxLayout, error)
	DestroyWorkerWorkspace(ctx context.Context, binding *workspace.Binding) error
}

// ProjectStore loads project metadata for worker sandbox provisioning.
type ProjectStore interface {
	Get(ctx context.Context, projectID string) (*project.Project, error)
}

func (b *BranchService) ClaimWorkerBranch(ctx context.Context, jobID string) (*api.WorkerTask, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return nil, ErrWorkerBranchClaimFailed
	}
	release, err := b.branchClaims.Acquire(ctx, jobID)
	if err != nil {
		return nil, err
	}
	defer release()
	task, ok, err := b.store.readTask(ctx, jobID)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrWorkerBranchUnread, jobID, err)
	}
	if !ok || task == nil {
		return nil, ErrWorkerBranchClaimFailed
	}
	if pending, err := workerops.PrerequisitePending(ctx, b.store.queries.LatestRoundJobForJob, b.store.readTask, *task); err != nil {
		return nil, err
	} else if pending {
		return nil, ErrWorkerPrerequisitesPending
	}
	unclaimed := strings.TrimSpace(task.WorkspaceRoot) == ""
	if unclaimed && !task.EffectiveScope().IsWrite() {
		reviewer, err := b.ReviewsWorker(ctx, task)
		if err != nil {
			return nil, err
		}
		if !reviewer {
			return task, nil
		}
	}
	claimCtx, stopPreparation := b.withWorkspacePreparation(ctx, task)
	defer stopPreparation()
	if err := b.provisionWorkerBranch(claimCtx, task); err != nil {
		return nil, err
	}
	if err := b.restoreClaimedTree(claimCtx, task); err != nil {
		return nil, err
	}
	if task.EffectiveScope().IsWrite() {
		if err := session.ClearWorkspaceCheckpointMark(task); err != nil {
			return nil, branchClaimError(err)
		}
	}
	stopPreparation()
	if unclaimed {
		b.changes.board(ctx, *task)
	}
	return task, nil
}

// restoreClaimedTree gives a round the newest files of its workspace. A tree that was lost is rebuilt from
// its last checkpoint: a restart, a stop that released the view, or retention loses it.
func (b *BranchService) restoreClaimedTree(ctx context.Context, task *api.WorkerTask) error {
	b.mu.Lock()
	ws := b.workerWorkspace
	b.mu.Unlock()
	lease, _, err := ensureBranchTree(ctx, task, ws)
	if err != nil {
		return branchClaimError(err)
	}
	lease.Release()
	return nil
}

// ReviewsWorker reports a read job that reviews a sealed result: it runs in
// a view of that result, prepared like a lane.
func (b *BranchService) ReviewsWorker(ctx context.Context, task *api.WorkerTask) (bool, error) {
	b.mu.Lock()
	lanes := b.lanes
	b.mu.Unlock()
	return lanes.Reviews(ctx, task)
}

func (b *BranchService) holdsLane(ctx context.Context, task *api.WorkerTask) (bool, error) {
	b.mu.Lock()
	lanes := b.lanes
	b.mu.Unlock()
	return lanes.Holds(ctx, task)
}

// branchRefusals are the stated reasons why a job cannot have a branch.
var branchRefusals = []error{
	ErrStackedBaseUnavailable, ErrWorkerBranchGone,
	workerlane.ErrHeld, workerlane.ErrNotPrepared, workerlane.ErrClosed,
	workerlane.ErrResultUnsettled, workerlane.ErrHandleStale,
	workerrecords.ErrWorkerNotFound, workerrecords.ErrResultNotFound, workerrecords.ErrRoundNotFound,
}

func branchRefused(err error) bool {
	if errors.Is(err, ErrWorkerBranchUnread) || errors.Is(err, recovery.ErrCheckpointUnread) {
		return false
	}
	return workspace.PreparationRefused(err) ||
		slices.ContainsFunc(branchRefusals, func(refusal error) bool { return errors.Is(err, refusal) })
}

// branchClaimError refuses a claim for good only when the error states why. Any other error is a
// question without an answer, which the next attempt asks again.
func branchClaimError(err error) error {
	if branchRefused(err) {
		return fmt.Errorf("%w: %w", ErrWorkerBranchClaimFailed, err)
	}
	if errors.Is(err, ErrWorkerBranchUnread) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrWorkerBranchUnread, err)
}

func (b *BranchService) provisionWorkerBranch(ctx context.Context, task *api.WorkerTask) error {
	if task == nil || strings.TrimSpace(task.WorkspaceRoot) != "" {
		return nil
	}
	reviewer, err := b.ReviewsWorker(ctx, task)
	if err != nil {
		return err
	}
	if !task.EffectiveScope().IsWrite() && !reviewer {
		return nil
	}
	b.mu.Lock()
	ws, projects, baselines, lanes := b.workerWorkspace, b.projects, b.baselines, b.lanes
	b.mu.Unlock()
	if ws == nil || baselines == nil {
		return ErrWorkerBranchClaimFailed
	}
	roots := TaskRootRefs(ctx, task, projects)
	if len(roots) == 0 {
		return ErrWorkerBranchClaimFailed
	}
	if task.Scope != nil && len(task.Scope.Paths) > 0 {
		ctx = workspace.WithWorkspaceSelection(ctx, adapter.WorkspaceSelection{}, task.Scope.Paths...)
	}
	ctx = workspace.WithWorkspaceProject(ctx, task.ProjectID)
	if lanes != nil {
		root, ok, err := lanes.Prepare(ctx, task, roots)
		if err != nil {
			return branchClaimError(err)
		}
		if ok {
			if err := b.KeepEndedChanges(ctx, root); err != nil {
				workerWorkspaceLog.Warn("an earlier round's changes stay in the worker's workspace", "job_id", task.ID, "workspace", root, "error", err)
			}
			return b.bindWorkerBranch(ctx, task, &workspace.Binding{ID: task.ID, Root: root}, workspace.SandboxLayout{}, baselines, ws, false)
		}
	}
	if reviewer {
		// A reviewer has no view but its subject's.
		return fmt.Errorf("%w: review view unavailable", ErrWorkerBranchClaimFailed)
	}
	parentCheckpoint, err := stackedParentCheckpoint(ctx, task, roots, b.store.readTask, ws)
	if err != nil {
		return branchClaimError(err)
	}
	activeID := strings.TrimSpace(task.WorkspaceRootID)
	binding, layout, err := createTaskBranch(ctx, ws, roots, activeID, task.ID, parentCheckpoint)
	if err != nil {
		return branchClaimError(err)
	}
	if binding == nil || strings.TrimSpace(binding.Root) == "" {
		return ErrWorkerBranchClaimFailed
	}
	return b.bindWorkerBranch(ctx, task, binding, layout, baselines, ws, true)
}

// bindWorkerBranch records the branch a job runs in. A branch the job
// created is released if another claim recorded one first; a worker's lane
// outlives the job and is never released here.
func (b *BranchService) bindWorkerBranch(ctx context.Context, task *api.WorkerTask, binding *workspace.Binding, layout workspace.SandboxLayout, baselines *workspacebaseline.Store, ws WorkerWorkspaceManager, owned bool) error {
	if binding == nil || strings.TrimSpace(binding.Root) == "" {
		return ErrWorkerBranchClaimFailed
	}
	// A view captured by checkpoint keeps nothing here: hashing the tree is what claiming must not do.
	baselinePath := ""
	uses, err := workspace.BranchUsesCheckpoints(binding.Root)
	if err != nil {
		return fmt.Errorf("%w: branch record: %w", ErrWorkerBranchClaimFailed, err)
	}
	if !uses {
		if !owned {
			roots, err := workspace.BranchRootRefs(binding.Root)
			if err != nil {
				return branchClaimError(fmt.Errorf("lane roots: %w", err))
			}
			layout = workspace.SandboxLayout{Roots: roots}
		}
		var err error
		baselinePath, err = baselines.Capture(ctx, task.ID, workspacebaseline.Branch(layout.Roots, binding.Root))
		if err != nil {
			return branchClaimError(fmt.Errorf("snapshot workspace: %w", err))
		}
		defer func() {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_ = baselines.Discard(cleanupCtx, baselinePath)
		}()
	}
	won, err := b.store.SetWorkerWorkspace(ctx, task.ID, binding.Root, baselinePath)
	if err != nil {
		return err
	}
	if !won {
		if !owned {
			binding = &workspace.Binding{ID: task.ID}
		}
		if err := b.adoptExistingWorkerWorkspace(ctx, task, binding, ws); err != nil {
			return err
		}
	} else {
		task.WorkspaceRoot, task.WorkspaceBaselinePath = binding.Root, baselinePath
	}
	return nil
}

// adoptExistingWorkerWorkspace takes the branch another claim recorded first and releases this one.
func (b *BranchService) adoptExistingWorkerWorkspace(ctx context.Context, task *api.WorkerTask, binding *workspace.Binding, ws WorkerWorkspaceManager) error {
	stored, ok, err := b.store.readTask(ctx, task.ID)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrWorkerBranchUnread, task.ID, err)
	}
	if !ok || stored == nil || strings.TrimSpace(stored.WorkspaceRoot) == "" {
		return ErrWorkerBranchClaimFailed
	}
	if filepath.Clean(stored.WorkspaceRoot) != filepath.Clean(binding.Root) {
		if err := ws.DestroyWorkerWorkspace(context.WithoutCancel(ctx), binding); err != nil {
			workerWorkspaceLog.Warn("losing worker workspace left in custody", "job_id", task.ID, "error", err)
		}
	}
	task.WorkspaceRoot, task.WorkspaceBaselinePath = stored.WorkspaceRoot, stored.WorkspaceBaselinePath
	return nil
}

func (b *BranchService) withWorkspacePreparation(ctx context.Context, task *api.WorkerTask) (context.Context, func()) {
	if task == nil || !task.EffectiveScope().IsWrite() {
		return ctx, func() {}
	}
	var reportMu sync.Mutex
	var lastEmit time.Time
	lastStage := ""
	stopped := false
	stop := func() {
		reportMu.Lock()
		defer reportMu.Unlock()
		if stopped {
			return
		}
		stopped = true
		b.mu.Lock()
		delete(b.preparations, task.ID)
		task.WorkspacePreparation = nil
		b.mu.Unlock()
	}
	return workspace.WithPreparationReporter(ctx, func(progress workspace.PreparationProgress) {
		reportMu.Lock()
		defer reportMu.Unlock()
		if stopped {
			return
		}
		preparation := &api.WorkspacePreparation{
			Strategy:          api.WorkspaceProvisionStrategy(progress.Strategy),
			Stage:             progress.Stage,
			Files:             progress.Files,
			Bytes:             progress.Bytes,
			TotalBytes:        progress.TotalBytes,
			TotalEntries:      progress.TotalEntries,
			UnreadableEntries: progress.UnreadableEntries,
			NotClonableReason: api.WorkspaceNotClonableReason(progress.NotClonableReason),
		}
		now := time.Now()
		emit := progress.Stage != lastStage || now.Sub(lastEmit) >= workspacePreparationEmitInterval
		b.mu.Lock()
		b.preparations[task.ID], task.WorkspacePreparation = preparation, preparation
		snapshot := *task
		b.mu.Unlock()
		if emit {
			lastEmit, lastStage = now, progress.Stage
			b.changes.board(context.WithoutCancel(ctx), snapshot)
		}
	}), stop
}

func (b *BranchService) decorateWorkspacePreparations(tasks []api.WorkerTask) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range tasks {
		tasks[i].WorkspacePreparation = b.preparations[tasks[i].ID]
	}
}

// overlayDivergesFromProject checks the full branch against the project. A branch that cannot be compared
// may diverge.
func (b *BranchService) overlayDivergesFromProject(ctx context.Context, task *api.WorkerTask) bool {
	if task == nil || !task.EffectiveScope().IsWrite() {
		return false
	}
	b.mu.Lock()
	projects := b.projects
	b.mu.Unlock()
	paths, err := session.OverlayWorkspaceDivergencePaths(ctx, task, TaskRootRefs(ctx, task, projects))
	return err != nil || len(paths) > 0
}

func (b *BranchService) destroyWorkerWorkspace(ctx context.Context, task *api.WorkerTask) {
	if task == nil || strings.TrimSpace(task.WorkspaceRoot) == "" {
		return
	}
	b.mu.Lock()
	ws := b.workerWorkspace
	b.mu.Unlock()
	if ws == nil {
		return
	}
	held, err := b.holdsLane(ctx, task)
	if err != nil {
		workerWorkspaceLog.Warn("worker workspace left in custody", "job_id", task.ID, "error", err)
		return
	}
	if held {
		return
	}
	if err := session.ClearWorkspaceCheckpointMark(task); err != nil {
		workerWorkspaceLog.Warn("failed to clear workspace checkpoint mark before destroy", "job_id", task.ID, "error", err)
	}
	if err := ws.DestroyWorkerWorkspace(context.WithoutCancel(ctx), &workspace.Binding{ID: task.ID, Root: task.WorkspaceRoot, Removal: b.endedRoundGrounds(task.ID)}); err != nil {
		workerWorkspaceLog.Warn("worker workspace left in custody", "job_id", task.ID, "error", err)
	}
}

// endedRoundGrounds reads an ended round again when its workspace is about to go: another claim may
// have started it since.
func (b *BranchService) endedRoundGrounds(jobID string) func(context.Context) (workspace.RemovalGrounds, error) {
	return func(ctx context.Context) (workspace.RemovalGrounds, error) {
		task, ok, err := b.store.readTask(ctx, jobID)
		if err != nil || !ok {
			return workspace.RemovalGrounds{Unsealed: UnsealedBaselineOf(nil)}, err
		}
		held, err := b.holdsLane(ctx, task)
		return workspace.RemovalGrounds{InUse: held || !task.Status.IsTerminal(), Unsealed: UnsealedBaselineOf(task)}, err
	}
}

// UnsealedBaselineOf names the base of an ended round's tree, or nil when an overlay holds what the round
// changed. A branch without a job has no base that anything names. Only a tree of an earlier format, or one
// whose record is gone, needs it.
func UnsealedBaselineOf(task *api.WorkerTask) *workspace.UnsealedBaseline {
	if task == nil {
		return &workspace.UnsealedBaseline{}
	}
	if strings.TrimSpace(task.WorkspaceOverlayPath) != "" {
		return nil
	}
	return &workspace.UnsealedBaseline{
		Path:    strings.TrimSpace(task.WorkspaceBaselinePath),
		Primary: projectroot.RootRef{ID: task.WorkspaceRootID, Path: task.WorkspacePath, IsPrimary: true},
	}
}

// captureOverlay seals a completing write worker's changes so its branch tree
// can be reclaimed and rebuilt while the overlay waits for review.
func (b *BranchService) captureOverlay(ctx context.Context, task *api.WorkerTask) (string, error) {
	b.mu.Lock()
	baselines, projects := b.baselines, b.projects
	b.mu.Unlock()
	if baselines == nil {
		return "", fmt.Errorf("worker %s: overlay capture requires a baseline store", task.ID)
	}
	captured, err := baselines.CaptureOverlay(ctx, task.ID, task.WorkspaceBaselinePath, TaskRootRefs(ctx, task, projects), task.WorkspaceRoot)
	if err != nil {
		return "", fmt.Errorf("worker %s: capture overlay: %w", task.ID, err)
	}
	workerWorkspaceLog.Info("sealed write overlay", "job_id", task.ID, "changed", captured.Changed, "deleted", captured.Deleted)
	return captured.Path, nil
}

// discardOverlay drops a capture the completion did not publish.
func (b *BranchService) discardOverlay(ctx context.Context, overlayPath string) {
	if overlayPath == "" {
		return
	}
	b.mu.Lock()
	baselines := b.baselines
	b.mu.Unlock()
	if baselines != nil {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = baselines.Discard(cleanupCtx, overlayPath)
	}
}

// EnsureWorkerBranch hands back the job's branch tree, rebuilding it first
// when retention reclaimed it.
func (b *BranchService) EnsureWorkerBranch(ctx context.Context, jobID string) (*api.WorkerTask, *BranchLease, BranchEnsureReport, error) {
	task, ok, err := b.store.readTask(ctx, strings.TrimSpace(jobID))
	if err != nil {
		return nil, nil, BranchEnsureReport{}, fmt.Errorf("%w: %s: %w", ErrWorkerBranchUnread, jobID, err)
	}
	if !ok || task == nil {
		return nil, nil, BranchEnsureReport{}, fmt.Errorf("%w: job %q not found: %w", ErrWorkerBranchUnavailable, jobID, ErrWorkerBranchGone)
	}
	b.mu.Lock()
	ws := b.workerWorkspace
	b.mu.Unlock()
	lease, report, err := ensureWorkerBranch(ctx, task, ws)
	if err != nil {
		return nil, nil, BranchEnsureReport{}, err
	}
	return task, lease, report, nil
}

func createTaskBranch(ctx context.Context, ws WorkerWorkspaceManager, roots []projectroot.RootRef, activeID, jobID, parentCheckpoint string) (*workspace.Binding, workspace.SandboxLayout, error) {
	if parentCheckpoint == "" {
		return ws.CreateWorkerBranch(ctx, roots, activeID, jobID)
	}
	return ws.CreateStackedWorkerBranch(ctx, roots, activeID, jobID, parentCheckpoint)
}

// ListBranchJobs reports every job that still names a branch tree.
func (b *BranchService) ListBranchJobs(ctx context.Context) ([]BranchJob, error) {
	rows, err := b.store.queries.ListWorkerJobsForBranchRetention(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]BranchJob, 0, len(rows))
	for _, row := range rows {
		status := api.WorkerStatus(row.Status)
		mergeStatus := api.WorkerMergeStatus(db.StringFromNull(row.MergeStatus))
		overlayID := db.StringFromNull(row.WorkspaceOverlayID)
		var branchRoot string
		if mergeStatus.IsInFlight() && status.IsTerminal() && strings.TrimSpace(overlayID) == "" {
			if task, ok := b.store.getTask(ctx, row.ID); ok && task != nil {
				branchRoot = task.WorkspaceRoot
			}
		}
		out = append(out, BranchJob{
			ID: row.ID, ProjectID: row.ProjectID, Branch: branchName(db.StringFromNull(row.WorkspaceRelpath)),
			Sealed: branchJobSealed(status, mergeStatus, overlayID, branchRoot),
		})
	}
	return out, nil
}

// branchName is the directory a branch root names, or "" for none.
func branchName(root string) string {
	if root = strings.TrimSpace(root); root == "" {
		return ""
	}
	return filepath.Base(filepath.Clean(root))
}
