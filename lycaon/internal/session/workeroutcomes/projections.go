package workeroutcomes

import (
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/session/workercloseout"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// WaitInterruptReason classifies why a whole-set wait cannot sleep or settle as
// satisfied and must instead wake with a specific priority reason.
type WaitInterruptReason string

const (
	WaitInterruptNone               WaitInterruptReason = ""
	WaitInterruptUnknown            WaitInterruptReason = "unknown"
	WaitInterruptDecision           WaitInterruptReason = "decision_pending"
	WaitInterruptPrerequisiteAction WaitInterruptReason = "prerequisite_action_required"
)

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
	State               api.WorkerState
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
		case api.WorkerStateWorking:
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
		case api.WorkerStateAsking:
			workerOutstanding = true
			p.AskingCount++
		case api.WorkerStateWaiting:
			if w.Reason == workerstate.ReasonRunPaused {
				workerOutstanding = true
				break
			}
			p.HeldOnPrerequisiteCount++
			if w.Prerequisite.ActionableFailure && !w.Prerequisite.HasActiveProducer {
				p.ActionablePrerequisiteCount++
			}
		case api.WorkerStateDelivered:
		case api.WorkerStateIdle, api.WorkerStateFailed:
			if isPartialOrFailedOutcome(w) {
				p.IdlePartialOrFailedCount++
			}
		case api.WorkerStatePlanned, api.WorkerStateClosed, api.WorkerStateRecovering:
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
		if w.State != api.WorkerStateWorking {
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
				// It goes on with its run, so its result is still to come.
				p.OutstandingWorkers = append(p.OutstandingWorkers, w.Key)
				break
			}
			// Held solely on prerequisite is excluded from runnable count;
			// surface actionable producer failures so dependents never deadlock.
			if w.Prerequisite.ActionableFailure && !w.Prerequisite.HasActiveProducer {
				p.ActionableDependents = append(p.ActionableDependents, w.Key)
			}
		case api.WorkerStatePlanned, api.WorkerStateDelivered, api.WorkerStateIdle, api.WorkerStateFailed, api.WorkerStateClosed, api.WorkerStateRecovering:
		}
	}

	for _, jobID := range r.PendingDeliveryJobs {
		if exclude != "" && jobID == exclude && !slices.Contains(r.NonTerminalDeliveryJobs, jobID) {
			continue
		}
		p.OutstandingDeliveryJobs = append(p.OutstandingDeliveryJobs, jobID)
	}

	switch {
	case len(p.AskingWorkers) > 0:
		p.InterruptReason = WaitInterruptDecision
		p.Satisfied = false
	case len(p.ActionableDependents) > 0:
		p.InterruptReason = WaitInterruptPrerequisiteAction
		p.Satisfied = false
	case len(p.OutstandingWorkers) > 0 || len(p.OutstandingDeliveryJobs) > 0:
		p.Satisfied = false
	default:
		p.Satisfied = true
	}
	return p
}

// WakeableOverlayJobs lists the jobs whose open changes wait on the coordinator
// now: those of every worker with no round running, queued, asking or held. A
// worker still carrying on may add to its earlier parts, so they wait for it.
func (r ParentReading) WakeableOverlayJobs() []string {
	carryingOn := map[string]struct{}{}
	for _, w := range r.Workers {
		switch w.State {
		case api.WorkerStateWorking, api.WorkerStateAsking, api.WorkerStateWaiting:
			for _, id := range w.PendingOverlayJobs {
				carryingOn[id] = struct{}{}
			}
		case api.WorkerStatePlanned, api.WorkerStateDelivered, api.WorkerStateIdle, api.WorkerStateFailed, api.WorkerStateClosed, api.WorkerStateRecovering:
		}
	}
	var out []string
	for _, id := range r.PendingOverlayJobs {
		if _, ok := carryingOn[id]; !ok {
			out = append(out, id)
		}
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
		case api.WorkerStateWorking:
			p.HasActiveWork = true
		case api.WorkerStateAsking:
			p.HasAskingDecisions = true
			if id := strings.TrimSpace(w.Key.JobID); id != "" {
				p.AskingJobIDs = append(p.AskingJobIDs, id)
			}
		case api.WorkerStateWaiting:
			if w.Reason == workerstate.ReasonRunPaused {
				p.HasActiveWork = true
				break
			}
			if w.Prerequisite.ActionableFailure && !w.Prerequisite.HasActiveProducer {
				p.HasActionablePrerequisites = true
				if id := strings.TrimSpace(w.Key.JobID); id != "" {
					p.ActionableDependentJobIDs = append(p.ActionableDependentJobIDs, id)
				}
			}
		case api.WorkerStatePlanned, api.WorkerStateDelivered, api.WorkerStateIdle, api.WorkerStateFailed, api.WorkerStateRecovering, api.WorkerStateClosed:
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
		if w.State != api.WorkerStateDelivered {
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
	return w.State == api.WorkerStateFailed || outcomeLeftWorkOpen(w.OutcomeStatus)
}

// outcomeLeftWorkOpen reports whether a settled round's outcome status, its
// leg status or else its task status, leaves part of the assignment open.
func outcomeLeftWorkOpen(status string) bool {
	return status == string(api.WorkerStatusFailed) ||
		workercloseout.StateFromLegStatus(status) == string(api.WorkerSummaryStatusPartial)
}
