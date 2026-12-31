package worker

import (
	"context"
	"sync"

	"github.com/lycaon/lycaon/internal/keylock"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

// SessionRootsResolver resolves a chat session's current folders, including any worktree binding.
type SessionRootsResolver func(ctx context.Context, sessionID string) ([]projectroot.RootRef, error)

// BranchService prepares, retains, and reconstructs worker branch state.
type BranchService struct {
	store           *SQLStore
	changes         *jobChanges
	mu              sync.Mutex
	branchClaims    keylock.Group
	preparations    map[string]api.WorkspacePreparation
	workerWorkspace WorkerWorkspaceManager
	projects        ProjectStore
	sessionRoots    SessionRootsResolver
	baselines       *workspacebaseline.Store
	lanes           *WorkerLanes
	settledChecks   func(context.Context, *api.WorkerTask) (workercompletion.SourceRevision, []string, error)
}

// WorkspacePreparation returns a copy of this process's live progress for display.
func (b *BranchService) WorkspacePreparation(jobID string) *api.WorkspacePreparation {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	progress, ok := b.preparations[jobID]
	if !ok {
		return nil
	}
	return &progress
}

func (b *BranchService) decorateTask(task *api.WorkerTask) {
	task.WorkspacePreparation = b.WorkspacePreparation(task.ID)
}

func (b *BranchService) rootRefs(ctx context.Context, task *api.WorkerTask) []projectroot.RootRef {
	b.mu.Lock()
	projects := b.projects
	b.mu.Unlock()
	return TaskRootRefs(ctx, task, projects)
}

// SetSettledChecks binds the verification reader used before releasing the branch.
func (b *BranchService) SetSettledChecks(read func(context.Context, *api.WorkerTask) (workercompletion.SourceRevision, []string, error)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.settledChecks = read
}

// SetWorkerWorkspaceManager provisions write-worker branches on first use.
func (b *BranchService) SetWorkerWorkspaceManager(ws WorkerWorkspaceManager) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.workerWorkspace = ws
}

// workspaces is nil in a queue without worker workspaces.
func (b *BranchService) workspaces() WorkerWorkspaceManager {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.workerWorkspace
}

// SetWorkerLanes runs worker rounds' write jobs in their workers' lanes.
func (b *BranchService) SetWorkerLanes(lanes *WorkerLanes) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lanes = lanes
	if lanes != nil {
		lanes.lineage = b.Lineage
	}
	if b.lanes != nil && b.lanes.Lanes != nil && b.baselines != nil {
		b.lanes.Lanes.SetSnapshotter(b.baselines.CaptureTrunkSnapshot)
	}
}

// SetProjectStore loads project roots when provisioning worker sandboxes.
func (b *BranchService) SetProjectStore(store ProjectStore) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.projects = store
}

// SetSessionRootsResolver supplies a chat's resolved folders for unstarted jobs
// created before jobs recorded their own roots.
func (b *BranchService) SetSessionRootsResolver(fn SessionRootsResolver) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sessionRoots = fn
}

func (b *BranchService) SetBaselineStore(store *workspacebaseline.Store) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.baselines = store
	if b.lanes != nil && b.lanes.Lanes != nil && b.baselines != nil {
		b.lanes.Lanes.SetSnapshotter(b.baselines.CaptureTrunkSnapshot)
	}
}
