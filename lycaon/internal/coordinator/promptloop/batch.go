package promptloop

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/agentpresence"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/ingestion"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolrejection"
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
	st := &promptLoopTurnState{
		coordinatorFrame: inject.CoordinatorTurnFrame{RunContext: runCtx},
		turnToolPlan:     turn.Plan,
		offeredToolNames: turn.OfferedTools,
		proseFinish:      turn.ProseFinish,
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
	var normal, late, terminal []api.ToolCall
	for i := range calls {
		contract, _ := registryContract(reg, calls[i].Name)
		switch contract.Order {
		case toolcontract.TurnOrderLate:
			late = append(late, calls[i])
		case toolcontract.TurnOrderTerminal:
			terminal = append(terminal, calls[i])
		default:
			normal = append(normal, calls[i])
		}
	}
	out := append([]api.ToolCall(nil), normal...)
	out = append(out, late...)
	out = append(out, terminal...)
	return out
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

// toolCallOutcome is one finished call and its result on the way into the transcript.
type toolCallOutcome struct {
	index    int
	toolName string
	toolArgs map[string]any
	// toolMsg is the composed result before evidence and fitting.
	toolMsg api.Message
	run     toolInvocation
	// toolCtx is the context the call ran in, nil for a call that never ran.
	toolCtx *tools.ToolContext
	// observed marks a result the owner produced, whose text and source the
	// session records.
	observed           bool
	advanced           bool
	handleEligible     bool
	taskCommitted      bool
	planItemCompleted  bool
	breakToolLoop      bool
	completion         *api.ToolCompletion
	committed          bool
	persistedStored    []api.Message
	persistedTransient []*api.Message
	// err is a failure that produced no durable result.
	err error
	// endTurn is a host fault that ends the turn once toolMsg is durable.
	endTurn error
}

// batchGroupableCalls reports whether two adjacent calls may run together under
// their contracts and their scratch destinations.
func batchGroupableCalls(aName string, aArgs map[string]any, a toolcontract.Contract, bName string, bArgs map[string]any, b toolcontract.Contract) bool {
	return toolcontract.BatchGroupableCalls(aName, aArgs, a, bName, bArgs, b) && !scratch.SaveAsConflict(aName, aArgs, bName, bArgs)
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
			groupable = leftOK && rightOK && batchGroupableCalls(
				calls[i].Name, calls[i].Args, left, calls[i+1].Name, calls[i+1].Args, right,
			)
		}
		if groupable {
			j := i + 1
			for j < len(calls) {
				previous, previousOK := registryContract(reg, calls[j-1].Name)
				current, currentOK := registryContract(reg, calls[j].Name)
				if !previousOK || !currentOK || !batchGroupableCalls(
					calls[j-1].Name, calls[j-1].Args, previous, calls[j].Name, calls[j].Args, current,
				) {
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
	startHolds := l.Control.batchStartHolds(ctx, sessionID, turnSurfaceID)
	if st != nil && st.spendSoftStopGranted {
		toolCalls = filterSpendSoftStopToolCalls(toolCalls)
	}
	toolCalls = reorderToolBatchExecution(l.Context.Deps.Tools, toolCalls)
	toolCalls = sanitizeToolCallsForExecution(toolCalls)
	// Persist only storage-safe tool results.
	result.history = patchAssistantToolCalls(result.history, assistantMessageID, toolCalls)
	l.syncAssistantToolCallsOnStore(ctx, sessionID, assistantMessageID, result.history, toolCalls)
	hasAssistant := strings.TrimSpace(assistantMessageID) != ""
	if l.Control.Deps.AssertRunnable != nil {
		if err := l.Control.Deps.AssertRunnable(ctx, sessionID); err != nil {
			if hasAssistant {
				result.breakToolLoop = true
				return result, nil
			}
			return result, err
		}
	}
	var frame inject.CoordinatorTurnFrame
	var machine inject.Machine
	ctx, frame, machine = applyTurnStateToToolContext(ctx, &baseToolCtx, history, turnSurfaceID, st)
	taskAllowlist := taskSpawnAllowlistForTurn(frame)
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
	// Publication precedes every tool, and the wait guard reads its result. It
	// also precedes the tool cards, which a reader sees below the note.
	published, err := l.publishMidTurnText(ctx, sess, sessionID, result.history, assistantMessageID, turnSurfaceID, toolCalls, &lastToolTS, st)
	result.history = published
	if err != nil {
		return result, err
	}
	// Commit tool cards before execution.
	if err := commitAssistant(); err != nil {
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
		if len(run) == 1 {
			tctx, refreshErr := l.toolContextForCall(ctx, sess, baseToolCtx, machine)
			if refreshErr != nil {
				return result, refreshErr
			}
			l.refreshOrchestrateTurnState(ctx, sess, frame.RunContext, result.history, baseImpl, baseImplLoaded, &tctx)
			out := l.executeOneToolCall(ctx, sess, sessionID, userPrompt, result.history, run[0], tctx, taskAllowlist, assistantMessageID, frame.RunContext, st != nil && st.proseFinish)
			var err error
			result.history, err = l.persistClassifiedToolOutcome(ctx, sessionID, sess, result.history, &out, &lastToolTS, st)
			if err != nil {
				return result, err
			}
			result.progress.observe(out.advanced, out.toolMsg.ToolResult)
			if out.planItemCompleted {
				result.planItemCompleted = true
			}
			result.turnTools = l.settleToolRow(ctx, sess, sessionID, out.toolName, result.turnTools, st)
			if out.taskCommitted {
				result.taskEnqueuedThisTurn++
			}
			if out.endTurn != nil {
				result.history, result.turnTools, err = l.closeBatchForHostFault(ctx, sess, sessionID, assistantMessageID, result.history, toolCalls, result.turnTools, &lastToolTS, st, out.endTurn)
				return result, err
			}
			if out.breakToolLoop || loopwake.ParkedCompletionEndsCycle(out.completion) ||
				loopwake.AskUserEndsCycle(out.toolName, out.toolMsg.Content, true) ||
				native.WorkerToolEndsCycle(out.toolName, out.toolMsg.ToolResult) ||
				l.Control.hostHITLParked(ctx, sessionID, startHolds) {
				result.history, result.turnTools, err = l.settleUnattemptedCalls(ctx, sess, sessionID, assistantMessageID, result.history, toolCalls, result.turnTools, &lastToolTS, st)
				result.breakToolLoop = true
				return result, err
			}
			continue
		}

		commit := newParallelBatchCommit(
			result.history, run, &lastToolTS, result.turnTools, result.taskEnqueuedThisTurn, st, sess, sessionID,
		)
		l.refreshOrchestrateTurnState(ctx, sess, frame.RunContext, result.history, baseImpl, baseImplLoaded, &baseToolCtx)
		outcomes := l.runConcurrentToolBatch(ctx, sess, sessionID, userPrompt, result.history, run, baseToolCtx, taskAllowlist, assistantMessageID, frame.RunContext, machine, commit, st != nil && st.proseFinish)

		for _, out := range outcomes {
			result.progress.observe(out.advanced, out.toolMsg.ToolResult)
			if out.planItemCompleted {
				result.planItemCompleted = true
			}
		}

		var err error
		result.history, result.turnTools, result.taskEnqueuedThisTurn, err =
			l.applyParallelToolOutcomes(ctx, outcomes, commit)
		if fault := batchHostFault(outcomes); err == nil && fault != nil {
			result.history, result.turnTools, err = l.closeBatchForHostFault(ctx, sess, sessionID, assistantMessageID, result.history, toolCalls, result.turnTools, &lastToolTS, st, fault)
		}
		if err != nil {
			return result, err
		}
		if l.Control.hostHITLParked(ctx, sessionID, startHolds) {
			result.history, result.turnTools, err = l.settleUnattemptedCalls(ctx, sess, sessionID, assistantMessageID, result.history, toolCalls, result.turnTools, &lastToolTS, st)
			result.breakToolLoop = true
			return result, err
		}
	}
	return result, nil
}

// batchHolds are the host-managed waits a batch may run under.
type batchHolds struct {
	// approval was already awaiting when the batch started.
	approval bool
	// host held the phase at batch start and the turn answers the person.
	answeringUnderHost bool
}

func (l *turnControl) batchStartHolds(ctx context.Context, sessionID, turnSurfaceID string) batchHolds {
	if l == nil {
		return batchHolds{}
	}
	return batchHolds{
		approval: l.Deps.HumanApprovalAwaiting != nil && l.Deps.HumanApprovalAwaiting(ctx, sessionID),
		answeringUnderHost: strings.TrimSpace(turnSurfaceID) == toolcontract.SurfaceAwaitHost &&
			l.Deps.HostObligationHeld != nil && l.Deps.HostObligationHeld(ctx, sessionID),
	}
}

// hostHITLParked reports a host-managed wait that ends the batch. A turn
// already running under one continues to its reply: review edits under an
// awaiting approval, and the person's turns while the host holds the phase.
func (l *turnControl) hostHITLParked(ctx context.Context, sessionID string, holds batchHolds) bool {
	if l == nil {
		return false
	}
	if !holds.approval && l.Deps.HumanApprovalAwaiting != nil && l.Deps.HumanApprovalAwaiting(ctx, sessionID) {
		return true
	}
	return !holds.answeringUnderHost && l.Deps.HostObligationHeld != nil && l.Deps.HostObligationHeld(ctx, sessionID)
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
			out := l.executeOneToolCall(ctx, sess, sessionID, userPrompt, history, call, tctx, taskAllowlist, assistantMessageID, runCtx, proseTurn)
			out.index = i
			outcomes[i] = out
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
func (l *toolBatch) announceToolAskAfterCommit(ctx context.Context, sessionID, toolName string) {
	if l == nil || l.Projection.Deps.AnnouncePendingToolAsk == nil {
		return
	}
	if strings.TrimSpace(strings.ToLower(toolName)) != toolcontract.ToolAskUser {
		return
	}
	l.Projection.Deps.AnnouncePendingToolAsk(ctx, sessionID)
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
	proseTurn bool,
) toolCallOutcome {
	out := l.runOneToolCall(ctx, sess, sessionID, userPrompt, history, tc, toolCtx, taskAllowlist, assistantMessageID, runCtx, proseTurn)
	out.toolArgs, out.toolCtx = tc.Args, &toolCtx
	return out
}

// runOneToolCall runs a call and composes its result. Nothing about the result
// is recorded yet: the commit records evidence, receipt and row.
func (l *toolBatch) runOneToolCall(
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
	proseTurn bool,
) toolCallOutcome {
	ctx, _ = withToolOccurrenceContext(ctx, sess, toolCtx)
	if proseTurn && !workerProseAllowsTool(sess, tc.Name) {
		return l.refuseToolCall(tc, assistantMessageID, l.Tools.rejectToolOccurrence(ctx, sess, tc, toolCtx, policycode.ToolInvokeProseTurn, nil))
	}
	ctx, doomPreCount, reject := l.preflightToolCall(ctx, sess, sessionID, assistantMessageID, tc, taskAllowlist, toolCtx.Source.EditorReadBases)
	if reject != nil {
		return l.refuseToolCall(tc, assistantMessageID, reject)
	}

	run := l.Tools.executeToolCall(ctx, sess, sessionID, userPrompt, history, tc, toolCtx, taskAllowlist, doomPreCount, assistantMessageID, runCtx)
	if !run.invoked && run.reject != nil {
		settled, err := l.settlePreInvokeReject(run)
		if err != nil {
			return l.settlementHostFault(tc, assistantMessageID, settled, err)
		}
		return l.refusePreInvokeReject(ctx, sess, sessionID, tc, assistantMessageID, settled.reject).withReceipt(settled)
	}
	if run.facts.Resolution() == api.ToolResultOutcomeRejected {
		return l.settleRejectedInvocation(ctx, sess, sessionID, tc, assistantMessageID, run)
	}
	// Policy and transcript use the same result provenance.
	toolOrigin := api.MessageOriginTool
	if ingestion.IsRetrievalTool(tc.Name) || strings.TrimSpace(run.captures.retrievedFrom) != "" {
		toolOrigin = api.MessageOriginRetrieval
	}
	admitted := l.admitToolOutput(ctx, sess, tc, &run)
	if admitted.reject != nil {
		return l.settleRejectedInvocation(ctx, sess, sessionID, tc, assistantMessageID, l.Tools.refuseOutputDelivery(ctx, sess, tc, toolCtx, run, admitted.reject.Code, admitted.reject.Data))
	}
	run.captures.sourceReads = agentpresence.WithinLimit(run.captures.sourceReads, admitted.limit)
	if reject, blocked := l.Closeout.evaluateContentAnchor(ctx, sess, oar.AnchorContentToolResult, oar.ContentObservation{Segments: []oar.ContentSegment{
		oarContentSegment(run.content, api.MessageRoleTool, toolOrigin, api.ContentAuthorityNone, api.ContentTrustTierUntrusted, tc.Name),
	}}, tc.Name, tc.Args); blocked {
		run.failure = rejectionFailure(reject.Code().String(), "content_policy_rejection", invocationFailureOwner(run.contract, run.captures), reject.Facts.FeedbackFor(reject.Code()).Details)
		settled, settleErr := l.Tools.planSettlement(run, api.InvocationStatusRejected, "content_policy", reject.Code().String(), run.captures.ownerRef)
		if settleErr != nil {
			return l.settlementHostFault(tc, assistantMessageID, settled, settleErr)
		}
		return l.refuseToolCall(tc, assistantMessageID, reject).withReceipt(settled)
	}

	if program := run.captures.commandProgram; program != nil && program.State == api.CommandProgramStateRejected {
		run.facts = run.facts.WithOutcome(api.ToolResultOutcomeRejected).WithCode(l.Tools.storedCode(ctx, sessionID, program.StopCode))
	}
	toolMsg := l.Tools.composeToolResultMessage(ctx, sessionID, tc, assistantMessageID, toolOrigin, &run)
	run, settleErr := l.settleToolResult(ctx, tc, toolCtx, toolMsg, run)
	if settleErr != nil {
		return l.settlementHostFault(tc, assistantMessageID, run, settleErr)
	}
	return toolCallOutcome{
		toolName:          tc.Name,
		toolMsg:           toolMsg,
		observed:          true,
		advanced:          toolWorkflowAdvanced(tc.Name, run.facts),
		completion:        run.captures.completion,
		taskCommitted:     taskSpawnCommitted(tc.Name, toolMsg.ToolResult, run.succeeded()),
		handleEligible:    sess != nil && toolEvidenceEligible(run, tc.Name, tc.Args),
		planItemCompleted: run.captures.planItemCompleted,
	}.withReceipt(run)
}

// admitToolOutput refuses a successful result the host could not retain whole,
// and gives a diff the page the model reads.
func (l *toolBatch) admitToolOutput(ctx context.Context, sess *api.Session, tc api.ToolCall, run *toolInvocation) outputFit {
	_, maxSpillBytes := l.toolResultLimits(ctx, sess)
	if run.succeeded() {
		if code, data := tooloutput.ClassifyEmitReject(tc.Name, tc.Args, run.content, maxSpillBytes); !code.IsZero() {
			spillWireLog.Info("tool emit rejected", "code", code, "tool", tc.Name, "bytes", data["bytes"], "cap", data["cap"])
			return outputFit{reject: &toolrejection.ToolReject{Code: code, Data: data}}
		}
	}
	if tc.Name != toolcontract.ToolGitDiff {
		return outputFit{}
	}
	stored, _ := l.Projection.storageSafeMessage(ctx, api.Message{Content: run.content, ToolResult: &api.ToolResult{Content: run.content, ToolArgs: tc.Args}})
	screened := messageText(stored)
	page, reject := projectGitDiff(ctx, l.Tools.hostDataDir(sess), tooloutput.Screened(screened), maxSpillBytes)
	if reject != nil {
		return outputFit{reject: reject}
	}
	if page == screened {
		return outputFit{}
	}
	run.content = page
	return outputFit{limit: agentpresence.OutputLimit{Spilled: true}}
}

// toolCallNames names each call of a batch, in order.
func toolCallNames(calls []api.ToolCall) []string {
	out := make([]string, len(calls))
	for i := range calls {
		out[i] = calls[i].Name
	}
	return out
}
