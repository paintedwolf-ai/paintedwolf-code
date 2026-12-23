package app

import (
	"context"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinationrecords"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/sourcerelations"
	"github.com/lycaon/lycaon/pkg/api"
)

// wireRecordReaders connects coordination, review, overlay, catalog, cost,
// secret, and worktree record relations to their live host owners through the
// common additive binders without replacing sibling readers.
func (b *serveBuilder) wireRecordReaders() {
	if b.sessions == nil || b.sessions.Manager == nil || b.sessions.Manager.ToolContext == nil {
		return
	}
	b.sessions.Manager.ToolContext.AddRecordReaderBinder(b.bindCoordinationReaders)
	b.sessions.Manager.ToolContext.AddRootRecordReaderBinder(b.bindSourceReaders)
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
	boundary := b.execution.Host.Boundary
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
		History: tctx.Source.History,
		Readable: func(ctx context.Context) (func(string) bool, error) {
			scope, err := boundary.CompileReadScope(ctx, root.Path, tctx.ProfileID())
			if err != nil {
				return nil, err
			}
			return func(rel string) bool { return scope.Filter == nil || scope.Filter(rel, false) }, nil
		},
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
	if activeRun := b.activeWorkflowRun(ctx, rootSession); activeRun != nil {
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
	if b.boards != nil && b.boards.Snapshot != nil && b.boards.Snapshot.Worktree != nil {
		worktreeFn := b.boards.Snapshot.Worktree
		deps.GitWorktree = func(ctx context.Context) (*api.BoardGitWorktree, error) {
			return worktreeFn(ctx, rootSession), nil
		}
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

func (b *serveBuilder) activeWorkflowRun(ctx context.Context, rootSession string) *api.WorkflowRun {
	if rootSession == "" || b.workflows == nil || b.workflows.Store == nil || b.workflows.Store.Runs == nil {
		return nil
	}
	run, err := b.workflows.Store.Runs.ActiveBySession(ctx, rootSession)
	if err != nil {
		return nil
	}
	return run
}
