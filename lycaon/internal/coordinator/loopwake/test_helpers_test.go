package loopwake

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/scaffoldvars"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// HostTurnFacts constructs baseline settlement facts for a host-originated turn.
func HostTurnFacts() TurnSettlementFacts { return TurnSettlementFacts{Origin: TurnOriginHost} }

// UserTurnFacts constructs baseline settlement facts for a user-originated turn.
func UserTurnFacts() TurnSettlementFacts { return TurnSettlementFacts{Origin: TurnOriginUser} }

func (l *Nudges) readRetryArmed(sessionID string) bool {
	if l == nil {
		return false
	}
	val, ok := l.pendingQueues.Load(strings.TrimSpace(sessionID))
	if !ok {
		return false
	}
	st := &val.(*sessionNudgeQueue).retry
	st.mu.Lock()
	armed := st.armed
	st.mu.Unlock()
	return armed
}

// loopDepsForTest returns idle coordinator defaults.
func loopDepsForTest() LoopDeps {
	return LoopDeps{
		IsCoordinatorSession: func(context.Context, *api.Session) bool { return true },
		Limits:               func(context.Context, *api.Session) (settings.SessionLimits, error) { return settings.DefaultSessionLimits(), nil },
		ParentWorkerReading:  idleParentReading,
		QueueInform:          func(context.Context, string, anchor.ID, anchor.Envelope) {},
	}
}

// observeOwed stubs the completion observation with an owed predicate.
func observeOwed(owed func(context.Context, string, string) (bool, error)) func(context.Context, string, string) (workeroutcomes.CompletionObservation, error) {
	return func(ctx context.Context, sessionID, jobID string) (workeroutcomes.CompletionObservation, error) {
		isOwed, err := owed(ctx, sessionID, jobID)
		return workeroutcomes.CompletionObservation{Owed: isOwed}, err
	}
}

func idleParentReading(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
	return workeroutcomes.ParentReading{Known: true}, nil
}

// busyParentReading reports a sibling round still running.
func busyParentReading(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
	return workeroutcomes.ParentReading{Known: true, Workers: []workeroutcomes.WorkerReading{{
		Key:   workeroutcomes.WorkerRoundKey{WorkerID: "w-busy", WorkerName: "busy", JobID: "job-busy"},
		State: workerstate.Working,
	}}}, nil
}

// deliveringParentReading reports jobs whose outcomes still owe delivery; a
// completing job never blocks its own whole-set check.
func deliveringParentReading(jobs func() []string) ParentWorkerReading {
	return func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
		return workeroutcomes.ParentReading{Known: true, PendingDeliveryJobs: jobs()}, nil
	}
}

func failingParentReading(err func() error) ParentWorkerReading {
	return func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
		if e := err(); e != nil {
			return workeroutcomes.ParentReading{}, e
		}
		return workeroutcomes.ParentReading{Known: true}, nil
	}
}

type StubLoopWF struct {
	run                *api.WorkflowRun
	vars               map[string]any
	hostObligationHeld bool
	hostObligationKind string
}

func (s StubLoopWF) ActiveBySession(context.Context, string) (*api.WorkflowRun, error) {
	return s.run, nil
}

func (s StubLoopWF) GetScaffoldVars(context.Context, string) (map[string]any, error) {
	if s.vars != nil {
		return s.vars, nil
	}
	return map[string]any{}, nil
}

func (s StubLoopWF) HumanApprovalAwaiting(context.Context, string) (bool, error) {
	return scaffoldvars.HumanApprovalAwaiting(s.vars), nil
}

func (s StubLoopWF) HostObligationHeld(context.Context, string) (bool, error) {
	return s.hostObligationHeld, nil
}

func (s StubLoopWF) HostObligationHoldKinds(context.Context, string) []string {
	if !s.hostObligationHeld || s.hostObligationKind == "" {
		return nil
	}
	return []string{s.hostObligationKind}
}

func loopDepsSnapshotForTest(l *LoopEngine) LoopDeps {
	var deps LoopDeps
	deps.GetSession = l.Subscriptions.loopDeps().GetSession
	deps.HostWakeOverlayPromoteDue = l.Subscriptions.loopDeps().HostWakeOverlayPromoteDue
	deps.ProcessReport = l.Subscriptions.loopDeps().ProcessReport
	deps.ObserveProcess = l.Subscriptions.loopDeps().ObserveProcess
	deps.ProcessRunning = l.Subscriptions.loopDeps().ProcessRunning
	deps.ProcessState = l.Subscriptions.loopDeps().ProcessState
	deps.ProcessSubject = l.Subscriptions.loopDeps().ProcessSubject
	deps.ScanCycleOpen = l.Subscriptions.loopDeps().ScanCycleOpen
	deps.ParentWorkerReading = l.Cycles.loopDeps().ParentWorkerReading
	deps.RunWaitResume = l.Deliveries.loopDeps().RunWaitResume
	deps.DropPendingKicksBeforeBatchSeq = l.Policy.loopDeps().DropPendingKicksBeforeBatchSeq
	deps.DropPendingKicksForBatchSeq = l.Policy.loopDeps().DropPendingKicksForBatchSeq
	deps.HostWakeActionable = l.Policy.loopDeps().HostWakeActionable
	deps.WorkflowSource = l.Policy.loopDeps().WorkflowSource
	deps.Limits = l.Facts.loopDeps().Limits
	deps.WorkflowObligationsOpen = l.Facts.loopDeps().WorkflowObligationsOpen
	deps.HostTurnBlocked = l.Turns.loopDeps().HostTurnBlocked
	deps.RunPrompt = l.Turns.loopDeps().RunPrompt
	deps.PublishWaitLease = l.Waits.loopDeps().PublishWaitLease
	deps.BoardWillForceInject = l.Nudges.loopDeps().BoardWillForceInject
	deps.CoordinatorFrame = l.Nudges.loopDeps().CoordinatorFrame
	deps.HasQueuedKick = l.Nudges.loopDeps().HasQueuedKick
	deps.OnLoopQuiescent = l.Nudges.loopDeps().OnLoopQuiescent
	deps.QueueInform = l.Nudges.loopDeps().QueueInform
	deps.IsCoordinatorSession = l.Admission.loopDeps().IsCoordinatorSession
	deps.IsEscalated = l.Admission.loopDeps().IsEscalated
	return deps
}
