package app

import (
	"context"
	"database/sql"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/app/boards"
	"github.com/lycaon/lycaon/internal/app/security"
	"github.com/lycaon/lycaon/internal/app/sessions"
	"github.com/lycaon/lycaon/internal/app/workerruntime"
	"github.com/lycaon/lycaon/internal/app/workflows"
	"github.com/lycaon/lycaon/internal/coordinationrecords"
	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/processrelations"
	"github.com/lycaon/lycaon/internal/processruns"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/recordaccess"
	"github.com/lycaon/lycaon/internal/tools/sourcerelations"
	"github.com/lycaon/lycaon/pkg/api"
)

// recordReaders answers the coordination, review, overlay, catalog, cost,
// secret, process, source and Git record relations of one invocation from the owners of
// that state.
type recordReaders struct {
	host      *toolhost.Runtime
	git       *git.Manager
	sessions  *sessions.Runtime
	workers   *workerruntime.Runtime
	boards    *boards.Runtime
	security  *security.Runtime
	workflows *workflows.Runtime
	costs     cost.CostTracker
	database  *db.Store
}

func (b *serveBuilder) recordReaders() recordReaders {
	return recordReaders{
		host: b.execution.Host, git: b.git.mgr, sessions: b.sessions, workers: b.workerRuntime,
		boards: b.boards, security: b.security, workflows: b.workflows, costs: b.providers.Costs, database: b.storage.Database,
	}
}

// wireRecordReaders adds the readers beside those other owners bind.
func (b *serveBuilder) wireRecordReaders() {
	if b.sessions == nil || b.sessions.Manager == nil || b.sessions.Manager.ToolContext == nil {
		return
	}
	readers := b.recordReaders()
	b.sessions.Manager.ToolContext.AddRecordReaderBinder(readers.bindCoordination)
	b.sessions.Manager.ToolContext.AddRecordReaderBinder(readers.bindProcesses)
	b.sessions.Manager.ToolContext.AddRootRecordReaderBinder(readers.bindSource)
	b.sessions.Manager.ToolContext.AddRootRecordReaderBinder(readers.bindGit)
	if b.storage.Database != nil {
		b.sessions.Manager.ToolContext.SetRecordReadersForReach(newQuestionReadersBinder(b.storage.Database, readers.liveCommands))
	}
}

// liveCommands is what this host knows of the commands the session started.
func (r recordReaders) liveCommands(sessionID string) map[string]processruns.Live {
	processes := r.sessions.Manager.Processes
	if processes == nil || processes.Background == nil {
		return nil
	}
	live, _ := processes.Background.LiveRuns(sessionID)
	return live
}

// bindProcesses attaches the commands this session started.
func (r recordReaders) bindProcesses(_ context.Context, tctx tools.ToolContext, readers *recordrelations.Readers) {
	processes := r.sessions.Manager.Processes
	if processes == nil || processes.Background == nil || r.database == nil {
		return
	}
	processrelations.Bind(readers, processrelations.Source{
		SessionID: tctx.Identity.SessionID,
		Jobs:      processes.Background,
		Statement: func(ctx context.Context, read func(*sql.Tx) error) error {
			snapshot, release, err := openRecordSnapshot(ctx, r.database)
			if err != nil {
				return err
			}
			defer release()
			return read(snapshot.tx)
		},
		Latest: func(ctx context.Context, read func(*sql.Tx) error) error {
			tx, err := r.database.BeginReadTx(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			return read(tx)
		},
	})
}

// bindGit attaches one visible root's Git history and status, read from
// the checkout this invocation works in, and the session's worktree when the
// root lies in it.
func (r recordReaders) bindGit(ctx context.Context, tctx tools.ToolContext, rootID, _ string, readers *recordrelations.Readers) {
	i := slices.IndexFunc(tctx.Source.Roots, func(ref projectroot.RootRef) bool { return !ref.Outside && ref.ID == rootID })
	if i < 0 {
		return
	}
	root := tctx.Source.Roots[i]
	sourcerelations.BindGit(ctx, readers, tctx, root, rootReadable(r.host, tctx, root))
	rootSession := tctx.ChatSessionID()
	coordinationrecords.Bind(readers, coordinationrecords.Deps{GitWorktree: func(ctx context.Context) (*api.BoardGitWorktree, error) {
		binding, bound, err := r.sessions.Manager.Workspace.SessionBinding(ctx, rootSession)
		if err != nil || !bound {
			return nil, err
		}
		if repo, ok := gitrepo.Discover(root.Path); !ok || repo.Root != gitrepo.CanonicalDir(binding.WorktreePath) {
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
		History:       tctx.Source.History,
		Readable:      rootReadable(r.host, tctx, root),
		WorkerRecords: r.workerRecordsByJob,
	})
}

func (r recordReaders) workerRecordsByJob(ctx context.Context, jobIDs []string) (map[string]string, error) {
	out := make(map[string]string, len(jobIDs))
	if r.workers == nil || r.workers.Tasks == nil {
		return out, nil
	}
	for _, id := range jobIDs {
		task, found, err := r.workers.Tasks.ReadTask(ctx, id)
		if err != nil {
			return nil, err
		}
		if found && task != nil && task.WorkerRecordID != "" {
			out[id] = task.WorkerRecordID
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

	if r.boards != nil && r.boards.Findings != nil {
		deps.Findings = r.boards.Findings
	}
	if r.security != nil {
		if capabilities := r.security.Capabilities(); capabilities != nil {
			deps.Secrets = capabilities
		}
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
		if r.workflows.Drafts != nil {
			deps.WorkflowDrafts = r.workflows.Drafts
		}
		if r.workflows.Composer != nil {
			deps.WorkflowTemplates = r.workflows.Composer.Templates
		}
		if r.workflows.Store != nil && r.workflows.Store.Runs != nil {
			deps.WorkflowRuns = appWorkflowRunSource{
				store:    r.workflows.Store.Runs,
				resolver: &resolver,
			}
		}
		if r.workflows.Manager != nil && r.workflows.Manager.Assignments != nil {
			deps.Reviews = appReviewSource{
				assignments: r.workflows.Manager.Assignments,
				roots:       tctx.Source.Roots,
			}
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
