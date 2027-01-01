package worker

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workeridentity"
	"github.com/lycaon/lycaon/internal/workerplan"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// TaskToolDeps wires the native task spawn tool.
type TaskToolDeps struct {
	Coordination     *workeradmission.Coordination
	Lanes            *WorkerLanes
	Queue            WorkerQueue
	Tasks            *TaskReads
	Agents           orchestration.AgentRegistry
	Workers          WorkersConfig
	ComposePrompt    ComposePrompt
	WebSearchEnabled func() bool
	Workflow         WorkflowTasks
	// WorkflowWork resolves dispatch constraints for an active workflow work id.
	WorkflowWork func(context.Context, string, string) (spawn.WorkflowWork, bool, error)
	TaskReceipt  func(context.Context, string, string) (*api.WorkerTask, error)
	// WorkerRecords records the worker each task starts and its first round.
	WorkerRecords *workerrecords.Store
	// Reviews binds a reviewer to the sealed result it reads.
	Reviews ReviewBinder
	// Plan resolves a task to its planned worker and gates its admission.
	Plan *workerplan.Service
	// HeadSHA records the workspace's Git base revision when an ad-hoc worker starts.
	HeadSHA workerplan.HeadSHAReader
}

// ComposePrompt renders a task's assignment. review is what a workflow review
// task reviews.
type ComposePrompt func(ctx context.Context, tctx tools.ToolContext, agentType string, brief api.WorkerTaskCharter, task *api.WorkerTask, review *reviewcoverage.Binding) (string, error)

// WorkflowTasks binds tasks to the session's workflow. Binding records nothing;
// a review is recorded in the transaction that adds its job.
type WorkflowTasks interface {
	BindWorkflowTask(ctx context.Context, tctx tools.ToolContext, workID string, task *api.WorkerTask) (*reviewcoverage.Reservation, error)
	RecordReviewTx(ctx context.Context, tx *sql.Tx, reservation reviewcoverage.Reservation) error
}

// ReviewBinder names a review's subject and accounts for it in the transaction
// that starts the review.
type ReviewBinder interface {
	Review(ctx context.Context, actor workerrecords.Actor, resultID string) (workerrecords.ReviewSubject, error)
	NoteReviewAccounted(sessionID, jobID string)
	stoppedWorkerReader
	// WorkerView reads a worker by its name.
	WorkerView(ctx context.Context, actor workerrecords.Actor, name string) (workerstate.View, error)
}

// IdentityResolver reads the same sources at admission and again at execution.
func (d TaskToolDeps) IdentityResolver() workeradmission.TaskIdentityResolver {
	r := workeradmission.TaskIdentityResolver{WorkflowWork: d.resolveWorkflowWork}
	if d.WorkerRecords != nil && d.Tasks != nil {
		r.Result, r.ReadTask = d.WorkerRecords.Result, d.Tasks.ReadTask
	}
	return r
}

func (d TaskToolDeps) resolveWorkflowWork(ctx context.Context, sessionID, workID string) (spawn.WorkflowWork, bool, error) {
	if d.WorkflowWork != nil {
		work, found, err := d.WorkflowWork(ctx, sessionID, workID)
		if err != nil || found {
			return work, found, err
		}
	}
	return d.Plan.ResolvePlannedWorkflowWork(ctx, sessionID, workID)
}

var taskToolLog = observability.LazyComponent("task_tool")

// RegisterTaskTool registers task(agent_type, brief, files?) for coordinator spawns.
func RegisterTaskTool(reg *tools.DefaultRegistry, deps TaskToolDeps) error {
	if reg == nil || deps.Queue == nil || deps.Agents == nil || deps.WorkerRecords == nil || deps.Reviews == nil || deps.Plan == nil || deps.ComposePrompt == nil {
		return fmt.Errorf("registry, queue, agents, worker records, reviews, plan and compose prompt required")
	}
	starts := &WorkerStarts{deps: deps, identity: deps.IdentityResolver()}
	return reg.Register("task", func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		req, err := newStartRequest(args, tctx)
		if err != nil {
			return "", err
		}
		started, replayed, err := starts.Replay(ctx, req)
		if err != nil {
			return "", err
		}
		if !replayed {
			prepared, err := starts.Prepare(ctx, req)
			if err != nil {
				return "", err
			}
			if started, err = starts.Start(ctx, prepared); err != nil {
				return "", err
			}
		}
		scope := project.ScopeFromToolContext(tctx.Identity.ProjectID, tctx.Source.ActiveRootID, tctx.Source.Roots, tctx.ActiveRootPath())
		return taskEnqueueOutput(tctx, scope, started)
	})
}

func taskIncludesLinkedCheckout(tctx tools.ToolContext, scope project.ProjectScope, task api.WorkerTask) bool {
	eff := task.EffectiveScope()
	if !eff.IsWrite() {
		return false
	}
	paths := eff.Paths
	if len(paths) == 0 {
		paths = task.Files
	}
	for _, root := range []string{scope.WorkspacePath, task.WorkspacePath, tctx.ActiveRootPath()} {
		if gitrepo.ScopeIncludesLinkedCheckout(root, paths) {
			return true
		}
	}
	for _, r := range tctx.Source.Roots {
		if gitrepo.ScopeIncludesLinkedCheckout(r.Path, paths) {
			return true
		}
	}
	return false
}

func taskEnqueueOutput(tctx tools.ToolContext, scope project.ProjectScope, started StartedWorker) (string, error) {
	task, worker, reviewed := started.Task, started.Worker, started.Reviewed
	if task.Status == api.WorkerStatusCanceled {
		return "", roundCanceledReject("task", worker)
	}
	jobID, childSessionID, agentType := task.ID, task.ChildSessionID, task.AgentType
	if tctx.Effects.Out != nil {
		tctx.Effects.Out.OwnerRef = jobID
		tctx.Effects.Out.Dispatch = &api.WorkerDispatch{
			WorkerID: jobID, ChildSessionID: childSessionID, AgentType: agentType,
			Label: workeridentity.DisplayLabel(worker, agentType, workeridentity.WorkspaceKey(scope.ProjectID, task.WorkerRecordID, jobID)),
		}
	}
	taskToolLog.Info("task enqueued",
		"parent_session_id", tctx.Identity.SessionID,
		"job_id", jobID,
		"agent_type", agentType,
		"project_id", scope.ProjectID,
		"workspace_path", scope.WorkspacePath,
	)

	out := map[string]any{
		"worker":             worker,
		"agent_type":         agentType,
		"status":             "enqueued",
		"scope_mode":         task.EffectiveScope().Mode,
		"sibling_files_live": false,
	}
	if reviewed.WorkerStoppedWithWorkLeft {
		out["reviewed_worker"] = reviewed.Worker
		out["worker_stopped_with_work_left"] = true
	}
	if reviewed.WorkerStateUnavailable {
		out["worker_state_unavailable"] = true
	}
	switch workerrecords.WorkspaceKindOf(&task) {
	case api.WorkerWorkspaceKindOwnFolder:
		out["workspace_kind"] = "private_snapshot"
		if task.EffectiveScope().IsWrite() && taskIncludesLinkedCheckout(tctx, scope, task) {
			out["linked_checkout"] = true
			out["vcs_access"] = false
			out["vcs_note"] = "Scope includes a linked worktree or submodule without VCS access in this workspace; route history or branch work to a read-scoped leg or the coordinator."
		}
	case api.WorkerWorkspaceKindReviewedState:
		out["workspace_kind"] = "reviewed_state"
	case api.WorkerWorkspaceKindProject:
		out["workspace_kind"] = "primary"
	case api.WorkerWorkspaceKindUnreadable:
		out["workspace_kind"] = "unreadable"
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return "", fmt.Errorf("encode task result: %w", err)
	}
	return string(raw), nil
}

func taskToolArgsDigest(args map[string]any, tctx tools.ToolContext) (string, error) {
	canonical := struct {
		SessionID    string         `json:"session_id"`
		ProjectID    string         `json:"project_id"`
		ActiveRootID string         `json:"active_root_id"`
		Args         map[string]any `json:"args"`
	}{
		SessionID: strings.TrimSpace(tctx.Identity.SessionID), ProjectID: strings.TrimSpace(tctx.Identity.ProjectID),
		ActiveRootID: strings.TrimSpace(tctx.Source.ActiveRootID), Args: args,
	}
	raw, err := json.Marshal(canonical)
	if err != nil {
		return "", fmt.Errorf("encode task arguments: %w", err)
	}
	digest := sha256.Sum256(raw)
	return fmt.Sprintf("%x", digest[:]), nil
}
