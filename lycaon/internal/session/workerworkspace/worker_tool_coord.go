package workerworkspace

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/call"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerrecords"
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

// heldReviewAssignments lists the review assignments of one worker job.
func (m *Service) heldReviewAssignments(ctx context.Context, jobID string) (map[string]bool, error) {
	if m.reviewAssignments == nil {
		return nil, nil
	}
	binding, err := m.reviewAssignments.ReviewBinding(ctx, jobID)
	if err != nil {
		return nil, fmt.Errorf("review assignment lookup: %w", err)
	}
	if binding == nil || strings.TrimSpace(binding.ID) == "" {
		return nil, nil
	}
	return map[string]bool{strings.TrimSpace(binding.ID): true}, nil
}

// RecordTopology is what decides which record relations a session can have rows
// of before any call runs: whether it is a worker, and the reviews it holds.
func (m *Service) RecordTopology(ctx context.Context, sess *api.Session) (recordrelations.Topology, error) {
	top := recordrelations.Topology{SessionID: sess.ID, IsWorker: sess.IsWorkerChild()}
	jobID := workercontext.Job(ctx)
	if !top.IsWorker || jobID == "" {
		return top, nil
	}
	var err error
	top.ReviewAssignments, err = m.heldReviewAssignments(ctx, jobID)
	return top, err
}

// ErrBranchUnclaimed reports a worker whose branch only its own run may claim.
var ErrBranchUnclaimed = errors.New("worker branch unclaimed")

// ErrWorkerFinished reports a worker job that has ended.
var ErrWorkerFinished = errors.New("worker job finished")

// Enrich binds child-session worker state, claiming the worker's branch.
func (m *Service) Enrich(ctx context.Context, sess *api.Session, tctx tools.ToolContext) (tools.ToolContext, error) {
	task, err := m.workerTask(ctx, sess, tctx)
	if err != nil || task == nil {
		return tctx, err
	}
	claims, err := claimsBranch(task)
	if err != nil {
		return tctx, err
	}
	if claims {
		if m.branches == nil {
			return tctx, fmt.Errorf("worker branch claim not available")
		}
		claimed, err := m.branches.ClaimWorkerBranch(ctx, task.ID)
		if err != nil {
			return tctx, fmt.Errorf("claim worker branch: %w", err)
		}
		if claimed == nil || strings.TrimSpace(claimed.WorkspaceRoot) == "" {
			return tctx, fmt.Errorf("claim worker branch returned no folder")
		}
		task = claimed
	}
	tctx, err = m.bindTask(ctx, sess, tctx, task)
	if err != nil {
		return tctx, err
	}
	root := strings.TrimSpace(task.WorkspaceRoot)
	if root != "" && !tctx.Source.ReadOnly {
		if _, err := m.BindPreparedBranch(root, task.ID, sess.ID); err != nil {
			return tctx, err
		}
	}
	m.EnsureTracker(task.ID, sess.ID, firstNonEmpty(task.WorkspacePath, sess.WorkspacePath), root, tctx.Source.Roots)
	return tctx, nil
}

// Observe binds child-session worker state for a host read on the worker's
// behalf. It never claims a branch or starts tracking.
func (m *Service) Observe(ctx context.Context, sess *api.Session, tctx tools.ToolContext) (tools.ToolContext, error) {
	task, err := m.workerTask(ctx, sess, tctx)
	if err != nil || task == nil {
		return tctx, err
	}
	if task.Status.IsTerminal() {
		return tctx, ErrWorkerFinished
	}
	claims, err := claimsBranch(task)
	if err != nil {
		return tctx, err
	}
	if claims {
		return tctx, ErrBranchUnclaimed
	}
	return m.bindTask(ctx, sess, tctx, task)
}

// claimsBranch reports a worker whose own folder, or whose view of the reviewed
// state, does not exist yet.
func claimsBranch(task *api.WorkerTask) (bool, error) {
	kind := workerrecords.WorkspaceKindOf(task)
	if kind == api.WorkerWorkspaceKindUnreadable {
		return false, fmt.Errorf("%w: workspace kind unreadable", ErrTaskUnavailable)
	}
	needsFolder := kind == api.WorkerWorkspaceKindOwnFolder || kind == api.WorkerWorkspaceKindReviewedState
	return needsFolder && strings.TrimSpace(task.WorkspaceRoot) == "", nil
}

// workerTask reads the job a worker session runs. It is nil outside a worker.
func (m *Service) workerTask(ctx context.Context, sess *api.Session, tctx tools.ToolContext) (*api.WorkerTask, error) {
	if !sess.IsWorkerChild() {
		return nil, nil
	}
	jobID := strings.TrimSpace(tctx.Identity.WorkerJobID)
	if jobID == "" {
		jobID = workercontext.Job(ctx)
	}
	if m == nil || m.tasks == nil {
		if jobID == "" {
			return nil, nil
		}
		return nil, fmt.Errorf("%w: no task reader", ErrTaskUnavailable)
	}
	if jobID == "" {
		return nil, fmt.Errorf("worker job id required")
	}
	task, found, err := m.tasks.ReadTask(ctx, jobID)
	if err != nil {
		return nil, fmt.Errorf("read worker task: %w", err)
	}
	if !found || task == nil {
		return nil, fmt.Errorf("%w: job not found", ErrTaskUnavailable)
	}
	return task, nil
}

// bindTask scopes a tool context to a worker's task and workspace.
func (m *Service) bindTask(ctx context.Context, sess *api.Session, tctx tools.ToolContext, task *api.WorkerTask) (tools.ToolContext, error) {
	var err error
	parentID := strings.TrimSpace(sess.ParentSessionID)
	tctx.Source.ReadOnly = tctx.Source.ReadOnly || !task.EffectiveScope().IsWrite()
	open := !task.Status.IsTerminal()
	tctx.Host.CoordinationOpen = func(context.Context) (bool, error) { return open, nil }
	tctx.Identity.WorkerJobID = task.ID
	tctx.Identity.WorkerRecordID = strings.TrimSpace(task.WorkerRecordID)
	tctx.Identity.WorkerLegID = strings.TrimSpace(task.LegID)
	// SandboxID is left empty until an actual isolation-owner binding supplies it;
	// task.RunnerID selects an execution runner and does not establish distinct sandbox ownership.
	if tctx.Host.ReviewAssignments, err = m.heldReviewAssignments(ctx, task.ID); err != nil {
		return tctx, err
	}
	// Ordinary read rounds use the project. A reviewer reads the sealed subject.
	tctx.Source.SourceWorkspaceKind = api.SourceWorkspaceKindProject
	tctx.Identity.ParentSessionID = parentID
	if tctx.Identity.RootSessionID == "" {
		tctx.Identity.RootSessionID = sessiontree.Root(sess)
	}
	tctx.Identity.HandoffSessionID = parentID
	tctx.Identity.HandoffAgentID = task.ID
	tctx.Source.WorkerCoord = m
	// A write worker's branch is its own; a reviewer's view is read-only.
	if root := strings.TrimSpace(task.WorkspaceRoot); root != "" {
		tctx, err = m.bindTaskFolder(ctx, tctx, task, root)
		if err != nil {
			return tctx, err
		}
	}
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

// BeforeWorkerWrite checks scope and reserves the target for this worker.
func (m *Service) BeforeWorkerWrite(ctx context.Context, tctx tools.ToolContext, relPath string) error {
	if m == nil || strings.TrimSpace(tctx.Identity.WorkerJobID) == "" {
		return nil
	}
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
	sessionID := strings.TrimSpace(tctx.Identity.HandoffSessionID)
	agent := strings.TrimSpace(tctx.Identity.HandoffAgentID)
	if sessionID == "" || agent == "" || m.calls == nil {
		return nil
	}
	res, err := m.calls.Reserve(ctx, sessionID, []string{relPath}, agent)
	if err != nil {
		return err
	}
	for _, file := range res.Files {
		m.Touches.reserve(tctx.Identity.WorkerJobID, tctx.Identity.WorkerRecordID, layeredfs.QualifiedPath{RootID: file.RootID, Rel: file.Path}, file.Holder)
	}
	return nil
}

// AfterWorkerWrite makes the committed path visible before publishing the board.
func (m *Service) AfterWorkerWrite(ctx context.Context, tctx tools.ToolContext, facts tools.WorkerFileObservationFacts) {
	if m == nil {
		return
	}
	job := tctx.Identity.WorkerJobID
	m.RecordUpperWriteWithFacts(job, tctx.Identity.SessionID, tctx.ActiveRootPath(), tctx.Source.WorkerBranchRoot, tctx.Source.Roots, facts)
	path := layeredfs.QualifiedPath{RootID: facts.RootID, Rel: facts.RelPath}
	m.Touches.RecordTouch(job, path, tctx.Source.Roots, tctx.Source.ActiveRootID)
	if tctx.Effects.Out != nil {
		if display, outcome := m.Touches.overlap(job, path); outcome != "" {
			tctx.Effects.Out.WithLock(func(out *tools.ToolInvocationOut) {
				out.Facts = out.Facts.WithRecordOutcomeNotices(guidance.RecordOutcomeNotice{
					Relation: recordrelations.PathReservations, RowID: display, Outcome: outcome,
				})
			})
		}
	}
	if m.events != nil && strings.TrimSpace(tctx.Identity.ProjectID) != "" {
		m.events.PublishBoard(ctx, strings.TrimSpace(tctx.Identity.ProjectID), strings.TrimSpace(tctx.Identity.HandoffSessionID))
	}
}

// EnsureBranch ensures a write worker has an isolated branch.
func (m *Service) EnsureBranch(ctx context.Context, tctx tools.ToolContext) (tools.ToolContext, error) {
	if m == nil {
		return tctx, nil
	}
	if strings.TrimSpace(tctx.Source.WorkerBranchRoot) != "" {
		if err := m.checkBranch(ctx, tctx.Source.WorkerBranchRoot); err != nil {
			return tctx, err
		}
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
	root := strings.TrimSpace(task.WorkspaceRoot)
	if root == "" {
		if workerrecords.WorkspaceKindOf(task) != api.WorkerWorkspaceKindProject {
			return tctx, fmt.Errorf("worker branch claim returned empty root")
		}
		tctx.Source.SourceWorkspaceKind = api.SourceWorkspaceKindProject
		return tctx, nil
	}
	tctx.Source.ReadOnly = tctx.Source.ReadOnly || !task.EffectiveScope().IsWrite()
	tctx, err = m.bindTaskFolder(ctx, tctx, task, root)
	if err != nil {
		return tctx, err
	}
	if !tctx.Source.ReadOnly {
		if _, err := m.BindPreparedBranch(root, task.ID, ""); err != nil {
			return tctx, err
		}
	}
	m.EnsureTracker(jobID, "", task.WorkspacePath, root, tctx.Source.Roots)
	return tctx, nil
}

func (m *Service) checkBranch(ctx context.Context, root string) error {
	if m.branches == nil {
		return fmt.Errorf("worker branch service unavailable")
	}
	return m.branches.CheckFolder(ctx, root)
}

func (m *Service) bindTaskFolder(ctx context.Context, tctx tools.ToolContext, task *api.WorkerTask, root string) (tools.ToolContext, error) {
	if err := m.checkBranch(ctx, root); err != nil {
		tctx.Source.BranchWorkspace = nil
		return tctx, err
	}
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
