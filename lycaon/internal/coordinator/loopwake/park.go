package loopwake

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/cacherefresh"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	parkedState      = "parked"
	waitResourceKind = "wait"
)

// parkRequest is one call parking its turn on the session's wait lease.
type parkRequest struct {
	probePorts      []uint16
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
		toArm := awaitstore.Lease{
			SessionID: sessionID, RootSessionID: rootSessionID(tctx), ProjectID: tctx.Identity.ProjectID,
			ProjectDir: tctx.ActiveRootPath(), ToolCallID: tctx.Identity.ToolCallID, WorkerJobID: tctx.Identity.WorkerJobID,
			ProfileID: tctx.Identity.Agent, Deadline: request.until, UntilComplete: request.untilComplete, Conditions: request.conditions,
			LoopbackPorts: request.probePorts, Reason: request.reason,
		}
		err := l.endings.arm(sessionID, func() (armed bool, err error) {
			if request.generationGuard != nil {
				lease, err = store.ArmIfGeneration(ctx, toArm, *request.generationGuard)
			} else {
				lease, err = store.Arm(ctx, toArm)
			}
			return true, err
		})
		if err != nil {
			return awaitstore.Lease{}, err
		}
		if !worker {
			// Keep a result that settled this lease during registration.
			if winner, ok := l.Deliveries.waitWinner(sessionID); ok && winner.LeaseID != lease.ID {
				l.Deliveries.dropWinner(sessionID, winner)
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
	if _, isProgram := lease.Program(); isProgram {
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
		if lease.ID != "" && l.Waits.IsSleeping(sessionID) {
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

// parkedProgram serializes promotion, completion, and interruption for one wait lease.
type parkedProgram struct {
	loop        *WaitSubscriptions
	sessionID   string
	agentID     string
	workerJobID string
	programID   string
	toolCallID  string
	reason      string
	detach      func(context.Context) (tools.PromotedProgram, error)
	interrupt   func(context.Context) tools.ProgramReceipt
	onWorkers   func() bool
	atHostWait  func() bool
	// armed holds until the lease exists, so an early interruption settles it.
	armed     sync.Mutex
	leaseID   string
	promoting bool
	// ended holds once an event has decided how the wait ends.
	ended   bool
	pending *parkedEvent
	telling *waitTelling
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
		programID: park.ProgramID, toolCallID: tctx.Identity.ToolCallID, reason: park.Reason, detach: park.Detach, interrupt: park.Interrupt, onWorkers: park.OnWorkers, atHostWait: park.AtHostWait,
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
	condition := awaitstore.Condition{Kind: string(WaitTriggerProgramDone), ProgramID: park.ProgramID}
	if park.Resume != nil {
		condition.ProgramResume = park.Resume()
	}
	lease, err := l.park(ctx, tctx, parkRequest{
		operation: "command", reason: park.Reason, untilComplete: true,
		conditions: []awaitstore.Condition{condition},
		// Only the program's own end settles the lease, so it arms no timer.
		triggers: []WaitTrigger{WaitTriggerProgramDone},
	})
	if err != nil {
		l.parkedPrograms.CompareAndDelete(sessionID, parked)
		return nil, err
	}
	parked.leaseID = lease.ID
	// The session goes on, so nothing is told of its earlier waits any more.
	l.Deliveries.forgetTellings(sessionID)
	parked.telling = &waitTelling{sessionID: sessionID}
	l.Deliveries.tellings.Store(lease.ID, parked.telling)
	return parked, nil
}

func (p *parkedProgram) LeaseID() string {
	p.armed.Lock()
	defer p.armed.Unlock()
	return p.leaseID
}

func (p *parkedProgram) KeepResume(ctx context.Context, resume json.RawMessage) error {
	store := p.loop.durableWaitStore()
	if store == nil {
		return tools.ErrParkUnavailable
	}
	return store.KeepProgramResume(ctx, p.LeaseID(), resume)
}

func (p *parkedProgram) HoldUntilTold(release func()) {
	p.armed.Lock()
	telling := p.telling
	p.armed.Unlock()
	telling.hold(release)
}

// parkedLeaseID names the wait of the session's parked program, if one is parked.
func (l *WaitSubscriptions) parkedLeaseID(sessionID string) string {
	value, ok := l.parkedPrograms.Load(strings.TrimSpace(sessionID))
	if !ok {
		return ""
	}
	return value.(*parkedProgram).LeaseID()
}

// parkedOnWorkers reports whether the session's parked program waits for records
// about its workers.
func (l *WaitSubscriptions) parkedOnWorkers(sessionID string) bool {
	value, ok := l.parkedPrograms.Load(strings.TrimSpace(sessionID))
	if !ok {
		return false
	}
	onWorkers := value.(*parkedProgram).onWorkers
	return onWorkers != nil && onWorkers()
}

// parkedAtHostWait reports whether the session's parked program stands at a
// host wait (on records or on a job), whose own condition ends it.
func parkedAtHostWait(l *WaitSubscriptions, sessionID string) bool {
	if l == nil {
		return false
	}
	value, ok := l.parkedPrograms.Load(strings.TrimSpace(sessionID))
	if !ok {
		return false
	}
	parked := value.(*parkedProgram)
	return (parked.atHostWait != nil && parked.atHostWait()) || (parked.onWorkers != nil && parked.onWorkers())
}

// parkedOwnProgram reports whether the session is a coordinator parked on its
// own program (not standing at a host wait on records or on a job).
func parkedOwnProgram(l *WaitSubscriptions, sessionID string) bool {
	if l == nil {
		return false
	}
	value, ok := l.parkedPrograms.Load(strings.TrimSpace(sessionID))
	if !ok {
		return false
	}
	parked := value.(*parkedProgram)
	if strings.TrimSpace(parked.workerJobID) != "" {
		return false
	}
	if (parked.atHostWait != nil && parked.atHostWait()) || (parked.onWorkers != nil && parked.onWorkers()) {
		return false
	}
	return true
}

// parkedWorkerWake carries the workers_idle state that detached a
// coordinator's parked program so the wake notice states it truthfully.
type parkedWorkerWake struct {
	reason  workeroutcomes.WaitInterruptReason
	workers []string
}

func parkedWorkerWakeFromProjection(proj workeroutcomes.WholeSetProjection) parkedWorkerWake {
	return parkedWorkerWake{
		reason:  proj.InterruptReason,
		workers: proj.InterruptHandles(),
	}
}

// ParkedProgramWorkerWakeFacts builds the template variables for the notice
// shown when workers_idle detaches a coordinator's parked program.
func ParkedProgramWorkerWakeFacts(reason workeroutcomes.WaitInterruptReason, workers []string, handle string) map[string]any {
	clean := make([]string, 0, len(workers))
	for _, w := range workers {
		if trimmed := strings.TrimSpace(w); trimmed != "" {
			clean = append(clean, trimmed)
		}
	}
	return map[string]any{
		"reason":       string(reason),
		"worker_count": len(clean),
		"worker_list":  strings.Join(clean, ", "),
		"handle":       strings.TrimSpace(handle),
	}
}

func parkedProgramWorkerWakeReport(ctx context.Context, wake parkedWorkerWake, handle, result string) string {
	notice, err := guidance.RenderGuidance(ctx, "utility/parked-program-worker-wake", ParkedProgramWorkerWakeFacts(wake.reason, wake.workers, handle))
	if err != nil {
		slog.ErrorContext(ctx, "the notice on a detached parked program does not render", "reason", wake.reason, "handle", handle, "error", err)
	}
	notice = strings.TrimSpace(notice)
	result = strings.TrimSpace(result)
	switch {
	case notice == "":
		return result
	case result == "":
		return notice
	default:
		return notice + "\n\n" + result
	}
}

// parkAnswer is what an event did to a parked program's wait.
type parkAnswer uint8

const (
	// parkIgnored holds if the wait was already over.
	parkIgnored parkAnswer = iota
	// parkEnded holds if the event ended the wait, whether or not the store has
	// recorded it yet.
	parkEnded
	// parkDeferred holds while a job is starting from the program: Promote ends
	// the wait with the event once the start is over.
	parkDeferred
)

type parkedEvent struct {
	winner    awaitstore.Condition
	interrupt bool
	detach    bool
	deliver   bool
	// endReason carries why the host ended a parked wait (such as phase_advanced)
	// so both the program receipt and the wait ending are written from one fact.
	endReason tools.ProgramEndReason
	// resume stops the program for the agent it belongs to, which goes on with
	// the program's partial result.
	resume bool
	// workerWake carries the workers_idle state when finished or blocked
	// workers detach a coordinator's own parked program.
	workerWake *parkedWorkerWake
	// ticket is the wake that the resumed turn answers.
	ticket *actionoutcome.Ticket
}

// Settle resolves the lease on the program's end and starts the resume.
func (p *parkedProgram) Settle(ctx context.Context, result string, shown []api.ShownEnd, err error) {
	winner := programWinner(p.programID, awaitstore.OutcomeCompleted, result)
	winner.Shown = shown
	if err != nil {
		winner.Outcome, winner.Report, winner.Shown = "failed", err.Error(), nil
	}
	p.acceptEvent(context.WithoutCancel(ctx), parkedEvent{winner: winner})
}

func (p *parkedProgram) Promote(ctx context.Context, start func() (tools.PromotedProgram, error)) error {
	p.armed.Lock()
	if p.ended || p.promoting || p.leaseID == "" {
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
	p.ended = true
	p.armed.Unlock()

	if pending != nil {
		if err == nil && pending.detach {
			report := promoted.Result
			if pending.workerWake != nil {
				report = parkedProgramWorkerWakeReport(ctx, *pending.workerWake, promoted.Handle, promoted.Result)
			}
			winner := programWinner(p.programID, awaitstore.OutcomeRunning, report)
			winner.Handle = promoted.Handle
			delivered = p.finish(context.WithoutCancel(ctx), parkedEvent{
				winner:    winner,
				interrupt: pending.interrupt,
				deliver:   pending.deliver,
				ticket:    pending.ticket,
			})
			return nil
		}
		p.finish(context.WithoutCancel(ctx), *pending)
		return err
	}
	winner := programWinner(p.programID, awaitstore.OutcomeRunning, promoted.Result)
	winner.Handle = promoted.Handle
	delivered = p.finish(context.WithoutCancel(ctx), parkedEvent{winner: winner})
	return err
}

// acceptEvent ends the wait on its first event.
func (p *parkedProgram) acceptEvent(ctx context.Context, event parkedEvent) parkAnswer {
	accepted, decided := p.claim(event)
	switch {
	case !accepted, decided && !p.finish(ctx, event):
		return parkIgnored
	case !decided:
		return parkDeferred
	default:
		return parkEnded
	}
}

// claim takes an event and reports whether it decides how the wait ends. While
// a job is starting from the program it does not: Promote finishes it then.
func (p *parkedProgram) claim(event parkedEvent) (accepted, decided bool) {
	p.armed.Lock()
	defer p.armed.Unlock()
	switch {
	case p.ended || p.leaseID == "":
		return false, false
	case p.promoting:
		if p.pending == nil {
			p.pending = &event
		}
		return true, false
	default:
		p.ended = true
		return true, true
	}
}

// finish settles the claimed event and reports whether it is how the wait
// ends. The program keeps its session's slot until the store has answered. ctx
// bounds only the wait for an interrupted program.
func (p *parkedProgram) finish(ctx context.Context, event parkedEvent) bool {
	lease := p.lease()
	if cr := p.loop.cacheRefreshManager(); cr != nil {
		if lease.ID != "" {
			cr.SettleLease(p.sessionID, p.agentID, lease.ID)
		}
		if event.interrupt {
			cr.CancelSession(p.sessionID)
		}
	}
	ending := &waitEnding{lease: lease, status: "resolved", winner: event.winner}
	var detachDelivery func(bool)
	switch {
	case event.detach && p.detach != nil:
		promoted, err := p.detach(ctx)
		if err == nil {
			report := promoted.Result
			if event.workerWake != nil {
				report = parkedProgramWorkerWakeReport(ctx, *event.workerWake, promoted.Handle, promoted.Result)
			}
			winner := programWinner(p.programID, awaitstore.OutcomeRunning, report)
			winner.Handle = promoted.Handle
			ending.winner = winner
			detachDelivery = promoted.Delivery
		} else {
			ending.winner = p.interruptWinner(ctx, event.endReason)
		}
	case event.resume || event.detach || (event.interrupt && ending.winner.Kind == ""):
		ending.winner = p.interruptWinner(ctx, event.endReason)
	}
	if event.interrupt {
		ending.status = "interrupted"
	}
	programRefusal := !event.detach && event.workerWake == nil && ending.winner.Kind == string(WaitTriggerProgramDone) && ending.winner.Outcome == awaitstore.OutcomeRunning
	ending.settled = func(ctx context.Context, answer waitAnswer) {
		p.loop.parkedPrograms.CompareAndDelete(p.sessionID, p)
		if answer.won && ending.status == "resolved" {
			resumeResolvedProgramLease(p.loop, ctx, answer.lease, ending.winner, event.ticket, programRefusal)
		}
		if !answer.won && ending.status == "resolved" {
			p.loop.Deliveries.WaitTold(lease.ID)
		}
	}
	answer, held := p.loop.end(context.WithoutCancel(ctx), ending)
	taken := answer.won || held
	if detachDelivery != nil {
		detachDelivery(taken && event.deliver)
	}
	if event.interrupt {
		if taken && event.deliver {
			p.loop.Deliveries.rememberEndedWait(p.sessionID, EndedWait{MessageID: lease.ID, Condition: ending.winner})
		} else {
			p.loop.Deliveries.WaitTold(lease.ID)
		}
	}
	return taken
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
	return awaitstore.Condition{Kind: string(WaitTriggerProgramDone), ProgramID: programID, Outcome: outcome, Report: report}
}

func (p *parkedProgram) interruptWinner(ctx context.Context, reason tools.ProgramEndReason) awaitstore.Condition {
	receipt := p.interrupt(tools.WithProgramEndReason(ctx, reason))
	if receipt.State == api.CommandProgramStateInterrupted && receipt.EndReason == "" {
		receipt.EndReason = reason
	}
	return receiptWinner(ctx, p.programID, receipt)
}

// receiptWinner is the winner of a program that its receipt tells of. Only the
// receipt says that it completed or was interrupted. A receipt without a state is
// of a program whose end is not known.
func receiptWinner(ctx context.Context, programID string, receipt tools.ProgramReceipt) awaitstore.Condition {
	winner := programWinner(programID, awaitstore.OutcomeUnavailable, receipt.Result)
	switch receipt.State {
	case api.CommandProgramStateCompleted, api.CommandProgramStateFailed, api.CommandProgramStateRejected:
		winner.Outcome = awaitstore.OutcomeCompleted
	case api.CommandProgramStateInterrupted:
		if receipt.EndReason == tools.ProgramEndPhaseAdvanced {
			winner.Outcome = awaitstore.OutcomePhaseAdvanced
		} else {
			winner.Outcome, winner.Code = awaitstore.OutcomeInterrupted, policycode.ToolOwnerInterrupted.String()
		}
	case api.CommandProgramStateRunning, api.CommandProgramStateWaiting:
		// The host lost the program while it ran or waited for a process it had
		// started, and no end was recorded. It may have finished since.
		winner.Outcome = awaitstore.OutcomeUnavailable
	}
	if winner.Outcome == awaitstore.OutcomeInterrupted || winner.Outcome == awaitstore.OutcomePhaseAdvanced || winner.Outcome == awaitstore.OutcomeCompleted && winner.Report != "" {
		winner.Shown = receipt.Shown
		return winner
	}
	report, err := guidance.RenderGuidance(ctx, "utility/command-result-missing", map[string]any{"completed": winner.Outcome == awaitstore.OutcomeCompleted})
	if err != nil {
		slog.ErrorContext(ctx, "the notice on a command's missing result does not render", "program_id", programID, "error", err)
	}
	winner.Report = report
	return winner
}

// detachParkedProgram continues the session's parked program as a running job
// and settles its wait lease so the chat can go on with its handle and output
// so far. When the program cannot detach (or already ended), it falls back to
// interrupting it.
func (l *WaitSubscriptions) detachParkedProgram(ctx context.Context, sessionID string, deliver bool) parkAnswer {
	if l == nil {
		return parkIgnored
	}
	value, ok := l.parkedPrograms.Load(strings.TrimSpace(sessionID))
	if !ok {
		return parkIgnored
	}
	return l.endParked(ctx, value.(*parkedProgram), parkedEvent{interrupt: true, detach: true, deliver: deliver})
}

// detachParkedProgramForWorkers continues a coordinator's own parked program
// as a running job when workers_idle is met or blocked, opening a resume turn
// with a notice naming what ended the wait, the job handle, and output so far.
// Programs standing at a host wait (on records or a job) are left alone.
func detachParkedProgramForWorkers(
	l *WaitSubscriptions,
	ctx context.Context,
	sessionID string,
	proj workeroutcomes.WholeSetProjection,
	ticket *actionoutcome.Ticket,
) parkAnswer {
	if l == nil {
		return parkIgnored
	}
	value, ok := l.parkedPrograms.Load(strings.TrimSpace(sessionID))
	if !ok {
		return parkIgnored
	}
	parked := value.(*parkedProgram)
	if strings.TrimSpace(parked.workerJobID) != "" ||
		(parked.atHostWait != nil && parked.atHostWait()) ||
		(parked.onWorkers != nil && parked.onWorkers()) {
		return parkIgnored
	}
	wake := parkedWorkerWakeFromProjection(proj)
	return parked.acceptEvent(context.WithoutCancel(ctx), parkedEvent{
		detach:     true,
		deliver:    true,
		workerWake: &wake,
		ticket:     ticket,
	})
}

// interruptParkedProgram ends the session's parked program at its waiting
// statement and settles its lease as interrupted with the program's result.
// With deliver set, the session's next turn opens with that result.
func (l *WaitSubscriptions) interruptParkedProgram(ctx context.Context, sessionID string, deliver bool) parkAnswer {
	if l == nil {
		return parkIgnored
	}
	value, ok := l.parkedPrograms.Load(strings.TrimSpace(sessionID))
	if !ok {
		return parkIgnored
	}
	return l.interruptParked(ctx, value.(*parkedProgram), deliver)
}

// interruptParkedProgramForLease interrupts the session's parked program for its
// next turn if the program waits on this lease.
func (l *WaitSubscriptions) interruptParkedProgramForLease(ctx context.Context, sessionID, leaseID string) parkAnswer {
	value, ok := l.parkedPrograms.Load(strings.TrimSpace(sessionID))
	if !ok || leaseID == "" || value.(*parkedProgram).LeaseID() != leaseID {
		return parkIgnored
	}
	return l.interruptParked(ctx, value.(*parkedProgram), true)
}

// endParkedProgramForAdvance ends the session's parked program because the
// workflow advanced to the next phase. A program whose condition was met keeps
// its completed outcome; one still waiting is reported as phase_advanced.
func (l *WaitSubscriptions) endParkedProgramForAdvance(ctx context.Context, sessionID string) parkAnswer {
	if l == nil {
		return parkIgnored
	}
	value, ok := l.parkedPrograms.Load(strings.TrimSpace(sessionID))
	if !ok {
		return parkIgnored
	}
	return l.endParked(ctx, value.(*parkedProgram), parkedEvent{interrupt: true, deliver: true, endReason: tools.ProgramEndPhaseAdvanced})
}

func (l *WaitSubscriptions) interruptParked(ctx context.Context, parked *parkedProgram, deliver bool) parkAnswer {
	return l.endParked(ctx, parked, parkedEvent{interrupt: true, deliver: deliver})
}

func (l *WaitSubscriptions) endParked(ctx context.Context, parked *parkedProgram, event parkedEvent) parkAnswer {
	if answer := parked.acceptEvent(context.WithoutCancel(ctx), event); answer != parkIgnored {
		return answer
	}
	leaseID := parked.LeaseID()
	winner, held := l.endings.takeOver(leaseID)
	if !held {
		return parkIgnored
	}
	if event.deliver {
		l.Deliveries.rememberEndedWait(parked.sessionID, EndedWait{MessageID: leaseID, Condition: winner})
	} else {
		l.Deliveries.WaitTold(leaseID)
	}
	return parkEnded
}

// resumeParkedProgram stops the session's parked program for a wake and resumes
// the turn with what the program did. No later check of the wake can then leave
// the stopped program without a turn.
func (l *WaitSubscriptions) resumeParkedProgram(ctx context.Context, sessionID string, ticket *actionoutcome.Ticket) parkAnswer {
	value, ok := l.parkedPrograms.Load(strings.TrimSpace(sessionID))
	if !ok {
		return parkIgnored
	}
	return value.(*parkedProgram).acceptEvent(context.WithoutCancel(ctx), parkedEvent{resume: true, ticket: ticket})
}

// resumeResolvedLease starts delivery once the store has recorded the winner.
func (l *WaitSubscriptions) resumeResolvedLease(ctx context.Context, lease awaitstore.Lease, winner awaitstore.Condition, ticket *actionoutcome.Ticket) {
	resumeResolvedProgramLease(l, ctx, lease, winner, ticket, false)
}

func resumeResolvedProgramLease(l *WaitSubscriptions, ctx context.Context, lease awaitstore.Lease, winner awaitstore.Condition, ticket *actionoutcome.Ticket, programRefusal bool) {
	l.settleRefreshLease(lease)
	coordinator := strings.TrimSpace(lease.WorkerJobID) == ""
	if coordinator {
		activity := l.Waits.beginWaitDelivery(ctx, lease.SessionID, lease.ToolCallID)
		delivery := l.Deliveries.rememberWaitDelivery(ctx, lease.SessionID, lease.ProjectID, lease.ID, winner, activity)
		if delivery != nil {
			ticket.Routed(lease.ID, &delivery.handoff)
		}
		if programRefusal && delivery != nil {
			l.Nudges.routeProgramRefusal(ctx, lease.SessionID, lease.ID, &delivery.handoff)
		}
	}
	l.Waits.BreakSleep(ctx, lease.SessionID, winner.Kind, false)
	if coordinator {
		l.Deliveries.runWaitResumeAsync(ctx, lease.SessionID)
	}
}

// SetLostProgramResult installs the program owner's account of a program the
// host lost, composed from its durable receipts after a restart and from what
// the lease kept of how to continue it.
func (l *WaitSubscriptions) SetLostProgramResult(result func(ctx context.Context, sessionID, programID string, resume json.RawMessage) (tools.ProgramReceipt, error)) {
	if l == nil {
		return
	}
	l.depsMu.Lock()
	l.lostProgramResult = result
	l.depsMu.Unlock()
}

// recoverParkedProgram ends the wait of a program the host lost: the program is
// never replayed, and the turn resumes with what its receipts say unless its
// chat already has it. Receipts that cannot be read are read again by the next
// pass; if they still cannot, do not exist or need repair, its end is not known.
func (l *WaitSubscriptions) recoverParkedProgram(ctx context.Context, lease awaitstore.Lease, program awaitstore.Condition) {
	l.depsMu.RLock()
	lost := l.lostProgramResult
	l.depsMu.RUnlock()
	ending := &waitEnding{
		lease: lease, status: "resolved", recovered: true,
		winner: receiptWinner(ctx, program.ProgramID, tools.ProgramReceipt{}),
	}
	if lost != nil {
		ending.read = func(ctx context.Context) (awaitstore.Condition, error) {
			receipt, err := lost(ctx, lease.SessionID, program.ProgramID, program.ProgramResume)
			if errors.Is(err, tools.ErrProgramUnreported) || NeedsRepair(err) {
				slog.WarnContext(ctx, "a lost program ends without its receipts", "session_id", lease.SessionID, "program_id", program.ProgramID, "error", err)
				return ending.winner, nil
			}
			return receiptWinner(ctx, program.ProgramID, receipt), err
		}
	}
	ending.settled = func(ctx context.Context, answer waitAnswer) {
		if answer.won && ending.status == "resolved" {
			l.resumeResolvedLease(ctx, answer.lease, ending.winner, nil)
		}
	}
	l.end(ctx, ending)
}
