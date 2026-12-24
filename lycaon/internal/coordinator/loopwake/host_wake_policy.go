package loopwake

import (
	"context"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

type HostWakePolicyDeps struct {
	DropPendingKicksBeforeBatchSeq func(sessionID string, liveSeq int)
	DropPendingKicksForBatchSeq    func(sessionID string, batchSeq int)
	HostWakeActionable             func(ctx context.Context, in HostWakeActionableInput) api.WakeReason
	WorkflowSource                 *WorkflowDomains
}
type HostWakePolicy struct {
	depsMu        sync.RWMutex
	deps          HostWakePolicyDeps
	Facts         *SessionFacts
	Subscriptions *WaitSubscriptions
	Waits         *Waits
	Cycles        *WorkerCycles
}

func (l *HostWakePolicy) setDeps(deps HostWakePolicyDeps) {
	l.depsMu.Lock()
	l.deps = deps
	l.depsMu.Unlock()
}
func (l *HostWakePolicy) loopDeps() HostWakePolicyDeps {
	if l == nil {
		return HostWakePolicyDeps{}
	}
	l.depsMu.RLock()
	defer l.depsMu.RUnlock()
	return l.deps
}
func (l *HostWakePolicy) coordinatorBatchState(ctx context.Context, sessionID string) batch.State {
	if l == nil {
		return batch.State{Phase: batch.PhasePreDispatch, Seq: 0}
	}
	_, vars, ok := l.Facts.activeRunAndVars(ctx, sessionID)
	if !ok || vars == nil {
		return batch.State{Phase: batch.PhasePreDispatch, Seq: 0}
	}
	return batch.Read(vars)
}
func (l *HostWakePolicy) coordinatorBatchStateStrict(ctx context.Context, sessionID string) (batch.State, error) {
	if l == nil {
		return batch.State{Phase: batch.PhasePreDispatch, Seq: 0}, nil
	}
	run, vars, err := l.Facts.activeRunAndVarsStrict(ctx, sessionID)
	if err != nil {
		return batch.State{}, err
	}
	if run == nil || vars == nil {
		return batch.State{Phase: batch.PhasePreDispatch, Seq: 0}, nil
	}
	return batch.Read(vars), nil
}
func (l *HostWakePolicy) dropStaleBatchWake(ctx context.Context, sessionID string, live batch.State) {
	deps := l.loopDeps()
	if deps.DropPendingKicksBeforeBatchSeq != nil && live.Seq > 0 {
		deps.DropPendingKicksBeforeBatchSeq(sessionID, live.Seq)
	}
}
func (l *HostWakePolicy) dropClosedBatchPendingKicks(ctx context.Context, sessionID string, live batch.State) {
	deps := l.loopDeps()
	if deps.DropPendingKicksForBatchSeq != nil && live.Seq > 0 {
		deps.DropPendingKicksForBatchSeq(sessionID, live.Seq)
	}
}
func (l *HostWakePolicy) hostWakeSkipReason(ctx context.Context, in HostWakeActionableInput) (api.WakeReason, bool) {
	if l == nil {
		return "", false
	}
	// Always-wake facts bypass worker-idle gating.
	// Dormant terminal transitions do not start another model turn.
	if isAlwaysWakeInform(in.Inform) || (isAlwaysWakeNudge(in.Wake) && strings.TrimSpace(in.CompletingJobID) != "") {
		finished, err := l.workflowRunFinished(ctx, in.SessionID)
		if err != nil {
			return api.WakeReasonLookupFailed, true
		}
		if in.Env.HasWorkerDecision() || !finished && !phaseAdvancedWake(in) {
			return "", false
		}
		if due, err := l.Subscriptions.OverlayPromoteDue(ctx, in.SessionID); err != nil {
			return api.WakeReasonLookupFailed, true
		} else if due {
			return "", false
		}
		if finished {
			return api.WakeReasonWorkflowTerminal, true
		}
		reason := l.actionabilityReason(ctx, in)
		return reason, reason != ""
	}
	live, err := l.coordinatorBatchStateStrict(ctx, in.SessionID)
	if err != nil {
		return api.WakeReasonLookupFailed, true
	}
	if isStaleBatchSeq(live, in.Env) {
		l.dropStaleBatchWake(ctx, in.SessionID, live)
		return api.WakeReasonStaleBatch, true
	}
	// Open workflow obligations keep timer wakes actionable.
	if in.Wake == anchor.WaitTimerFired {
		if open, err := l.Facts.workflowObligationsOpen(ctx, in.SessionID); err != nil {
			return api.WakeReasonLookupFailed, true
		} else if open {
			return "", false
		}
	}
	if in.Wake == anchor.WaitTimerFired && live.Phase == batch.PhaseClosed {
		l.Waits.disarmTimerOnClosedBatch(ctx, in.SessionID, live)
		return api.WakeReasonBatchClosed, true
	}
	if due, err := l.Subscriptions.OverlayPromoteDue(ctx, in.SessionID); err != nil {
		return api.WakeReasonLookupFailed, true
	} else if due {
		return "", false
	}
	// A worker decision stays actionable during sibling work.
	if in.Env.HasWorkerDecision() {
		return "", false
	}
	reason := l.actionabilityReason(ctx, in)
	if in.Wake == anchor.WaitTimerFired {
		if reason == api.WakeReasonLookupFailed {
			return reason, true
		}
		if reason != "" {
			l.Waits.DisarmTimerBackstop(ctx, in.SessionID)
			return reason, true
		}
	}
	if reason == "" {
		return "", false
	}
	if phaseAdvancedWake(in) {
		return reason, true
	}
	// Post-turn drain without a live completing job reuses the existing terminal fact.
	// An owed worker completion with a live job ID must not be swallowed by a racing closeout draft.
	if in.PostTurnDrain && in.Wake == anchor.WorkerTaskFinished {
		if strings.TrimSpace(in.CompletingJobID) == "" || reason == api.WakeReasonLookupFailed ||
			reason == api.WakeReasonNoRequest || live.Phase == batch.PhaseClosed {
			return reason, true
		}
		if finished, err := l.workflowRunFinished(ctx, in.SessionID); err != nil {
			return api.WakeReasonLookupFailed, true
		} else if finished {
			return reason, true
		}
	}
	if in.Wake == anchor.WaitTimerFired {
		return "", false
	}
	if strings.TrimSpace(in.CompletingJobID) == "" && in.Wake != anchor.WorkerTaskFinished {
		return "", false
	}
	if reason == api.WakeReasonLookupFailed {
		return api.WakeReasonLookupFailed, true
	}
	proj, _, readErr := l.Cycles.WholeSetWait(ctx, in.SessionID, in.CompletingJobID)
	if readErr != nil || !proj.Known {
		return api.WakeReasonLookupFailed, true
	}
	if proj.Satisfied || proj.InterruptReason == workeroutcomes.WaitInterruptDecision || proj.InterruptReason == workeroutcomes.WaitInterruptPrerequisiteAction {
		return "", false
	}
	return api.WakeReasonTurnRearm, true
}
func (l *HostWakePolicy) actionabilityReason(ctx context.Context, in HostWakeActionableInput) api.WakeReason {
	deps := l.loopDeps()
	if deps.HostWakeActionable == nil {
		return ""
	}
	return deps.HostWakeActionable(ctx, in)
}
func (l *HostWakePolicy) workflowRunFinished(ctx context.Context, sessionID string) (bool, error) {
	if l == nil {
		return false, nil
	}
	deps := l.loopDeps()
	if deps.WorkflowSource == nil {
		return false, nil
	}
	run, err := deps.WorkflowSource.Runs.ActiveBySession(ctx, sessionID)
	if err != nil {
		return false, err
	}
	return run == nil || run.Status != api.WorkflowRunStatusRunning, nil
}
