package workerworkspace

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/call"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	sessioncheckpoint "github.com/lycaon/lycaon/internal/session/checkpoint"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// SetCalls wires inter-agent reservations for sibling worker coordination.
func (m *Service) SetCalls(cm call.CallManager) {
	if m == nil {
		return
	}
	m.calls = cm
}

// ErrTaskUnavailable stops a worker whose confinement could not be established.
var ErrTaskUnavailable = errors.New("worker task unavailable")

// ErrTaskUnread stops an attempt whose task or record could not be read. Another attempt reads it again.
var ErrTaskUnread = errors.New("worker task could not be read")

// Enrich binds child-session worker state.
func (m *Service) Enrich(ctx context.Context, sess *api.Session, tctx tools.ToolContext) (tools.ToolContext, error) {
	if !sess.IsWorkerChild() {
		return tctx, nil
	}
	parentID := strings.TrimSpace(sess.ParentSessionID)
	jobID := strings.TrimSpace(tctx.Identity.WorkerJobID)
	if jobID == "" {
		jobID = workercontext.Job(ctx)
	}
	if jobID == "" && (m == nil || m.tasks == nil) {
		return tctx, nil
	}
	task, err := m.readTask(ctx, jobID)
	if err != nil {
		return tctx, err
	}
	// A write worker claims its branch; a reviewer its view of the subject.
	unclaimed := strings.TrimSpace(task.WorkspaceRoot) == ""
	ownWorkspace := task.EffectiveScope().IsWrite()
	if unclaimed && !ownWorkspace && m.branches != nil {
		if ownWorkspace, err = m.branches.ReviewsWorker(ctx, task); err != nil {
			return tctx, fmt.Errorf("%w: %w", ErrTaskUnread, err)
		}
	}
	if unclaimed && ownWorkspace {
		if m.branches == nil {
			return tctx, fmt.Errorf("worker branch claim not available")
		}
		claimed, err := m.branches.ClaimWorkerBranch(ctx, task.ID)
		if err != nil {
			return tctx, fmt.Errorf("claim worker branch: %w", err)
		}
		if claimed == nil {
			return tctx, fmt.Errorf("claim worker branch returned no task")
		}
		task = claimed
	}
	tctx.Source.ReadOnly = tctx.Source.ReadOnly || !task.EffectiveScope().IsWrite()
	tctx.Identity.WorkerJobID = task.ID
	// A worker addresses its own workspace only once it has a private branch;
	// a read-scoped worker reads the project tree and its open documents.
	tctx.Source.SourceWorkspaceKind = api.SourceWorkspaceKindProject
	tctx.Identity.ParentSessionID = parentID
	if tctx.Identity.RootSessionID == "" && m.store != nil {
		tctx.Identity.RootSessionID = sessiontree.RootID(ctx, m.store, sess.ID)
	}
	if tctx.Identity.RootSessionID == "" {
		tctx.Identity.RootSessionID = parentID
	}
	tctx.Identity.HandoffSessionID = parentID
	tctx.Identity.HandoffAgentID = task.ID
	tctx.Source.WorkerCoord = m
	// A write worker's branch is its own; a reviewer's view is read-only.
	if root := strings.TrimSpace(task.WorkspaceRoot); root != "" {
		layout, err := workspace.LoadBranchLayout(root)
		if err != nil {
			tctx.Source.BranchWorkspace = nil
			return tctx, err
		}
		tctx.Source.SourceWorkspaceKind = api.SourceWorkspaceKindWorker
		tctx.Source.WorkerSourceRoots = workerSourceRootPaths(layout.Roots)
		tctx.Source.Roots = layout.Roots
		tctx.Source.WorkerBranchRoot, tctx.Source.WorkerBranchName = root, workspace.BranchName(root)
		tctx.Source.RecordViewProcess = workspace.BranchProcessRecorder(root)
		tctx.Source.WorkerViewBoundary = workspace.BranchViewBoundary(root)
		tctx.Source.WorkerBaselinePath = task.WorkspaceBaselinePath
		branchState, err := m.branchState(root)
		if err != nil {
			return tctx, err
		}
		tctx.Source.BranchWorkspace = branchState
		if !tctx.Source.ReadOnly {
			_, _ = m.BindPreparedBranch(root, task.ID, sess.ID)
		}
	}
	m.EnsureTracker(task.ID, sess.ID, firstNonEmpty(task.WorkspacePath, sess.WorkspacePath), strings.TrimSpace(task.WorkspaceRoot), tctx.Source.Roots)
	return tctx, nil
}

func (m *Service) BoardRoots(ctx context.Context, sess *api.Session) ([]projectroot.RootRef, error) {
	roots, err := m.workspace.Roots(ctx, sess)
	if err != nil {
		return nil, err
	}
	tctx, err := m.Enrich(ctx, sess, tools.ToolContext{Source: tools.InvocationSource{Roots: roots, ActiveRootID: sess.WorkspaceRootID}})
	if err != nil {
		return nil, err
	}
	return tctx.Source.Roots, nil
}

func (m *Service) readTask(ctx context.Context, jobID string) (*api.WorkerTask, error) {
	if jobID == "" {
		return nil, fmt.Errorf("worker job id required")
	}
	if m == nil || m.tasks == nil {
		return nil, fmt.Errorf("%w: no task reader", ErrTaskUnavailable)
	}
	task, found, err := m.tasks.ReadTask(ctx, jobID)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrTaskUnread, err)
	}
	if !found || task == nil {
		return nil, fmt.Errorf("%w: job not found", ErrTaskUnavailable)
	}
	return task, nil
}

// PromptJob observes the active job without claiming a branch. A preview
// before dispatch cannot borrow the previous job from a reused child.
func (m *Service) PromptJob(ctx context.Context, sess *api.Session) (*api.WorkerTask, error) {
	jobID := workercontext.Job(ctx)
	if !sess.IsWorkerChild() || jobID == "" {
		return nil, nil
	}
	task, err := m.readTask(ctx, jobID)
	if err != nil {
		return nil, err
	}
	if task.ParentSessionID != sess.ParentSessionID || task.ChildSessionID != "" && task.ChildSessionID != sess.ID {
		return nil, fmt.Errorf("%w: job %q does not belong to child %q", ErrTaskUnavailable, task.ID, sess.ID)
	}
	return task, nil
}

// PromptSource derives the branch and command authority from the same job.
func PromptSource(sess *api.Session, task *api.WorkerTask) (string, toolcontract.PythonSource) {
	if !sess.IsWorkerChild() {
		return "", toolcontract.PythonSource{}
	}
	if task == nil {
		return "", toolcontract.PythonSource{Worker: true, ReadOnly: true}
	}
	root := strings.TrimSpace(task.WorkspaceRoot)
	return root, toolcontract.PythonSource{Worker: true, OnBranch: root != "", ReadOnly: !task.EffectiveScope().IsWrite()}
}

// BeforeWorkerWrite rejects read-scoped worker file mutations and records live touches.
func (m *Service) BeforeWorkerWrite(ctx context.Context, tctx tools.ToolContext, relPath string) error {
	if m == nil || strings.TrimSpace(tctx.Identity.WorkerJobID) == "" {
		return nil
	}
	relPath = sessioncheckpoint.NormalizePath(relPath)
	if relPath == "" {
		return nil
	}
	if m.tasks != nil {
		task, ok, err := m.tasks.ReadTask(ctx, tctx.Identity.WorkerJobID)
		if err != nil {
			return fmt.Errorf("read worker job scope: %w", err)
		}
		if ok {
			if scope := task.EffectiveScope(); !scope.IsWrite() {
				return &toolrejection.ToolReject{
					Code: policycode.TaskScopeReadMutationDenied,
					Data: map[string]any{
						"path":       relPath,
						"agent_type": strings.TrimSpace(task.AgentType),
						"scope_mode": string(scope.Mode),
					},
				}
			}
		}
	}
	if m.Touches != nil {
		m.Touches.RecordTouch(tctx.Identity.WorkerJobID, relPath)
	}
	m.RecordUpperWrite(tctx.Identity.WorkerJobID, "", "", tctx.Source.WorkerBranchRoot, tctx.Source.Roots, relPath)
	sessionID := strings.TrimSpace(tctx.Identity.HandoffSessionID)
	agent := strings.TrimSpace(tctx.Identity.HandoffAgentID)
	if sessionID == "" || agent == "" || m.calls == nil {
		return nil
	}
	_, err := m.calls.Reserve(ctx, sessionID, []string{relPath}, agent)
	return err
}

// AfterWorkerWrite refreshes the board so pulse lines show live touches.
func (m *Service) AfterWorkerWrite(ctx context.Context, tctx tools.ToolContext, relPath string) {
	if m != nil && strings.TrimSpace(relPath) != "" {
		m.RecordUpperWrite(tctx.Identity.WorkerJobID, "", "", tctx.Source.WorkerBranchRoot, tctx.Source.Roots, relPath)
	}
	if m == nil || m.events == nil || strings.TrimSpace(tctx.Identity.ProjectID) == "" {
		return
	}
	m.events.PublishBoard(ctx, strings.TrimSpace(tctx.Identity.ProjectID), strings.TrimSpace(tctx.Identity.HandoffSessionID))
}

// EnsureBranch ensures a write worker has an isolated branch.
func (m *Service) EnsureBranch(ctx context.Context, tctx tools.ToolContext) (tools.ToolContext, error) {
	if m == nil {
		return tctx, nil
	}
	if strings.TrimSpace(tctx.Source.WorkerBranchRoot) != "" {
		if len(tctx.Source.WorkerSourceRoots) == 0 {
			layout, err := workspace.LoadBranchLayout(tctx.Source.WorkerBranchRoot)
			if err != nil {
				return tctx, err
			}
			tctx.Source.WorkerSourceRoots = workerSourceRootPaths(layout.Roots)
			if len(tctx.Source.Roots) == 0 {
				tctx.Source.Roots = layout.Roots
			}
		}
		if err := tools.RequireBranchWorkspace(tctx); err != nil {
			return tctx, err
		}
		return tctx, nil
	}
	jobID := strings.TrimSpace(tctx.Identity.WorkerJobID)
	if jobID == "" {
		return tctx, nil
	}
	if m.branches == nil {
		return tctx, fmt.Errorf("worker branch claim not available")
	}
	task, err := m.branches.ClaimWorkerBranch(ctx, jobID)
	if err != nil {
		return tctx, err
	}
	if task == nil {
		return tctx, fmt.Errorf("worker branch claim returned no task")
	}
	if !task.EffectiveScope().IsWrite() {
		// A read-scoped worker stays on the project tree and its documents.
		tctx.Source.SourceWorkspaceKind = api.SourceWorkspaceKindProject
		return tctx, nil
	}
	root := strings.TrimSpace(task.WorkspaceRoot)
	if root == "" {
		return tctx, fmt.Errorf("worker branch claim returned empty root")
	}
	tctx.Source.SourceWorkspaceKind = api.SourceWorkspaceKindWorker
	tctx.Source.WorkerBranchRoot, tctx.Source.WorkerBranchName = root, workspace.BranchName(root)
	tctx.Source.RecordViewProcess = workspace.BranchProcessRecorder(root)
	tctx.Source.WorkerViewBoundary = workspace.BranchViewBoundary(root)
	tctx.Source.WorkerBaselinePath = task.WorkspaceBaselinePath
	layout, err := workspace.LoadBranchLayout(root)
	if err != nil {
		return tctx, err
	}
	tctx.Source.WorkerSourceRoots = workerSourceRootPaths(layout.Roots)
	tctx.Source.Roots = layout.Roots
	branchState, err := m.branchState(root)
	if err != nil {
		return tctx, err
	}
	tctx.Source.BranchWorkspace = branchState
	_, _ = m.BindPreparedBranch(root, jobID)
	m.EnsureTracker(jobID, "", task.WorkspacePath, root, tctx.Source.Roots)
	return tctx, nil
}

func workerSourceRootPaths(roots []projectroot.RootRef) []string {
	out := make([]string, 0, len(roots))
	for _, root := range roots {
		if path := strings.TrimSpace(root.Path); path != "" {
			out = append(out, path)
		}
	}
	return out
}

// ReleaseReservations clears sibling reservations and touch ledger rows after promote.
func (m *Service) ReleaseReservations(ctx context.Context, parentSessionID, jobID string) error {
	parentSessionID = strings.TrimSpace(parentSessionID)
	jobID = strings.TrimSpace(jobID)
	if parentSessionID == "" || jobID == "" {
		return nil
	}
	if m.Touches != nil {
		m.Touches.ClearJob(jobID)
	}
	m.CleanupTracker(jobID)
	if m.calls == nil {
		return nil
	}
	return m.calls.ReleaseAll(ctx, parentSessionID, jobID)
}
