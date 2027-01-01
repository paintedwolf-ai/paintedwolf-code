package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workeridentity"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerplan"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// Coordinator tools that act on long-lived workers.
const (
	InstructWorkerTool = "instruct_worker"
	ShelveOverlayTool  = "shelve_overlay"
	WorkerHistoryTool  = "worker_history"
)

// WorkerToolDeps wires the worker tools.
type WorkerToolDeps struct {
	Lanes         *WorkerLanes
	Ops           *workerops.Service
	Queue         WorkerQueue
	Tasks         WorkerTasks
	Workers       WorkersConfig
	Plan          *workerplan.Service
	Workflow      WorkflowTasks
	ComposePrompt ComposePrompt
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
	return sessionCoordinator(tctx.Identity.SessionID)
}

func sessionCoordinator(sessionID string) workerrecords.Actor {
	id := strings.TrimSpace(sessionID)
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
			CallerProfile: tctx.ProfileID(),
			AskMode:       tctx.Source.AskMode,
			Worker:        strings.TrimSpace(stringArg(args["worker"])), Instructions: strings.TrimSpace(stringArg(args["instructions"])),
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
		receipt, err := deps.Ops.Instruct(ctx, coordinatorActor(tctx), op, in, roundEnqueuer(deps, tctx, args))
		if err != nil {
			var tooLarge *workerrecords.MessageTooLargeError
			if errors.As(err, &tooLarge) {
				return "", toolrejection.WorkerMessageTooLarge(InstructWorkerTool, "instructions", tooLarge.Bytes, tooLarge.Cap)
			}
			return "", deps.Lanes.nameMismatch(ctx, tctx, err, ToolRejectFromError(InstructWorkerTool, in.Worker, in.AgentType, err))
		}
		if tctx.Effects.Out != nil {
			tctx.Effects.Out.Instruction = &api.WorkerInstructReceipt{Outcome: receipt.Outcome, Round: receipt.Round, InstructionSeq: receipt.InstructionSeq}
			if receipt.JobID != "" {
				tctx.Effects.Out.OwnerRef = receipt.JobID
			}
			// The new round's completion lands on this result, as a task's does.
			if receipt.Outcome == api.WorkerInstructOutcomeStarted && receipt.JobID != "" {
				agentType := receipt.AgentType
				key := workeridentity.WorkspaceKey(tctx.Identity.ProjectID, receipt.WorkerID, receipt.JobID)
				tctx.Effects.Out.Dispatch = &api.WorkerDispatch{
					WorkerID: receipt.JobID, ChildSessionID: receipt.ChildSessionID, AgentType: agentType,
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
		raw, err := literaljson.Marshal(receipt)
		return string(raw), err
	}
}

// latestRoundJob returns nil without error only before the first round.
func latestRoundJob(ctx context.Context, records *workerrecords.Store, actor workerrecords.Actor, w workerrecords.Worker, readTask func(context.Context, string) (*api.WorkerTask, bool, error)) (*api.WorkerTask, error) {
	rounds, err := records.RoundsBefore(ctx, actor, w.ID, 0, 1)
	if err != nil {
		return nil, err
	}
	if len(rounds) == 0 && w.NextRoundOrdinal == 1 {
		return nil, nil
	}
	if len(rounds) == 0 || rounds[0].Ordinal != w.NextRoundOrdinal-1 {
		return nil, fmt.Errorf("worker %s has no matching last round", w.ID)
	}
	task, found, err := readTask(ctx, rounds[0].JobID)
	if err != nil {
		return nil, err
	}
	if !found || task == nil {
		return nil, fmt.Errorf("worker %s has no job for its last round", w.ID)
	}
	if task.WorkspaceKind == api.WorkerWorkspaceKindUnreadable {
		return nil, fmt.Errorf("%w: worker job %s scope is unreadable", db.ErrDamaged, task.ID)
	}
	return task, nil
}

// roundEnqueuer enqueues a new round's job on the worker's own child session
// and records the round with it. The job's prompt is the instruction, with the new
// brief when the goal changed; the conversation carries everything else.
func roundEnqueuer(deps WorkerToolDeps, tctx tools.ToolContext, args map[string]any) workerops.Enqueuer {
	return func(ctx context.Context, job workerops.RoundJob, write func(ctx context.Context, jobID, executionTarget string, hooks workerops.JobTxHooks) error) (api.WorkerTask, error) {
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
			return api.WorkerTask{}, err
		}
		scope := project.ScopeFromToolContext(tctx.Identity.ProjectID, tctx.Source.ActiveRootID, tctx.Source.Roots, tctx.ActiveRootPath())
		prior, err := latestRoundJob(ctx, deps.Ops.Reader.Records, coordinatorActor(tctx), w, deps.Tasks.ReadTask)
		if err != nil {
			return api.WorkerTask{}, fmt.Errorf("read the worker's last round: %w", err)
		}
		taskScope, files := roundFocus(api.TaskScope{Mode: api.TaskScopeMode(mode)}, nil, w, prior)
		if taskScope.Mode == api.TaskScopeModeWrite && len(tctx.Source.Roots) > 0 && deps.Lanes != nil && deps.Lanes.Lanes != nil && deps.Lanes.lineage != nil {
			lanes := deps.Lanes
			lineage, err := lanes.lineage(ctx, scope.ProjectID, w.SessionID)
			if err != nil {
				return api.WorkerTask{}, err
			}
			if err := lanes.Lanes.CheckNextRoundWorkspace(ctx, lanes.State, lineage, lanes.Checkpoints, coordinatorActor(tctx), w.ID, tctx.Source.Roots); err != nil {
				return api.WorkerTask{}, err
			}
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
			return api.WorkerTask{}, err
		}
		if !outcome.Admitted() {
			return api.WorkerTask{}, outcome.ToolError()
		}
		task := api.WorkerTask{
			ID:              uuid.NewString(),
			ParentSessionID: w.SessionID,
			ChildSessionID:  w.ChildSessionID,
			AgentType:       agent,
			Prompt:          job.Instructions,
			Brief:           charter.Goal,
			Scope:           &taskScope,
			Files:           files,
			WorkflowRunID:   w.WorkflowRunID,
			WorkflowPhase:   w.WorkflowPhase,
			WorkflowWorkID:  w.WorkflowWorkID,
			ProjectID:       scope.ProjectID,
			WorkspaceRootID: scope.WorkspaceRootID,
			WorkspacePath:   scope.WorkspacePath,
			SpawnReason:     api.SpawnReasonHumanRequest,
			Status:          api.WorkerStatusPending,
			ExecutionTarget: DefaultExecutionTarget(deps.Workers),
			SourceCall: api.WorkerSourceCall{
				ID:         strings.TrimSpace(tctx.Identity.ToolCallID),
				ArgsDigest: digest,
			},
		}
		if err := ApplyEnqueueDefaults(&task, scope, deps.Workers); err != nil {
			return api.WorkerTask{}, err
		}
		var review *reviewcoverage.Binding
		record := func(*sql.Tx) error { return nil }
		if deps.Workflow != nil && (w.WorkflowRunID != "" || w.WorkflowWorkID != "") {
			reservation, err := deps.Workflow.BindWorkflowTask(ctx, tctx, w.WorkflowWorkID, &task)
			if err != nil {
				return api.WorkerTask{}, err
			}
			if reservation != nil {
				review = &reservation.Binding
				record = func(tx *sql.Tx) error { return deps.Workflow.RecordReviewTx(ctx, tx, *reservation) }
			}
		}
		task.Prompt = job.Instructions
		composed, err := deps.ComposePrompt(ctx, tctx, agent, charter, &task, review)
		if err != nil {
			return api.WorkerTask{}, err
		}
		task.Prompt = composed
		return deps.Queue.EnqueueWithTx(ctx, "", task, func(ctx context.Context, prepared api.WorkerTask, hooks TxJobHooks) (string, error) {
			if err := write(ctx, prepared.ID, string(prepared.ExecutionTarget), workerops.JobTxHooks{
				Insert: func(ctx context.Context, tx *sql.Tx) error {
					if err := record(tx); err != nil {
						return err
					}
					return hooks.Insert(ctx, tx)
				},
				Announce: hooks.Announce,
			}); err != nil {
				return "", err
			}
			return prepared.ID, nil
		})
	}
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
		raw, err := literaljson.Marshal(struct {
			OverlayID string `json:"overlay_id"`
			Status    string `json:"status"`
			Reason    string `json:"reason"`
			Accounted bool   `json:"accounted"`
			api.ResultWorkerState
		}{d.ResultID, d.ChangeState, d.ShelveReason, d.AccountedAt != "", resultWorkerState(ctx, deps.Ops, coordinatorActor(tctx), handle)})
		return string(raw), err
	}
}

type workerHistoryRound struct {
	Round     int64  `json:"round"`
	Settled   bool   `json:"settled"`
	OverlayID string `json:"overlay_id,omitempty"`
	Changed   *bool  `json:"changed,omitempty"`
	// OverlayOperations are what can still be done with the overlay: empty, and
	// not absent, when nothing can.
	OverlayOperations []string `json:"overlay_operations,omitzero"`
}

type workerHistoryMessage struct {
	Seq        int64                `json:"seq"`
	From       string               `json:"from"`
	Round      int64                `json:"round"`
	Text       string               `json:"text"`
	NeedsReply bool                 `json:"needs_reply,omitempty"`
	ReplyState api.WorkerReplyState `json:"reply_state,omitempty"`
	ReplyTo    []int64              `json:"reply_to,omitempty"`
}

type workerHistoryResult struct {
	Worker      string                 `json:"worker"`
	AgentType   string                 `json:"agent_type"`
	ScopeMode   string                 `json:"scope_mode"`
	State       api.WorkerState        `json:"state"`
	Reason      workerstate.Reason     `json:"reason,omitempty"`
	Brief       string                 `json:"brief"`
	Rounds      []workerHistoryRound   `json:"rounds"`
	Messages    []workerHistoryMessage `json:"messages"`
	Before      int64                  `json:"before,omitempty"`
	BeforeRound int64                  `json:"before_round,omitempty"`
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
		rounds := make([]workerHistoryRound, 0, len(page.Rounds))
		for _, r := range page.Rounds {
			row := workerHistoryRound{Round: r.Ordinal, Settled: r.SettledAt != ""}
			if r.ResultID != "" {
				row.OverlayID = r.ResultID
				row.Changed = r.Changed()
				row.OverlayOperations = admittedOps(page.ResultOps[r.ResultID])
			}
			rounds = append(rounds, row)
		}
		messages := make([]workerHistoryMessage, 0, len(page.Messages))
		for _, m := range page.Messages {
			row := workerHistoryMessage{Seq: m.Seq, From: string(m.SenderRole), Round: m.RoundOrdinal, Text: m.Body}
			if m.NeedsReply {
				row.NeedsReply = true
			}
			row.ReplyState = m.ReplyState
			row.ReplyTo = m.ReplyTo
			messages = append(messages, row)
		}
		out := workerHistoryResult{
			Worker:    page.Worker.Name,
			AgentType: page.Worker.AgentType,
			ScopeMode: page.Worker.ScopeMode,
			State:     page.State.State,
			Brief:     page.Worker.Charter.Goal,
			Rounds:    rounds,
			Messages:  messages,
		}
		if page.State.Reason != workerstate.ReasonNone {
			out.Reason = page.State.Reason
		}
		if page.Before > 0 {
			out.Before = page.Before
		}
		if page.BeforeRound > 0 {
			out.BeforeRound = page.BeforeRound
		}
		raw, err := literaljson.Marshal(out)
		if err != nil {
			return "", err
		}
		// The page carries what the notice of a finished round says: that it
		// ended and the handle of its result. A question's text is not on it.
		for _, r := range page.Rounds {
			if r.SettledAt != "" {
				tctx.Effects.Out.AddShownEnd(owedresults.KindWorkerResult.End(r.JobID))
			}
		}
		return string(raw), nil
	}
}

// instructRefusalCode names the state an instruction cannot reach.
func instructRefusalCode(view workerstate.View) (policycode.Code, bool) {
	if recordDamaged(view) {
		return policycode.InstructWorkerRecovering, true
	}
	switch view.State {
	case api.WorkerStateAsking:
		return policycode.InstructWorkerAsking, true
	case api.WorkerStateWaiting:
		return policycode.InstructWorkerWaiting, true
	case api.WorkerStatePlanned:
		return policycode.InstructWorkerPlanned, true
	case api.WorkerStateRecovering:
		return policycode.InstructWorkerRecovering, true
	case api.WorkerStateClosed:
		return policycode.InstructWorkerClosed, true
	case api.WorkerStateWorking, api.WorkerStateDelivered, api.WorkerStateIdle, api.WorkerStateFailed:
	}
	return policycode.Code{}, false
}

// recordDamaged reports a working round that takes no instruction because its
// record cannot be read.
func recordDamaged(view workerstate.View) bool {
	return view.State == api.WorkerStateWorking && !view.Admits(workerstate.OpInstruct)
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
	var mismatch *workerlane.WorkspaceMismatchError
	switch {
	case errors.As(err, &mismatch):
		status := ""
		if mismatch.Err != nil {
			status = "unavailable"
		}
		return &toolrejection.ToolReject{
			Code: policycode.WorkerLaneWorkspaceMismatch, BeforeEffect: true,
			Data: map[string]any{
				"worker":          worker,
				"root_label":      workerlane.RootLabel(mismatch.LaneRoot),
				"path":            mismatch.LaneRoot.Path,
				"requested_path":  mismatch.RequestedPath,
				"base_overlay_id": mismatch.BaseResultID,
				"root_status":     status,
			},
		}
	case errors.Is(err, workerops.ErrRoundCanceled):
		return roundCanceledReject(tool, worker)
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
		if refusal.View.State == api.WorkerStateWaiting {
			data["worker_run_paused"] = refusal.View.Reason == workerstate.ReasonRunPaused
		}
		if refusal.View.State == api.WorkerStateRecovering || recordDamaged(refusal.View) {
			data["worker_workspace_unreadable"] = refusal.Recovery == workerstate.RecordUnavailable
			data["worker_instructions_unreadable"] = refusal.View.Reason == workerstate.ReasonUnreadable
			data["worker_result_unreadable"] = refusal.View.Reason == workerstate.ReasonResultUnread
			data["worker_round_unreadable"] = refusal.View.Reason == workerstate.ReasonRoundUnread
			data["unaccounted_handles"] = refusal.ClearableResults
			data["worker_cancels_round"] = refusal.View.Admits(workerstate.OpCancel)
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
		if code, ok := instructRefusalCode(refusal.View); ok {
			return &toolrejection.ToolReject{Code: code, Data: data}
		}
	}
	return runstate.RefuseToolCall(tool, err)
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

func roundCanceledReject(tool, worker string) *toolrejection.ToolReject {
	return &toolrejection.ToolReject{Code: policycode.WorkerRoundCanceled, Data: map[string]any{"tool": tool, "worker": worker}}
}
