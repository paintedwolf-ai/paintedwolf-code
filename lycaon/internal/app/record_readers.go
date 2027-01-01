package app

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/app/boards"
	"github.com/lycaon/lycaon/internal/app/scanning"
	"github.com/lycaon/lycaon/internal/app/security"
	"github.com/lycaon/lycaon/internal/app/sessions"
	"github.com/lycaon/lycaon/internal/app/workerruntime"
	"github.com/lycaon/lycaon/internal/app/workflows"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/capabilitygrants"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/coordinationrecords"
	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/hostos"
	"github.com/lycaon/lycaon/internal/hostprocess"
	"github.com/lycaon/lycaon/internal/hostrelations"
	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/internal/processrelations"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/recordrelations"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/recordaccess"
	"github.com/lycaon/lycaon/internal/tools/sourcerelations"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
)

// recordReaders answers the transcript, coordination, review, overlay, catalog,
// cost, secret, process, source and Git record relations of one invocation from the owners of
// that state.
type recordReaders struct {
	host      *toolhost.Runtime
	git       *git.Manager
	sessions  *sessions.Runtime
	workers   *workerruntime.Runtime
	boards    *boards.Runtime
	security  *security.Runtime
	workflows *workflows.Runtime
	scanning  *scanning.Runtime
	costs     cost.CostTracker
	jobs      *bgprocess.Registry
	stored    *store.Repositories
	database  *db.Store
	watches   func() *watch.Store
}

func (b *serveBuilder) recordReaders() recordReaders {
	return recordReaders{
		host: b.execution.Host, git: b.git.mgr, sessions: b.sessions, workers: b.workerRuntime,
		boards: b.boards, security: b.security, workflows: b.workflows, scanning: b.scanning, costs: b.providers.Costs,
		jobs: b.interactions.Processes, stored: b.storage.Sessions, database: b.storage.Database,
		watches: b.watchStore,
	}
}

// wireRecordReaders adds the readers beside those other owners bind.
func (b *serveBuilder) wireRecordReaders() {
	if b.sessions == nil || b.sessions.Manager == nil || b.sessions.Manager.ToolContext == nil {
		return
	}
	readers := b.recordReaders()
	b.sessions.Manager.ToolContext.AddRecordReaderBinder(readers.bindCoordination)
	b.sessions.Manager.ToolContext.AddRecordReaderBinder(readers.bindTranscript)
	b.sessions.Manager.ToolContext.AddRecordReaderBinder(readers.bindHost)
	b.sessions.Manager.ToolContext.AddRecordReaderBinder(readers.bindProcesses)
	b.sessions.Manager.ToolContext.AddRootRecordReaderBinder(readers.bindSource)
	b.sessions.Manager.ToolContext.AddRootRecordReaderBinder(readers.bindGit)
	if b.storage.Database != nil {
		b.sessions.Manager.ToolContext.SetRecordReadersForReach(newQuestionReadersBinder(b.storage.Database, func(tctx tools.ToolContext) progress.ContentNow {
			return checkContent(b.execution.Host.Boundary, tctx)
		}))
	}
}

// bindTranscript attaches the session's messages and recorded results.
func (r recordReaders) bindTranscript(_ context.Context, tctx tools.ToolContext, readers *recordrelations.Readers) {
	if r.boards == nil || r.boards.Recall == nil {
		return
	}
	r.boards.Recall.BindRelations(readers, recallCaller(tctx))
}

// recordSources finds where the records that a result shows were observed.
func (b *serveBuilder) recordSources(ctx context.Context, tctx tools.ToolContext, rows []evidence.ShownRecord) (*api.SourceContext, error) {
	if b.boards == nil || b.boards.Recall == nil {
		return nil, nil
	}
	return b.boards.Recall.SourcesShown(ctx, recallCaller(tctx), rows)
}

func recallCaller(tctx tools.ToolContext) recall.RelationCaller {
	return recall.RelationCaller{ProjectID: tctx.Identity.ProjectID, Topology: recordaccess.Topology(tctx)}
}

// bindHost attaches the host as this invocation's approval lets it be seen.
func (r recordReaders) bindHost(_ context.Context, tctx tools.ToolContext, readers *recordrelations.Readers) {
	if r.jobs == nil {
		return
	}
	hostrelations.Bind(readers, &hostrelations.Source{
		SessionID: tctx.Identity.SessionID, External: tctx.ObservesHostProcesses(),
		Capture: hostprocess.CaptureHost, Runs: r.jobs.RunsByLineage, Host: hostos.Host{},
		Roots: func(ctx context.Context) ([]confine.SandboxRoot, bool) {
			return r.host.Executor.Boundary.SandboxRoots(ctx, tctx)
		},
		Grants: func(ctx context.Context) ([]capabilitygrants.Standing, error) {
			_, reach, err := r.hostResources(ctx, tctx)
			if err != nil {
				return nil, err
			}
			return r.host.Executor.Process.CapabilityStandings(ctx, tctx, reach.Offered)
		},
		Resources: func(ctx context.Context) (hostresources.Snapshot, error) {
			snapshot, _, err := r.hostResources(ctx, tctx)
			return snapshot, err
		},
	})
}

// hostResources reads the snapshot and reach the session's own prompt states.
func (r recordReaders) hostResources(ctx context.Context, tctx tools.ToolContext) (hostresources.Snapshot, hostresources.Reach, error) {
	sess, err := r.stored.Sessions.Get(ctx, tctx.Identity.SessionID)
	if err != nil {
		return hostresources.Snapshot{}, hostresources.Reach{}, err
	}
	return r.sessions.Manager.Profiles.HostResources(ctx, sess, tctx.ProfileID())
}

// bindProcesses attaches the commands this session started.
func (r recordReaders) bindProcesses(_ context.Context, tctx tools.ToolContext, readers *recordrelations.Readers) {
	if r.jobs == nil || r.database == nil {
		return
	}
	processrelations.Bind(readers, processrelations.Source{
		SessionID: tctx.Identity.SessionID,
		Jobs:      r.jobs,
		Database:  r.database,
	})
	if r.sessions == nil || r.sessions.Endpoints == nil {
		return
	}
	readers.EndpointReadiness = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.EndpointReadinessRow, []recordrelations.Incomplete, error) {
		return r.sessions.Endpoints.Rows(ctx, tctx.Identity.SessionID, req)
	}
}

// bindGit attaches one visible root's files, Git history and status, read from
// the checkout this invocation works in, and the session's worktree when the
// root lies in it.
func (r recordReaders) bindGit(ctx context.Context, tctx tools.ToolContext, rootID, _ string, readers *recordrelations.Readers) {
	i := slices.IndexFunc(tctx.Source.Roots, func(ref projectroot.RootRef) bool { return !ref.Outside && ref.ID == rootID })
	if i < 0 {
		return
	}
	root := tctx.Source.Roots[i]
	readable := rootReadable(r.host, tctx, root)
	sourcerelations.BindGit(ctx, readers, tctx, root, readable)
	sourcerelations.BindFiles(ctx, readers, tctx, root, readable)
	rootSession := tctx.ChatSessionID()
	coordinationrecords.Bind(readers, coordinationrecords.Deps{GitWorktree: func(ctx context.Context) (*api.BoardGitWorktree, error) {
		binding, bound, err := r.sessions.Manager.Workspace.SessionBinding(ctx, rootSession)
		if err != nil || !bound {
			return nil, err
		}
		repo, err := gitrepo.Discover(root.Path)
		if errors.Is(err, gitrepo.ErrNotRepository) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if repo.Root != gitrepo.CanonicalDir(binding.WorktreePath) {
			return nil, nil
		}
		return sessionscope.WorktreeState(ctx, r.git, binding)
	}})
}

// rootReadable returns the invocation's profile path filter for one root.
func rootReadable(host *toolhost.Runtime, tctx tools.ToolContext, root projectroot.RootRef) sourcerelations.Readable {
	return func(ctx context.Context) (func(string) bool, error) {
		scope, err := host.Boundary.CompileReadScope(ctx, root.Path, tctx.ProfileID())
		if err != nil {
			return nil, err
		}
		return func(rel string) bool { return scope.Filter == nil || scope.Filter(rel, false) }, nil
	}
}

// bindSource attaches the source history of one visible root, read on
// the branch this invocation writes.
func (r recordReaders) bindSource(_ context.Context, tctx tools.ToolContext, rootID, _ string, readers *recordrelations.Readers) {
	i := slices.IndexFunc(tctx.Source.Roots, func(ref projectroot.RootRef) bool { return !ref.Outside && ref.ID == rootID })
	if i < 0 {
		return
	}
	branch, err := tctx.SourceBranch(rootID)
	if err != nil {
		return
	}
	root := tctx.Source.Roots[i]
	readers.FileTextShown = func(ctx context.Context, file recordrelations.FileText) error {
		return tctx.ObserveRootFileDelivery(ctx, file.RootID, file.Path, file.Text)
	}
	sourcerelations.BindRoot(readers, sourcerelations.RootConfig{
		ProjectID:     tctx.Identity.ProjectID,
		SessionID:     tctx.Identity.SessionID,
		Root:          root,
		AllRoots:      tctx.Source.Roots,
		Branch:        branch,
		WorkspaceKind: tctx.Source.SourceWorkspaceKind,
		WorkerTree: tools.SourceTree{
			BaselinePath: tctx.Source.WorkerBaselinePath,
			BranchRoot:   tctx.Source.WorkerBranchRoot,
			Roots:        tctx.Source.Roots,
		},
		OutputDir:     tctx.Host.SessionOutputDir,
		History:       tctx.Source.History,
		Readable:      rootReadable(r.host, tctx, root),
		WorkerRecords: r.workerRecordsByJob,
	})
}

func (r recordReaders) workerRecordsByJob(ctx context.Context, jobIDs []string) (map[string]string, error) {
	out := make(map[string]string, len(jobIDs))
	if r.boards == nil || r.boards.WorkerRecords == nil {
		return out, nil
	}
	for _, id := range jobIDs {
		round, found, err := r.boards.WorkerRecords.RoundByJob(ctx, id)
		if err != nil {
			return nil, err
		}
		if found {
			out[id] = round.WorkerID
		}
	}
	return out, nil
}

func (r recordReaders) bindCoordination(ctx context.Context, tctx tools.ToolContext, readers *recordrelations.Readers) {
	if readers == nil {
		return
	}
	top := recordaccess.Topology(tctx)
	rootSession := top.RootSessionID
	var activeRunID string
	activeRun, activeRunErr := r.activeWorkflowRun(ctx, rootSession)
	if activeRun != nil {
		activeRunID = activeRun.ID
	}

	deps := coordinationrecords.Deps{
		SessionID:         tctx.Identity.SessionID,
		RootSessionID:     rootSession,
		ProjectID:         tctx.Identity.ProjectID,
		ChatSessionID:     tctx.ChatSessionID(),
		ActiveRootPath:    tctx.ActiveRootPath(),
		IsWorker:          top.IsWorker,
		WorkerID:          top.WorkerID,
		WorkerJobID:       strings.TrimSpace(tctx.Identity.WorkerJobID),
		ActiveRunID:       activeRunID,
		ActiveRunErr:      activeRunErr,
		Roots:             tctx.Source.Roots,
		VisibleRoots:      top.VisibleRoots,
		ReviewAssignments: top.ReviewAssignments,
		Costs:             r.costs,
	}

	if !top.IsWorker && r.watches != nil {
		if store := r.watches(); store.Configured() {
			reader := watch.Reader{ProjectID: tctx.Identity.ProjectID, SessionID: tctx.Identity.SessionID, Visible: top.VisibleRoots}
			readers.StandingWatches = func(ctx context.Context, _ recordrelations.Request) ([]recordrelations.StandingWatchesRow, []recordrelations.Incomplete, error) {
				return (&watch.ProposalRows{Store: store}).Rows(ctx, reader)
			}
		}
	}
	if r.boards != nil && r.boards.Findings != nil {
		deps.Findings = r.boards.Findings
	}
	if r.sessions != nil && r.sessions.Store != nil {
		deps.Deliveries = r.sessions.Store.Deliveries
	}
	if r.boards != nil && r.boards.Progress != nil && !top.IsWorker {
		deps.Plan, deps.CheckContent = r.boards.Progress, checkContent(r.host.Boundary, tctx)
	}
	if r.security != nil {
		if capabilities := r.security.Capabilities(); capabilities != nil {
			deps.Secrets = capabilities
		}
	}
	if r.workers != nil && r.workers.Merge != nil && r.stored != nil && !top.IsWorker {
		deps.Results = appResultSource{merge: r.workers.Merge, results: r.workers.Ops, stored: r.stored.ResultDecisions}
	}
	if roster := r.newWorkerRosterSource(tctx.Identity.ProjectID, rootSession); roster != nil {
		deps.Workers = roster
	}
	if overlays := r.newOverlaySource(tctx, top); overlays != nil {
		deps.Overlays = overlays
	}
	if r.workflows != nil {
		resolver := r.workflows.Resolver
		deps.WorkflowResolver = &resolver
		if r.workflows.Composer != nil {
			deps.WorkflowTemplates = r.workflows.Composer.Templates
		}
		if r.workflows.Store != nil && r.workflows.Store.Runs != nil {
			deps.WorkflowRuns = appWorkflowRunSource{
				store:    r.workflows.Store.Runs,
				verdicts: r.workflows.Store.Verdicts,
				resolver: &resolver,
			}
		}
		if r.workflows.Manager != nil && r.workflows.Manager.Assignments != nil {
			reviews := appReviewSource{
				assignments: r.workflows.Manager.Assignments,
				roots:       tctx.Source.Roots,
				readable: func(root projectroot.RootRef) sourcerelations.Readable {
					return rootReadable(r.host, tctx, root)
				},
			}
			if r.scanning != nil && r.scanning.Store != nil {
				reviews.scanFolder = r.scanning.Store.Reads.Folder
			}
			deps.Reviews = reviews
		}
	}
	coordinationrecords.Bind(readers, deps)
}

func (r recordReaders) activeWorkflowRun(ctx context.Context, rootSession string) (*api.WorkflowRun, error) {
	if rootSession == "" || r.workflows == nil || r.workflows.Store == nil || r.workflows.Store.Runs == nil {
		return nil, nil
	}
	return r.workflows.Store.Runs.ActiveBySession(ctx, rootSession)
}
