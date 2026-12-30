package worker

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/spawn"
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
	if reg == nil || deps.Ops == nil || deps.Queue == nil || deps.Tasks == nil || deps.Plan == nil {
		return fmt.Errorf("registry, worker operations, queue and plan required")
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
		receipt, err := deps.Ops.Instruct(ctx, coordinatorActor(tctx), op, in, roundEnqueuer(deps, tctx, args))
		if err != nil {
			return "", workerToolReject(InstructWorkerTool, in.Worker, in.AgentType, err)
		}
		if tctx.Effects.Out != nil {
			tctx.Effects.Out.Instruction = &api.WorkerInstructReceipt{Outcome: receipt.Outcome, Round: receipt.Round, InstructionSeq: receipt.InstructionSeq}
			if receipt.JobID != "" {
				tctx.Effects.Out.OwnerRef = receipt.JobID
			}
			// The new round's completion lands on this result, as a task's does.
			if receipt.Outcome == api.WorkerInstructOutcomeStarted && receipt.JobID != "" {
				tctx.Effects.Out.Dispatch = &api.WorkerDispatch{
					WorkerID: receipt.JobID, ChildSessionID: receipt.ChildSessionID, AgentType: receipt.AgentType,
					Label: workeridentity.DisplayLabel(receipt.Worker, receipt.AgentType, workeridentity.WorkspaceKey(tctx.Identity.ProjectID, "", receipt.JobID)),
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

// The new round reuses the worker's child session. Its prompt includes the
// instruction and any new brief. The conversation carries the rest.
func roundEnqueuer(deps WorkerToolDeps, tctx tools.ToolContext, args map[string]any) workerops.Enqueuer {
	return func(ctx context.Context, job workerops.RoundJob, write func(ctx context.Context, jobID, executionTarget string, hooks workerops.JobTxHooks) error) (api.WorkerTask, error) {
		w := job.Worker
		agent, mode := w.AgentType, w.ScopeMode
		if job.AgentType != "" {
			agent, mode = job.AgentType, job.ScopeMode
		}
		prompt := job.Instructions
		charter := w.Charter
		if job.Goal != "" {
			charter = api.WorkerTaskCharter{Goal: job.Goal}
			prompt = spawn.FormatCharter(charter) + "\n\n" + job.Instructions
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
		// The paths a worker was scoped to carry over while its mode holds.
		taskScope := &api.TaskScope{Mode: api.TaskScopeMode(mode)}
		prior, hasPrior := deps.Tasks.GetLatestByChildSessionID(ctx, w.ChildSessionID)
		if hasPrior && prior.EffectiveScope().Mode == taskScope.Mode {
			taskScope.Paths = append([]string(nil), prior.EffectiveScope().Paths...)
		} else if len(w.Files) > 0 && taskScope.Mode == api.TaskScopeMode(w.ScopeMode) {
			taskScope.Paths = append([]string(nil), w.Files...)
		}
		if taskScope.Mode == api.TaskScopeModeWrite {
			if err := checkLaneWorkspaceForNextRound(ctx, deps, coordinatorActor(tctx), w, tctx.Source.Roots); err != nil {
				return api.WorkerTask{}, err
			}
		}
		if err := deps.Plan.CheckRoundAdmission(ctx, workerplan.RoundAdmissionRequest{
			Actor:      coordinatorActor(tctx),
			Tool:       InstructWorkerTool,
			ProjectID:  scope.ProjectID,
			Worker:     w,
			ScopeMode:  string(taskScope.Mode),
			WritePaths: taskScope.Paths,
		}); err != nil {
			return api.WorkerTask{}, err
		}
		task := api.WorkerTask{
			ID:              uuid.NewString(),
			ParentSessionID: w.SessionID,
			ChildSessionID:  w.ChildSessionID,
			AgentType:       agent,
			Prompt:          prompt,
			Brief:           charter.Goal,
			Scope:           taskScope,
			Files:           append([]string(nil), w.Files...),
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
		if deps.BindWorkflowTask != nil && (w.WorkflowRunID != "" || w.WorkflowWorkID != "") {
			if err := deps.BindWorkflowTask(ctx, tctx, w.WorkflowWorkID, &task); err != nil {
				return api.WorkerTask{}, err
			}
		}
		if deps.ComposePrompt != nil {
			task.Prompt = job.Instructions
			composed, err := deps.ComposePrompt(ctx, tctx, agent, charter, &task)
			if err != nil {
				return api.WorkerTask{}, err
			}
			task.Prompt = composed
		}
		return deps.Queue.EnqueueWithTx(ctx, "", task, func(ctx context.Context, prepared api.WorkerTask, hooks TxJobHooks) (string, error) {
			if err := write(ctx, prepared.ID, string(prepared.ExecutionTarget), workerops.JobTxHooks{
				Insert:   hooks.Insert,
				Announce: hooks.Announce,
			}); err != nil {
				return "", err
			}
			return prepared.ID, nil
		})
	}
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
			return "", workerToolReject(ShelveOverlayTool, "", "", err, handle)
		}
		raw, err := json.Marshal(map[string]any{"overlay_id": d.ResultID, "status": d.ChangeState, "reason": d.ShelveReason, "accounted": d.AccountedAt != ""})
		return string(raw), err
	}
}

type workerHistoryRound struct {
	Round     int64  `json:"round"`
	Settled   bool   `json:"settled"`
	OverlayID string `json:"overlay_id,omitempty"`
	Changed   *bool  `json:"changed,omitempty"`
}

type workerHistoryMessage struct {
	Seq        int64  `json:"seq"`
	From       string `json:"from"`
	Round      int64  `json:"round"`
	Text       string `json:"text"`
	NeedsReply bool   `json:"needs_reply,omitempty"`
	ReplyTo    int64  `json:"reply_to,omitempty"`
}

type workerHistoryResult struct {
	Worker      string                 `json:"worker"`
	AgentType   string                 `json:"agent_type"`
	ScopeMode   string                 `json:"scope_mode"`
	State       workerstate.State      `json:"state"`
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
			return "", workerToolReject(WorkerHistoryTool, name, "", err)
		}
		rounds := make([]workerHistoryRound, 0, len(page.Rounds))
		for _, r := range page.Rounds {
			row := workerHistoryRound{Round: r.Ordinal, Settled: r.SettledAt != ""}
			if r.ResultID != "" {
				row.OverlayID = r.ResultID
				row.Changed = r.Changed()
			}
			rounds = append(rounds, row)
		}
		messages := make([]workerHistoryMessage, 0, len(page.Messages))
		for _, m := range page.Messages {
			row := workerHistoryMessage{Seq: m.Seq, From: string(m.SenderRole), Round: m.RoundOrdinal, Text: m.Body}
			if m.NeedsReply {
				row.NeedsReply = true
			}
			if m.ReplyToSeq > 0 {
				row.ReplyTo = m.ReplyToSeq
			}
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

func checkLaneWorkspaceForNextRound(
	ctx context.Context,
	deps WorkerToolDeps,
	actor workerrecords.Actor,
	w workerrecords.Worker,
	roots []projectroot.RootRef,
) error {
	if len(roots) == 0 {
		return nil
	}
	if q, ok := deps.Queue.(*SQLQueue); ok && q != nil && q.Branches != nil {
		q.Branches.mu.Lock()
		lanes := q.Branches.lanes
		q.Branches.mu.Unlock()
		if lanes != nil && lanes.Lanes != nil {
			return lanes.Lanes.CheckNextRoundWorkspace(ctx, lanes.State, lanes.Checkpoints, actor, w.ID, roots)
		}
	}
	// A queue without a workspace service can only admit an unprepared worker.
	_, prepared, err := deps.Ops.Reader.Records.LatestPreparation(ctx, actor, w.ID)
	if err != nil || !prepared {
		return err
	}
	return fmt.Errorf("worker lane unavailable for %s", w.ID)
}

// workerToolReject maps operation errors to typed rejections. Unmapped errors
// pass through unchanged.
func workerToolReject(tool, worker, agent string, err error, handle ...string) error {
	err = runstate.RefuseToolCall(tool, err)
	var refusal *workerops.Refusal
	var stale *workerops.StaleRoundError
	var mismatch *workerlane.WorkspaceMismatchError
	switch {
	case errors.As(err, &mismatch):
		reason := ""
		switch {
		case mismatch.Err != nil && mismatch.BaseResultID != "":
			reason = fmt.Sprintf("base result %q workspace folders are unknown or unreadable (%v)", mismatch.BaseResultID, mismatch.Err)
		case mismatch.Err != nil:
			reason = fmt.Sprintf("lane workspace metadata could not be read (%v); start a new worker to continue", mismatch.Err)
		case mismatch.BaseResultID != "" && mismatch.RequestedPath != "":
			reason = fmt.Sprintf("worker builds on unlanded base result %q while chat now uses %q", mismatch.BaseResultID, mismatch.RequestedPath)
		case mismatch.BaseResultID != "":
			reason = fmt.Sprintf("worker builds on unlanded base result %q", mismatch.BaseResultID)
		case mismatch.RequestedPath != "":
			reason = fmt.Sprintf("chat now uses %q", mismatch.RequestedPath)
		}
		return &toolrejection.ToolReject{
			Code: policycode.WorkerLaneWorkspaceMismatch, BeforeEffect: true,
			Data: map[string]any{
				"worker":     worker,
				"root_label": mismatch.LaneLabel,
				"path":       mismatch.LanePath,
				"reason":     reason,
			},
		}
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
		data := map[string]any{"tool": tool, "worker": refusal.Worker, "state": string(refusal.View.State), "admitted": admittedOps(refusal.View),
			"overlay_id": refusal.ChangedResult, "workflow_work_id": refusal.WorkflowWorkID}
		if refusal.View.Reason != workerstate.ReasonNone {
			data["reason"] = string(refusal.View.Reason)
		}
		data["worker_run_paused"] = refusal.View.Reason == workerstate.ReasonRunPaused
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

func admittedOps(v workerstate.View) []string {
	out := make([]string, 0, len(v.Ops))
	for _, op := range v.Ops {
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
