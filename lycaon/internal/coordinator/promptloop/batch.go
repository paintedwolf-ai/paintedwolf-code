package promptloop

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/ingestion"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

// storedCode resolves a code the session carries by identifier, such as a
// program receipt's stop code, against the session's catalog.
func (l *toolInvocations) storedCode(ctx context.Context, sessionID, id string) policycode.Code {
	code, _ := l.Deps.PolicyCode(ctx, sessionID, id)
	return code
}

// ContractTurn describes the turn facts applied before batch execution.
type ContractTurn struct {
	Plan         toolsurface.Plan
	OfferedTools []string
	ProseFinish  bool
}

// ExecuteBatchForContract executes one tool-call batch through the production
// tool-batch pipeline for contract tests verifying live refusal emission.
func (l *PromptLoop) ExecuteBatchForContract(
	ctx context.Context,
	sess *api.Session,
	runCtx api.CoordinatorRunContext,
	history []api.Message,
	turnSurfaceID string,
	turn ContractTurn,
	calls []api.ToolCall,
) ([]api.Message, error) {
	if l == nil || sess == nil {
		return nil, fmt.Errorf("prompt loop and session required")
	}
	turnLimits := settings.DefaultSessionLimits()
	if l.Context != nil && l.Context.Deps.Limits != nil {
		var err error
		turnLimits, err = l.Context.Deps.Limits(ctx, sess)
		if err != nil {
			return nil, err
		}
	}
	st := &promptLoopTurnState{
		coordinatorFrame: inject.CoordinatorTurnFrame{RunContext: runCtx},
		turnToolPlan:     turn.Plan,
		offeredToolNames: turn.OfferedTools,
		proseFinish:      turn.ProseFinish,
		limits:           turnLimits,
	}
	if l.Context != nil && l.Context.Deps.ImplementSessionState != nil {
		st.turnImplState = l.Context.Deps.ImplementSessionState(ctx, sess)
		st.turnImplStateLoaded = true
	}
	baseTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: sess.AgentType},
		Turn: tools.InvocationTurn{
			TurnSurfaceID: turnSurfaceID,
			TurnToolPlan:  turn.Plan,
		},
	}
	out, err := l.Batch.executeToolCallsInTurn(ctx, sess, sess.ID, calls, baseTC, history, "", "", turnSurfaceID, st)
	return out.history, err
}

// toolBatch runs one assistant message's tool calls: ordering, concurrency, holds, and settlement.
func registryContract(reg tools.ToolRegistry, name string) (toolcontract.Contract, bool) {
	if reg == nil {
		return toolcontract.Contract{}, false
	}
	def, ok := reg.Definition(name)
	return def.Contract, ok
}

func reorderToolBatchExecution(reg tools.ToolRegistry, calls []api.ToolCall) []api.ToolCall {
	if len(calls) < 2 {
		return calls
	}
	var normal, terminal []api.ToolCall
	for i := range calls {
		contract, _ := registryContract(reg, calls[i].Name)
		if contract.Order == toolcontract.TurnOrderTerminal {
			terminal = append(terminal, calls[i])
		} else {
			normal = append(normal, calls[i])
		}
	}
	return append(normal, terminal...)
}

func concurrentRunLimit(reg tools.ToolRegistry, run []api.ToolCall) int {
	limit := spawn.MaxConcurrentToolCalls
	for i := range run {
		contract, ok := registryContract(reg, run[i].Name)
		if ok && contract.BatchConcurrencyLimit > 0 && contract.BatchConcurrencyLimit < limit {
			limit = contract.BatchConcurrencyLimit
		}
	}
	return limit
}

type toolCallOutcome struct {
	advanced           bool
	index              int
	toolName           string
	toolArgs           map[string]any
	toolMsg            api.Message
	presentation       toolPresentation
	taskCommitted      bool
	operations         []string
	handleEligible     bool
	deliveries         []tools.SourceDeliveryTag
	taskMessageID      string
	committed          bool
	persistedStored    []api.Message
	persistedTransient []*api.Message
	// err is a failure that produced no durable result.
	err error
	// endTurn is a host fault that ends the turn once toolMsg is durable.
	endTurn           error
	planItemCompleted bool
	operations        []string
}

func partitionToolBatchRuns(reg tools.ToolRegistry, calls []api.ToolCall) [][]api.ToolCall {
	if len(calls) == 0 {
		return nil
	}
	var runs [][]api.ToolCall
	i := 0
	for i < len(calls) {
		groupable := false
		if i+1 < len(calls) {
			left, leftOK := registryContract(reg, calls[i].Name)
			right, rightOK := registryContract(reg, calls[i+1].Name)
			groupable = leftOK && rightOK && toolcontract.BatchGroupableCalls(left, right)
		}
		if groupable {
			j := i + 1
			for j < len(calls) {
				previous, previousOK := registryContract(reg, calls[j-1].Name)
				current, currentOK := registryContract(reg, calls[j].Name)
				if !previousOK || !currentOK || !toolcontract.BatchGroupableCalls(previous, current) {
					break
				}
				j++
			}
			runs = append(runs, calls[i:j])
			i = j
			continue
		}
		runs = append(runs, calls[i:i+1])
		i++
	}
	return runs
}

// toolContextForCall refreshes the session tool context before execution.
func (l *toolBatch) toolContextForCall(ctx context.Context, sess *api.Session, base tools.ToolContext, machine inject.Machine) (tools.ToolContext, error) {
	if l == nil || l.Context.Deps.RefreshToolContext == nil || sess == nil {
		return base, nil
	}
	refreshed, err := l.Context.Deps.RefreshToolContext(ctx, sess, machine)
	if err != nil {
		return tools.ToolContext{}, err
	}
	refreshed.Turn.TurnSurfaceID = base.Turn.TurnSurfaceID
	refreshed.Turn.UserIntentID = base.Turn.UserIntentID
	refreshed.Turn.WorkflowRunID = base.Turn.WorkflowRunID
	refreshed.Turn.TurnToolPlan = base.Turn.TurnToolPlan
	refreshed.Turn.CitationRepair = base.Turn.CitationRepair
	refreshed.Turn.SpendWindDown = base.Turn.SpendWindDown
	refreshed.Turn.TurnWorkerRoster = tools.TurnWorkerRoster{
		Known:      base.Turn.TurnWorkerRoster.Known,
		Unreadable: base.Turn.TurnWorkerRoster.Unreadable,
		Rounds:     maps.Clone(base.Turn.TurnWorkerRoster.Rounds),
	}
	refreshed.Turn.TurnPrograms = base.Turn.TurnPrograms
	refreshed.Turn.TurnOfferedToolNames = slices.Clone(base.Turn.TurnOfferedToolNames)
	refreshed.Turn.TurnOfferedToolSchemas = base.Turn.TurnOfferedToolSchemas
	refreshed.Turn.TurnOfferedToolBindings = maps.Clone(base.Turn.TurnOfferedToolBindings)
	refreshed.Turn.Reader = base.Turn.Reader
	refreshed.Source.ModelSourceContext = base.Source.ModelSourceContext
	refreshed.Source.AskMode = base.Source.AskMode
	refreshed.Source.ReadOnly = refreshed.Source.ReadOnly || base.Source.ReadOnly
	if base.Identity.RootSessionID != "" {
		refreshed.Identity.RootSessionID = base.Identity.RootSessionID
	}
	refreshed.Source.EditorReadBases = base.Source.EditorReadBases
	refreshed.Turn.TurnWritePinRootID = base.Turn.TurnWritePinRootID
	refreshed.Turn.TurnWritePinGlobs = append([]string(nil), base.Turn.TurnWritePinGlobs...)
	return refreshed, nil
}

// refreshOrchestrateTurnState populates live worker/result counts and
// direct_work_returns from the lightweight count lookup on orchestrate-family
// surfaces so each call sees post-mutation delivery-time counts without
// enumerating overlay paths.
func (l *toolBatch) refreshOrchestrateTurnState(
	ctx context.Context,
	sess *api.Session,
	runCtx api.CoordinatorRunContext,
	history []api.Message,
	baseImplState surface.ImplementSessionState,
	baseLoaded bool,
	tc *tools.ToolContext,
) {
	if l == nil || tc == nil || sess == nil {
		return
	}
	if surfacecatalog.ExecutionMode(tc.Turn.TurnSurfaceID) != surfacecatalog.ExecutionModeOrchestrate {
		return
	}
	if l.Context == nil || (l.Context.Deps.OrchestrateCounts == nil && l.Context.Deps.ImplementSessionState == nil) {
		return
	}
	live := l.Context.orchestrateSessionState(ctx, sess)
	merged := live
	if baseLoaded {
		merged = baseImplState
		merged.WorkersInFlight = live.WorkersInFlight
		merged.WorkersDelivered = live.WorkersDelivered
		merged.DeliveredJobIDs = live.DeliveredJobIDs
		merged.PendingOverlayIDs = live.PendingOverlayIDs
		if live.BatchPhase != "" {
			merged.BatchPhase = live.BatchPhase
			merged.BatchSeq = live.BatchSeq
		}
	}
	tc.Turn.WorkersInFlight = merged.WorkersInFlight
	tc.Turn.ResultsPending = surface.ResultsPending(merged)
	tc.Turn.DirectWorkReturns = surface.DirectWorkReturns(surface.FlowTable{}, runCtx, history, merged, sess)
}

type toolBatchOutcome struct {
	history              []api.Message
	turnTools            []string
	taskEnqueuedThisTurn int
	breakToolLoop        bool
	progress             batchProgressOutcome
	planItemCompleted    bool
}

func applyTurnStateToToolContext(
	ctx context.Context,
	baseToolCtx *tools.ToolContext,
	history []api.Message,
	turnSurfaceID string,
	st *promptLoopTurnState,
) (context.Context, inject.CoordinatorTurnFrame, inject.Machine) {
	if baseToolCtx.Source.EditorDocuments != nil {
		baseToolCtx.Source.EditorReadBases = tools.NewAgentReadBases(
			baseToolCtx.Source.EditorDocuments.FreezeAgentReads(baseToolCtx.Identity.ProjectID, baseToolCtx.Identity.SessionID),
		)
	}
	baseToolCtx.Turn.TurnSurfaceID = strings.TrimSpace(turnSurfaceID)
	baseToolCtx.Turn.UserIntentID = currentUserIntentID(history)
	if st == nil {
		return ctx, inject.CoordinatorTurnFrame{}, inject.Machine{}
	}
	frame := st.coordinatorFrame
	baseToolCtx.Turn.WorkflowRunID = strings.TrimSpace(frame.RunContext.RunID)
	baseToolCtx.Turn.TurnToolPlan = st.turnToolPlan
	baseToolCtx.Turn.CitationRepair = st.citationRepair
	baseToolCtx.Turn.TurnWorkerRoster = tools.TurnWorkerRoster{
		Known:      st.turnWorkerRoster.Known,
		Unreadable: st.turnWorkerRoster.Unreadable,
		Rounds:     maps.Clone(st.turnWorkerRoster.Rounds),
	}
	baseToolCtx.Turn.TurnPrograms = st.turnPrograms
	baseToolCtx.Turn.TurnOfferedToolNames = slices.Clone(st.offeredToolNames)
	baseToolCtx.Turn.TurnOfferedToolSchemas = st.offeredToolSchemas
	baseToolCtx.Turn.TurnOfferedToolBindings = maps.Clone(st.offeredToolBindings)
	baseToolCtx.Turn.Reader = st.reader
	baseToolCtx.Source.ModelSourceContext = st.output.sourceContext
	return tools.WithAgentPolicy(ctx, st.output.policyCheck), frame, st.machine
}

func (l *toolBatch) executeToolCallsInTurn(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	toolCalls []api.ToolCall,
	baseToolCtx tools.ToolContext,
	history []api.Message,
	userPrompt string,
	assistantMessageID string,
	turnSurfaceID string,
	st *promptLoopTurnState,
) (toolBatchOutcome, error) {
	result := toolBatchOutcome{history: history}
	baseToolCtx.Turn.SpendWindDown = st != nil && st.spendSoftStopGranted
	if baseToolCtx.Turn.SpendWindDown {
		toolCalls = filterSpendSoftStopToolCalls(toolCalls)
	}
	toolCalls = reorderToolBatchExecution(l.Context.Deps.Tools, toolCalls)
	toolCalls = sanitizeToolCallsForExecution(toolCalls)
	// Persist only storage-safe tool results.
	result.history = patchAssistantToolCalls(result.history, assistantMessageID, toolCalls)
	l.syncAssistantToolCallsOnStore(ctx, sessionID, assistantMessageID, result.history, toolCalls)
	hasAssistant := strings.TrimSpace(assistantMessageID) != ""
	var lastToolTS time.Time
	assistantCommitted := false
	commitAssistant := func() error {
		if !hasAssistant || assistantCommitted {
			return nil
		}
		var err error
		result.history, err = l.Projection.commitProvisionalAssistantInHistory(ctx, sess, sessionID, result.history, turnSurfaceID, assistantMessageID)
		if err != nil {
			return err
		}
		// Keep the draft open through tool settlement.
		assistantCommitted = true
		return nil
	}
	// A batch that stops at a failed read ends the turn held; the next turn reads again.
	runStopped := false
	stopBatch := func(unread error) (toolBatchOutcome, error) {
		cause := notRunBoundary
		switch {
		case unread != nil:
			cause = notRunWorkflowUnread
		case runStopped:
			cause = notRunStopped
		}
		var err error
		result.history, result.turnTools, err = l.settleUnattemptedCalls(ctx, sess, sessionID, assistantMessageID, result.history, toolCalls, result.turnTools, &lastToolTS, st, cause)
		result.breakToolLoop = unread == nil
		return result, cmp.Or(err, unread)
	}
	var notRunnable error
	if l.Control.Deps.AssertRunnable != nil {
		notRunnable = l.Control.Deps.AssertRunnable(ctx, sessionID)
		runStopped = notRunnable != nil && stopsAnsweredTurn(assistantMessageID, notRunnable)
	}
	var startHolds batchHolds
	if notRunnable == nil {
		startHolds, notRunnable = l.Control.batchStartHolds(ctx, sessionID, turnSurfaceID)
	}
	var frame inject.CoordinatorTurnFrame
	var machine inject.Machine
	ctx, frame, machine = applyTurnStateToToolContext(ctx, &baseToolCtx, history, turnSurfaceID, st)
	taskAllowlist := taskSpawnAllowlistForTurn(frame)
	// Publication precedes every tool, and the wait guard reads its result. It
	// also precedes the tool cards, which a reader sees below the note. A batch that
	// cannot start keeps its text for the model, so that text is settled here too.
	starting := toolCalls
	if notRunnable != nil {
		starting = nil
	}
	published, err := l.publishMidTurnText(ctx, sess, sessionID, result.history, assistantMessageID, turnSurfaceID, starting, &lastToolTS, st)
	result.history = published
	if err != nil {
		return result, err
	}
	// Commit tool cards before execution.
	if err := commitAssistant(); err != nil {
		return result, err
	}
	if runStopped {
		return stopBatch(nil)
	}
	if notRunnable != nil {
		return stopBatch(notRunnable)
	}
	endBatch := func(fault error) (toolBatchOutcome, error) {
		var err error
		result.history, result.turnTools, err = l.closeBatchForHostFault(ctx, sess, sessionID, assistantMessageID, result.history, toolCalls, result.turnTools, &lastToolTS, st, fault)
		return result, err
	}
	// Batch closure survives request cancellation.
	l.Nudges.publishWorkerProgress(ctx, sess, st.workerRunID(), st.progress().BeginBatch(toolCallNames(toolCalls), time.Now()), false)
	defer func() {
		l.Nudges.publishWorkerProgress(context.WithoutCancel(ctx), sess, st.workerRunID(), st.progress().EndBatch(), false)
	}()

	var baseImpl surface.ImplementSessionState
	var baseImplLoaded bool
	if st != nil {
		baseImpl = st.turnImplState
		baseImplLoaded = st.turnImplStateLoaded
	}
	for _, run := range partitionToolBatchRuns(l.Context.Deps.Tools, toolCalls) {
		waiting, err := l.Control.instructionWaiting(ctx, st)
		if err != nil {
			return result, err
		}
		if waiting {
			// The next request carries the instruction, so the cycle goes on.
			result.history, result.turnTools, err = l.settleUnattemptedCalls(ctx, sess, sessionID, assistantMessageID, result.history, toolCalls, result.turnTools, &lastToolTS, st, notRunInstructionWaiting)
			return result, err
		}
		if len(run) == 1 {
			ended, err := l.executeSingleToolCallInBatch(
				ctx, sess, sessionID, userPrompt, run[0], baseToolCtx, frame, machine,
				baseImpl, baseImplLoaded, taskAllowlist, assistantMessageID, startHolds,
				&lastToolTS, st, &result, stopBatch, endBatch,
			)
			if err != nil || ended {
				return result, err
			}
			continue
		}

		commit := newParallelBatchCommit(
			result.history, run, &lastToolTS, result.turnTools, result.taskEnqueuedThisTurn, st, sess, sessionID,
		)
		l.refreshOrchestrateTurnState(ctx, sess, frame.RunContext, result.history, baseImpl, baseImplLoaded, &baseToolCtx)
		outcomes := l.runConcurrentToolBatch(ctx, sess, sessionID, userPrompt, result.history, run, baseToolCtx, taskAllowlist, assistantMessageID, frame.RunContext, machine, commit, turnResultLimits(st), st != nil && st.proseFinish)

		for _, out := range outcomes {
			result.progress.observe(out.advanced, out.toolMsg.ToolResult)
			if out.planItemCompleted {
				result.planItemCompleted = true
			}
		}

		result.history, result.turnTools, result.taskEnqueuedThisTurn, err =
			l.applyParallelToolOutcomes(ctx, outcomes, commit)
		if fault := batchHostFault(outcomes); err == nil && fault != nil {
			return endBatch(fault)
		}
		if err != nil {
			return result, err
		}
		if slices.ContainsFunc(outcomes, func(out toolCallOutcome) bool { return native.EndsTurn(out.toolMsg.ToolResult) }) {
			return stopBatch(nil)
		}
		parked, err := l.Control.hostHITLParked(ctx, sessionID, startHolds)
		if err != nil {
			return stopBatch(err)
		}
		if parked {
			return stopBatch(nil)
		}
	}
	return result, nil
}

func (l *toolBatch) executeSingleToolCallInBatch(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	userPrompt string,
	call api.ToolCall,
	baseToolCtx tools.ToolContext,
	frame inject.CoordinatorTurnFrame,
	machine inject.Machine,
	baseImpl surface.ImplementSessionState,
	baseImplLoaded bool,
	taskAllowlist []string,
	assistantMessageID string,
	startHolds batchHolds,
	lastToolTS *time.Time,
	st *promptLoopTurnState,
	result *toolBatchOutcome,
	stopBatch func(error) (toolBatchOutcome, error),
	endBatch func(error) (toolBatchOutcome, error),
) (bool, error) {
	tctx, refreshErr := l.toolContextForCall(ctx, sess, baseToolCtx, machine)
	if refreshErr != nil {
		var err error
		*result, err = stopBatch(refreshErr)
		return true, err
	}
	l.refreshOrchestrateTurnState(ctx, sess, frame.RunContext, result.history, baseImpl, baseImplLoaded, &tctx)
	tctx.Effects.Out = &tools.ToolInvocationOut{}
	out := l.executeOneToolCall(ctx, sess, sessionID, userPrompt, result.history, call, tctx, taskAllowlist, assistantMessageID, frame.RunContext, turnResultLimits(st), st != nil && st.proseFinish)
	result.progress.observe(out.advanced, out.toolMsg.ToolResult)
	if out.planItemCompleted {
		result.planItemCompleted = true
	}
	var err error
	result.history, err = l.persistClassifiedToolOutcome(
		ctx, sessionID, sess, result.history, toolCallOutcome{
			toolName:       out.toolName,
			toolArgs:       call.Args,
			toolMsg:        out.toolMsg,
			presentation:   out.presentation,
			handleEligible: out.handleEligible,
			deliveries:     out.deliveries,
		}, lastToolTS, st,
	)
	tools.ReleaseFires(tctx.Effects.Out.TakeShownFires())
	if err != nil {
		return true, err
	}
	result.turnTools = l.settleToolRow(ctx, sess, sessionID, out.toolName, out.operations, out.toolMsg.ToolResult, result.turnTools, st)
	result.turnTools = append(result.turnTools, out.operations...)
	if out.taskCommitted {
		result.taskEnqueuedThisTurn++
	}
	if out.endTurn != nil {
		*result, err = endBatch(out.endTurn)
		return true, err
	}
	ends := out.breakToolLoop || loopwake.ParkedCompletionEndsCycle(out.completion) ||
		native.EndsTurn(out.toolMsg.ToolResult)
	if !ends {
		if ends, err = l.Control.hostHITLParked(ctx, sessionID, startHolds); err != nil {
			*result, err = stopBatch(err)
			return true, err
		}
	}
	if ends {
		*result, err = stopBatch(nil)
		return true, err
	}
	return false, nil
}

// batchHolds are the host-managed waits a batch may run under.
type batchHolds struct {
	// approval was already awaiting when the batch started.
	approval bool
	// host held the phase at batch start and the turn answers the person.
	answeringUnderHost bool
}

func (l *turnControl) batchStartHolds(ctx context.Context, sessionID, turnSurfaceID string) (batchHolds, error) {
	approval, err := l.approvalAwaiting(ctx, sessionID)
	if err != nil {
		return batchHolds{}, err
	}
	if strings.TrimSpace(turnSurfaceID) != toolcontract.SurfaceAwaitHost {
		return batchHolds{approval: approval}, nil
	}
	held, err := l.hostHeld(ctx, sessionID)
	return batchHolds{approval: approval, answeringUnderHost: held}, err
}

// hostHITLParked reports a host-managed wait that ends the batch. A turn
// already running under one continues to its reply: review edits under an
// awaiting approval, and the person's turns while the host holds the phase.
func (l *turnControl) hostHITLParked(ctx context.Context, sessionID string, holds batchHolds) (bool, error) {
	if !holds.approval {
		if awaiting, err := l.approvalAwaiting(ctx, sessionID); awaiting || err != nil {
			return awaiting, err
		}
	}
	if holds.answeringUnderHost {
		return false, nil
	}
	return l.hostHeld(ctx, sessionID)
}

// instructionWaiting reports an instruction to the worker that came after the
// request these calls answer. A worker's last request still delivers:
// settlement opens the next round for the instruction.
func (l *turnControl) instructionWaiting(ctx context.Context, st *promptLoopTurnState) (bool, error) {
	if l == nil || l.Deps.WorkerInstructionWaiting == nil || st == nil || st.workerJobID == "" || st.proseFinish {
		return false, nil
	}
	waiting, err := l.Deps.WorkerInstructionWaiting(ctx, st.workerJobID)
	if err != nil {
		return false, fmt.Errorf("read whether an instruction waits for the worker: %w", err)
	}
	return waiting, nil
}

func (l *turnControl) approvalAwaiting(ctx context.Context, sessionID string) (bool, error) {
	if l == nil || l.Deps.HumanApprovalAwaiting == nil {
		return false, nil
	}
	awaiting, err := l.Deps.HumanApprovalAwaiting(ctx, sessionID)
	if err != nil {
		return false, fmt.Errorf("read whether an approval is awaited: %w", err)
	}
	return awaiting, nil
}

func (l *turnControl) hostHeld(ctx context.Context, sessionID string) (bool, error) {
	if l == nil || l.Deps.HostObligationHeld == nil {
		return false, nil
	}
	held, err := l.Deps.HostObligationHeld(ctx, sessionID)
	if err != nil {
		return false, fmt.Errorf("read whether the host holds the phase: %w", err)
	}
	return held, nil
}

// runConcurrentToolBatch executes bounded concurrent calls and preserves call order.
func (l *toolBatch) runConcurrentToolBatch(
	ctx context.Context,
	sess *api.Session,
	sessionID, userPrompt string,
	history []api.Message,
	run []api.ToolCall,
	baseToolCtx tools.ToolContext,
	taskAllowlist []string,
	assistantMessageID string,
	runCtx api.CoordinatorRunContext,
	machine inject.Machine,
	commit *parallelBatchCommit,
	limits settings.SessionLimits,
	proseTurn bool,
) []toolCallOutcome {
	outcomes := make([]toolCallOutcome, len(run))
	sem := make(chan struct{}, concurrentRunLimit(l.Context.Deps.Tools, run))
	var wg sync.WaitGroup
	for idx, tc := range run {
		wg.Add(1)
		go func(i int, call api.ToolCall) {
			defer wg.Done()
			// Confine panics to their call outcome.
			defer func() {
				r := recover()
				if r == nil {
					return
				}
				observability.LogRecoveredPanic("promptloop.toolcall", r,
					"tool", call.Name, "tool_call_id", call.ID)
				outcomes[i] = toolCallOutcome{
					index: i,
					err:   fmt.Errorf("tool %s panicked: %v", call.Name, r),
				}
			}()
			sem <- struct{}{}
			defer func() { <-sem }()
			tctx, refreshErr := l.toolContextForCall(ctx, sess, baseToolCtx, machine)
			if refreshErr != nil {
				outcomes[i] = toolCallOutcome{index: i, err: refreshErr}
				return
			}
			tctx.Turn.WorkersInFlight = baseToolCtx.Turn.WorkersInFlight
			tctx.Turn.ResultsPending = baseToolCtx.Turn.ResultsPending
			tctx.Turn.DirectWorkReturns = baseToolCtx.Turn.DirectWorkReturns
			tctx.Effects.Out = &tools.ToolInvocationOut{}
			defer func() { tools.ReleaseFires(tctx.Effects.Out.TakeShownFires()) }()
			out := l.executeOneToolCall(ctx, sess, sessionID, userPrompt, history, call, tctx, taskAllowlist, assistantMessageID, runCtx, limits, proseTurn)
			outcomes[i] = toolCallOutcome{
				index:             i,
				advanced:          out.advanced,
				toolName:          out.toolName,
				toolArgs:          call.Args,
				toolMsg:           out.toolMsg,
				presentation:      out.presentation,
				taskCommitted:     out.taskCommitted,
				operations:        out.operations,
				handleEligible:    out.handleEligible,
				deliveries:        out.deliveries,
				taskMessageID:     out.toolMsg.ID,
				endTurn:           out.endTurn,
				planItemCompleted: out.planItemCompleted,
				operations:        out.operations,
			}
			l.appendParallelResult(ctx, commit, &outcomes[i])
		}(idx, tc)
	}
	wg.Wait()
	return outcomes
}

// applyParallelToolOutcomes retains every settled result before returning a host error.
func (l *toolBatch) applyParallelToolOutcomes(
	ctx context.Context,
	outcomes []toolCallOutcome,
	commit *parallelBatchCommit,
) ([]api.Message, []string, int, error) {
	if err := l.finishParallelToolOutcomes(ctx, commit, outcomes); err != nil {
		history, turnTools, taskEnqueuedThisTurn := commitSnapshot(commit)
		return history, turnTools, taskEnqueuedThisTurn, err
	}
	history, turnTools, taskEnqueuedThisTurn := commitSnapshot(commit)
	for i := 0; i < len(outcomes); i++ {
		out := outcomes[i]
		if out.err != nil {
			return history, turnTools, taskEnqueuedThisTurn, out.err
		}
	}
	return history, turnTools, taskEnqueuedThisTurn, nil
}

func commitSnapshot(commit *parallelBatchCommit) ([]api.Message, []string, int) {
	if commit == nil {
		return nil, nil, 0
	}
	return commit.history, commit.turnTools, commit.taskEnqueuedThisTurn
}

func (l *toolBatch) syncAssistantToolCallsOnStore(
	ctx context.Context,
	sessionID, assistantMessageID string,
	history []api.Message,
	toolCalls []api.ToolCall,
) {
	if l == nil || l.Projection.Deps.UpdateMessage == nil {
		return
	}
	assistantMessageID = strings.TrimSpace(assistantMessageID)
	if assistantMessageID == "" {
		return
	}
	for _, msg := range history {
		if msg.ID != assistantMessageID {
			continue
		}
		patch := msg
		patch.ToolCalls = toolCalls
		_ = l.Projection.Deps.UpdateMessage(ctx, sessionID, assistantMessageID, patch)
		return
	}
}

// announceToolAskAfterCommit adds the question card after its tool row is durable.
func (l *toolBatch) announceToolAskAfterCommit(ctx context.Context, sessionID string, result *api.ToolResult) {
	if l == nil || l.Projection.Deps.AnnouncePendingToolAsk == nil {
		return
	}
	if result == nil || result.TurnEffect == nil || result.TurnEffect.Kind != api.TurnEffectKindParks {
		return
	}
	l.Projection.Deps.AnnouncePendingToolAsk(ctx, sessionID)
}

type singleToolOutcome struct {
	advanced       bool
	toolName       string
	toolMsg        api.Message
	presentation   toolPresentation
	completion     *api.ToolCompletion
	taskCommitted  bool
	operations     []string
	handleEligible bool
	// deliveries states what each source read covered, for the row's tags.
	deliveries    []tools.SourceDeliveryTag
	breakToolLoop bool
	// endTurn is a host fault or a failed read that ends the turn once toolMsg is
	// durable.
	endTurn           error
	planItemCompleted bool
	operations        []string
}

func (l *toolBatch) executeOneToolCall(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	userPrompt string,
	history []api.Message,
	tc api.ToolCall,
	toolCtx tools.ToolContext,
	taskAllowlist []string,
	assistantMessageID string,
	runCtx api.CoordinatorRunContext,
	limits settings.SessionLimits,
	proseTurn bool,
) (out singleToolOutcome) {
	var rejectCause error
	defer func() { out.endTurn = cmp.Or(out.endTurn, unreadReview(out.toolMsg.ToolResult, rejectCause)) }()
	if proseTurn {
		toolCtx.Source.AskMode, toolCtx.Turn.Closing = true, true
	}
	ctx, _ = withToolOccurrenceContext(ctx, sess, toolCtx)
	if proseTurn && !workerProseAllowsTool(sess, tc.Name) {
		return l.refuseToolCall(tc, assistantMessageID, l.Tools.rejectToolOccurrence(ctx, sess, tc, toolCtx, policycode.ToolInvokeProseTurn, nil))
	}
	ctx, doomPreCount, reject := l.preflightToolCall(ctx, sess, sessionID, assistantMessageID, tc, taskAllowlist, toolCtx.Source.EditorReadBases)
	if reject != nil {
		return l.refuseToolCall(tc, assistantMessageID, reject)
	}

	run := l.Tools.executeToolCall(ctx, sess, sessionID, userPrompt, history, tc, toolCtx, taskAllowlist, doomPreCount, assistantMessageID, runCtx)
	if run.reject != nil {
		rejectCause = run.reject
	}
	if !run.invoked && run.reject != nil {
		settled, err := l.settlePreInvokeReject(ctx, run)
		if err != nil {
			return l.settlementHostFault(ctx, sess, sessionID, tc, assistantMessageID, run, err)
		}
		refused := l.refusePreInvokeReject(ctx, sess, sessionID, tc, assistantMessageID, settled.reject)
		return attachRejectReceipt(refused, settled.receipt)
	}
	if run.facts.Resolution() == api.ToolResultOutcomeRejected {
		return l.settleRejectedInvocation(ctx, sess, sessionID, tc, assistantMessageID, run)
	}
	// Policy and transcript use the same result provenance.
	toolOrigin := api.MessageOriginTool
	if ingestion.IsRetrievalTool(tc.Name) && !run.outputRefused() {
		toolOrigin = api.MessageOriginRetrieval
	}
	if refused, ok := l.fitToolOutputToProjectedWire(ctx, sess, sessionID, tc, assistantMessageID, toolOrigin, toolCtx, limits, &run); ok {
		return refused
	}
	if reject, blocked := l.Closeout.evaluateContentAnchor(ctx, sess, oar.AnchorContentToolResult, oar.ContentObservation{Segments: []oar.ContentSegment{
		oarContentSegment(run.content, api.MessageRoleTool, toolOrigin, api.ContentAuthorityNone, api.ContentTrustTierUntrusted, tc.Name),
	}}, tc.Name, tc.Args); blocked {
		run = l.Tools.withholdOutput(ctx, run, hostWords{
			content: reject.Body, facts: reject.Facts,
			failure: rejectionFailure(reject.Code().String(), "content_policy_rejection", invocationFailureOwner(run.contract, run.captures), reject.Facts.FeedbackFor(reject.Code()).Details),
		})
		if run.interruption == nil {
			settled, settleErr := l.Tools.settleInvocation(ctx, run, api.InvocationStatusRejected, "content_policy", reject.Code().String(), run.captures.ownerRef)
			if settleErr != nil {
				return l.settlementHostFault(ctx, sess, sessionID, tc, assistantMessageID, run, settleErr)
			}
			return l.rejectedOutcome(ctx, sess, sessionID, tc, assistantMessageID, settled)
		}
	}

	if program := run.captures.commandProgram; program != nil && program.State == api.CommandProgramStateRejected {
		run.facts = run.facts.WithOutcome(api.ToolResultOutcomeRejected).WithCode(l.Tools.storedCode(ctx, sessionID, program.StopCode))
	}
	if run.outputRefused() {
		toolOrigin = api.MessageOriginTool
	}
	toolMsg := l.Tools.composeToolResultMessage(ctx, sess, sessionID, tc, assistantMessageID, toolOrigin, &run)
	settled, settleErr := l.settleToolResult(ctx, tc, toolCtx, toolMsg, run)
	if settleErr != nil {
		return l.settlementHostFault(ctx, sess, sessionID, tc, assistantMessageID, run, settleErr)
	}
	run = settled
	l.Tools.recordReturnedText(ctx, sessionID, tc, run)
	l.Tools.recordSourceRunEvidence(ctx, sessionID, sess, tc.Name, run)
	if run.succeeded() && l.Context.Deps.ToolObserved != nil {
		l.Context.Deps.ToolObserved(ctx, sess, toolCtx, tc.Name)
	}
	if toolMsg.ToolResult != nil {
		toolMsg.ToolResult.Invocation = run.receipt
	}
	return singleToolOutcome{
		advanced:          run.facts.WorkflowAdvanced == nil || *run.facts.WorkflowAdvanced,
		toolName:          tc.Name,
		toolMsg:           toolMsg,
		presentation:      run.presentation(toolOrigin, tc.Name),
		completion:        run.captures.completion,
		taskCommitted:     run.startedWorker(),
		operations:        run.captures.operations,
		handleEligible:    sess != nil && toolEvidenceEligible(run, tc.Name, tc.Args),
		deliveries:        run.captures.sourceDeliveries,
		planItemCompleted: run.captures.planItemCompleted,
		operations:        run.captures.operations,
	}
}

// toolCallNames names each call of a batch, in order.
func toolCallNames(calls []api.ToolCall) []string {
	out := make([]string, len(calls))
	for i := range calls {
		out[i] = calls[i].Name
	}
	return out
}
