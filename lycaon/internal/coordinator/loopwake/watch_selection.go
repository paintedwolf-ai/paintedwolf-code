package loopwake

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

func (l *WaitSubscriptions) SetWatchStore(store *watch.Store) {
	if l == nil {
		return
	}
	l.depsMu.Lock()
	l.watchStore = store
	l.depsMu.Unlock()
}

func (l *WaitSubscriptions) WatchStore() *watch.Store {
	if l == nil {
		return nil
	}
	l.depsMu.RLock()
	defer l.depsMu.RUnlock()
	return l.watchStore
}

// BreakSleep clears the runtime sleep projection for a session.
func (l *Waits) BreakSleep(ctx context.Context, sessionID, reason string, preserveDeadline bool) {
	l.breakSleep(ctx, sessionID, reason, preserveDeadline)
}

// NotifyWatchLeaseResolved records the settled watch winner and wakes the coordinator turn.
func (l *WaitDeliveries) NotifyWatchLeaseResolved(ctx context.Context, sessionID, leaseID string, winner awaitstore.Condition) {
	if l == nil {
		return
	}
	var activity WaitLease
	if l.Subscriptions != nil {
		activity = l.Subscriptions.Waits.beginWaitDelivery(ctx, sessionID, "")
	}
	l.rememberWaitDelivery(ctx, sessionID, "", leaseID, winner, activity)
	if l.Subscriptions != nil {
		l.Subscriptions.Waits.breakSleep(ctx, sessionID, winner.Kind, false)
	}
	l.runWaitResumeAsync(ctx, sessionID)
}

// watchedCommands are the commands behind the process_done watches among
// watchHandles.
func (l *WaitSubscriptions) watchedCommands(ctx context.Context, sessionID string, watchHandles []string) []string {
	store := l.WatchStore()
	if store == nil || len(watchHandles) == 0 {
		return nil
	}
	var out []string
	for command, watchHandle := range store.WatchedCommandHandles(ctx, sessionID) {
		if slices.Contains(watchHandles, watchHandle) {
			out = append(out, command)
		}
	}
	return out
}

func watchHandlesFromConditions(conditions []awaitstore.Condition) []string {
	var handles []string
	for _, condition := range conditions {
		if condition.Kind == watch.ConditionWatchMatch {
			handles = append(handles, condition.Handles...)
		}
	}
	return normalizeProcessHandles(handles)
}

func mapWatchReject(err error) error {
	if err == nil {
		return nil
	}
	var unknown *watch.UnknownHandleError
	if errors.As(err, &unknown) {
		return &toolrejection.ToolReject{Code: policycode.WatchHandleUnknown, Data: map[string]any{"handle": unknown.Handle}}
	}
	var invalid *watch.ValidationError
	if errors.As(err, &invalid) {
		return &toolrejection.ToolReject{
			Code: invalid.Code,
			Data: map[string]any{"field": invalid.Field, "reason": invalid.Message, "watch_invalid_fields": invalid.InvalidFields()},
		}
	}
	return err
}

func evaluateDirectCondition(ctx context.Context, loop *WaitSubscriptions, sessionID string, request waitRequest, triggers []WaitTrigger) (*awaitstore.Condition, *awaitstore.ParentGenerationGuard, error) {
	if len(request.ProcessHandles) > 0 {
		if winner, ready := loop.processConditionOutcome(ctx, sessionID, awaitstore.Condition{Kind: string(WaitTriggerProcessDone), Handles: request.ProcessHandles}); ready {
			return &winner, nil, nil
		}
	}
	workerWinner, genGuard, readErr := wholeSetDirectOutcome(ctx, loop, sessionID, triggers, request.ExplicitConditions)
	if readErr != nil {
		return nil, nil, readErr
	}
	if workerWinner != nil {
		return workerWinner, genGuard, nil
	}
	batchPhase := loop.Policy.coordinatorBatchState(ctx, sessionID).Phase
	batchClosed := batchPhase == batch.PhaseClosed
	pendingUserInput := loop.Facts.sessionHasPendingUserInput(ctx, sessionID)
	if !batchClosed && !pendingUserInput && waitSubscribesScanDone(triggers) && !loop.scanCycleOpen(ctx, sessionID) {
		return &awaitstore.Condition{Kind: string(WaitTriggerScanDone), Outcome: awaitstore.OutcomeSatisfied, Report: "No security scans are pending or running for this project."}, genGuard, nil
	}
	if (len(request.ProcessHandles) == 0 || hasUnscopedProcessCondition(request.Conditions)) && !batchClosed && !pendingUserInput && waitSubscribesProcessDone(triggers) && !loop.processCycleOpen(sessionID, nil) {
		return &awaitstore.Condition{Kind: string(WaitTriggerProcessDone), Outcome: awaitstore.OutcomeSatisfied, Report: "No selected commands are running for this session."}, genGuard, nil
	}
	return nil, genGuard, nil
}

type waitReturnMeta struct {
	status  string
	leaseID string
	handle  string
}

func executeWatchWait(ctx context.Context, loop *WaitSubscriptions, deps WaitToolDeps, args map[string]any, tctx tools.ToolContext, request waitRequest) (string, waitReturnMeta, error) {
	watchStore := loop.WatchStore()
	if watchStore == nil {
		return "", waitReturnMeta{}, waitRequestReject(errors.New("watch store is not configured"))
	}
	sessionID := tctx.Identity.SessionID
	triggers := ensureTimerBackstop(request.Triggers)
	timeoutMS := request.TimeoutMS
	until, resumed := loop.Waits.ResolveWaitUntil(ctx, sessionID, request.Resume && !request.ExplicitMode, time.Duration(timeoutMS)*time.Millisecond)
	if request.ResumeDeadline.After(watchStore.Clock().Now()) {
		until, resumed = request.ResumeDeadline, true
	}
	if loop.Facts.sessionHasPendingUserInput(ctx, sessionID) && args["timeout_ms"] == nil {
		if pendingUntil := loop.Facts.pendingUserInputWaitDeadline(ctx, sessionID); pendingUntil.After(until) {
			until = pendingUntil
		}
	}

	if _, err := loop.interruptParkedProgram(ctx, sessionID, true); err != nil {
		loop.deferParkedProgramSettleRetry(ctx, sessionID, err)
		return "", waitReturnMeta{}, err
	}
	owner := watch.ScopeOwner(tctx.Identity.ProjectID, sessionID, tctx.Identity.WorkerJobID)
	var selResult watch.SelectResult
	for attempt := range maxGenerationCommitAttempts {
		directWinner, genGuard, readErr := evaluateDirectCondition(ctx, loop, sessionID, request, triggers)
		if readErr != nil {
			return "", waitReturnMeta{}, readErr
		}
		var err error
		selResult, err = watchStore.SelectOrPark(ctx, watch.SelectRequest{
			Owner:                 owner,
			Handles:               request.WatchHandles,
			DirectWinner:          directWinner,
			AllowPark:             directWinner == nil,
			ParentGenerationGuard: genGuard,
			ParkLease: awaitstore.Lease{
				SessionID:     sessionID,
				RootSessionID: rootSessionID(tctx),
				ProjectID:     tctx.Identity.ProjectID,
				ProjectDir:    tctx.ActiveRootPath(),
				ToolCallID:    tctx.Identity.ToolCallID,
				WorkerJobID:   tctx.Identity.WorkerJobID,
				ProfileID:     tctx.Identity.Agent,
				Deadline:      until,
				UntilComplete: request.UntilComplete,
				Conditions:    request.Conditions,
				LoopbackPorts: append([]uint16(nil), tctx.Local.LoopbackConnectPorts...),
				Reason:        request.Reason,
			},
		})
		if errors.Is(err, awaitstore.ErrGenerationMismatch) {
			if attempt+1 == maxGenerationCommitAttempts {
				return "", waitReturnMeta{}, generationMismatchReadUnknown(sessionID, "parent worker generation changed during watch wait admission")
			}
			continue
		}
		if err != nil {
			return "", waitReturnMeta{}, mapWatchReject(err)
		}
		break
	}

	if !selResult.Parked {
		status := selResult.Winner.Kind
		if status == "" {
			return "", waitReturnMeta{}, fmt.Errorf("wait settled without a condition kind")
		}
		meta := waitReturnMeta{status: status, leaseID: selResult.Lease.ID}
		if len(selResult.Winner.Handles) > 0 {
			meta.handle = selResult.Winner.Handles[0]
		} else if len(request.WatchHandles) == 1 {
			meta.handle = request.WatchHandles[0]
		}
		if status == string(WaitTriggerProcessDone) {
			ObserveProcessWait(sessionID, selResult.Winner, loop.loopDeps().ObserveProcess)
		}
		out, err := literaljson.Marshal(WaitToolResult{
			Status:        status,
			Conditions:    []awaitstore.Condition{selResult.Winner},
			ActiveHandles: selResult.ActiveHandles,
		})
		if err != nil {
			return "", meta, err
		}
		var receiptHandles []string
		if strings.TrimSpace(selResult.Winner.Kind) == watch.ConditionWatchMatch {
			receiptHandles = watch.WinnerMatchReceiptHandles(selResult.Winner.Report)
		}
		if len(receiptHandles) == 0 {
			return string(out), meta, nil
		}
		var tagged strings.Builder
		for _, h := range receiptHandles {
			if tctx.Effects.Out != nil {
				tctx.Effects.Out.AddSourceDelivery(tools.SourceDeliveryTag{Handle: h})
			}
			tagged.WriteString("[")
			tagged.WriteString(h)
			tagged.WriteString("]\n")
		}
		tagged.Write(out)
		return tagged.String(), meta, nil
	}

	lease := selResult.Lease
	worker := strings.TrimSpace(tctx.Identity.WorkerJobID) != ""
	if !worker {
		if winner, ok := loop.Deliveries.waitWinner(sessionID); ok && winner.LeaseID != lease.ID {
			loop.Deliveries.waitWinners.CompareAndDelete(strings.TrimSpace(sessionID), winner)
		}
	}
	sleepTriggers := triggers
	if worker {
		sleepTriggers = removeWaitTrigger(sleepTriggers, WaitTriggerTimer)
	}
	loop.Waits.enterSleep(ctx, sessionID, sleepArm{
		until: until, untilComplete: request.UntilComplete, reason: request.Reason,
		triggers: sleepTriggers, conditions: request.Conditions,
		processHandles: request.ProcessHandles, workerHandles: request.WorkerHandles,
		watchHandles:   request.WatchHandles,
		refusalHandles: loop.watchedCommands(ctx, sessionID, request.WatchHandles),
		mover:          SleepMoverHost, caller: waitCaller{tool: "wait", toolCallID: tctx.Identity.ToolCallID},
		holdKind: SleepHoldExplicitWait,
		trigger:  "wait_tool",
		leaseID:  lease.ID,
	})
	loop.Waits.MarkWaitCalled(sessionID)
	if tctx.Effects.Out != nil {
		tctx.Effects.Out.OwnerRef = lease.ID
		tctx.Effects.Out.Completion = &api.ToolCompletion{
			Operation: "wait", State: parkedState, ResourceKind: waitResourceKind,
			ResourceID: lease.ID, Reason: request.Reason,
		}
	}
	if deps.Store != nil {
		monitorCtx := deps.RuntimeContext
		if monitorCtx == nil {
			monitorCtx = context.Background()
		}
		startConditionMonitor(monitorCtx, loop, deps.Store, lease) //nolint:contextcheck // Monitor follows application lifetime.
	}
	result := WaitToolResult{
		Status: "parked", LeaseID: lease.ID, Reason: request.Reason, UntilComplete: request.UntilComplete,
		Resumed: resumed, Conditions: request.Conditions, ActiveHandles: selResult.ActiveHandles,
	}
	if !until.IsZero() {
		result.WakeAt = until.Format(time.RFC3339)
	}
	if !resumed {
		result.TimeoutMS = timeoutMS
	}
	meta := waitReturnMeta{status: "parked", leaseID: lease.ID}
	if len(request.WatchHandles) == 1 {
		meta.handle = request.WatchHandles[0]
	}
	out, err := literaljson.Marshal(result)
	return string(out), meta, err
}
