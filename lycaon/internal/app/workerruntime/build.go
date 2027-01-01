package workerruntime

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/app/configuration"
	"github.com/lycaon/lycaon/internal/app/execution"
	"github.com/lycaon/lycaon/internal/app/persistence"
	"github.com/lycaon/lycaon/internal/app/providers"
	"github.com/lycaon/lycaon/internal/app/scanning"
	"github.com/lycaon/lycaon/internal/app/sessions"
	"github.com/lycaon/lycaon/internal/app/workflows"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/branchgen"
	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/localdata"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerplan"
	"github.com/lycaon/lycaon/internal/workflow"
	"github.com/lycaon/lycaon/internal/workspace"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Dependencies provides inputs for building delegation workers and workflow integration.
type Dependencies struct {
	Git                       *git.Manager
	Workflows                 *workflows.Runtime
	Sessions                  *sessions.Runtime
	Storage                   persistence.Runtime
	Execution                 execution.Runtime
	Scanning                  *scanning.Runtime
	Catalog                   configuration.Catalog
	Agents                    configuration.Agents
	Providers                 providers.Runtime
	Coordinator               func() *coordinator.Runtime
	StartOrchestratedTopology func(ctx context.Context, sessionID string, run *wire.WorkflowRun) error
	Progress                  func() progress.Store
	TrackResource             func(name string, priority int, fn func(context.Context) error)
	Retry                     func(ctx context.Context, key string, fn func(context.Context) error)
}

// BuildWorkers constructs workers, executors, cancellations, and links workflow hooks.
func (r *Runtime) BuildWorkers(ctx context.Context, deps Dependencies) error {
	if deps.TrackResource == nil {
		return errors.New("worker runtime: TrackResource is required")
	}
	r.SetDependencies(deps)
	r.Topology.Coordination = coordinationProfiles(deps)

	r.InjectRenderer = prompts.NewInjectRenderer(deps.Sessions.PromptEngine)
	r.Executor = worker.NewLocalWorkerExecutor(deps.Sessions.Manager.Workers, r.Queue, deps.Sessions.Manager.Workspace, deps.Sessions.Manager.Submissions, deps.Sessions.Manager.Runner.Transcript, deps.Sessions.Manager.Runner.Execution, deps.Sessions.Manager.WorkerRecords, deps.Sessions.Manager.Workers.Cancellations)
	r.Executor.Waits = &awaitstore.Store{DB: deps.Storage.Database}
	r.Executor.Questions = deps.Sessions.Decisions
	r.Queue.SetSessionAdmission(deps.Sessions.Manager.Chats.Gate.AdmitSessionTree)
	r.Executor.SetPromptInjects(r.InjectRenderer)
	r.Executor.SetPhaseTouchPaths(deps.Workflows.Manager.Ambient)
	if deps.Sessions != nil && deps.Sessions.Manager != nil && deps.Sessions.Manager.Workers != nil && deps.Sessions.Manager.Workers.Workspaces != nil {
		r.Executor.Touches = deps.Sessions.Manager.Workers.Workspaces.Touches
	}
	r.BranchRoot = enginepaths.WorkerBranchesRootUnder(deps.Storage.Directory)
	if err := localdata.ClearRetiredWorkerSeeds(deps.Storage.Directory); err != nil {
		slog.WarnContext(ctx, "clear retired worker seeds", "err", err)
	}
	coordinator, err := newWorkerRecovery(deps.Storage.Directory, deps.Execution.PrivateGit)
	if err != nil {
		return err
	}
	r.Recovery = coordinator
	r.Incarnations = branchgen.New()
	r.Workspace = workspace.NewManager(r.BranchRoot, workspace.HostSelector(), workspace.Filesystem{}).WithPrivateGit(deps.Execution.PrivateGit).WithRecovery(coordinator).WithIncarnations(r.Incarnations)
	ws := r.Workspace
	deps.TrackResource("worker-branch-root", 160, func(context.Context) error { ws.GiveUpBranchRoot(); return nil })
	r.Queue.Branches.SetWorkerWorkspaceManager(r.Workspace)
	r.Queue.Branches.SetSettledChecks(deps.Sessions.Manager.Verification.SettledWorkerChecks)
	r.Queue.Branches.SetBaselineStore(deps.Storage.SourceLedger.Baselines)
	r.Queue.Branches.SetProjectStore(deps.Storage.Projects)
	r.SessionRoots = func(ctx context.Context, sessionID string) ([]projectroot.RootRef, error) {
		sess, err := deps.Storage.Sessions.Sessions.Get(ctx, sessionID)
		if err != nil || sess == nil {
			return nil, err
		}
		return deps.Sessions.Manager.Workspace.Roots(ctx, sess)
	}
	r.Queue.Branches.SetSessionRootsResolver(r.SessionRoots)

	r.Cancel = &worker.CancelService{
		Queue:         r.Queue,
		Tasks:         r.Tasks,
		Cancellations: deps.Sessions.Manager.Workers.Cancellations,
		Events:        deps.Sessions.Manager.Coordinator.Workers,
		Reject:        deps.Execution.Rejections,
		Reports: worker.ChangeReportDeps{
			Messages: func(c context.Context, childSessionID string) ([]wire.Message, error) {
				return deps.Storage.Sessions.Transcript.GetMessages(c, childSessionID)
			},
		},
	}
	deps.Workflows.Manager.Controls.Cleanup.Workers = &worker.RunStopService{
		Queue:         r.Queue,
		Tasks:         r.Tasks,
		Holds:         deps.Sessions.Manager.Workers.Cards,
		Cancellations: deps.Sessions.Manager.Workers.Cancellations,
		Reports:       r.Cancel.Reports,
		Records:       r.Records,
	}
	deps.Workflows.Manager.Recovery.Busy = func(c context.Context, sessionID string) bool {
		sess, err := deps.Storage.Sessions.Sessions.Get(c, sessionID)
		if err != nil || sess == nil {
			return false
		}
		return sess.Status == wire.SessionStatusBusy
	}
	r.Executor.Reports = r.Cancel.Reports
	r.Queue.SetCancellationReports(r.Cancel.Reports)

	workflowReady := workflow.RegistryWorkflowReadyChecker{
		Registry: deps.Workflows.Conditions,
		Sessions: deps.Storage.Sessions.Sessions,
		Runs:     deps.Workflows.Store.Runs,
	}
	plan, err := workerplan.New(workerplan.Deps{
		Records:       r.Records,
		Plans:         deps.Workflows.Blueprints,
		Approvals:     deps.Workflows.Blueprints,
		WorkflowReady: workflowReady,
		Runs:          deps.Workflows.Manager.Policy,
		ActiveRuns:    deps.Workflows.Store.Runs,
		HeadSHA:       deps.Git,
		GitDiff:       workerplan.NewGitDiffAdapter(deps.Git),
		Checks:        deps.Sessions.Manager.Verification,
		Jobs:          r.Tasks,
		Security:      deps.Scanning.Closeout,
		HostDataDir: func(_ context.Context, projectID string) (string, error) {
			return project.EnsureHostDataDir(deps.Storage.Directory, projectID)
		},
	})
	if err != nil {
		return err
	}
	r.Plan = plan
	deps.Workflows.Manager.Fanout.PlannedWorkKnown = r.Plan.HasPlannedWorker
	deps.Sessions.Manager.Coordinator.Guards.SetPlanCloseout(r.Plan)
	r.Queue.SetRoundDeliveryHooks(r.roundCriteriaOutcomes, r.NotifySettledPlanCloseout)
	worker.SetSettlementContinuation(r.Queue, r.Records, r.checkSettlementAdmission)
	r.Executor.SettlementRounds = r.Records
	if deps.Sessions != nil && deps.Sessions.Manager != nil && deps.Sessions.Manager.Coordinator.Loading != nil {
		deps.Sessions.Manager.Coordinator.Loading.SetWorkerBriefs(r.lookupWorkerBrief)
	}

	if err := r.configureWorkflow(deps); err != nil {
		return err
	}
	return r.wireWorkerContext(deps)
}

func (r *Runtime) lookupWorkerBrief(ctx context.Context, jobID string) (string, bool, error) {
	readCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	round, ok, err := r.Records.RoundByJob(readCtx, jobID)
	if err != nil || !ok {
		return "", false, err
	}
	brief := strings.TrimSpace(round.Brief)
	return brief, brief != "", nil
}
