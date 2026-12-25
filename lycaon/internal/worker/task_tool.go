package worker

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workeridentity"
	"github.com/lycaon/lycaon/internal/workerplan"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// TaskToolDeps wires the native task spawn tool.
type TaskToolDeps struct {
	Queue            WorkerQueue
	Agents           orchestration.AgentRegistry
	Workers          WorkersConfig
	ComposePrompt    func(ctx context.Context, tctx tools.ToolContext, agentType string, brief api.WorkerTaskCharter, task *api.WorkerTask) (string, error)
	WebSearchEnabled func() bool
	BindWorkflowTask func(context.Context, tools.ToolContext, string, *api.WorkerTask) error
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
	// CoordinationGate enforces coordination record profile and rule eligibility.
	CoordinationGate *workeradmission.CoordinationRecordsGate
}

// ReviewBinder names a review's subject and accounts for it once the
// reviewer's round is admitted.
type ReviewBinder interface {
	Review(ctx context.Context, actor workerrecords.Actor, resultID string) (workerrecords.ReviewSubject, error)
	ReviewStarted(ctx context.Context, actor workerrecords.Actor, op workerrecords.Op, subject workerrecords.ReviewSubject) error
	stoppedWorkerReader
}

// IdentityResolver supplies the same plan source to task admission and execution.
func (d TaskToolDeps) IdentityResolver() workeradmission.TaskIdentityResolver {
	return workeradmission.TaskIdentityResolver{WorkflowWork: d.resolveWorkflowWork}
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
	identityResolver := deps.IdentityResolver()
	return reg.Register("task", func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		sourceDigest, err := taskToolArgsDigest(args, tctx)
		if err != nil {
			return "", err
		}
		if replayed, handled, rErr := replayTaskCall(ctx, deps, tctx, sourceDigest); handled || rErr != nil {
			return replayed, rErr
		}
		identity, err := identityResolver.Resolve(ctx, tctx.Identity.SessionID, args)
		if err != nil {
			return "", err
		}
		if tctx.Source.AskMode {
			if err := workeradmission.RequireAskReadScope("task", identity.MutationCapable, true, identity.Scope); err != nil {
				return "", err
			}
		}
		agentType := identity.AgentType
		agentDef, err := deps.Agents.Get(agentType)
		if err != nil {
			return "", &toolrejection.ToolReject{
				Code: policycode.WorkerTypeUnavailable,
				Data: map[string]any{"agent_type": agentType, "reason": "unknown_agent_type"},
			}
		}
		start := workeradmission.CoordinationStartInput{
			Tool:          "task",
			ProjectID:     tctx.Identity.ProjectID,
			SessionID:     tctx.Identity.SessionID,
			RootSessionID: tctx.ChatSessionID(),
			CallerProfile: tctx.ProfileID(),
			WorkerProfile: agentDef.ToolProfile,
			AgentType:     agentType,
		}
		if err := deps.CoordinationGate.CheckStart(ctx, start); err != nil {
			return "", err
		}
		brief, err := plannedTaskCharter(identity.Charter, args)
		if err != nil {
			return "", err
		}
		after, err := parseAfterWorkers(args)
		if err != nil {
			return "", err
		}
		files := parseTaskFilesArg(args)
		normalizedScope := identity.Scope
		scopePtr := &normalizedScope
		name, err := workerNameArg(args)
		if err != nil {
			return "", err
		}
		projScope := project.ScopeFromToolContext(tctx.Identity.ProjectID, tctx.Source.ActiveRootID, tctx.Source.Roots, tctx.ActiveRootPath())
		plannedWorker, after, files, err := applyPlannedWorkerTask(ctx, deps, tctx, projScope.ProjectID, identity.WorkflowWorkID, name, scopePtr, files, after)
		if err != nil {
			return "", err
		}
		subject, err := bindReviewSubject(ctx, deps, tctx, args, identity.WorkflowWorkID, after, normalizedScope)
		if err != nil {
			return "", err
		}
		if after, err = resolveTaskAddresses(ctx, deps, tctx, after, scopePtr); err != nil {
			return "", err
		}
		jobID := uuid.NewString()
		if !projScope.HasRoots && !prompts.AgentRunsWithoutWorkspace(agentType) {
			return "", &toolrejection.ToolReject{
				Code: policycode.WorkerWorkspaceRequired,
				Data: map[string]any{"agent_type": agentType, "reason": "project_roots_required"},
			}
		}
		if agentdef.DeclaresAny(agentType, agentdef.CapabilityExternal) && deps.WebSearchEnabled != nil && !deps.WebSearchEnabled() {
			return "", &toolrejection.ToolReject{
				Code: policycode.WebSearchDisabled,
				Data: map[string]any{"agent_type": agentType},
			}
		}
		task := api.WorkerTask{
			ID:              jobID,
			AfterWorkers:    after,
			ParentSessionID: tctx.Identity.SessionID,
			AgentType:       agentType,
			Brief:           brief.Goal,
			Scope:           scopePtr,
			Files:           files,
			ProjectID:       projScope.ProjectID,
			WorkspaceRootID: projScope.WorkspaceRootID,
			WorkspacePath:   projScope.WorkspacePath,
			SpawnReason:     api.SpawnReasonHumanRequest,
			// Held until its round is recorded, so no executor claims it
			// as work without a round.
			Status:          api.WorkerStatusHeld,
			ExecutionTarget: DefaultExecutionTarget(deps.Workers),
		}
		task.SourceToolCallID = strings.TrimSpace(tctx.Identity.ToolCallID)
		shownName := name
		if plannedWorker != nil {
			shownName = plannedWorker.Name
		}
		if err := askBeforeStart(ctx, deps.CoordinationGate, start, tctx, args, shownName, brief); err != nil {
			return "", err
		}
		if deps.BindWorkflowTask != nil {
			if err := deps.BindWorkflowTask(ctx, tctx, identity.WorkflowWorkID, &task); err != nil {
				return "", err
			}
		}
		composed, err := deps.ComposePrompt(ctx, tctx, agentType, brief, &task)
		if err != nil {
			return "", err
		}
		task.Prompt = composed
		if err := ApplyEnqueueDefaults(&task, projScope, deps.Workers); err != nil {
			return "", err
		}

		task.SourceArgsDigest = sourceDigest
		created, discardOnFail, err := ensureTaskWorker(ctx, deps, tctx, task, name, brief, plannedWorker)
		if err != nil {
			return "", err
		}
		enqueuedID, err := deps.Queue.Enqueue(ctx, task)
		if err != nil {
			if discardOnFail {
				if discardErr := deps.WorkerRecords.Discard(ctx, coordinatorActor(tctx), taskWorkerOp(tctx, "worker"), created.WorkerID); discardErr != nil {
					return "", errors.Join(err, discardErr)
				}
			}
			var active *ReviewAssignmentActiveError
			if errors.As(err, &active) {
				return "", &toolrejection.ToolReject{Code: policycode.ToolArgsInvalid, Data: map[string]any{"tool": "task", "field": "workflow_work_id", "reason": "review_assignment_already_active", "action": "wait_for_work", "job_ids": []string{active.JobID}, "workflow_work_id": task.WorkflowWorkID}}
			}
			return "", err
		}
		task.ID = enqueuedID
		workerName, err := startWorkerRound(ctx, deps, tctx, task, &created, subject)
		if err != nil {
			return "", err
		}
		var reviewed api.ResultWorkerState
		if subject != nil {
			if err := deps.Reviews.ReviewStarted(ctx, coordinatorActor(tctx), taskWorkerOp(tctx, "review"), *subject); err != nil {
				return "", err
			}
			reviewed = resultWorkerState(ctx, deps.Reviews, coordinatorActor(tctx), subject.ResultID)
		}
		if err := deps.Queue.ReleaseAdmitted(ctx, task.ID); err != nil {
			return "", err
		}
		return taskEnqueueOutput(tctx, projScope, task, workerName, reviewed)
	})
}

// askBeforeStart has the person answer where a rule asks before a worker
// starts, and then checks the start again: the rules may have changed meanwhile.
func askBeforeStart(ctx context.Context, gate *workeradmission.CoordinationRecordsGate, start workeradmission.CoordinationStartInput, tctx tools.ToolContext, args map[string]any, name string, brief api.WorkerTaskCharter) error {
	asks, err := gate.AsksPerson(ctx, start.ProjectID, start.SessionID, start.RootSessionID)
	if err != nil || !asks {
		return err
	}
	if tctx.Host.AskCoordination == nil {
		return &workeradmission.CoordinationAuthorityUnavailableError{Reason: "approval_card_unavailable"}
	}
	// Planned work names neither its agent nor its brief in the arguments.
	raw, err := json.Marshal(brief)
	if err != nil {
		return fmt.Errorf("encode brief: %w", err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return fmt.Errorf("decode brief: %w", err)
	}
	shown := maps.Clone(args)
	shown["agent_type"], shown["brief"] = start.AgentType, fields
	if name != "" {
		shown["name"] = name
	}
	if err := tctx.Host.AskCoordination(ctx, shown); err != nil {
		return err
	}
	return gate.CheckStart(ctx, start)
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

func taskEnqueueOutput(tctx tools.ToolContext, scope project.ProjectScope, task api.WorkerTask, worker string, reviewed api.ResultWorkerState) (string, error) {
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
	if task.EffectiveScope().IsWrite() {
		out["workspace_kind"] = "private_snapshot"
		if taskIncludesLinkedCheckout(tctx, scope, task) {
			out["linked_checkout"] = true
			out["vcs_access"] = false
			out["vcs_note"] = "Scope includes a linked worktree or submodule without VCS access in this workspace; route history or branch work to a read-scoped leg or the coordinator."
		}
	} else {
		out["workspace_kind"] = "primary"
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
