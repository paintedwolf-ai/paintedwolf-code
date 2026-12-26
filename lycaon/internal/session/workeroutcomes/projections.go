package workeroutcomes

import (
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/session/workercloseout"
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

// WorkProjection summarizes active, parked, asking, prerequisite-held,
// delivered, and idle worker counts derived from a ParentReading.
type WorkProjection struct {
	Known                       bool
	Generation                  int64
	OutstandingCount            int
	RunnableCount               int
	RunningCount                int
	QueuedCount                 int
	ParkedCount                 int
	ApprovalWaitCount           int
	AskingCount                 int
	HeldOnPrerequisiteCount     int
	ActionablePrerequisiteCount int
	PendingDeliveryCount        int
	UnaccountedCount            int
	PendingOverlayCount         int
	ShelvedOverlayCount         int
	IdlePartialOrFailedCount    int
	ReusableWorkers             []WorkerRoundKey
}

// CapacityProjection separates model execution slot occupancy from whole-set
// work. Parked workers, prerequisite-held workers, and asking workers occupy 0
// model slots while remaining visible to WorkProjection / WholeSetProjection.
type CapacityProjection struct {
	Known              bool
	Generation         int64
	OccupiedSlots      int
	OccupiedReadSlots  int
	OccupiedWriteSlots int
	OccupiedJobs       []api.WorkerTask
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
	FinishedWorkers         []WorkerRoundKey
	OutstandingWorkers      []WorkerRoundKey
	OutstandingDeliveryJobs []string
}

// ObligationsProjection summarizes unresolved coordinator obligations derived
// from the same ParentReading.
type ObligationsProjection struct {
	Known                      bool
	Generation                 int64
	HasPendingDeliveries       bool
	HasUnaccountedResults      bool
	HasUnresolvedOverlays      bool
	HasAskingDecisions         bool
	HasActionablePrerequisites bool
	HasActiveWork              bool
	PendingDeliveryJobs        []string
	UnaccountedJobIDs          []string
	PendingOverlayJobIDs       []string
	AskingJobIDs               []string
	ActionableDependentJobIDs  []string
}

// WorkerOutcomeFact captures the latest effective outcome per worker while
// retaining any older outstanding deliveries or overlays, for turn settlement
// and report-eligibility evaluation.
type WorkerOutcomeFact struct {
	Key                 WorkerRoundKey
	State               workerstate.State
	Reason              workerstate.Reason
	OutcomeStatus       string
	ResultID            string
	LatestResultJobID   string
	LatestResultOrdinal int64
	Accounted           bool
	UnaccountedJobs     []string
	DeliveryOutstanding bool
	PendingDeliveryJobs []string
	Overlay             OverlayDisposition
	PendingOverlayJobs  []string
	Reusable            bool
	Ops                 []workerstate.Operation
}

// EligibilityInputs is the versioned shared disposition contract consumed by
// wake/sleep admission, continuation/settlement, and report closeout
// eligibility.
type EligibilityInputs struct {
	ProjectID               string
	CoordinatorSessionID    string
	WorkerGeneration        int64
	ProgressVersion         int64
	RunID                   string
	IntentID                string
	Known                   bool
	Unknown                 *ReadUnknownError
	Work                    WorkProjection
	Capacity                CapacityProjection
	WholeSet                WholeSetProjection
	Obligations             ObligationsProjection
	LatestEffectiveOutcomes []WorkerOutcomeFact
}

// A damaged record with a settled or absent round needs no intervention to end a wait.
func (w WorkerReading) blockedByInstructions() bool {
	return w.State == workerstate.Recovering && w.Reason == workerstate.ReasonUnreadable && (w.Queued || w.Prerequisite.Held)
}

// Work derives the work-state counts from r.
func (r ParentReading) Work() WorkProjection {
	p := WorkProjection{
		Known:                r.Known,
		Generation:           r.Generation,
		PendingDeliveryCount: len(r.PendingDeliveryJobs),
		PendingOverlayCount:  len(r.PendingOverlayJobs),
	}
	countedDeliveryJobs := map[string]struct{}{}
	for _, w := range r.Workers {
		workerOutstanding := false
		switch w.State {
		case workerstate.Working:
			workerOutstanding = true
			p.RunnableCount++
			switch {
			case w.ApprovalWait || w.Reason == workerstate.ReasonApprovalWait:
				p.ApprovalWaitCount++
			case w.Parked || w.Reason == workerstate.ReasonParked:
				p.ParkedCount++
			case w.Queued || w.Reason == workerstate.ReasonQueued:
				p.QueuedCount++
			default:
				p.RunningCount++
			}
		case workerstate.Asking:
			workerOutstanding = true
			p.AskingCount++
		case workerstate.Waiting:
			p.HeldOnPrerequisiteCount++
			if w.Prerequisite.ActionableFailure && !w.Prerequisite.HasActiveProducer {
				p.ActionablePrerequisiteCount++
			}
		case workerstate.Delivered:
		case workerstate.Idle, workerstate.Failed:
			if isPartialOrFailedOutcome(w) {
				p.IdlePartialOrFailedCount++
			}
		case workerstate.Recovering:
			workerOutstanding = w.blockedByInstructions()
		case workerstate.Planned, workerstate.Closed:
		}
		if len(w.UnaccountedJobs) > 0 {
			p.UnaccountedCount += len(w.UnaccountedJobs)
		} else if w.Unaccounted {
			p.UnaccountedCount++
		}
		if w.Overlay == OverlayShelved {
			p.ShelvedOverlayCount++
		}
		if w.DeliveryOutstanding && !workerOutstanding {
			workerOutstanding = true
		}
		for _, id := range w.PendingDeliveryJobs {
			countedDeliveryJobs[id] = struct{}{}
		}
		if workerOutstanding {
			p.OutstandingCount++
		}
		if w.Reusable && !w.Closed {
			p.ReusableWorkers = append(p.ReusableWorkers, w.Key)
		}
	}
	// Any pending delivery job not already represented by a worker row still counts.
	for _, id := range r.PendingDeliveryJobs {
		if _, ok := countedDeliveryJobs[id]; !ok {
			p.OutstandingCount++
		}
	}
	return p
}

// Capacity derives model execution slot occupancy from r.
// Parked watches/processes/timers, asking workers, and prerequisite-held
// workers release slot capacity and occupy 0 slots.
func (r ParentReading) Capacity() CapacityProjection {
	p := CapacityProjection{
		Known:      r.Known,
		Generation: r.Generation,
	}
	for _, w := range r.Workers {
		if w.State != workerstate.Working {
			continue
		}
		if w.Parked || w.Reason == workerstate.ReasonParked {
			continue
		}
		p.OccupiedSlots++
		if w.ScopeMode == api.TaskScopeModeWrite {
			p.OccupiedWriteSlots++
		} else {
			p.OccupiedReadSlots++
		}
		if w.job != nil {
			p.OccupiedJobs = append(p.OccupiedJobs, *w.job)
		}
	}
	return p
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

	for _, w := range r.Workers {
		// Only the current round can answer a named wait. A previous result
		// may still be visible while its successor is running.
		if w.Key.JobID != "" && w.JobStatus.IsTerminal() && !w.DeliveryOutstanding && !slices.Contains(r.PendingDeliveryJobs, w.Key.JobID) {
			p.FinishedWorkers = append(p.FinishedWorkers, w.Key)
		}
		switch w.State {
		case workerstate.Working:
			// Active work (running, queued, approval wait, parked) is always
			// outstanding; a publishing exclusion cannot erase an active round.
			p.OutstandingWorkers = append(p.OutstandingWorkers, w.Key)
		case workerstate.Asking:
			p.AskingWorkers = append(p.AskingWorkers, w.Key)
			p.OutstandingWorkers = append(p.OutstandingWorkers, w.Key)
		case workerstate.Waiting:
			// Held solely on prerequisite is excluded from runnable count;
			// surface actionable producer failures so dependents never deadlock.
			if w.Prerequisite.ActionableFailure && !w.Prerequisite.HasActiveProducer {
				p.ActionableDependents = append(p.ActionableDependents, w.Key)
			}
		case workerstate.Recovering:
			if w.blockedByInstructions() {
				p.BlockedByInstructions = append(p.BlockedByInstructions, w.Key)
				p.OutstandingWorkers = append(p.OutstandingWorkers, w.Key)
			}
		case workerstate.Planned, workerstate.Delivered, workerstate.Idle, workerstate.Failed, workerstate.Closed:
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
	notSelected := func(k WorkerRoundKey) bool { return !slices.Contains(handles, k.WaitHandle()) }
	p.BlockedByInstructions = slices.DeleteFunc(slices.Clone(p.BlockedByInstructions), notSelected)
	p.ActionableDependents = slices.DeleteFunc(slices.Clone(p.ActionableDependents), notSelected)
	p.InterruptReason = p.interruption()
	return p
}

// WaitHandle names a worker for waits and watches, including standalone jobs.
func (k WorkerRoundKey) WaitHandle() string {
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
		h := k.WaitHandle()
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

// Obligations derives the unresolved coordinator obligations from r.
func (r ParentReading) Obligations() ObligationsProjection {
	p := ObligationsProjection{
		Known:                r.Known,
		Generation:           r.Generation,
		PendingDeliveryJobs:  append([]string(nil), r.PendingDeliveryJobs...),
		PendingOverlayJobIDs: append([]string(nil), r.PendingOverlayJobs...),
	}
	for _, w := range r.Workers {
		switch w.State {
		case workerstate.Working:
			p.HasActiveWork = true
		case workerstate.Asking:
			p.HasAskingDecisions = true
			if id := strings.TrimSpace(w.Key.JobID); id != "" {
				p.AskingJobIDs = append(p.AskingJobIDs, id)
			}
		case workerstate.Waiting:
			if w.Prerequisite.ActionableFailure && !w.Prerequisite.HasActiveProducer {
				p.HasActionablePrerequisites = true
				if id := strings.TrimSpace(w.Key.JobID); id != "" {
					p.ActionableDependentJobIDs = append(p.ActionableDependentJobIDs, id)
				}
			}
		case workerstate.Recovering:
			p.HasActiveWork = p.HasActiveWork || w.blockedByInstructions()
		case workerstate.Planned, workerstate.Delivered, workerstate.Idle, workerstate.Failed, workerstate.Closed:
		}
		if len(w.UnaccountedJobs) > 0 {
			p.HasUnaccountedResults = true
			for _, id := range w.UnaccountedJobs {
				if id = strings.TrimSpace(id); id != "" && !slices.Contains(p.UnaccountedJobIDs, id) {
					p.UnaccountedJobIDs = append(p.UnaccountedJobIDs, id)
				}
			}
		} else if w.Unaccounted {
			p.HasUnaccountedResults = true
			id := strings.TrimSpace(w.LatestResultJobID)
			if id == "" {
				id = strings.TrimSpace(w.Key.JobID)
			}
			if id == "" {
				id = strings.TrimSpace(w.Key.WorkerID)
			}
			if id != "" && !slices.Contains(p.UnaccountedJobIDs, id) {
				p.UnaccountedJobIDs = append(p.UnaccountedJobIDs, id)
			}
		}
	}
	p.HasPendingDeliveries = len(p.PendingDeliveryJobs) > 0
	p.HasUnresolvedOverlays = len(p.PendingOverlayJobIDs) > 0
	sort.Strings(p.UnaccountedJobIDs)
	sort.Strings(p.AskingJobIDs)
	sort.Strings(p.ActionableDependentJobIDs)
	return p
}

// EligibilityInputs packages the versioned shared reading and its named
// projections for continuation, wake/sleep, and report closeout admission.
func (r ParentReading) EligibilityInputs(progressVersion int64, runID, intentID string) EligibilityInputs {
	outcomes := make([]WorkerOutcomeFact, 0, len(r.Workers))
	for _, w := range r.Workers {
		outcomes = append(outcomes, WorkerOutcomeFact{
			Key:                 w.Key,
			State:               w.State,
			Reason:              w.Reason,
			OutcomeStatus:       w.OutcomeStatus,
			ResultID:            w.ResultID,
			LatestResultJobID:   w.LatestResultJobID,
			LatestResultOrdinal: w.LatestResultOrdinal,
			Accounted:           w.Accounted,
			UnaccountedJobs:     append([]string(nil), w.UnaccountedJobs...),
			DeliveryOutstanding: w.DeliveryOutstanding,
			PendingDeliveryJobs: append([]string(nil), w.PendingDeliveryJobs...),
			Overlay:             w.Overlay,
			PendingOverlayJobs:  append([]string(nil), w.PendingOverlayJobs...),
			Reusable:            w.Reusable,
			Ops:                 append([]workerstate.Operation(nil), w.Ops...),
		})
	}
	return EligibilityInputs{
		ProjectID:               r.ProjectID,
		CoordinatorSessionID:    r.CoordinatorSessionID,
		WorkerGeneration:        r.Generation,
		ProgressVersion:         progressVersion,
		RunID:                   strings.TrimSpace(runID),
		IntentID:                strings.TrimSpace(intentID),
		Known:                   r.Known,
		Unknown:                 r.Unknown,
		Work:                    r.Work(),
		Capacity:                r.Capacity(),
		WholeSet:                r.WholeSetWait(""),
		Obligations:             r.Obligations(),
		LatestEffectiveOutcomes: outcomes,
	}
}

// RuntimeOccupied reports whether active execution (running, queued, approval
// wait, or parked watch/process/timer), pending outcome delivery, or unknown
// worker state occupies the parent's runtime. Delivered asking decisions and
// prerequisite holds remain task obligations rather than runtime occupancy,
// while WholeSetWait still interrupts for them.
func (r ParentReading) RuntimeOccupied() bool {
	if !r.Known {
		return true
	}
	return r.Work().RunnableCount > 0 || len(r.PendingDeliveryJobs) > 0
}

// DeliveredJobIDs returns the job (or worker) IDs of workers currently in the
// Delivered state, sorted deterministically.
func (r ParentReading) DeliveredJobIDs() []string {
	var ids []string
	for _, w := range r.Workers {
		if w.State != workerstate.Delivered {
			continue
		}
		id := strings.TrimSpace(w.Key.JobID)
		if id == "" {
			id = strings.TrimSpace(w.Key.WorkerID)
		}
		if id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

func isPartialOrFailedOutcome(w WorkerReading) bool {
	return w.State == workerstate.Failed || outcomeLeftWorkOpen(w.OutcomeStatus)
}

// outcomeLeftWorkOpen reports whether a settled round's outcome status, its
// leg status or else its task status, leaves part of the assignment open.
func outcomeLeftWorkOpen(status string) bool {
	return status == string(api.WorkerStatusFailed) ||
		workercloseout.StateFromLegStatus(status) == string(api.WorkerSummaryStatusPartial)
}
