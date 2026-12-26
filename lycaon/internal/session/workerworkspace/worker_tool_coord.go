package workerworkspace

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/call"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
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
	if m == nil || m.tasks == nil {
		if jobID == "" {
			return tctx, nil
		}
		return tctx, fmt.Errorf("%w: no task reader", ErrTaskUnavailable)
	}
	if jobID == "" {
		return tctx, fmt.Errorf("worker job id required")
	}
	task, found, err := m.tasks.ReadTask(ctx, jobID)
	if err != nil {
		return tctx, fmt.Errorf("%w: %w", ErrTaskUnavailable, err)
	}
	if !found || task == nil {
		return tctx, fmt.Errorf("%w: job not found", ErrTaskUnavailable)
	}
	// A write worker claims its branch; a reviewer its view of the subject.
	ownWorkspace := task.EffectiveScope().IsWrite()
	if !ownWorkspace && m.branches != nil {
		if ownWorkspace, err = m.branches.ReviewsWorker(ctx, task); err != nil {
			return tctx, fmt.Errorf("%w: %w", ErrTaskUnavailable, err)
		}
	}
	if strings.TrimSpace(task.WorkspaceRoot) == "" && ownWorkspace {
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
	tctx.Identity.WorkerRecordID = strings.TrimSpace(task.WorkerRecordID)
	tctx.Identity.WorkerLegID = strings.TrimSpace(task.LegID)
	// SandboxID is left empty until an actual isolation-owner binding supplies it;
	// task.RunnerID selects an execution runner and does not establish distinct sandbox ownership.
	if m.reviewAssignments != nil {
		binding, err := m.reviewAssignments.ReviewBinding(ctx, task.ID)
		if err != nil {
			return tctx, fmt.Errorf("review assignment lookup: %w", err)
		}
		if binding != nil {
			if aid := strings.TrimSpace(binding.ID); aid != "" {
				tctx.Host.ReviewAssignments = map[string]bool{aid: true}
			}
		}
	}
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
		tctx.Source.WorkerBranchRoot = root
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

// PythonSource observes the active worker job without claiming a write branch.
func (m *Service) PythonSource(ctx context.Context, sess *api.Session) toolcontract.PythonSource {
	if !sess.IsWorkerChild() {
		return toolcontract.PythonSource{}
	}
	source := toolcontract.PythonSource{Worker: true, ReadOnly: true}
	if m == nil || m.tasks == nil {
		return source
	}
	if job := workercontext.Job(ctx); job != "" {
		if task, ok := m.tasks.Get(job); ok && task != nil {
			source.OnBranch = strings.TrimSpace(task.WorkspaceRoot) != ""
			source.ReadOnly = !task.EffectiveScope().IsWrite()
		}
	}
	return source
}

// OnWorkerBranch reports the isolated branch root for a worker child session,
// or ("", false) when the session runs on the live project tree.
func (m *Service) OnWorkerBranch(ctx context.Context, sess *api.Session) (string, bool) {
	if sess == nil || strings.TrimSpace(sess.ParentSessionID) == "" {
		return "", false
	}
	jobID := workercontext.Job(ctx)
	if m != nil && m.tasks != nil && jobID != "" {
		if task, ok := m.tasks.Get(jobID); ok && task != nil {
			if root := strings.TrimSpace(task.WorkspaceRoot); root != "" {
				return root, true
			}
		}
	}
	if m != nil {
		m.obsMu.RLock()
		st := lookupStateLocked(&m.WorkspaceTrackerRegistry, jobID, strings.TrimSpace(sess.ID), "")
		var branchRoot string
		if st != nil {
			branchRoot = strings.TrimSpace(st.BranchRoot)
		}
		m.obsMu.RUnlock()
		if branchRoot != "" {
			return branchRoot, true
		}
	}
	if wsPath := strings.TrimSpace(sess.WorkspacePath); wsPath != "" {
		if _, err := workspace.LoadBranchLayout(wsPath); err == nil {
			return wsPath, true
		}
	}
	return "", false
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
	jobID := strings.TrimSpace(tctx.Identity.WorkerJobID)
	m.RecordUpperWrite(jobID, "", "", tctx.Source.WorkerBranchRoot, tctx.Source.Roots, relPath)
	sessionID := strings.TrimSpace(tctx.Identity.HandoffSessionID)
	agent := strings.TrimSpace(tctx.Identity.HandoffAgentID)
	projectID := strings.TrimSpace(tctx.Identity.ProjectID)
	var res *call.ReservationResult
	if sessionID != "" && agent != "" && m.calls != nil {
		if projectID == "" {
			return fmt.Errorf("worker write requires project_id")
		}
		var err error
		res, err = m.calls.Reserve(ctx, sessionID, []string{relPath}, agent)
		if err != nil {
			return err
		}
	}
	rootID := strings.TrimSpace(tctx.Source.ActiveRootID)
	exactPath := relPath
	if len(tctx.Source.Roots) > 0 {
		if abs, root, err := projectroot.ResolveAbs(tctx.Source.Roots, tctx.Source.ActiveRootID, relPath); err == nil {
			rootID = strings.TrimSpace(root.ID)
			if rel, relErr := filepath.Rel(root.Path, abs); relErr == nil {
				exactPath = filepath.ToSlash(rel)
			}
		}
	}
	var others []string
	if m.Touches != nil {
		others = m.Touches.RecordTouchAndOthers(projectID, rootID, exactPath, jobID)
	}
	blocked := false
	if res != nil {
		if holder := strings.TrimSpace(res.BlockedBy[relPath]); holder != "" && holder != jobID {
			blocked = true
			if !slices.Contains(others, holder) {
				others = append(others, holder)
			}
		} else if slices.Contains(res.Blocked, relPath) {
			blocked = true
			if len(others) == 0 {
				others = append(others, "other")
			}
		}
	}
	if len(others) > 0 && tctx.Effects.Out != nil {
		notify := false
		for _, other := range others {
			if m.Touches == nil || m.Touches.MarkOverlapNotified(jobID, other, rootID, exactPath) {
				notify = true
			}
		}
		if notify {
			outcome := "overlap_reserved"
			if blocked {
				outcome = "blocked"
			}
			tctx.Effects.Out.WithLock(func(out *tools.ToolInvocationOut) {
				out.Facts = out.Facts.WithRecordOutcomeNotices(guidance.RecordOutcomeNotice{
					Relation: string(recordrelations.PathReservations),
					RowID:    relPath,
					Outcome:  outcome,
				})
			})
		}
	}
	return nil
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
	tctx.Source.WorkerBranchRoot = root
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
