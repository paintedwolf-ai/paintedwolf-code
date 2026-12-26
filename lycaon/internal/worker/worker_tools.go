package worker

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workeridentity"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerplan"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// Coordinator tools that act on long-lived workers.
const (
	InstructWorkerTool = "instruct_worker"
	ShelveOverlayTool  = "shelve_overlay"
	WorkerHistoryTool  = "worker_history"
)

// WorkerToolDeps wires the worker tools.
type WorkerToolDeps struct {
	Ops              *workerops.Service
	Queue            WorkerQueue
	Tasks            WorkerTasks
	Workers          WorkersConfig
	Plan             *workerplan.Service
	BindWorkflowTask func(context.Context, tools.ToolContext, string, *api.WorkerTask) error
	ComposePrompt    func(context.Context, tools.ToolContext, string, api.WorkerTaskCharter, *api.WorkerTask) (string, error)
}

// RegisterWorkerTools registers instruct_worker, shelve_overlay and
// worker_history.
func RegisterWorkerTools(reg *tools.DefaultRegistry, deps WorkerToolDeps) error {
	if reg == nil || deps.Ops == nil || deps.Queue == nil || deps.Tasks == nil || deps.Plan == nil || deps.ComposePrompt == nil {
		return fmt.Errorf("registry, worker operations, queue, tasks, plan and compose prompt required")
	}
	for name, h := range map[string]tools.ToolHandler{
		InstructWorkerTool: instructWorkerHandler(deps),
		ShelveOverlayTool:  shelveOverlayHandler(deps),
		WorkerHistoryTool:  workerHistoryHandler(deps),
	} {
		if err := reg.Register(name, h); err != nil {
			return err
		}
	}
	return nil
}

func coordinatorActor(tctx tools.ToolContext) workerrecords.Actor {
	id := strings.TrimSpace(tctx.Identity.SessionID)
	return workerrecords.Actor{SessionID: id, Role: workerrecords.RoleCoordinator, PrincipalID: id}
}

// toolOp is a tool call's operation identity: a replayed call returns its
// first receipt.
func toolOp(tool string, tctx tools.ToolContext) (workerrecords.Op, error) {
	call := strings.TrimSpace(tctx.Identity.ToolCallID)
	if call == "" {
		return workerrecords.Op{}, fmt.Errorf("%s requires a tool call identity", tool)
	}
	return workerrecords.Op{ID: tool + ":" + strings.TrimSpace(tctx.Identity.SessionID) + ":" + call}, nil
}

func instructWorkerHandler(deps WorkerToolDeps) tools.ToolHandler {
	return func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		op, err := toolOp(InstructWorkerTool, tctx)
		if err != nil {
			return "", err
		}
		in := workerops.Instruction{
			AskMode: tctx.Source.AskMode,
			Worker:  strings.TrimSpace(stringArg(args["worker"])), Instructions: strings.TrimSpace(stringArg(args["instructions"])),
			Goal: strings.TrimSpace(stringArg(args["brief"])), AgentType: strings.TrimSpace(stringArg(args["agent_type"])),
		}
		if !tctx.Turn.TurnWorkerRoster.Unreadable && tctx.Turn.TurnWorkerRoster.Known {
			if expected, observed := tctx.Turn.TurnWorkerRoster.Rounds[in.Worker]; observed {
				in.RoundCheck = workerops.RoundCheckExact
				in.ExpectedRound = expected
			} else {
				in.RoundCheck = workerops.RoundCheckAbsent
			}
		}
		if in.Worker == "" || in.Instructions == "" {
			return "", fmt.Errorf("worker and instructions are required")
		}
		var started api.WorkerTask
		receipt, err := deps.Ops.Instruct(ctx, coordinatorActor(tctx), op, in, roundEnqueuer(deps, tctx, args, &started))
		if err != nil {
			var tooLarge *workerrecords.MessageTooLargeError
			if errors.As(err, &tooLarge) {
				return "", toolrejection.WorkerMessageTooLarge(InstructWorkerTool, "instructions", tooLarge.Bytes, tooLarge.Cap)
			}
			return "", ToolRejectFromError(InstructWorkerTool, in.Worker, in.AgentType, err)
		}
		if tctx.Effects.Out != nil {
			tctx.Effects.Out.Instruction = &api.WorkerInstructReceipt{Outcome: receipt.Outcome, Round: receipt.Round, InstructionSeq: receipt.InstructionSeq}
			if receipt.JobID != "" {
				tctx.Effects.Out.OwnerRef = receipt.JobID
			}
			if receipt.UnseenRounds > 0 {
				tctx.Effects.Out.Facts = tctx.Effects.Out.Facts.WithFeedback(policycode.WorkerStartedInNewChat, map[string]any{
					"worker": receipt.Worker, "unseen_rounds": receipt.UnseenRounds,
				}, nil)
			}
			// The new round's completion lands on this result, as a task's does.
			if receipt.Outcome == api.WorkerInstructOutcomeStarted && receipt.JobID != "" {
				agentType := started.AgentType
				if agentType == "" {
					agentType = receipt.AgentType
				}
				key := workeridentity.WorkspaceKey(tctx.Identity.ProjectID, started.WorkerRecordID, receipt.JobID)
				tctx.Effects.Out.Dispatch = &api.WorkerDispatch{
					WorkerID: receipt.JobID, ChildSessionID: started.ChildSessionID, AgentType: agentType,
					Label: workeridentity.DisplayLabel(receipt.Worker, agentType, key),
				}
			} else if receipt.Outcome != "" {
				tctx.Effects.Out.StateCardFact(api.ActionFact{
					Kind:  api.ActionFactWorker,
					Role:  receipt.AgentType,
					State: string(receipt.Outcome),
				})
			}
		}
		raw, err := json.Marshal(receipt)
		return string(raw), err
	}
}

// roundEnqueuer enqueues a new round's job on the worker's own child session
// and records it in started. The job's prompt is the instruction, with the new
// brief when the goal changed; the conversation carries everything else.
func roundEnqueuer(deps WorkerToolDeps, tctx tools.ToolContext, args map[string]any, started *api.WorkerTask) workerops.Enqueuer {
	return func(ctx context.Context, job workerops.RoundJob, admit workerops.RoundAdmitter) (workerrecords.RoundReceipt, error) {
		w := job.Worker
		agent, mode := w.AgentType, w.ScopeMode
		if job.AgentType != "" {
			agent, mode = job.AgentType, job.ScopeMode
		}
		charter := w.Charter
		if job.Goal != "" {
			charter = api.WorkerTaskCharter{Goal: job.Goal}
		}
		// A worker started without a charter works toward its instruction.
		if charter.Goal == "" {
			charter.Goal = job.Instructions
		}
		digest, err := instructArgsDigest(args, tctx)
		if err != nil {
			return workerrecords.RoundReceipt{}, err
		}
		scope := project.ScopeFromToolContext(tctx.Identity.ProjectID, tctx.Source.ActiveRootID, tctx.Source.Roots, tctx.ActiveRootPath())
		taskScope, err := nextRoundScope(ctx, deps.Tasks, job, api.TaskScopeMode(mode))
		if err != nil {
			return workerrecords.RoundReceipt{}, err
		}
		outcome, err := deps.Plan.CheckRoundAdmission(ctx, workerplan.RoundAdmissionRequest{
			Actor:      coordinatorActor(tctx),
			Tool:       InstructWorkerTool,
			ProjectID:  scope.ProjectID,
			Worker:     w,
			ScopeMode:  string(taskScope.Mode),
			WritePaths: taskScope.Paths,
		})
		if err != nil {
			return workerrecords.RoundReceipt{}, err
		}
		if !outcome.Admitted() {
			return workerrecords.RoundReceipt{}, outcome.ToolError()
		}
		task := api.WorkerTask{
			ID:               uuid.NewString(),
			ParentSessionID:  w.SessionID,
			ChildSessionID:   w.ChildSessionID,
			AgentType:        agent,
			Prompt:           job.Instructions,
			Brief:            charter.Goal,
			Scope:            taskScope,
			Files:            append([]string(nil), w.Files...),
			WorkflowRunID:    w.WorkflowRunID,
			WorkflowPhase:    w.WorkflowPhase,
			WorkflowWorkID:   w.WorkflowWorkID,
			ProjectID:        scope.ProjectID,
			WorkspaceRootID:  scope.WorkspaceRootID,
			WorkspacePath:    scope.WorkspacePath,
			SpawnReason:      api.SpawnReasonHumanRequest,
			Status:           api.WorkerStatusHeld,
			ExecutionTarget:  DefaultExecutionTarget(deps.Workers),
			SourceToolCallID: strings.TrimSpace(tctx.Identity.ToolCallID),
			SourceArgsDigest: digest,
		}
		if err := ApplyEnqueueDefaults(&task, scope, deps.Workers); err != nil {
			return workerrecords.RoundReceipt{}, err
		}
		if deps.BindWorkflowTask != nil && (w.WorkflowRunID != "" || w.WorkflowWorkID != "") {
			if err := deps.BindWorkflowTask(ctx, tctx, w.WorkflowWorkID, &task); err != nil {
				return workerrecords.RoundReceipt{}, err
			}
		}
		task.Prompt = job.Instructions
		composed, err := deps.ComposePrompt(ctx, tctx, agent, charter, &task)
		if err != nil {
			return workerrecords.RoundReceipt{}, err
		}
		task.Prompt = composed
		var receipt workerrecords.RoundReceipt
		var admitted bool
		id, err := deps.Queue.EnqueueWithRound(ctx, task, func(admitCtx context.Context, tx *sql.Tx, jobID, target string) error {
			var admitErr error
			receipt, admitErr = admit(admitCtx, tx, jobID, target)
			if admitErr == nil {
				admitted = true
			}
			return admitErr
		})
		if err != nil {
			return workerrecords.RoundReceipt{}, err
		}
		if !admitted {
			receipt, err = admit(ctx, nil, id, string(task.ExecutionTarget))
			if err != nil {
				return workerrecords.RoundReceipt{}, err
			}
		}
		task.ID = id
		*started = task
		return receipt, nil
	}
}

// nextRoundScope carries the scope of the worker's latest round over while its
// mode holds. A round whose job cannot be read leaves the scope unknown, and an
// unknown scope starts nothing. An empty path list is known: it sets no focus.
func nextRoundScope(ctx context.Context, tasks WorkerTasks, job workerops.RoundJob, mode api.TaskScopeMode) (*api.TaskScope, error) {
	scope := &api.TaskScope{Mode: mode}
	if job.LatestJobID != "" {
		prior, found, err := tasks.ReadTask(ctx, job.LatestJobID)
		if err != nil {
			return nil, fmt.Errorf("read the scope of the worker's latest round: %w", err)
		}
		if !found {
			return nil, fmt.Errorf("the job %s of the worker's latest round is missing, so its scope is unknown", job.LatestJobID)
		}
		if priorScope := prior.EffectiveScope(); priorScope.Mode == mode {
			scope.Paths = slices.Clone(priorScope.Paths)
			scope.BaseOverlayID = priorScope.BaseOverlayID
			return scope, nil
		}
	}
	if mode == api.TaskScopeMode(job.Worker.ScopeMode) {
		scope.Paths = slices.Clone(job.Worker.Files)
	}
	return scope, nil
}

func instructArgsDigest(args map[string]any, tctx tools.ToolContext) (string, error) {
	raw, err := json.Marshal(struct {
		Tool      string         `json:"tool"`
		SessionID string         `json:"session_id"`
		Args      map[string]any `json:"args"`
	}{InstructWorkerTool, strings.TrimSpace(tctx.Identity.SessionID), args})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("%x", sum[:]), nil
}

func shelveOverlayHandler(deps WorkerToolDeps) tools.ToolHandler {
	return func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		op, err := toolOp(ShelveOverlayTool, tctx)
		if err != nil {
			return "", err
		}
		handle, reason := strings.TrimSpace(stringArg(args["overlay_id"])), strings.TrimSpace(stringArg(args["reason"]))
		if handle == "" || reason == "" {
			return "", fmt.Errorf("overlay_id and reason are required")
		}
		d, err := deps.Ops.Shelve(ctx, coordinatorActor(tctx), op, handle, reason)
		if err != nil {
			return "", ToolRejectFromError(ShelveOverlayTool, "", "", err, handle)
		}
		raw, err := json.Marshal(struct {
			OverlayID string `json:"overlay_id"`
			Status    string `json:"status"`
			Reason    string `json:"reason"`
			Accounted bool   `json:"accounted"`
			api.ResultWorkerState
		}{d.ResultID, d.ChangeState, d.ShelveReason, d.AccountedAt != "", resultWorkerState(ctx, deps.Ops, coordinatorActor(tctx), handle)})
		return string(raw), err
	}
}

func workerHistoryHandler(deps WorkerToolDeps) tools.ToolHandler {
	return func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		name := strings.TrimSpace(stringArg(args["worker"]))
		if name == "" {
			return "", fmt.Errorf("worker is required")
		}
		before, _ := args["before"].(float64)
		var beforeRound int64
		if raw, has := args["before_round"]; has && raw != nil {
			f, ok := raw.(float64)
			if !ok || f < 1 || f != float64(int64(f)) {
				return "", &toolrejection.ToolReject{Code: policycode.ToolArgsInvalid, Data: map[string]any{"tool": WorkerHistoryTool, "field": "before_round"}}
			}
			beforeRound = int64(f)
		}
		limit, _ := args["limit"].(float64)
		page, err := deps.Ops.HistoryPaged(ctx, coordinatorActor(tctx), name, workerops.HistoryQuery{
			BeforeSeq:   int64(before),
			BeforeRound: beforeRound,
			Limit:       int(limit),
		})
		if err != nil {
			return "", ToolRejectFromError(WorkerHistoryTool, name, "", err)
		}
		rounds := make([]map[string]any, 0, len(page.Rounds))
		for _, r := range page.Rounds {
			row := map[string]any{"round": r.Ordinal, "settled": r.SettledAt != ""}
			if r.ResultID != "" {
				row["overlay_id"] = r.ResultID
				row["changed"] = r.CheckpointID != ""
				row["operations"] = admittedOps(page.ResultOps[r.ResultID])
			}
			rounds = append(rounds, row)
		}
		messages := make([]map[string]any, 0, len(page.Messages))
		for _, m := range page.Messages {
			row := map[string]any{"seq": m.Seq, "from": m.SenderRole, "round": m.RoundOrdinal, "text": m.Body}
			if m.NeedsReply {
				row["needs_reply"] = true
			}
			if m.ReplyState != "" {
				row["reply_state"] = m.ReplyState
			}
			if len(m.ReplyTo) > 0 {
				row["reply_to"] = m.ReplyTo
			}
			messages = append(messages, row)
		}
		out := map[string]any{
			"worker": page.Worker.Name, "agent_type": page.Worker.AgentType, "scope_mode": page.Worker.ScopeMode,
			"state": page.State.State, "brief": page.Worker.Charter.Goal, "rounds": rounds, "messages": messages,
		}
		if page.State.Reason != workerstate.ReasonNone {
			out["reason"] = page.State.Reason
		}
		if page.Before > 0 {
			out["before"] = page.Before
		}
		if page.BeforeRound > 0 {
			out["before_round"] = page.BeforeRound
		}
		raw, err := json.Marshal(out)
		return string(raw), err
	}
}

// instructRefusalCodes name each state an instruction cannot reach.
var instructRefusalCodes = map[workerstate.State]policycode.Code{
	workerstate.Asking:     policycode.InstructWorkerAsking,
	workerstate.Waiting:    policycode.InstructWorkerWaiting,
	workerstate.Planned:    policycode.InstructWorkerPlanned,
	workerstate.Recovering: policycode.InstructWorkerRecovering,
	workerstate.Closed:     policycode.InstructWorkerClosed,
}

var agentChangeCodes = map[workerstate.AgentChange]policycode.Code{
	workerstate.AgentChangeSealed:      policycode.InstructWorkerAgentSealed,
	workerstate.AgentChangeBusy:        policycode.InstructWorkerAgentBetweenRounds,
	workerstate.AgentChangeOpenChanges: policycode.InstructWorkerAgentChangesOpen,
}

// ToolRejectFromError maps operation errors to typed rejections. Unmapped errors
// pass through unchanged.
func ToolRejectFromError(tool, worker, agent string, err error, handle ...string) error {
	var refusal *workerops.Refusal
	var stale *workerops.StaleRoundError
	switch {
	case errors.As(err, &stale):
		return &toolrejection.ToolReject{
			Code: policycode.InstructWorkerStaleRound, BeforeEffect: true,
			Data: map[string]any{"tool": tool, "worker": stale.Worker, "reason": string(stale.Reason),
				"expected_round": stale.ExpectedRound, "actual_round": stale.ActualRound},
		}
	case errors.Is(err, workerrecords.ErrWorkerNotFound):
		return &toolrejection.ToolReject{Code: policycode.WorkerNameUnknown, Data: map[string]any{"tool": tool, "worker": worker}}
	case errors.Is(err, workerrecords.ErrResultNotFound):
		return &toolrejection.ToolReject{Code: policycode.ResultHandleUnknown, Data: map[string]any{"tool": tool, "overlay_id": firstOf(handle)}}
	case errors.Is(err, workerops.ErrUnknownAgent):
		return &toolrejection.ToolReject{Code: policycode.WorkerTypeUnavailable, Data: map[string]any{"agent_type": agent, "reason": "unknown_agent_type"}}
	case errors.Is(err, workerops.ErrNoChanges):
		return &toolrejection.ToolReject{Code: policycode.ShelveOverlayNoChanges, Data: map[string]any{"overlay_id": firstOf(handle)}}
	case errors.As(err, &refusal):
		ops := refusal.View.Ops
		if refusal.ResultScoped {
			ops = refusal.ResultOps
		}
		data := map[string]any{"tool": tool, "worker": refusal.Worker, "state": string(refusal.View.State), "admitted": admittedOps(ops),
			"overlay_id": refusal.ChangedResult, "workflow_work_id": refusal.WorkflowWorkID}
		if refusal.ResultScoped {
			data["result_change"] = string(refusal.ResultFacts.Change)
			data["later_round_unsettled"] = refusal.ResultFacts.LaterRoundUnsettled
			data["promotion_in_flight"] = refusal.ResultFacts.PromotionInFlight
		}
		if refusal.View.Reason != workerstate.ReasonNone {
			data["reason"] = string(refusal.View.Reason)
		}
		switch refusal.Op {
		case workerstate.OpCancel:
			return &toolrejection.ToolReject{Code: policycode.WorkerCancelNotRunning, Data: data}
		case workerstate.OpAnswer:
			return &toolrejection.ToolReject{Code: policycode.DecisionNotFound, Data: data}
		case workerstate.OpPreview, workerstate.OpPromote, workerstate.OpReject, workerstate.OpShelve:
			return &toolrejection.ToolReject{Code: policycode.ResultChangesNotAdmitted, Data: data}
		default:
		}
		if code, ok := agentChangeCodes[refusal.AgentChange]; ok {
			return &toolrejection.ToolReject{Code: code, Data: data}
		}
		if code, ok := instructRefusalCodes[refusal.View.State]; ok {
			return &toolrejection.ToolReject{Code: code, Data: data}
		}
	}
	return err
}

func admittedOps(ops []workerstate.Operation) []string {
	out := make([]string, 0, len(ops))
	for _, op := range ops {
		out = append(out, string(op))
	}
	return out
}

func firstOf(s []string) string {
	if len(s) == 0 {
		return ""
	}
	return s[0]
}
