package loopwake

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/llm/cacherefresh"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	parkedState      = "parked"
	waitResourceKind = "wait"
)

// parkRequest is one call parking its turn on the session's wait lease.
type parkRequest struct {
	operation       string
	reason          string
	until           time.Time
	untilComplete   bool
	conditions      []awaitstore.Condition
	triggers        []WaitTrigger
	processHandles  []string
	workerHandles   []string
	generationGuard *awaitstore.ParentGenerationGuard
}

// park arms the session's single wait lease for the calling turn and ends the
// turn on it. Wait calls and parked programs share it: one lease, one sleep
// projection, one delivery path.
func (l *WaitSubscriptions) park(ctx context.Context, tctx tools.ToolContext, request parkRequest) (awaitstore.Lease, error) {
	sessionID := tctx.Identity.SessionID
	worker := strings.TrimSpace(tctx.Identity.WorkerJobID) != ""
	var lease awaitstore.Lease
	if store := l.durableWaitStore(); store != nil {
		var err error
		toArm := awaitstore.Lease{
			SessionID: sessionID, RootSessionID: rootSessionID(tctx), ProjectID: tctx.Identity.ProjectID,
			ProjectDir: tctx.ActiveRootPath(), ToolCallID: tctx.Identity.ToolCallID, WorkerJobID: tctx.Identity.WorkerJobID,
			ProfileID: tctx.Identity.Agent, Deadline: request.until, UntilComplete: request.untilComplete, Conditions: request.conditions,
			LoopbackPorts: append([]uint16(nil), tctx.Local.LoopbackConnectPorts...), Reason: request.reason,
		}
		if request.generationGuard != nil {
			lease, err = store.ArmIfGeneration(ctx, toArm, *request.generationGuard)
		} else {
			lease, err = store.Arm(ctx, toArm)
		}
		if err != nil {
			return awaitstore.Lease{}, err
		}
		if !worker {
			// Keep a result that settled this lease during registration.
			if winner, ok := l.Deliveries.waitWinner(sessionID); ok && winner.LeaseID != lease.ID {
				l.Deliveries.waitWinners.CompareAndDelete(strings.TrimSpace(sessionID), winner)
			}
		}
	}
	triggers := request.triggers
	if worker {
		// The durable worker queue schedules its own deadline.
		triggers = removeWaitTrigger(triggers, WaitTriggerTimer)
	}
	holdKind := SleepHoldExplicitWait
	trigger := "wait_tool"
	if _, isProgram := leaseProgram(lease); isProgram {
		holdKind = SleepHoldParkedProgram
		trigger = "program_park"
	}
	l.Waits.enterSleep(ctx, sessionID, sleepArm{
		until: request.until, untilComplete: request.untilComplete, reason: request.reason,
		triggers: triggers, conditions: request.conditions,
		processHandles: request.processHandles, workerHandles: request.workerHandles, mover: SleepMoverHost,
		caller:   waitCaller{tool: request.operation, toolCallID: tctx.Identity.ToolCallID},
		holdKind: holdKind,
		trigger:  trigger,
		leaseID:  lease.ID,
	})
	l.Waits.MarkWaitCalled(sessionID)
	if cr := l.cacheRefreshManager(); cr != nil {
		agentID := parkAgentID(tctx)
		if lease.ID != "" {
			cr.TransferToPark(cacherefresh.Lease{
				SessionID: sessionID,
				AgentID:   agentID,
				LeaseID:   lease.ID,
				Triggers:  mapParkTriggersToCacheRefresh(ctx, l.Facts, sessionID, request.conditions, triggers),
			})
		} else {
			cr.DropHandoff(sessionID, agentID)
		}
	}
	if tctx.Effects.Out != nil {
		tctx.Effects.Out.OwnerRef = lease.ID
		tctx.Effects.Out.Completion = &api.ToolCompletion{
			Operation: request.operation, State: parkedState, ResourceKind: waitResourceKind,
			ResourceID: lease.ID, Reason: request.reason,
		}
	}
	return lease, nil
}

// ProgramParking parks command calls whose program waits. The program's own
// end resolves the lease and resumes the turn with its complete result; any
// other end of the wait interrupts the program first.
type ProgramParking struct{ Subscriptions *WaitSubscriptions }

var _ tools.ProgramParking = ProgramParking{}

type unsettledPark struct {
	winner    awaitstore.Condition
	interrupt bool
	deliver   bool
	wakeOwed  bool
}

// parkedProgram serializes promotion, completion, and interruption for one wait lease.
type parkedProgram struct {
	loop        *WaitSubscriptions
	sessionID   string
	agentID     string
	workerJobID string
	programID   string
	toolCallID  string
	reason      string
	interrupt   func(context.Context) string
	// armed holds until the lease exists, so an early interruption settles it.
	armed     sync.Mutex
	leaseID   string
	promoting bool
	closing   bool
	pending   *parkedEvent
	// unsettled is how the wait ended when the store could not record it; the
	// next event records that instead of its own ending.
	unsettled *unsettledPark
}

// ParkProgram arms the session's lease on the program's completion once the
// program's wait is claimed. A wait that already ended, a session already
// holding a parked call, or a host without a durable wait store keeps the
// program in the foreground.
func (p ProgramParking) ParkProgram(ctx context.Context, tctx tools.ToolContext, park tools.ProgramPark) (tools.ParkedProgram, error) {
	l := p.Subscriptions
	sessionID := strings.TrimSpace(tctx.Identity.SessionID)
	if l == nil || l.durableWaitStore() == nil || sessionID == "" || park.ProgramID == "" || park.Claim == nil || park.Interrupt == nil {
		return nil, tools.ErrParkUnavailable
	}
	parked := &parkedProgram{
		loop: l, sessionID: sessionID, agentID: parkAgentID(tctx), workerJobID: strings.TrimSpace(tctx.Identity.WorkerJobID),
		programID: park.ProgramID, toolCallID: tctx.Identity.ToolCallID, reason: park.Reason, interrupt: park.Interrupt,
	}
	parked.armed.Lock()
	defer parked.armed.Unlock()
	if _, held := l.parkedPrograms.LoadOrStore(sessionID, parked); held {
		return nil, tools.ErrParkUnavailable
	}
	if !park.Claim() {
		l.parkedPrograms.CompareAndDelete(sessionID, parked)
		return nil, tools.ErrWaitEnded
	}
	lease, err := l.park(ctx, tctx, parkRequest{
		operation: "command", reason: park.Reason, untilComplete: true,
		conditions: []awaitstore.Condition{{Kind: string(WaitTriggerProgramDone), ProgramID: park.ProgramID}},
		// Only the program's own end settles the lease, so it arms no timer.
		triggers: []WaitTrigger{WaitTriggerProgramDone},
	})
	if err != nil {
		l.parkedPrograms.CompareAndDelete(sessionID, parked)
		return nil, err
	}
	parked.leaseID = lease.ID
	return parked, nil
}

func (p *parkedProgram) LeaseID() string {
	p.armed.Lock()
	defer p.armed.Unlock()
	return p.leaseID
}

type parkAcceptResult uint8

const (
	parkAcceptIgnored parkAcceptResult = iota
	parkAcceptSettled
	parkAcceptDeferred
)

type parkedEvent struct {
	winner    awaitstore.Condition
	ctx       context.Context
	interrupt bool
	deliver   bool
	wakeOwed  bool
	deferred  bool
	// resume interrupts the program and resolves its lease, so the parked
	// worker resumes with the program's partial result.
	resume bool
}

// Settle resolves the lease on the program's end and starts the resume.
func (p *parkedProgram) Settle(ctx context.Context, result string, err error) {
	winner := programWinner(p.programID, awaitstore.OutcomeCompleted, result)
	if err != nil {
		winner.Outcome, winner.Report = "failed", err.Error()
	}
	settleCtx := context.WithoutCancel(ctx)
	if _, settleErr := p.acceptEvent(parkedEvent{winner: winner, ctx: settleCtx}); settleErr != nil {
		p.deferSettleRetry(settleCtx, settleErr)
	}
}

func (p *parkedProgram) deferSettleRetry(ctx context.Context, settleErr error) {
	if p.loop == nil || p.loop.Nudges == nil {
		return
	}
	leaseID := p.LeaseID()
	pending := pendingLoopWake{
		wake:              anchor.LoopWake,
		inform:            anchor.LoopWake,
		leaseID:           leaseID,
		retryParkedSettle: true,
	}
	if leaseID != "" {
		pending.dedupKey = buildWakeDedupKey(p.sessionID, "", anchor.LoopWake, "", "", leaseID, anchor.Envelope{})
	}
	p.loop.Nudges.deferForReadRetry(ctx, p.sessionID, pending, settleErr)
}

func (p *parkedProgram) Promote(ctx context.Context, start func() (tools.PromotedProgram, error)) error {
	p.armed.Lock()
	if p.closing || p.promoting || p.leaseID == "" {
		p.armed.Unlock()
		return tools.ErrWaitEnded
	}
	p.promoting = true
	p.armed.Unlock()

	promoted, err := start()
	delivered := false
	if promoted.Delivery != nil {
		defer func() { promoted.Delivery(delivered) }()
	}
	p.armed.Lock()
	p.promoting = false
	pending := p.pending
	p.pending = nil
	if err != nil && pending == nil {
		p.armed.Unlock()
		return err
	}
	p.closing = true
	p.armed.Unlock()

	if pending != nil {
		if _, settleErr := p.finish(*pending); settleErr != nil {
			p.deferSettleRetry(pending.ctx, settleErr) //nolint:contextcheck // The deferred event carries the detached context of its own caller.
		}
		return err
	}
	winner := programWinner(p.programID, awaitstore.OutcomeRefused, promoted.Result)
	winner.Handle = promoted.Handle
	settleCtx := context.WithoutCancel(ctx)
	var settleErr error
	delivered, settleErr = p.finish(parkedEvent{winner: winner, ctx: settleCtx})
	if settleErr != nil {
		p.deferSettleRetry(settleCtx, settleErr)
	}
	return err
}

// acceptEvent reports whether the event settled the wait, was deferred until
// Promote finishes, or was ignored.
func (p *parkedProgram) acceptEvent(event parkedEvent) (parkAcceptResult, error) {
	p.armed.Lock()
	switch {
	case p.closing || p.leaseID == "":
		p.armed.Unlock()
		return parkAcceptIgnored, nil
	case p.promoting:
		if p.pending == nil {
			event.deferred = true
			p.pending = &event
		}
		p.armed.Unlock()
		return parkAcceptDeferred, nil
	default:
		p.closing = true
		p.armed.Unlock()
		won, err := p.finish(event)
		if won {
			return parkAcceptSettled, err
		}
		return parkAcceptIgnored, err
	}
}

func (p *parkedProgram) finish(event parkedEvent) (bool, error) {
	store, lease := p.loop.durableWaitStore(), p.lease()
	callerWakes := event.interrupt && !event.deferred
	p.armed.Lock()
	unsettled := p.unsettled
	p.armed.Unlock()
	if unsettled != nil {
		event.winner = unsettled.winner
		event.interrupt = event.interrupt || unsettled.interrupt
		event.deliver = event.deliver || unsettled.deliver
		event.wakeOwed = event.wakeOwed || unsettled.wakeOwed
	} else if event.resume || event.interrupt {
		event.winner = programWinner(p.programID, awaitstore.OutcomeInterrupted, p.interrupt(event.ctx))
	}
	if !event.interrupt {
		won := false
		if store != nil {
			var err error
			if won, err = store.SettleLease(event.ctx, lease.ID, "resolved", event.winner); err != nil {
				slog.Warn("parked program's wait not settled", "session", p.sessionID, "lease", lease.ID, "error", err)
				p.armed.Lock()
				p.unsettled = &unsettledPark{winner: event.winner}
				p.closing = false
				p.armed.Unlock()
				return false, err
			}
		}
		if cr := p.loop.cacheRefreshManager(); cr != nil && lease.ID != "" {
			cr.SettleLease(p.sessionID, p.agentID, lease.ID)
		}
		p.loop.parkedPrograms.CompareAndDelete(p.sessionID, p)
		if won {
			p.loop.resumeResolvedLease(event.ctx, lease, event.winner)
		}
		return won, nil
	}
	won := true
	if store != nil {
		var err error
		if won, err = store.SettleLease(event.ctx, lease.ID, "interrupted", event.winner); err != nil {
			slog.Warn("parked program's interrupted wait not settled", "session", p.sessionID, "lease", lease.ID, "error", err)
			p.armed.Lock()
			p.unsettled = &unsettledPark{winner: event.winner, interrupt: true, deliver: event.deliver, wakeOwed: event.wakeOwed}
			p.closing = false
			p.armed.Unlock()
			return false, err
		}
	}
	if cr := p.loop.cacheRefreshManager(); cr != nil {
		if lease.ID != "" {
			cr.SettleLease(p.sessionID, p.agentID, lease.ID)
		}
		cr.CancelSession(p.sessionID)
	}
	p.loop.parkedPrograms.CompareAndDelete(p.sessionID, p)
	if won && event.deliver {
		p.loop.Deliveries.rememberEndedWait(p.sessionID, event.winner)
	}
	if won && !callerWakes && event.wakeOwed && p.loop.Nudges != nil {
		_ = p.loop.Nudges.Nudge(event.ctx, p.sessionID, anchor.WaitTimerFired, anchor.WaitTimerFired, "", anchor.Envelope{})
	}
	return won, nil
}

func (p *parkedProgram) lease() awaitstore.Lease {
	return awaitstore.Lease{ID: p.LeaseID(), SessionID: p.sessionID, WorkerJobID: p.workerJobID, ToolCallID: p.toolCallID}
}

func parkAgentID(tctx tools.ToolContext) string {
	if agent := strings.TrimSpace(tctx.Identity.Agent); agent != "" {
		return agent
	}
	return "coordinator"
}

func (l *WaitSubscriptions) settleRefreshLease(lease awaitstore.Lease) {
	if cr := l.cacheRefreshManager(); cr != nil {
		cr.SettleLease(lease.SessionID, leaseAgentID(lease), lease.ID)
	}
}

func leaseAgentID(lease awaitstore.Lease) string {
	if agent := strings.TrimSpace(lease.ProfileID); agent != "" {
		return agent
	}
	return "coordinator"
}

func mapWaitTriggerToCacheRefresh(tr WaitTrigger) cacherefresh.WaitTriggerKind {
	switch tr {
	case WaitTriggerProgramDone:
		return cacherefresh.TriggerSessionProgram
	case WaitTriggerProcessDone:
		return cacherefresh.TriggerLocalProcess
	case WaitTriggerNextWorkerDone, WaitTriggerAllWorkersIdle:
		return cacherefresh.TriggerWorkerCompletion
	case WaitTriggerTimer:
		return cacherefresh.TriggerGenericTimer
	case WaitTriggerWatchMatch:
		return cacherefresh.TriggerWatch
	case WaitTriggerHTTPReady, WaitTriggerPortReady:
		return cacherefresh.TriggerHTTPPortReadiness
	default:
		return cacherefresh.TriggerExternalWait
	}
}

func mapParkTriggersToCacheRefresh(ctx context.Context, facts *SessionFacts, sessionID string, conditions []awaitstore.Condition, triggers []WaitTrigger) []cacherefresh.WaitTriggerKind {
	var out []cacherefresh.WaitTriggerKind
	if len(conditions) > 0 {
		out = make([]cacherefresh.WaitTriggerKind, 0, len(conditions)+2)
		for _, c := range conditions {
			out = append(out, mapWaitTriggerToCacheRefresh(WaitTrigger(strings.TrimSpace(c.Kind))))
		}
	} else {
		out = make([]cacherefresh.WaitTriggerKind, 0, len(triggers)+2)
		for _, tr := range triggers {
			out = append(out, mapWaitTriggerToCacheRefresh(tr))
		}
	}
	if facts != nil {
		if facts.sessionHasPendingUserInput(ctx, sessionID) {
			out = append(out, cacherefresh.TriggerHumanQuestion)
		}
		if facts.sessionHumanApprovalAwaiting(ctx, sessionID) {
			out = append(out, cacherefresh.TriggerHumanApproval)
		}
	}
	return out
}

// programWinner is the condition a parked program's lease settles on.
func programWinner(programID string, outcome awaitstore.Outcome, report string) awaitstore.Condition {
	condition := awaitstore.Condition{Kind: string(WaitTriggerProgramDone), ProgramID: programID, Outcome: outcome, Report: report}
	if outcome == awaitstore.OutcomeInterrupted {
		condition.Code = policycode.ToolOwnerInterrupted.String()
	}
	return condition
}

// interruptParkedProgram ends the session's parked program at its waiting
// statement and settles its lease as interrupted with the program's result.
// With deliver set, the session's next turn opens with that result. It reports
// whether a parked program was live.
func (l *WaitSubscriptions) interruptParkedProgram(ctx context.Context, sessionID string, deliver bool) (bool, error) {
	res, err := l.interruptParkedProgramResult(ctx, sessionID, deliver, false)
	return res != parkAcceptIgnored, err
}

func (l *WaitSubscriptions) interruptParkedProgramResult(ctx context.Context, sessionID string, deliver, wakeOwed bool) (parkAcceptResult, error) {
	if l == nil {
		return parkAcceptIgnored, nil
	}
	value, ok := l.parkedPrograms.Load(strings.TrimSpace(sessionID))
	if !ok {
		return parkAcceptIgnored, nil
	}
	return value.(*parkedProgram).acceptEvent(parkedEvent{
		ctx: context.WithoutCancel(ctx), interrupt: true, deliver: deliver, wakeOwed: wakeOwed,
	})
}

func (l *WaitSubscriptions) interruptParkedProgramForLease(ctx context.Context, sessionID, leaseID string, deliver, wakeOwed bool) (parkAcceptResult, error) {
	leaseID = strings.TrimSpace(leaseID)
	if l == nil || leaseID == "" {
		return parkAcceptIgnored, nil
	}
	value, ok := l.parkedPrograms.Load(strings.TrimSpace(sessionID))
	if !ok {
		return parkAcceptIgnored, nil
	}
	parked := value.(*parkedProgram)
	if parked.LeaseID() != leaseID {
		return parkAcceptIgnored, nil
	}
	return parked.acceptEvent(parkedEvent{
		ctx: context.WithoutCancel(ctx), interrupt: true, deliver: deliver, wakeOwed: wakeOwed,
	})
}

func (l *WaitSubscriptions) deferParkedProgramSettleRetry(ctx context.Context, sessionID string, settleErr error) {
	if l == nil || settleErr == nil {
		return
	}
	value, ok := l.parkedPrograms.Load(strings.TrimSpace(sessionID))
	if !ok {
		return
	}
	value.(*parkedProgram).deferSettleRetry(context.WithoutCancel(ctx), settleErr)
}

func (l *WaitSubscriptions) retryParkedProgramSettle(ctx context.Context, sessionID, leaseID string) error {
	leaseID = strings.TrimSpace(leaseID)
	if l == nil || leaseID == "" {
		return nil
	}
	value, ok := l.parkedPrograms.Load(strings.TrimSpace(sessionID))
	if !ok {
		return nil
	}
	parked := value.(*parkedProgram)
	if parked.LeaseID() != leaseID {
		return nil
	}
	parked.armed.Lock()
	hasUnsettled := parked.unsettled != nil
	parked.armed.Unlock()
	if !hasUnsettled {
		return nil
	}
	_, err := parked.acceptEvent(parkedEvent{ctx: context.WithoutCancel(ctx)})
	return err
}

// WakeParkedWorker ends a parked worker's wait when its round holds an
// instruction it has not been shown, and reports whether it did. The sender
// asks once the instruction is stored and the queue once the job is parked, so
// whichever comes last finds the other.
func (l *WaitSubscriptions) WakeParkedWorker(ctx context.Context, jobID string) (bool, error) {
	if l == nil {
		return false, nil
	}
	l.depsMu.RLock()
	hasUnread := l.unreadInstruction
	l.depsMu.RUnlock()
	if hasUnread == nil {
		return false, nil
	}
	store := l.durableWaitStore()
	lease, parked, err := store.ParkedWorkerWait(ctx, jobID)
	if err != nil || !parked {
		return false, err
	}
	if unread, err := hasUnread(ctx, jobID); err != nil || !unread {
		return false, err
	}
	if _, parksProgram := leaseProgram(lease); parksProgram {
		value, live := l.parkedPrograms.Load(lease.SessionID)
		if !live {
			// Restart recovery resolves the lease of a program the host lost.
			return false, nil
		}
		res, err := value.(*parkedProgram).acceptEvent(parkedEvent{ctx: context.WithoutCancel(ctx), resume: true})
		return res != parkAcceptIgnored, err
	}
	return l.resolveLease(ctx, store, lease, awaitstore.Condition{Kind: "instruction", Outcome: "received"})
}

func (l *WaitSubscriptions) interruptUnownedLeases(ctx context.Context, sessionID, status, cause string) {
	if _, ownsLease := l.parkedPrograms.Load(strings.TrimSpace(sessionID)); ownsLease {
		return
	}
	if store := l.durableWaitStore(); store != nil {
		_ = store.RetireSession(ctx, sessionID, status, cause)
	}
}

// resolveLease settles a lease on the condition that ended it and starts its
// delivery: a coordinator resume turn, or the worker queue's own wake.
func (l *WaitSubscriptions) resolveLease(ctx context.Context, store *awaitstore.Store, lease awaitstore.Lease, winner awaitstore.Condition) (bool, error) {
	if store == nil || strings.TrimSpace(lease.ID) == "" {
		return false, nil
	}
	won, err := store.SettleLease(ctx, lease.ID, "resolved", winner)
	if err != nil || !won {
		return won, err
	}
	l.resumeResolvedLease(ctx, lease, winner)
	return true, nil
}

func (l *WaitSubscriptions) resumeResolvedLease(ctx context.Context, lease awaitstore.Lease, winner awaitstore.Condition) {
	l.settleRefreshLease(lease)
	coordinator := strings.TrimSpace(lease.WorkerJobID) == ""
	if coordinator {
		activity := l.Waits.beginWaitDelivery(ctx, lease.SessionID, lease.ToolCallID)
		delivery := l.Deliveries.rememberWaitDelivery(ctx, lease.SessionID, lease.ProjectID, lease.ID, winner, activity)
		if winner.Kind == string(WaitTriggerProgramDone) && winner.Outcome == awaitstore.OutcomeRefused && delivery != nil {
			l.Nudges.routeProgramRefusal(ctx, lease.SessionID, lease.ID, &delivery.handoff)
		}
	}
	l.Waits.breakSleep(ctx, lease.SessionID, winner.Kind, false)
	if coordinator {
		l.Deliveries.runWaitResumeAsync(ctx, lease.SessionID)
	}
}

// SetUnreadInstruction installs the reader of whether a job's round holds an
// instruction its worker has not been shown.
func (l *WaitSubscriptions) SetUnreadInstruction(read func(ctx context.Context, jobID string) (bool, error)) {
	l.depsMu.Lock()
	l.unreadInstruction = read
	l.depsMu.Unlock()
}

// SetLostProgramResult installs the program owner's account of a program the
// host lost, composed from its durable receipts after a restart.
func (l *WaitSubscriptions) SetLostProgramResult(result func(ctx context.Context, sessionID, programID string) (string, error)) {
	if l == nil {
		return
	}
	l.depsMu.Lock()
	l.lostProgramResult = result
	l.depsMu.Unlock()
}

// recoverParkedProgram resolves the lease of a program the host lost: the
// program is never replayed, and the turn resumes with its partial result.
func (l *WaitSubscriptions) recoverParkedProgram(ctx context.Context, store *awaitstore.Store, lease awaitstore.Lease, programID string) error {
	l.depsMu.RLock()
	lost := l.lostProgramResult
	l.depsMu.RUnlock()
	report := ""
	if lost != nil {
		var err error
		if report, err = lost(ctx, lease.SessionID, programID); err != nil {
			// The lease still resolves, so the turn resumes without its receipts.
			slog.WarnContext(ctx, "parked program receipts unavailable", "session_id", lease.SessionID, "program_id", programID, "error", err)
			report = ""
		}
	}
	_, err := l.resolveLease(ctx, store, lease, programWinner(programID, awaitstore.OutcomeInterrupted, report))
	return err
}

// leaseProgram returns the program a lease parks, if it parks one.
func leaseProgram(lease awaitstore.Lease) (string, bool) {
	for _, condition := range lease.Conditions {
		if condition.Kind == string(WaitTriggerProgramDone) && condition.ProgramID != "" {
			return condition.ProgramID, true
		}
	}
	return "", false
}
