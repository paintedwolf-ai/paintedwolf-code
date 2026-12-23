package app

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinationrecords"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// wireRecordReaders connects coordination, review, overlay, catalog, cost,
// secret, worktree, question and time record relations to their live host
// owners through the common additive binders without replacing sibling readers.
func (b *serveBuilder) wireRecordReaders() {
	if b.sessions == nil || b.sessions.Manager == nil || b.sessions.Manager.ToolContext == nil {
		return
	}
	b.sessions.Manager.ToolContext.AddRecordTopologyBinder(b.bindCoordinationTopology)
	b.sessions.Manager.ToolContext.AddRecordReaderBinder(b.bindCoordinationReaders)
	if b.storage.Database != nil {
		var workflowVars recordsScaffoldVarsSource
		if b.workflows != nil && b.workflows.Manager != nil {
			workflowVars = b.workflows.Manager.Policy
		}
		b.sessions.Manager.ToolContext.SetRecordReadersForReach(newQuestionReadersBinder(b.storage.Database, workflowVars))
	}
}

func (b *serveBuilder) bindCoordinationTopology(ctx context.Context, tctx tools.ToolContext, top *recordrelations.Topology) {
	if top == nil {
		return
	}
	if jobID := strings.TrimSpace(tctx.Identity.WorkerJobID); jobID != "" {
		top.LegID = jobID
		top.IsWorker = true
	}
	if wid := b.resolveStableWorkerID(ctx, tctx); wid != "" {
		top.WorkerID = wid
		top.IsWorker = true
	}
	if top.IsWorker {
		rootSession := effectiveRootSession(tctx)
		if activeRun := b.activeWorkflowRun(ctx, rootSession); activeRun != nil {
			if assigns := b.resolveWorkerReviewAssignments(ctx, activeRun, tctx); len(assigns) > 0 {
				if top.ReviewAssignments == nil {
					top.ReviewAssignments = make(map[string]bool, len(assigns))
				}
				for id := range assigns {
					top.ReviewAssignments[id] = true
				}
			}
		}
	}
}

func (b *serveBuilder) bindCoordinationReaders(ctx context.Context, tctx tools.ToolContext, readers *recordrelations.Readers) {
	if readers == nil {
		return
	}
	rootSession := effectiveRootSession(tctx)
	var visibleRoots map[string]bool
	var isWorker bool
	var workerID string
	var reviewAssignments map[string]bool
	if top := tctx.Host.RecordTopology; top != nil {
		visibleRoots = top.VisibleRoots
		isWorker = top.IsWorker
		workerID = top.WorkerID
		reviewAssignments = top.ReviewAssignments
	} else {
		visibleRoots = make(map[string]bool, len(tctx.Source.Roots))
		for _, r := range tctx.Source.Roots {
			if !r.Outside && strings.TrimSpace(r.ID) != "" {
				visibleRoots[r.ID] = true
			}
		}
		isWorker = tctx.Identity.WorkerJobID != "" || tctx.Source.WorkerBranchRoot != ""
		workerID = b.resolveStableWorkerID(ctx, tctx)
	}

	var activeRunID string
	if activeRun := b.activeWorkflowRun(ctx, rootSession); activeRun != nil {
		activeRunID = activeRun.ID
		if isWorker && len(reviewAssignments) == 0 {
			reviewAssignments = b.resolveWorkerReviewAssignments(ctx, activeRun, tctx)
		}
	}

	deps := coordinationrecords.Deps{
		SessionID:         tctx.Identity.SessionID,
		RootSessionID:     rootSession,
		ProjectID:         tctx.Identity.ProjectID,
		ChatSessionID:     tctx.ChatSessionID(),
		ActiveRootPath:    tctx.ActiveRootPath(),
		IsWorker:          isWorker,
		WorkerID:          workerID,
		WorkerJobID:       strings.TrimSpace(tctx.Identity.WorkerJobID),
		ActiveRunID:       activeRunID,
		Roots:             tctx.Source.Roots,
		VisibleRoots:      visibleRoots,
		ReviewAssignments: reviewAssignments,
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
	if overlays := b.newOverlaySource(tctx, isWorker, workerID); overlays != nil {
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

func effectiveRootSession(tctx tools.ToolContext) string {
	if s := strings.TrimSpace(tctx.Identity.RootSessionID); s != "" {
		return s
	}
	if s := strings.TrimSpace(tctx.Identity.ParentSessionID); s != "" {
		return s
	}
	return strings.TrimSpace(tctx.Identity.SessionID)
}

func (b *serveBuilder) resolveStableWorkerID(ctx context.Context, tctx tools.ToolContext) string {
	if b.workerRuntime == nil || b.workerRuntime.Records == nil {
		return ""
	}
	if jobID := strings.TrimSpace(tctx.Identity.WorkerJobID); jobID != "" {
		if round, ok, err := b.workerRuntime.Records.RoundByJob(ctx, jobID); err == nil && ok && strings.TrimSpace(round.WorkerID) != "" {
			return strings.TrimSpace(round.WorkerID)
		}
	}
	if sessID := strings.TrimSpace(tctx.Identity.SessionID); sessID != "" {
		if w, err := b.workerRuntime.Records.Self(ctx, workerrecords.Actor{
			SessionID:   sessID,
			Role:        workerrecords.RoleWorker,
			PrincipalID: sessID,
		}); err == nil && strings.TrimSpace(w.ID) != "" {
			return strings.TrimSpace(w.ID)
		}
	}
	return ""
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

func (b *serveBuilder) resolveWorkerReviewAssignments(ctx context.Context, run *api.WorkflowRun, tctx tools.ToolContext) map[string]bool {
	if run == nil || b.workflows == nil || b.workflows.Manager == nil || b.workflows.Manager.Assignments == nil {
		return nil
	}
	assigns := b.workflows.Manager.Assignments
	if assigns.Records == nil || assigns.WorkerTasks == nil {
		return nil
	}
	jobID := strings.TrimSpace(tctx.Identity.WorkerJobID)
	childSession := strings.TrimSpace(tctx.Identity.SessionID)
	if jobID == "" || childSession == "" {
		return nil
	}
	// Keyed lookup: dispatch constructs binding.ID from task.ID, avoiding any list cap.
	binding, err := assigns.Records.ReviewBinding(ctx, jobID)
	if err != nil || binding == nil || binding.RunID != run.ID || binding.Phase != run.CurrentPhase {
		return nil
	}
	tasks, err := assigns.WorkerTasks(ctx, run.ID)
	if err != nil {
		return nil
	}
	for _, task := range tasks {
		if task.ID == jobID && task.ChildSessionID == childSession {
			return map[string]bool{binding.ID: true}
		}
	}
	return nil
}
