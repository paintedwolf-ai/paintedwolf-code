package app

import (
	"context"
	"database/sql"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinationrecords"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/processrelations"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/sourcerelations"
	"github.com/lycaon/lycaon/pkg/api"
)

// wireRecordReaders connects coordination, review, overlay, catalog, cost,
// secret, source, and Git record relations to their live host owners through the
// common additive binders without replacing sibling readers.
func (b *serveBuilder) wireRecordReaders() {
	if b.sessions == nil || b.sessions.Manager == nil || b.sessions.Manager.ToolContext == nil {
		return
	}
	b.sessions.Manager.ToolContext.AddRecordReaderBinder(b.bindCoordinationReaders)
	b.sessions.Manager.ToolContext.AddRecordReaderBinder(b.bindProcessReaders)
	b.sessions.Manager.ToolContext.AddRootRecordReaderBinder(b.bindSourceReaders)
	b.sessions.Manager.ToolContext.AddRootRecordReaderBinder(b.bindGitReaders)
}

// bindProcessReaders attaches the commands and held calls this session started.
func (b *serveBuilder) bindProcessReaders(_ context.Context, tctx tools.ToolContext, readers *recordrelations.Readers) {
	processes := b.sessions.Manager.Processes
	if processes == nil || processes.Background == nil || b.storage.Database == nil {
		return
	}
	processrelations.Bind(readers, processrelations.Source{
		SessionID: tctx.Identity.SessionID,
		Jobs:      processes.Background,
		Snapshot: func(ctx context.Context, read func(*sql.Tx) error) error {
			tx, err := b.storage.Database.BeginReadTx(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			return read(tx)
		},
	})
}

// bindGitReaders attaches one visible root's Git history and status, read from
// the checkout this invocation works in, and the session's worktree when the
// root lies in it.
func (b *serveBuilder) bindGitReaders(ctx context.Context, tctx tools.ToolContext, rootID, _ string, readers *recordrelations.Readers) {
	i := slices.IndexFunc(tctx.Source.Roots, func(r projectroot.RootRef) bool { return !r.Outside && r.ID == rootID })
	if i < 0 {
		return
	}
	root := tctx.Source.Roots[i]
	sourcerelations.BindGit(ctx, readers, tctx, root, b.rootReadable(tctx, root))
	if b.boards == nil || b.boards.Snapshot == nil || b.boards.Snapshot.Worktree == nil || b.sessions.Store == nil {
		return
	}
	rootSession := tctx.RecordTopology().RootSessionID
	coordinationrecords.Bind(readers, coordinationrecords.Deps{GitWorktree: func(ctx context.Context) (*api.BoardGitWorktree, error) {
		binding, bound, err := b.sessions.Store.Sessions.GetWorktreeBinding(ctx, rootSession)
		if err != nil || !bound {
			return nil, err
		}
		if repo, ok := gitrepo.Discover(root.Path); !ok || repo.Root != gitrepo.CanonicalDir(binding.WorktreePath) {
			return nil, nil
		}
		return b.boards.Snapshot.Worktree(ctx, rootSession), nil
	}})
}

// rootReadable returns the invocation's profile path filter for one root.
func (b *serveBuilder) rootReadable(tctx tools.ToolContext, root projectroot.RootRef) sourcerelations.Readable {
	return func(ctx context.Context) (func(string) bool, error) {
		scope, err := b.execution.Host.Boundary.CompileReadScope(ctx, root.Path, tctx.ProfileID())
		if err != nil {
			return nil, err
		}
		return func(rel string) bool { return scope.Filter == nil || scope.Filter(rel, false) }, nil
	}
}

// bindSourceReaders attaches the source history of one visible root, read on
// the branch this invocation writes.
func (b *serveBuilder) bindSourceReaders(_ context.Context, tctx tools.ToolContext, rootID, _ string, readers *recordrelations.Readers) {
	i := slices.IndexFunc(tctx.Source.Roots, func(r projectroot.RootRef) bool { return !r.Outside && r.ID == rootID })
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
		Readable:      b.rootReadable(tctx, root),
		WorkerRecords: b.workerRecordsByJob,
	})
}

func (b *serveBuilder) workerRecordsByJob(ctx context.Context, jobIDs []string) (map[string]string, error) {
	out := make(map[string]string, len(jobIDs))
	if b.workerRuntime == nil || b.workerRuntime.Tasks == nil {
		return out, nil
	}
	for _, id := range jobIDs {
		task, found, err := b.workerRuntime.Tasks.ReadTask(ctx, id)
		if err != nil {
			return nil, err
		}
		if found && task != nil && task.WorkerRecordID != "" {
			out[id] = task.WorkerRecordID
		}
	}
	return out, nil
}

func (b *serveBuilder) bindCoordinationReaders(ctx context.Context, tctx tools.ToolContext, readers *recordrelations.Readers) {
	if readers == nil {
		return
	}
	top := tctx.RecordTopology()
	rootSession := top.RootSessionID
	var activeRunID string
	activeRun, activeRunErr := b.activeWorkflowRun(ctx, rootSession)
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
		Costs:             b.providers.Costs,
	}

	if b.boards != nil && b.boards.Findings != nil {
		deps.Findings = b.boards.Findings
	}
	if b.security != nil && b.security.Capabilities != nil {
		deps.Secrets = b.security.Capabilities
	}
	if roster := b.newWorkerRosterSource(tctx.Identity.ProjectID, rootSession); roster != nil {
		deps.Workers = roster
	}
	if overlays := b.newOverlaySource(tctx, top); overlays != nil {
		deps.Overlays = overlays
	}
	if b.workflows != nil {
		resolver := b.workflows.Resolver
		deps.WorkflowResolver = &resolver
		if b.workflows.Drafts != nil {
			deps.WorkflowDrafts = b.workflows.Drafts
		}
		if b.workflows.Store != nil && b.workflows.Store.Runs != nil {
			deps.WorkflowRuns = appWorkflowRunSource{
				store:    b.workflows.Store.Runs,
				resolver: &resolver,
			}
		}
		if b.workflows.Manager != nil && b.workflows.Manager.Assignments != nil {
			deps.Reviews = appReviewSource{
				assignments: b.workflows.Manager.Assignments,
				roots:       tctx.Source.Roots,
			}
		}
	}
	coordinationrecords.Bind(readers, deps)
}

func (b *serveBuilder) activeWorkflowRun(ctx context.Context, rootSession string) (*api.WorkflowRun, error) {
	if rootSession == "" || b.workflows == nil || b.workflows.Store == nil || b.workflows.Store.Runs == nil {
		return nil, nil
	}
	return b.workflows.Store.Runs.ActiveBySession(ctx, rootSession)
}
