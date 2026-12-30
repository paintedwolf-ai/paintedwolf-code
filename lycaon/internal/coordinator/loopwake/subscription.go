package loopwake

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
)

// WaitTrigger names a host wake source an agent subscribed to in wait().
type WaitTrigger string

const (
	WaitTriggerTimer          WaitTrigger = "timer"
	WaitTriggerNextWorkerDone WaitTrigger = "next_worker_done"
	WaitTriggerAllWorkersIdle WaitTrigger = awaitstore.AllWorkersIdle
	WaitTriggerOverlayPromote WaitTrigger = "overlay_promote_pending"
	WaitTriggerScanDone       WaitTrigger = "scan_done"
	WaitTriggerProcessDone    WaitTrigger = "process_done"
	WaitTriggerWatchMatch     WaitTrigger = "watch_match"
	WaitTriggerHTTPReady      WaitTrigger = "http_ready"
	WaitTriggerPortReady      WaitTrigger = "port_ready"
	// WaitTriggerProgramDone ends a parked command call's wait. Only the host
	// arms it; a wait call cannot subscribe to it.
	WaitTriggerProgramDone WaitTrigger = awaitstore.ConditionProgramDone
)

// DefaultCoordinatorWaitTriggers selects implicit coordinator subscriptions.
func DefaultCoordinatorWaitTriggers(overlayPromoteDue bool) []WaitTrigger {
	out := []WaitTrigger{
		WaitTriggerTimer,
		WaitTriggerNextWorkerDone,
		WaitTriggerAllWorkersIdle,
	}
	if overlayPromoteDue {
		out = append(out, WaitTriggerOverlayPromote)
	}
	return out
}

// AwaitUserWaitTriggers parks until user input or an overlay is ready.
func AwaitUserWaitTriggers(overlayPromoteDue bool) []WaitTrigger {
	if overlayPromoteDue {
		return []WaitTrigger{WaitTriggerOverlayPromote}
	}
	return []WaitTrigger{}
}

// WorkflowObligationWaitTriggers bounds an unmet workflow obligation.
func WorkflowObligationWaitTriggers(overlayPromoteDue bool) []WaitTrigger {
	out := []WaitTrigger{WaitTriggerTimer}
	if overlayPromoteDue {
		out = append(out, WaitTriggerOverlayPromote)
	}
	return out
}

// HostObligationWaitTriggers waits for phase settlement without polling.
func HostObligationWaitTriggers(overlayPromoteDue bool) []WaitTrigger {
	if overlayPromoteDue {
		return []WaitTrigger{WaitTriggerOverlayPromote}
	}
	return []WaitTrigger{}
}

var validWaitTriggers = map[WaitTrigger]struct{}{
	WaitTriggerTimer:          {},
	WaitTriggerNextWorkerDone: {},
	WaitTriggerAllWorkersIdle: {},
	WaitTriggerOverlayPromote: {},
	WaitTriggerScanDone:       {},
	WaitTriggerProcessDone:    {},
	WaitTriggerWatchMatch:     {},
	WaitTriggerHTTPReady:      {},
	WaitTriggerPortReady:      {},
}

func removeWaitTrigger(triggers []WaitTrigger, remove WaitTrigger) []WaitTrigger {
	out := make([]WaitTrigger, 0, len(triggers))
	for _, trigger := range triggers {
		if trigger != remove {
			out = append(out, trigger)
		}
	}
	return out
}

// ResolveProcessHandlesArgs normalizes the optional exact command selection for
// wait(process_done). Omitted or empty means any command job in the session.
func ResolveProcessHandlesArgs(raw any) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	var handles []string
	switch values := raw.(type) {
	case []string:
		handles = values
	case []any:
		for _, value := range values {
			handle, ok := value.(string)
			if !ok {
				return nil, fmt.Errorf("handles entries must be strings")
			}
			handles = append(handles, handle)
		}
	default:
		return nil, fmt.Errorf("handles must be an array of command handles")
	}
	return normalizeProcessHandles(handles), nil
}

func dedupeWaitTriggers(in []WaitTrigger) []WaitTrigger {
	if len(in) == 0 {
		return nil
	}
	seen := map[WaitTrigger]struct{}{}
	var out []WaitTrigger
	for _, t := range in {
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	return out
}

func waitSubscribesAllWorkersIdle(triggers []WaitTrigger) bool {
	_, ok := waitTriggerSet(triggers)[WaitTriggerAllWorkersIdle]
	return ok
}

func waitSubscribesNextWorkerDone(triggers []WaitTrigger) bool {
	_, ok := waitTriggerSet(triggers)[WaitTriggerNextWorkerDone]
	return ok
}

func waitSubscribesScanDone(triggers []WaitTrigger) bool {
	_, ok := waitTriggerSet(triggers)[WaitTriggerScanDone]
	return ok
}

func waitSubscribesProcessDone(triggers []WaitTrigger) bool {
	_, ok := waitTriggerSet(triggers)[WaitTriggerProcessDone]
	return ok
}

// ensureTimerBackstop gives event waits a durable deadline.
func ensureTimerBackstop(triggers []WaitTrigger) []WaitTrigger {
	if len(triggers) == 0 {
		return triggers
	}
	set := waitTriggerSet(triggers)
	if _, hasTimer := set[WaitTriggerTimer]; hasTimer {
		return triggers
	}
	hasEvent := false
	for t := range set {
		if t != WaitTriggerTimer {
			hasEvent = true
			break
		}
	}
	if !hasEvent {
		return triggers
	}
	return dedupeWaitTriggers(append([]WaitTrigger{WaitTriggerTimer}, triggers...))
}

func waitTriggerSet(triggers []WaitTrigger) map[WaitTrigger]struct{} {
	set := make(map[WaitTrigger]struct{}, len(triggers))
	for _, t := range triggers {
		set[t] = struct{}{}
	}
	return set
}

type waitMatchInput struct {
	Wake            anchor.ID
	CompletingJobID string
	// Subject is the wake's handle: a process handle, or the running job a worker wake is about.
	Subject string
	// Worker names the worker whose job the wake is about; waits on workers
	// match it, so a wait follows a worker into its later rounds.
	Worker         string
	Conditions     []awaitstore.Condition
	ProcessHandles []string
	// RefusalHandles are commands watched through a watch, whose refusal
	// alone ends the wait.
	RefusalHandles []string
	// WorkerHandles narrows next_worker_done to the named task ids.
	WorkerHandles []string
	// WholeSet is the authoritative parent-scoped whole-set projection.
	WholeSet          workeroutcomes.WholeSetProjection
	CycleIdle         bool
	OverlayPromoteDue bool
	// NeedsDecision unblocks the coordinator before sibling work settles.
	NeedsDecision bool
	// CompletionNotOwed marks a completing job whose completion is already
	// settled at wake admission time so it cannot satisfy a parked wait.
	CompletionNotOwed bool
	// hasGeneration says that WholeSet's generation can guard an ending.
	hasGeneration bool
	// unread is why a fact about the workers could not be read.
	unread error
}

// undecided reports whether a wait must be asked about this wake again. State
// that needs repair keeps only a wake it leaves unmatched.
func (in waitMatchInput) undecided(triggers []WaitTrigger, matched bool) bool {
	return in.unread != nil && waitsOnWorkers(triggers) && (!matched || !NeedsRepair(in.unread))
}

func waitsOnWorkers(triggers []WaitTrigger) bool {
	return slices.ContainsFunc(triggers, func(trigger WaitTrigger) bool {
		return trigger == WaitTriggerNextWorkerDone || trigger == WaitTriggerAllWorkersIdle || trigger == WaitTriggerOverlayPromote
	})
}

func (in waitMatchInput) wholeSetUnknown() bool {
	return in.WholeSet.Unknown != nil || in.WholeSet.InterruptReason == workeroutcomes.WaitInterruptUnknown
}

func (in waitMatchInput) wholeSetSatisfied() bool {
	if in.wholeSetUnknown() {
		return false
	}
	if in.WholeSet.Known {
		return in.WholeSet.Satisfied
	}
	return in.CycleIdle
}

func (in waitMatchInput) decisionHandles() []string {
	if handles := workerRoundHandles(in.WholeSet.AskingWorkers); len(handles) > 0 {
		return handles
	}
	if handle := in.workerHandle(in.CompletingJobID); handle != "" {
		return []string{handle}
	}
	return nil
}

func waitEventMatches(triggers []WaitTrigger, in waitMatchInput) bool {
	set := waitTriggerSet(triggers)
	switch in.Wake {
	case anchor.WaitTimerFired:
		_, ok := set[WaitTriggerTimer]
		return ok
	case anchor.ScanFinished:
		_, ok := set[WaitTriggerScanDone]
		return ok
	case anchor.ProcessFinished:
		return in.matchesProcess(set, in.Subject)
	case anchor.ProcessRefused:
		return refusalEndsWait(set, in)
	case anchor.WorkerRoundNotice, anchor.WorkerMessageReceived, anchor.WorkerPrerequisiteBlocked:
		_, ok := runningWorkerCondition(set, in, in.workerHandle(in.Subject))
		return ok
	case anchor.WorkerTaskFinished, anchor.LegFinished:
		if in.CompletionNotOwed {
			return false
		}
		if in.OverlayPromoteDue {
			if _, ok := set[WaitTriggerOverlayPromote]; ok {
				return true
			}
		}
		// Worker decisions bypass batch-idle parking.
		if in.NeedsDecision || in.WholeSet.InterruptReason == workeroutcomes.WaitInterruptDecision {
			if in.NeedsDecision {
				return true
			}
			if _, ok := set[WaitTriggerAllWorkersIdle]; ok {
				return true
			}
			if _, ok := set[WaitTriggerNextWorkerDone]; ok {
				return true
			}
		}
		if strings.TrimSpace(in.CompletingJobID) != "" && in.matchesNextWorker(set, in.workerHandle(in.CompletingJobID)) {
			return true
		}
		if _, ok := set[WaitTriggerAllWorkersIdle]; ok {
			if in.wholeSetUnknown() {
				return false
			}
			if in.WholeSet.InterruptReason == workeroutcomes.WaitInterruptPrerequisiteAction {
				return true
			}
			if in.wholeSetSatisfied() {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// refusalEndsWait reports a refusal by a process the wait names directly or
// watches. The watch itself stays armed for the process's exit.
func refusalEndsWait(set map[WaitTrigger]struct{}, in waitMatchInput) bool {
	if in.matchesProcess(set, in.Subject) {
		return true
	}
	return slices.Contains(in.RefusalHandles, strings.TrimSpace(in.Subject))
}

// runningWorkerCondition finds the worker subscription a wake about running
// job jobID resumes: a wait on that worker, or on all workers.
func runningWorkerCondition(set map[WaitTrigger]struct{}, in waitMatchInput, jobID string) (WaitTrigger, bool) {
	if in.matchesNextWorker(set, jobID) {
		return WaitTriggerNextWorkerDone, true
	}
	if _, ok := set[WaitTriggerAllWorkersIdle]; ok {
		return WaitTriggerAllWorkersIdle, true
	}
	return "", false
}

func waitConditionForWake(triggers []WaitTrigger, in waitMatchInput) (awaitstore.Condition, bool) {
	set := waitTriggerSet(triggers)
	switch in.Wake {
	case anchor.ScanFinished:
		_, ok := set[WaitTriggerScanDone]
		return awaitstore.Condition{Kind: string(WaitTriggerScanDone), Outcome: awaitstore.OutcomeSatisfied}, ok
	case anchor.ProcessFinished:
		ok := in.matchesProcess(set, in.Subject)
		return awaitstore.Condition{Kind: string(WaitTriggerProcessDone), Handles: []string{in.Subject}, Outcome: awaitstore.OutcomeSatisfied}, ok
	case anchor.ProcessRefused:
		// A refusal wakes the waiter while the job continues running.
		return awaitstore.Condition{Kind: string(WaitTriggerProcessDone), Handles: []string{in.Subject}, Outcome: awaitstore.OutcomeRefused}, refusalEndsWait(set, in)
	case anchor.WorkerRoundNotice, anchor.WorkerMessageReceived, anchor.WorkerPrerequisiteBlocked:
		// The worker has not finished, so the wait ends with what arrived, not as satisfied.
		outcome := awaitstore.OutcomeNotice
		if in.Wake == anchor.WorkerMessageReceived {
			outcome = awaitstore.OutcomeMessage
		}
		handle := in.workerHandle(in.Subject)
		trigger, ok := runningWorkerCondition(set, in, handle)
		return awaitstore.Condition{Kind: string(trigger), Handles: []string{handle}, Outcome: outcome}, ok
	case anchor.WorkerTaskFinished, anchor.LegFinished:
		if in.CompletionNotOwed {
			return awaitstore.Condition{}, false
		}
		if in.OverlayPromoteDue {
			if _, ok := set[WaitTriggerOverlayPromote]; ok {
				return awaitstore.Condition{Kind: string(WaitTriggerOverlayPromote), Outcome: awaitstore.OutcomeSatisfied}, true
			}
		}
		if in.NeedsDecision || in.WholeSet.InterruptReason == workeroutcomes.WaitInterruptDecision {
			_, subAll := set[WaitTriggerAllWorkersIdle]
			_, subNext := set[WaitTriggerNextWorkerDone]
			if subAll || subNext {
				return awaitstore.Condition{
					Kind:    workerDecisionNeededKind,
					Outcome: awaitstore.Outcome(workeroutcomes.WaitInterruptDecision),
					Handles: in.decisionHandles(),
					Report:  workerDecisionPendingReport,
				}, true
			}
		}
		if strings.TrimSpace(in.CompletingJobID) != "" && in.matchesNextWorker(set, in.workerHandle(in.CompletingJobID)) {
			return awaitstore.Condition{Kind: string(WaitTriggerNextWorkerDone), Handles: []string{in.workerHandle(in.CompletingJobID)}, Outcome: awaitstore.OutcomeSatisfied}, true
		}
		if _, ok := set[WaitTriggerAllWorkersIdle]; ok {
			if in.wholeSetUnknown() {
				return awaitstore.Condition{}, false
			}
			if in.WholeSet.InterruptReason == workeroutcomes.WaitInterruptPrerequisiteAction {
				return awaitstore.Condition{
					Kind:    string(workeroutcomes.WaitInterruptPrerequisiteAction),
					Outcome: awaitstore.Outcome(workeroutcomes.WaitInterruptPrerequisiteAction),
					Handles: workerRoundHandles(in.WholeSet.ActionableDependents),
					Report:  prerequisiteActionRequiredReport,
				}, true
			}
			if in.wholeSetSatisfied() {
				return awaitstore.Condition{
					Kind:    string(WaitTriggerAllWorkersIdle),
					Outcome: awaitstore.OutcomeSatisfied,
					Report:  allWorkersIdleSatisfiedReport,
				}, true
			}
		}
	default:
	}
	return awaitstore.Condition{}, false
}

func normalizeProcessHandles(handles []string) []string {
	seen := make(map[string]struct{}, len(handles))
	var out []string
	for _, handle := range handles {
		handle = strings.TrimSpace(handle)
		if handle == "" {
			continue
		}
		if _, ok := seen[handle]; ok {
			continue
		}
		seen[handle] = struct{}{}
		out = append(out, handle)
	}
	return out
}

// handleMatches reports whether completed is selected; no handles select all.
// workerHandle is how a wait names the worker running job: its name, or the
// job itself for a job that runs no worker round.
func (in waitMatchInput) workerHandle(job string) string {
	if name := strings.TrimSpace(in.Worker); name != "" {
		return name
	}
	return strings.TrimSpace(job)
}

func (in waitMatchInput) matchesProcess(set map[WaitTrigger]struct{}, subject string) bool {
	if len(in.Conditions) > 0 {
		return conditionsMatchHandle(in.Conditions, WaitTriggerProcessDone, subject)
	}
	_, ok := set[WaitTriggerProcessDone]
	return ok && handleMatches(in.ProcessHandles, subject)
}

func (in waitMatchInput) matchesNextWorker(set map[WaitTrigger]struct{}, handle string) bool {
	if len(in.Conditions) > 0 {
		return conditionsMatchHandle(in.Conditions, WaitTriggerNextWorkerDone, handle)
	}
	_, ok := set[WaitTriggerNextWorkerDone]
	return ok && handleMatches(in.WorkerHandles, handle)
}

func conditionsMatchHandle(conditions []awaitstore.Condition, trigger WaitTrigger, completed string) bool {
	for _, c := range conditions {
		if WaitTrigger(c.Kind) == trigger && handleMatches(c.Handles, completed) {
			return true
		}
	}
	return false
}

func handleMatches(wanted []string, completed string) bool {
	if len(wanted) == 0 {
		return true
	}
	completed = strings.TrimSpace(completed)
	for _, handle := range wanted {
		if handle == completed {
			return true
		}
	}
	return false
}

func shouldDeferForAllWorkersIdle(triggers []WaitTrigger, wake anchor.ID, completingJobID string) bool {
	if wake != anchor.WorkerTaskFinished && wake != anchor.LegFinished {
		return false
	}
	set := waitTriggerSet(triggers)
	if _, ok := set[WaitTriggerAllWorkersIdle]; !ok {
		return false
	}
	if _, ok := set[WaitTriggerNextWorkerDone]; ok {
		return false
	}
	return strings.TrimSpace(completingJobID) != "" || wake == anchor.WorkerTaskFinished
}

func isAlwaysWakeInform(inform anchor.ID) bool {
	return anchorcatalog.HasLoopWake(string(inform), anchorcatalog.LoopWakeInform)
}

func isAlwaysWakeNudge(wake anchor.ID) bool {
	return anchorcatalog.HasLoopWake(string(wake), anchorcatalog.LoopWakeNudge)
}

// Unarmed slots use host-driven sleep.

// HostWakeActionableInput carries loop wake context for skip-turn policy.
type HostWakeActionableInput struct {
	RaisedAt        time.Time
	SessionID       string
	Wake            anchor.ID
	Inform          anchor.ID
	CompletingJobID string
	Env             anchor.Envelope
	// PostTurnDrain marks wakes released after a host prompt.
	PostTurnDrain bool
	// ReceiptID names the stored receipt of a turn that did not begin.
	ReceiptID string
}
