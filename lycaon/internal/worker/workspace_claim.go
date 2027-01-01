package worker

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

const workspacePreparationEmitInterval = 500 * time.Millisecond

// ErrWorkerBranchClaimFailed is returned when a write worker cannot get an isolated sandbox.
var ErrWorkerBranchClaimFailed = fmt.Errorf("worker branch claim failed")

// ErrWorkerBranchUnread marks a worker branch whose state could not be read.
var ErrWorkerBranchUnread = fmt.Errorf("worker branch unreadable")

var workerWorkspaceLog = observability.LazyComponent("worker_workspace")

// WorkerWorkspaceManager provisions isolated sandbox copies for write workers.
type WorkerWorkspaceManager interface {
	workerlane.BranchCreator
	CheckFolder(context.Context, string) error
	DiscardUnboundBranch(ctx context.Context, roots []projectroot.RootRef, activeID, jobID string, confirm func(context.Context) error) error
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
		return nil, fmt.Errorf("%w: %w", ErrWorkerBranchClaimFailed, err)
	}
	if !ok || task == nil {
		return nil, ErrWorkerBranchClaimFailed
	}
	if err := workerrecords.CheckInstructions(ctx, b.store.queries, task.WorkerRecordID); err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrWorkerBranchUnread, jobID, err)
	}
	if !api.PrerequisitesReady(task) {
		return nil, ErrWorkerPrerequisitesPending
	}
	kind := workerrecords.WorkspaceKindOf(task)
	if kind == api.WorkerWorkspaceKindUnreadable {
		return nil, fmt.Errorf("%w: %s: %w", ErrWorkerBranchClaimFailed, jobID, db.ErrDamaged)
	}
	if kind == api.WorkerWorkspaceKindProject {
		return task, nil
	}
	b.mu.Lock()
	lanes := b.lanes
	b.mu.Unlock()
	round, err := lanes.laneRound(ctx, task)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrWorkerBranchClaimFailed, err)
	}
	if strings.TrimSpace(task.WorkspaceRoot) != "" {
		if workspace.BranchHeld(task.WorkspaceRoot) {
			return nil, fmt.Errorf("%w: %w", ErrWorkerBranchClaimFailed, workspace.ErrBranchInUse)
		}
		if err := b.refillRecordedBranch(ctx, task); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrWorkerBranchClaimFailed, err)
		}
		return task, nil
	}
	claimCtx, stopPreparation := b.withWorkspacePreparation(ctx, task)
	defer stopPreparation()
	if err := b.provisionWorkerBranch(claimCtx, task, lanes, round); err != nil {
		return nil, err
	}
	stopPreparation()
	b.changes.board(ctx, *task, task.ProjectID)
	return task, nil
}

// refillRecordedBranch brings back the contents of an open write job's folder. A job outlives the
// mount that filled its folder, so a recorded folder alone does not show that the work is in it.
func (b *BranchService) refillRecordedBranch(ctx context.Context, task *api.WorkerTask) error {
	if task.Status.IsTerminal() || !task.EffectiveScope().IsWrite() {
		return nil
	}
	// What cannot be told here is refused by the folder check before the first use.
	if present, err := workspace.BranchTreePresent(task.WorkspaceRoot); err != nil || present {
		return nil
	}
	_, lease, _, err := b.EnsureWorkerBranch(ctx, task.ID)
	if err != nil {
		return err
	}
	lease.Release()
	return nil
}

// CheckFolder validates the installation's current placement before handing
// an already bound branch to a tool.
func (b *BranchService) CheckFolder(ctx context.Context, root string) error {
	b.mu.Lock()
	ws := b.workerWorkspace
	b.mu.Unlock()
	if ws == nil {
		return ErrWorkerBranchClaimFailed
	}
	return ws.CheckFolder(ctx, root)
}

func (b *BranchService) provisionWorkerBranch(ctx context.Context, task *api.WorkerTask, lanes *WorkerLanes, round *workerrecords.Round) error {
	kind := workerrecords.WorkspaceKindOf(task)
	if kind == api.WorkerWorkspaceKindUnreadable {
		return ErrWorkerBranchClaimFailed
	}
	if kind == api.WorkerWorkspaceKindProject {
		return nil
	}
	b.mu.Lock()
	ws, projects, sessionRoots, baselines := b.workerWorkspace, b.projects, b.sessionRoots, b.baselines
	b.mu.Unlock()
	if ws == nil || baselines == nil {
		return ErrWorkerBranchClaimFailed
	}
	roots := TaskRootRefs(ctx, task, projects)
	if len(task.WorkspaceRoots) == 0 && strings.TrimSpace(task.ParentSessionID) != "" && sessionRoots != nil {
		resolved, err := sessionRoots(ctx, task.ParentSessionID)
		if err != nil {
			return fmt.Errorf("%w: resolve chat workspace roots: %w", ErrWorkerBranchClaimFailed, err)
		}
		if len(resolved) == 0 {
			return fmt.Errorf("%w: chat %q has no resolved workspace roots", ErrWorkerBranchClaimFailed, task.ParentSessionID)
		}
		roots = projectroot.WithPrimary(resolved, task.WorkspaceRootID)
	}
	if len(roots) == 0 {
		return fmt.Errorf("%w: job %s names no usable folder", ErrWorkerBranchClaimFailed, task.ID)
	}
	if task.Scope != nil && len(task.Scope.Paths) > 0 {
		ctx = workspace.WithWorkspaceSelection(ctx, adapter.WorkspaceSelection{}, task.Scope.Paths...)
	}
	ctx = workspace.WithWorkspaceProject(ctx, task.ProjectID)
	if round != nil {
		root, err := lanes.prepare(ctx, task, roots, *round)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrWorkerBranchClaimFailed, err)
		}
		return b.bindWorkerBranch(ctx, task, &workspace.Binding{ID: task.ID, Root: root}, workspace.SandboxLayout{}, baselines, ws, false, nil)
	}
	parentCheckpoint, err := b.stackedParentCheckpoint(ctx, task, roots, ws)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrWorkerBranchClaimFailed, err)
	}
	prep := workerlane.Preparation{
		ViewID: task.ID, ProjectID: task.ProjectID, Roots: roots, ActiveRootID: strings.TrimSpace(task.WorkspaceRootID),
		Checkpoint: parentCheckpoint, Snapshot: baselines.CaptureTrunkSnapshot,
	}
	err = ws.DiscardUnboundBranch(ctx, roots, prep.ActiveRootID, task.ID, func(ctx context.Context) error {
		current, found, err := b.store.readTask(ctx, task.ID)
		if err != nil {
			return err
		}
		if !found || current.Status.IsTerminal() || current.WorkspaceRoot != "" || current.WorkspaceOverlayPath != "" || current.WorkspaceBaselinePath != "" {
			return workspace.ErrBranchInUse
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("%w: %w", ErrWorkerBranchClaimFailed, err)
	}
	err = prep.Publish(ctx, ws, ws.DestroyWorkerWorkspace, func(binding *workspace.Binding, layout workspace.SandboxLayout, snap *workspacebaseline.SourceSnapshot) error {
		return b.bindWorkerBranch(ctx, task, binding, layout, baselines, ws, true, snap)
	})
	if errors.Is(err, errRoundStartUnread) {
		return err
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrWorkerBranchClaimFailed, err)
	}
	return nil
}

// bindWorkerBranch records the branch a job runs in. A branch the job
// created is released if another claim recorded one first; a worker's lane
// outlives the job and is never released here.
func (b *BranchService) bindWorkerBranch(ctx context.Context, task *api.WorkerTask, binding *workspace.Binding, layout workspace.SandboxLayout, baselines *workspacebaseline.Store, ws WorkerWorkspaceManager, owned bool, snap *workspacebaseline.SourceSnapshot) error {
	if binding == nil || strings.TrimSpace(binding.Root) == "" {
		return ErrWorkerBranchClaimFailed
	}
	// A view captured by checkpoint keeps nothing here: hashing the tree is what claiming must not do.
	baselinePath := ""
	checkpoints, err := workspace.BranchUsesCheckpoints(binding.Root)
	if err != nil {
		return fmt.Errorf("%w: read worker folder: %w", ErrWorkerBranchClaimFailed, err)
	}
	if !checkpoints {
		if !owned {
			roots, err := workspace.BranchRootRefs(binding.Root)
			if err != nil {
				return fmt.Errorf("%w: lane roots: %w", ErrWorkerBranchClaimFailed, err)
			}
			layout = workspace.SandboxLayout{Roots: roots}
			loadedSnap, _, err := workspacebaseline.LoadBranchSourceSnapshot(binding.Root)
			if err != nil {
				return fmt.Errorf("%w: load branch snapshot: %w", ErrWorkerBranchClaimFailed, err)
			}
			snap = loadedSnap
		}
		baselinePath, err = baselines.CaptureWithSnapshot(ctx, task.ID, workspacebaseline.Branch(layout.Roots, binding.Root), snap)
		if err != nil {
			return fmt.Errorf("%w: snapshot workspace: %w", ErrWorkerBranchClaimFailed, err)
		}
		defer func() {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_ = baselines.Discard(cleanupCtx, baselinePath)
		}()
	}
	stateRoot, err := b.store.jobs.DataDir()
	if err != nil {
		return err
	}
	if checkpoints {
		// Before the job names the folder, so what a crash leaves in it always belongs to a round.
		if err := nameFolderRound(ws, binding.Root, task.ID); err != nil {
			return fmt.Errorf("%w: %w", ErrWorkerBranchClaimFailed, err)
		}
	}
	won, err := b.store.SetWorkerWorkspace(ctx, task.ID, binding.Root, baselinePath)
	if err != nil {
		return err
	}
	if !won {
		if !owned {
			binding = &workspace.Binding{}
		}
		if err := b.adoptExistingWorkerWorkspace(ctx, task, binding, ws); err != nil {
			return err
		}
	} else {
		task.WorkspaceStateRoot = stateRoot
		task.WorkspaceRoot = binding.Root
		task.WorkspaceBaselinePath = baselinePath
	}
	return nil
}

func nameFolderRound(ws WorkerWorkspaceManager, root, jobID string) error {
	coordinator, err := ws.CheckpointCoordinator()
	if err != nil {
		return err
	}
	return coordinator.SetActiveRound(recovery.WorkspaceID(workspace.BranchName(root)), recovery.RoundID(jobID))
}

// adoptExistingWorkerWorkspace takes the branch another claim recorded first and releases this one.
func (b *BranchService) adoptExistingWorkerWorkspace(ctx context.Context, task *api.WorkerTask, binding *workspace.Binding, ws WorkerWorkspaceManager) error {
	stored, ok, err := b.store.readTask(ctx, task.ID)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrWorkerBranchClaimFailed, err)
	}
	if !ok || stored == nil || strings.TrimSpace(stored.WorkspaceRoot) == "" {
		return ErrWorkerBranchClaimFailed
	}
	if binding.Root != "" && filepath.Clean(stored.WorkspaceRoot) != filepath.Clean(binding.Root) {
		if err := ws.DestroyWorkerWorkspace(context.WithoutCancel(ctx), binding); err != nil {
			workerWorkspaceLog.Warn("losing worker workspace left in custody", "job_id", task.ID, "error", err)
		}
	}
	task.WorkerFolders = stored.WorkerFolders
	return nil
}

func (b *BranchService) withWorkspacePreparation(ctx context.Context, task *api.WorkerTask) (context.Context, func()) {
	if workerrecords.WorkspaceKindOf(task) != api.WorkerWorkspaceKindOwnFolder {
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
		b.mu.Unlock()
	}
	return workspace.WithPreparationReporter(ctx, func(progress workspace.PreparationProgress) {
		reportMu.Lock()
		defer reportMu.Unlock()
		if stopped {
			return
		}
		preparation := api.WorkspacePreparation{
			Strategy:          api.WorkspaceProvisionStrategy(progress.Strategy),
			Stage:             progress.Stage,
			Files:             progress.Files,
			Bytes:             progress.Bytes,
			TotalBytes:        progress.TotalBytes,
			TotalEntries:      progress.TotalEntries,
			UnreadableEntries: progress.UnreadableEntries,
			NotClonableReason: progress.NotClonableReason,
		}
		now := time.Now()
		emit := progress.Stage != lastStage || now.Sub(lastEmit) >= workspacePreparationEmitInterval
		b.mu.Lock()
		b.preparations[task.ID] = preparation
		snapshot := *task
		b.mu.Unlock()
		if emit {
			lastEmit, lastStage = now, progress.Stage
			b.changes.board(context.WithoutCancel(ctx), snapshot, task.ProjectID)
		}
	}), stop
}

func (b *BranchService) decorateWorkspacePreparations(tasks []api.WorkerTask) {
	for i := range tasks {
		b.decorateTask(&tasks[i])
	}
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
	cleanup := context.WithoutCancel(ctx)
	gone, err := branchDisposal{store: b.store, workspaces: ws}.releaseBranch(cleanup, task.ID, true)
	if err != nil {
		if gone && isOnlyWriteLoss(err) {
			workerWorkspaceLog.Warn("worker workspace removed with lost writes", "job_id", task.ID, "error", err)
		} else {
			workerWorkspaceLog.Warn("worker workspace left in custody", "job_id", task.ID, "error", err)
		}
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
		return nil, nil, BranchEnsureReport{}, err
	}
	if !ok || task == nil {
		return nil, nil, BranchEnsureReport{}, fmt.Errorf("%w: job %q not found: %w", ErrWorkerBranchUnavailable, jobID, ErrWorkerBranchGone)
	}
	b.mu.Lock()
	ws := b.workerWorkspace
	b.mu.Unlock()
	stateRoot, err := b.store.jobs.DataDir()
	if err != nil {
		return nil, nil, BranchEnsureReport{}, err
	}
	lease, report, err := ensureWorkerBranch(ctx, stateRoot, task, ws)
	if err != nil {
		return nil, nil, BranchEnsureReport{}, err
	}
	return task, lease, report, nil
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
		if status.IsTerminal() && strings.TrimSpace(overlayID) == "" {
			if task, ok := b.store.getTask(ctx, row.ID); ok && task != nil {
				branchRoot = task.WorkspaceRoot
			}
		}
		out = append(out, BranchJob{
			ID: row.ID, ProjectID: row.ProjectID, Branch: workspace.BranchName(db.StringFromNull(row.WorkspaceRelpath)),
			Sealed: branchJobSealed(status, mergeStatus, overlayID, branchRoot),
		})
	}
	return out, nil
}
