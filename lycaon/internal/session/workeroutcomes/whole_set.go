package workeroutcomes

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// WaitReports holds the whole-set wait messages loaded with the worker configuration.
type WaitReports struct {
	InstructionsUnreadable string `yaml:"instructions_unreadable"`
	AllIdle                string `yaml:"all_idle"`
	DispatchedFinished     string `yaml:"dispatched_finished"`
	DecisionPending        string `yaml:"decision_pending"`
	PrerequisiteAction     string `yaml:"prerequisite_action_required"`
	RecoveryRequired       string `yaml:"recovery_required"`
}

// WaitInterruptReason classifies why a whole-set wait cannot sleep or settle as
// satisfied and must instead wake with a specific priority reason.
type WaitInterruptReason string

const (
	WaitInterruptNone               WaitInterruptReason = ""
	WaitInterruptUnknown            WaitInterruptReason = "unknown"
	WaitInterruptDecision           WaitInterruptReason = "decision_pending"
	WaitInterruptInstructions       WaitInterruptReason = WaitInterruptReason(workerstate.ReasonUnreadable)
	WaitInterruptPrerequisiteAction WaitInterruptReason = "prerequisite_action_required"
)

// Interrupts distinguishes actionable wait outcomes from unknown or unrecognized state.
func (reason WaitInterruptReason) Interrupts() bool {
	switch reason {
	case WaitInterruptDecision, WaitInterruptInstructions, WaitInterruptPrerequisiteAction:
		return true
	case WaitInterruptUnknown, WaitInterruptNone:
	}
	return false
}

// WholeSetProjection evaluates all_workers_idle / cycle-idle semantics from a
// ParentReading, honoring the narrow publishing-job exclusion and surfacing
// priority interrupts (pending decisions, actionable failed prerequisites, or
// unknown reads) instead of fabricating an idle match.
type WholeSetProjection struct {
	Known                   bool
	Unknown                 *ReadUnknownError
	Generation              int64
	Satisfied               bool
	InterruptReason         WaitInterruptReason
	AskingWorkers           []WorkerRoundKey
	ActionableDependents    []WorkerRoundKey
	BlockedByInstructions   []WorkerRoundKey
	workers                 []WorkerReading
	OutstandingWorkers      []WorkerRoundKey
	OutstandingDeliveryJobs []string
}

// WholeSetWait evaluates whether the parent's worker set is idle for whole-set
// waits. excludingJobID applies narrowly to an exact terminal job whose outcome
// delivery is outstanding; it never excludes a non-terminal job or an active
// successor on a newer ordinal.
func (r ParentReading) WholeSetWait(excludingJobID string) WholeSetProjection {
	p := WholeSetProjection{
		Known:      r.Known,
		Unknown:    r.Unknown,
		Generation: r.Generation,
	}
	if !r.Known {
		p.InterruptReason = WaitInterruptUnknown
		return p
	}
	exclude := strings.TrimSpace(excludingJobID)

	p.workers = r.Workers
	for _, w := range r.Workers {
		switch w.State {
		case api.WorkerStateWorking:
			// Active work (running, queued, approval wait, parked) is always
			// outstanding; a publishing exclusion cannot erase an active round.
			p.OutstandingWorkers = append(p.OutstandingWorkers, w.Key)
		case api.WorkerStateAsking:
			p.AskingWorkers = append(p.AskingWorkers, w.Key)
			p.OutstandingWorkers = append(p.OutstandingWorkers, w.Key)
		case api.WorkerStateWaiting:
			if w.Reason == workerstate.ReasonRunPaused {
				p.OutstandingWorkers = append(p.OutstandingWorkers, w.Key)
				break
			}
			// Held solely on prerequisite is excluded from runnable count;
			// surface actionable producer failures so dependents never deadlock.
			if w.Prerequisite.ActionableFailure && !w.Prerequisite.HasActiveProducer {
				p.ActionableDependents = append(p.ActionableDependents, w.Key)
			}
		case api.WorkerStateRecovering:
			if w.blockedByInstructions() {
				p.BlockedByInstructions = append(p.BlockedByInstructions, w.Key)
				p.OutstandingWorkers = append(p.OutstandingWorkers, w.Key)
			}
		case api.WorkerStatePlanned, api.WorkerStateDelivered, api.WorkerStateIdle, api.WorkerStateFailed, api.WorkerStateClosed:
		}
	}

	for _, jobID := range r.PendingDeliveryJobs {
		if exclude != "" && jobID == exclude && !slices.Contains(r.NonTerminalDeliveryJobs, jobID) {
			continue
		}
		p.OutstandingDeliveryJobs = append(p.OutstandingDeliveryJobs, jobID)
	}

	p.InterruptReason = p.interruption()
	p.Satisfied = p.InterruptReason == WaitInterruptNone && len(p.OutstandingWorkers) == 0 && len(p.OutstandingDeliveryJobs) == 0
	return p
}

func (p WholeSetProjection) interruption() WaitInterruptReason {
	switch {
	case len(p.AskingWorkers) > 0:
		return WaitInterruptDecision
	case len(p.BlockedByInstructions) > 0:
		return WaitInterruptInstructions
	case len(p.ActionableDependents) > 0:
		return WaitInterruptPrerequisiteAction
	default:
		return WaitInterruptNone
	}
}

// SelectInterruptions restricts local problems to the requested workers before
// choosing a reason. A decision always belongs to the whole chat.
func (p WholeSetProjection) SelectInterruptions(handles []string) WholeSetProjection {
	if len(handles) == 0 || !p.InterruptReason.Interrupts() || p.InterruptReason == WaitInterruptDecision {
		return p
	}
	notSelected := func(k WorkerRoundKey) bool { return !slices.Contains(handles, k.waitHandle()) }
	p.BlockedByInstructions = slices.DeleteFunc(slices.Clone(p.BlockedByInstructions), notSelected)
	p.ActionableDependents = slices.DeleteFunc(slices.Clone(p.ActionableDependents), notSelected)
	p.InterruptReason = p.interruption()
	return p
}

// A worker keeps its name between rounds. Only its latest job can speak for it.
func (p WholeSetProjection) currentJob(name, job string) *WorkerReading {
	if !p.Known || job == "" {
		return nil
	}
	for i := range p.workers {
		w := &p.workers[i]
		if w.Key.WorkerName == name && w.Key.JobID == job {
			return w
		}
	}
	return nil
}

// UnsettledJob checks a notice against the worker or standalone job in this reading.
func (p WholeSetProjection) UnsettledJob(name, job string) bool {
	w := p.currentJob(name, job)
	return w != nil && w.JobStatus.IsUnsettled()
}

// NamedCompletion selects a terminal round by name. A live event may
// publish a result whose delivery is still pending, but a notice for an
// earlier round must not settle the successor's wait.
func (p WholeSetProjection) NamedCompletion(names []string, eventName, eventJob string) string {
	if !p.Known {
		return ""
	}
	if eventJob != "" {
		// A standalone job is its own handle and has no successor round.
		if eventName == "" && slices.Contains(names, eventJob) {
			return eventJob
		}
		if slices.Contains(names, eventName) && p.currentJob(eventName, eventJob) != nil {
			return eventName
		}
		return ""
	}
	for _, w := range p.workers {
		if w.Key.JobID == "" || !w.JobStatus.IsTerminal() || w.State == api.WorkerStateWorking || w.DeliveryOutstanding {
			continue
		}
		if h := w.Key.waitHandle(); slices.Contains(names, h) && !slices.Contains(p.OutstandingDeliveryJobs, w.Key.JobID) {
			return h
		}
	}
	return ""
}

// waitHandle names a worker for waits and watches, including standalone jobs.
func (k WorkerRoundKey) waitHandle() string {
	if name := strings.TrimSpace(k.WorkerName); name != "" {
		return name
	}
	if id := strings.TrimSpace(k.JobID); id != "" {
		return id
	}
	return strings.TrimSpace(k.WorkerID)
}

// InterruptHandles names each affected worker once, in the order of the parent reading.
func (p WholeSetProjection) InterruptHandles() []string {
	var keys []WorkerRoundKey
	switch p.InterruptReason {
	case WaitInterruptDecision:
		keys = p.AskingWorkers
	case WaitInterruptInstructions:
		keys = p.BlockedByInstructions
	case WaitInterruptPrerequisiteAction:
		keys = p.ActionableDependents
	case WaitInterruptUnknown, WaitInterruptNone:
		return nil
	}
	if len(keys) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(keys))
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		h := k.waitHandle()
		if h == "" {
			continue
		}
		if _, ok := seen[h]; ok {
			continue
		}
		seen[h] = struct{}{}
		out = append(out, h)
	}
	return out
}
