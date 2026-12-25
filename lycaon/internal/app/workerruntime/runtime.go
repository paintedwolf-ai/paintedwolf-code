package workerruntime

import (
	"context"
	"errors"
	"log/slog"

	"github.com/lycaon/lycaon/internal/branchgen"
	"github.com/lycaon/lycaon/internal/branchretention"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/repoinfo"
	"github.com/lycaon/lycaon/internal/session/workerresults"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workercontext"
	"github.com/lycaon/lycaon/internal/workerplan"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workertopology"
	"github.com/lycaon/lycaon/internal/workspace"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Runtime manages worker queues, records, executors, cancellations, and workspaces.
type Runtime struct {
	Queue           *worker.SQLQueue
	Tasks           *worker.TaskReads
	Investigations  workerresults.InvestigationAssignments
	Promotions      *worker.PromotionStore
	Executor        *worker.LocalWorkerExecutor
	Cancel          *worker.CancelService
	Outcomes        *worker.OutcomeDelivery
	Workspace       *workspace.Manager
	Incarnations    *branchgen.Registry
	Recovery        *recovery.Coordinator
	InjectRenderer  *prompts.InjectRenderer
	PlaybookMatcher *prompts.PlaybookMatcher
	ContextLoader   *workercontext.CompositeWorkerContext
	BranchRoot      string
	Records         *workerrecords.Store
	Plan            *workerplan.Service
	Topology        *workertopology.Runtime
	// LaneRoots lists every open worker's current lane, which branch
	// reconciliation keeps.
	LaneRoots func(context.Context) ([]string, error)
	deps      Dependencies
}

// SetRepoProvider binds the repo provider to the worker context loader.
func (r *Runtime) SetRepoProvider(p repoinfo.Provider) {
	if r.ContextLoader != nil {
		r.ContextLoader.Repo = p
	}
}

// SetDependencies binds dependencies for the worker runtime.
func (r *Runtime) SetDependencies(deps Dependencies) {
	r.deps = deps
}

// New initializes the worker queue, worker records, and topology services.
func New(database *db.Store, outbox *eventoutbox.Outbox, workersCfg worker.WorkersConfig) *Runtime {
	services := worker.NewSQLServices(database, workersCfg.Poller.MaxConcurrency)
	queue := services.Queue
	if outbox != nil {
		queue.SetEventOutbox(outbox)
	}
	queue.SetWorkersConfig(workersCfg)
	records := workerrecords.New(database)
	return &Runtime{
		Queue:          queue,
		Tasks:          services.Tasks,
		Investigations: services.Investigations,
		Promotions:     services.Promotions,
		Records:        records,
		Topology:       workertopology.New(records, queue, services.Tasks),
	}
}

// BranchRetentionDeps binds sweep parameters to this engine's branch root and queue.
func (r *Runtime) BranchRetentionDeps() branchretention.Deps {
	return branchretention.Deps{
		BranchRoot: r.BranchRoot,
		Jobs: func(ctx context.Context) (map[string]branchretention.JobState, error) {
			jobs, err := r.Queue.Branches.ListBranchJobs(ctx)
			if err != nil {
				return nil, err
			}
			out := make(map[string]branchretention.JobState, len(jobs))
			for _, job := range jobs {
				out[job.ID] = branchretention.JobState{Sealed: job.Sealed}
			}
			return out, nil
		},
		Evict: r.Queue.Branches.EvictBranch,
	}
}

// SandboxSettler settles a worker's runtime and keeps its work before any path deletes its sandbox.
func (r *Runtime) SandboxSettler() workspace.SandboxSettler {
	if r.Workspace == nil {
		return nil
	}
	return func(ctx context.Context, hold *workspace.BranchHold) (workspace.RemovalConsent, error) {
		task, _, err := r.Tasks.ReadTask(ctx, hold.JobID())
		if err != nil {
			return workspace.RemovalConsent{}, err
		}
		return r.Workspace.SettleForRemoval(ctx, hold, worker.UnsealedBaselineOf(task))
	}
}

// RegisterPlanTools registers coordinator blueprint planning tools.
func (r *Runtime) RegisterPlanTools(reg *tools.DefaultRegistry) error {
	return workerplan.RegisterPlanFromBlueprintTool(reg, r.Plan)
}

// RecoverWorkerViews runs once at engine startup, before the poller can claim. Collection runs
// here too, because no publisher can be mid-capture yet; a failure is reported, not fatal.
func (r *Runtime) RecoverWorkerViews(ctx context.Context) error {
	if r.Recovery == nil || r.Queue == nil {
		return nil
	}
	err := worker.SettleWorkerViewsAtStartup(ctx, r.Queue, r.Tasks, r.Queue.Branches, r.Workspace)
	if _, gcErr := r.Recovery.CollectGarbage(ctx); gcErr != nil {
		slog.WarnContext(ctx, "collect retained worker checkpoints", "err", gcErr)
	}
	r.reportLocalDataInventory(ctx)
	return err
}

// reportLocalDataInventory states what startup found in each local-data bucket.
func (r *Runtime) reportLocalDataInventory(ctx context.Context) {
	inventory, err := workspace.BuildLocalDataInventory(ctx, r.BranchRoot, r.Recovery)
	if err != nil {
		slog.WarnContext(ctx, "build worker local data inventory", "err", err)
		return
	}
	bytesByBucket := make(map[recovery.InventoryBucket]int64, 3)
	for _, entry := range inventory.Entries {
		bytesByBucket[entry.Bucket] += entry.Bytes
	}
	slog.InfoContext(ctx, "worker local data",
		"retained_results_bytes", bytesByBucket[recovery.BucketRetainedWorkerResults],
		"interrupted_bytes", bytesByBucket[recovery.BucketInterruptedWorkingData],
		"disposable_bytes", bytesByBucket[recovery.BucketDisposableRuntimeCache])
}

// ReconcileWorkerSandboxes preserves durable job references even when their captured root is detached.
func (r *Runtime) ReconcileWorkerSandboxes(ctx context.Context, roots []string) (int, error) {
	if r.BranchRoot == "" || r.Queue == nil {
		return 0, nil
	}
	loadRetainedJobs := func(c context.Context) (map[string]struct{}, error) {
		jobs, err := r.Queue.Branches.ListBranchJobs(c)
		if err != nil {
			return nil, err
		}
		retained := make(map[string]struct{}, len(jobs))
		for _, job := range jobs {
			retained[job.ID] = struct{}{}
			if job.Branch != "" {
				retained[job.Branch] = struct{}{}
			}
		}
		return retained, worker.RetainLanes(c, retained, r.LaneRoots)
	}
	settle := r.SandboxSettler()
	removed, err := workspace.ReconcileSandboxRoots(ctx, r.BranchRoot, roots, settle, loadRetainedJobs)
	var errs []error
	if err != nil {
		errs = append(errs, err)
	}
	for _, root := range roots {
		removedJobs, jobErr := worker.ReconcileProjectSandboxes(ctx, r.BranchRoot, root, settle, func(c context.Context) ([]wire.WorkerTask, error) {
			return r.Tasks.ListByWorkspacePath(c, root)
		}, r.LaneRoots)
		removed += removedJobs
		if jobErr != nil {
			errs = append(errs, jobErr)
		}
	}
	return removed, errors.Join(errs...)
}
