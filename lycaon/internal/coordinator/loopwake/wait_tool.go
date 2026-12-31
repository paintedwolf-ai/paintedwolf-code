package loopwake

import (
	"context"
	"errors"
	"fmt"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/scaffoldvars"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// One-second waits support short local readiness checks.
const (
	MinWaitSeconds     = 1
	DefaultWaitSeconds = 60
	MaxWaitSeconds     = 1800
)

// WaitToolResult is returned by the cross-role wait tool.
type WaitToolResult struct {
	UntilComplete bool                   `json:"until_complete,omitempty"`
	Status        string                 `json:"status"`
	LeaseID       string                 `json:"lease_id,omitempty"`
	WakeAt        string                 `json:"wake_at,omitempty"`
	Reason        string                 `json:"reason,omitempty"`
	TimeoutMS     int                    `json:"timeout_ms,omitempty"`
	Resumed       bool                   `json:"resumed,omitempty"`
	Conditions    []awaitstore.Condition `json:"conditions,omitempty"`
	ActiveHandles []string               `json:"active_handles,omitempty"`
}

type WaitToolDeps struct {
	WaitReports       workeroutcomes.WaitReports
	Store             *awaitstore.Store
	Watches           *watch.Store
	ProfileConditions map[string]map[string]bool
	SecretMatcher     *secretmatch.Matcher
	RuntimeContext    context.Context
	Clock             commandprogram.Clock
	// WorkerKnown reports whether handle names a worker of the session, or a
	// job of it that runs no worker round.
	WorkerKnown func(ctx context.Context, sessionID, handle string) (bool, error)
}

type waitSubscription struct {
	Conditions         []awaitstore.Condition
	Triggers           []WaitTrigger
	ProcessHandles     []string
	WorkerHandles      []string
	WatchHandles       []string
	ExplicitConditions bool
	UntilComplete      bool
}

// Phase and the pending question come from the same workflow observation.
type waitWorkflow struct {
	phase            string
	pendingUserInput bool
}

func (l *SessionFacts) waitWorkflow(ctx context.Context, sessionID string) (waitWorkflow, error) {
	_, vars, err := l.activeRunAndVarsStrict(ctx, sessionID)
	if err != nil {
		return waitWorkflow{}, fmt.Errorf("read workflow state for wait: %w", err)
	}
	return waitWorkflow{phase: batch.Read(vars).Phase, pendingUserInput: scaffoldvars.HasPendingUserInput(vars)}, nil
}

func (w waitWorkflow) mustPark() bool {
	return w.pendingUserInput || w.phase == batch.PhaseClosed
}

// Before dispatch an idle set can satisfy an explicit all-workers wait.
// It cannot stand in for an actual completion.
func (w waitWorkflow) holdIdle(explicitAll bool) bool {
	return w.phase == batch.PhasePreDispatch && !explicitAll
}

type waitRequest struct {
	workflow waitWorkflow
	waitSubscription
	probePorts     []uint16
	Resume         bool
	TimeoutMS      int
	Reason         string
	ResumeDeadline time.Time
	ExplicitMode   bool
}

// RegisterWaitTool registers durable agent waits.
func RegisterWaitTool(reg *tools.DefaultRegistry, loop *WaitSubscriptions, deps WaitToolDeps) error {
	if reg == nil || loop == nil || deps.WorkerKnown == nil {
		return fmt.Errorf("registry, loop engine and worker lookup required")
	}
	loop.waitReports = deps.WaitReports
	loop.SetWaitStore(deps.Store)
	if deps.Watches != nil {
		loop.SetWatchStore(deps.Watches)
	}
	if deps.Clock != nil {
		loop.SetClock(deps.Clock)
	}
	return reg.Register("wait", func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		return executeWaitTool(ctx, loop, deps, args, tctx)
	})
}

func executeWaitTool(ctx context.Context, loop *WaitSubscriptions, deps WaitToolDeps, args map[string]any, tctx tools.ToolContext) (outStr string, retErr error) {
	startedAt := loop.clock().Now()
	var retStatus, retLeaseID, retHandle string
	defer func() {
		now := loop.clock().Now()
		if retStatus == "" && retErr != nil {
			retStatus = "rejected"
		}
		awaitstore.EmitPhaseRecord(ctx, awaitstore.PhaseRecord{
			SessionID:  tctx.Identity.SessionID,
			ToolCallID: tctx.Identity.ToolCallID,
			LeaseID:    retLeaseID,
			Handle:     retHandle,
			Tool:       "wait",
			Phase:      "wait_handler_return",
			Status:     retStatus,
			DurationMS: now.Sub(startedAt).Milliseconds(),
			RecordedAt: now,
			Failed:     retErr != nil,
		})
	}()
	request, err := prepareWaitRequest(ctx, loop, deps, args, tctx)
	if err != nil {
		return "", err
	}
	if len(request.ProcessHandles) == 1 {
		retHandle = request.ProcessHandles[0]
	}
	if subject := processDisplaySubject(loop, tctx.Identity.SessionID, request.ProcessHandles); subject != "" {
		tctx.SetDisplaySubject(subject)
	}
	if len(request.WatchHandles) > 0 {
		out, meta, err := executeWatchWait(ctx, loop, deps, args, tctx, request)
		if meta.status != "" {
			retStatus = meta.status
		}
		if meta.leaseID != "" {
			retLeaseID = meta.leaseID
		}
		if meta.handle != "" {
			retHandle = meta.handle
		}
		return out, err
	}
	if names := conditionTargets(request.Conditions, WaitTriggerProcessDone).named; len(names) > 0 {
		winner, ready := loop.processConditionOutcome(ctx, tctx.Identity.SessionID, awaitstore.Condition{
			Kind: string(WaitTriggerProcessDone), Handles: names,
		})
		if ready {
			retStatus = "process_done"
			if len(winner.Handles) > 0 {
				retHandle = winner.Handles[0]
			}
			out, err := literaljson.Marshal(WaitToolResult{Status: "process_done", Conditions: []awaitstore.Condition{winner}})
			if err == nil {
				ObserveProcessWait(tctx.Identity.SessionID, winner, loop.loopDeps().ObserveProcess)
			}
			return string(out), err
		}
	}
	triggers := ensureTimerBackstop(request.Triggers)
	triggerNames := make([]string, len(triggers))
	for i, t := range triggers {
		triggerNames[i] = string(t)
	}
	// These states require a real wait even when workers are already idle.
	if !request.workflow.mustPark() && waitSubscribesScanDone(triggers) && !loop.scanCycleOpen(ctx, tctx.Identity.SessionID) {
		retStatus = "scan_done"
		return waitAlreadySatisfied(
			"scan_done",
			"No security scans are pending or running for this project.",
			triggerNames,
		)
	}
	if (len(request.ProcessHandles) == 0 || hasUnscopedProcessCondition(request.Conditions)) && !request.workflow.mustPark() && waitSubscribesProcessDone(triggers) && !loop.processCycleOpen(tctx.Identity.SessionID, nil) {
		retStatus = "process_done"
		return waitAlreadySatisfied(
			"process_done",
			"No selected commands are running for this session.",
			triggerNames,
		)
	}
	out, status, leaseID, err := parkWaitLease(ctx, loop, deps, args, tctx, request, triggers, triggerNames)
	retStatus = status
	retLeaseID = leaseID
	return out, err
}

func parkWaitLease(
	ctx context.Context,
	loop *WaitSubscriptions,
	deps WaitToolDeps,
	args map[string]any,
	tctx tools.ToolContext,
	request waitRequest,
	triggers []WaitTrigger,
	triggerNames []string,
) (string, string, string, error) {
	var lease awaitstore.Lease
	var until time.Time
	var resumed bool
	var err error
	for attempt := range maxGenerationCommitAttempts {
		workerWinner, genGuard, readErr := wholeSetDirectOutcome(ctx, loop, tctx.Identity.SessionID, triggers, request)
		if readErr != nil {
			return "", "", "", readErr
		}
		if workerWinner != nil {
			out, immErr := waitImmediateCondition(*workerWinner, triggerNames)
			return out, workerWinner.Kind, "", immErr
		}
		if attempt == 0 {
			until, resumed = loop.Waits.ResolveWaitUntil(ctx, tctx.Identity.SessionID, request.Resume && !request.ExplicitMode, time.Duration(request.TimeoutMS)*time.Millisecond)
			if request.ResumeDeadline.After(loop.clock().Now()) {
				until, resumed = request.ResumeDeadline, true
			}
			if request.workflow.pendingUserInput && args["timeout_ms"] == nil {
				if pendingUntil := loop.Facts.pendingUserInputWaitDeadline(ctx, tctx.Identity.SessionID); pendingUntil.After(until) {
					until = pendingUntil
				}
			}
			// A new lease replaces the armed one, so a program parked on it ends first.
			loop.interruptParkedProgram(ctx, tctx.Identity.SessionID, true)
		}
		lease, err = loop.park(ctx, tctx, parkRequest{
			operation: "wait", reason: request.Reason, until: until, untilComplete: request.UntilComplete,
			conditions: request.Conditions, triggers: triggers, processHandles: request.ProcessHandles, workerHandles: request.WorkerHandles,
			generationGuard: genGuard, probePorts: request.probePorts,
		})
		if errors.Is(err, awaitstore.ErrGenerationMismatch) {
			if attempt+1 == maxGenerationCommitAttempts {
				return "", "", "", generationMismatchReadUnknown(tctx.Identity.SessionID, "parent worker generation changed during wait admission")
			}
			continue
		}
		if err != nil {
			return "", "", "", err
		}
		break
	}
	leaseID := lease.ID
	if deps.Store != nil {
		monitorCtx := deps.RuntimeContext
		if monitorCtx == nil {
			monitorCtx = context.Background()
		}
		startConditionMonitor(monitorCtx, loop, deps.Store, lease) //nolint:contextcheck // Monitor follows application lifetime.
	}
	result := WaitToolResult{
		Status: "parked", LeaseID: leaseID, Reason: request.Reason, UntilComplete: request.UntilComplete,
		Resumed: resumed, Conditions: request.Conditions,
	}
	if !until.IsZero() {
		result.WakeAt = until.Format(time.RFC3339)
	}
	if !resumed {
		result.TimeoutMS = request.TimeoutMS
	}
	out, err := literaljson.Marshal(result)
	if err != nil {
		return "", "parked", leaseID, err
	}
	return string(out), "parked", leaseID, nil
}

func waitRequestReject(err error) error {
	if toolrejection.AsToolReject(err) != nil {
		return err
	}
	return &toolrejection.ToolReject{Code: policycode.ToolArgsInvalid, Data: map[string]any{
		"tool": "wait", "reason": err.Error(),
	}}
}

func prepareWaitRequest(ctx context.Context, loop *WaitSubscriptions, deps WaitToolDeps, args map[string]any, tctx tools.ToolContext) (waitRequest, error) {
	request, err := parseWaitRequest(args)
	if err != nil {
		return waitRequest{}, waitRequestReject(err)
	}
	if request.Resume {
		if err := restoreWaitRequest(ctx, loop, deps.Store, tctx, &request); err != nil {
			return waitRequest{}, err
		}
	}
	if err := validateProfileConditions(tctx.Identity.Agent, request.Conditions, deps.ProfileConditions); err != nil {
		return waitRequest{}, err
	}
	for _, handle := range conditionTargets(request.Conditions, WaitTriggerNextWorkerDone).named {
		known, err := deps.WorkerKnown(ctx, tctx.Identity.SessionID, handle)
		if err != nil {
			return waitRequest{}, err
		}
		if !known {
			return waitRequest{}, &toolrejection.ToolReject{Code: policycode.WorkerNameUnknown, Data: map[string]any{"tool": "wait", "worker": handle}}
		}
	}
	if err := screenWaitURLs(ctx, deps, tctx, request.Conditions); err != nil {
		return waitRequest{}, err
	}
	request.probePorts, err = validatedProbePorts(request.Conditions, tctx)
	if err != nil {
		return waitRequest{}, err
	}
	if request.UntilComplete {
		if err := validateCompletionWait(ctx, loop, tctx, args, deps.ProfileConditions, request.Conditions); err != nil {
			return waitRequest{}, waitRequestReject(err)
		}
		if deps.Store == nil {
			return waitRequest{}, waitRequestReject(fmt.Errorf("completion waits require a durable wait store"))
		}
	}
	request.workflow, err = loop.Facts.waitWorkflow(ctx, tctx.Identity.SessionID)
	if err != nil {
		return waitRequest{}, err
	}
	return request, nil
}
