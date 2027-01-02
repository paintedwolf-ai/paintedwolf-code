package workerworkspace

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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

// ErrTaskUnread marks a transient task lookup failure that another attempt can retry.
var ErrTaskUnread = errors.New("worker task could not be read")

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
	if claims || m.lacksRecordedFolder(ctx, task) {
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
		if claimed.ID != task.ID {
			return tctx, ErrTaskUnavailable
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
	return m.bindAsItIs(ctx, sess, tctx, task)
}

// bindAsItIs binds what the worker has now. Only the worker's own work claims its
// folder or fills it again.
func (m *Service) bindAsItIs(ctx context.Context, sess *api.Session, tctx tools.ToolContext, task *api.WorkerTask) (tools.ToolContext, error) {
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

// lacksRecordedFolder reports an open write job whose recorded folder a restart or a returned disk
// left without its contents. A folder that cannot be checked is left to the binding, which names why.
func (m *Service) lacksRecordedFolder(ctx context.Context, task *api.WorkerTask) bool {
	root := strings.TrimSpace(task.WorkspaceRoot)
	if root == "" || task.Status.IsTerminal() || !task.EffectiveScope().IsWrite() || m.checkBranch(ctx, root) != nil {
		return false
	}
	present, err := workspace.BranchTreePresent(root)
	return err == nil && !present
}

// workerTask reads the job a worker session runs. It is nil outside a worker.
func (m *Service) workerTask(ctx context.Context, sess *api.Session, tctx tools.ToolContext) (*api.WorkerTask, error) {
	if !sess.IsWorkerChild() {
		return nil, nil
	}
	jobID := strings.TrimSpace(tctx.Identity.WorkerJobID)
	if active := workercontext.Job(ctx); active != "" {
		if jobID != "" && jobID != active {
			return nil, ErrTaskUnavailable
		}
		jobID = active
	}
	if jobID == "" && (m == nil || m.tasks == nil) {
		return nil, nil
	}
	task, err := m.readTask(ctx, jobID)
	if err != nil {
		return nil, err
	}
	parentID := strings.TrimSpace(sess.ParentSessionID)
	if task.ID != jobID || task.ChildSessionID != "" && task.ChildSessionID != sess.ID || task.ParentSessionID != "" && task.ParentSessionID != parentID {
		return nil, ErrTaskUnavailable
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
		if err := m.bindTaskBranch(ctx, &tctx, task, sess.ID); err != nil {
			return tctx, err
		}
	}
	return tctx, nil
}

// BoardRoots lists the folders a session works in, also a finished worker's. It
// only looks.
func (m *Service) BoardRoots(ctx context.Context, sess *api.Session) ([]projectroot.RootRef, error) {
	roots, err := m.workspace.Roots(ctx, sess)
	if err != nil {
		return nil, err
	}
	tctx := tools.ToolContext{Source: tools.InvocationSource{Roots: roots, ActiveRootID: sess.WorkspaceRootID}}
	task, err := m.workerTask(ctx, sess, tctx)
	if err != nil {
		return nil, err
	}
	if task == nil {
		return roots, nil
	}
	if tctx, err = m.bindAsItIs(ctx, sess, tctx, task); err != nil {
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

// CheckWorkerScope refuses a change of path when the round only reads, when the store
// has no job for it, or when that job could not be read.
func (m *Service) CheckWorkerScope(ctx context.Context, tctx tools.ToolContext, path string) error {
	jobID := strings.TrimSpace(tctx.Identity.WorkerJobID)
	if m == nil || m.tasks == nil || jobID == "" {
		return nil
	}
	task, err := m.readTask(ctx, jobID)
	if err != nil {
		return err
	}
	scope := task.EffectiveScope()
	if scope.IsWrite() {
		return nil
	}
	return &toolrejection.ToolReject{
		Code: policycode.TaskScopeReadMutationDenied,
		Data: map[string]any{
			"path":       path,
			"agent_type": strings.TrimSpace(task.AgentType),
			"scope_mode": string(scope.Mode),
		},
	}
}

// BeforeWorkerWrite reserves the targets for this worker.
func (m *Service) BeforeWorkerWrite(ctx context.Context, tctx tools.ToolContext, targets ...tools.WorkerWriteTarget) error {
	if m == nil || strings.TrimSpace(tctx.Identity.WorkerJobID) == "" {
		return nil
	}
	var paths []string
	for _, target := range targets {
		if target.RootID != "" {
			paths = append(paths, target.Path)
		}
	}
	sessionID := strings.TrimSpace(tctx.Identity.HandoffSessionID)
	agent := strings.TrimSpace(tctx.Identity.HandoffAgentID)
	if len(paths) == 0 || sessionID == "" || agent == "" || m.calls == nil {
		return nil
	}
	m.Touches.reserving.Lock()
	defer m.Touches.reserving.Unlock()
	res, err := m.calls.Reserve(ctx, sessionID, paths, agent)
	if err != nil {
		return err
	}
	for i, file := range res.Files {
		m.Touches.reserve(tctx.Identity.WorkerJobID, tctx.Identity.WorkerRecordID, layeredfs.QualifiedPath{RootID: file.RootID, Rel: file.Path},
			hold{holder: file.Holder, nested: file.Nested, added: file.Added, spelling: paths[i]}, tctx.Identity.ToolCallID)
	}
	return nil
}

// UnconfirmedWorkerWrite keeps the reservation of a change that may have landed.
func (m *Service) UnconfirmedWorkerWrite(jobID, rootID, relPath string) {
	if m != nil {
		m.Touches.settleHold(jobID, layeredfs.QualifiedPath{RootID: rootID, Rel: relPath})
	}
}

// EndWorkerCall releases what the call reserved for changes that did not land.
func (m *Service) EndWorkerCall(ctx context.Context, tctx tools.ToolContext) {
	job := strings.TrimSpace(tctx.Identity.WorkerJobID)
	if m == nil || m.Touches == nil || job == "" || m.calls == nil {
		return
	}
	m.Touches.reserving.Lock()
	defer m.Touches.reserving.Unlock()
	unused := m.Touches.endCall(job, tctx.Identity.ToolCallID)
	if len(unused) == 0 {
		return
	}
	sessionID, agent := strings.TrimSpace(tctx.Identity.HandoffSessionID), strings.TrimSpace(tctx.Identity.HandoffAgentID)
	if err := m.calls.Release(context.WithoutCancel(ctx), sessionID, unused, agent); err != nil {
		slog.WarnContext(ctx, "unused worker reservations were not released", "component", "worker_workspace", "job_id", job, "error", err)
	}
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
		claims := m.Touches.overlap(job, path)
		var notices []guidance.RecordOutcomeNotice
		for _, conflict := range claims.conflicts(m.changesCanLand) {
			notices = append(notices, guidance.RecordOutcomeNotice{
				Relation: recordrelations.PathReservations, RowID: claims.display, Outcome: conflict.Outcome(), Other: conflict.Nested,
			})
		}
		if len(notices) > 0 {
			tctx.Effects.Out.WithLock(func(out *tools.ToolInvocationOut) {
				out.Facts = out.Facts.WithRecordOutcomeNotices(notices...)
			})
		}
	}
	if m.events != nil && strings.TrimSpace(tctx.Identity.ProjectID) != "" {
		m.events.PublishBoard(ctx, strings.TrimSpace(tctx.Identity.ProjectID), strings.TrimSpace(tctx.Identity.HandoffSessionID))
	}
}

// changesCanLand reports whether the changes of a job can still land. A job
// that cannot be read counts as one whose changes can.
func (m *Service) changesCanLand(jobID string) bool {
	if m.tasks == nil {
		return true
	}
	task, ok := m.tasks.Get(jobID)
	return !ok || task == nil || task.ChangesCanLand()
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
	if err := m.bindTaskBranch(ctx, &tctx, task, tctx.Identity.SessionID); err != nil {
		return tctx, err
	}
	if !tctx.Source.ReadOnly {
		if _, err := m.BindPreparedBranch(root, task.ID, tctx.Identity.SessionID); err != nil {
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
